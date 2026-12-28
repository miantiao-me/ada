"""Measure Ada with local fixtures only. All metrics are lower-is-better."""

import argparse
import json
import os
import platform
import sqlite3
import subprocess
import sys
from contextlib import closing
from pathlib import Path
from statistics import median
from tempfile import TemporaryDirectory
from time import perf_counter_ns


def measure(args, root):
    binary = args.binary.resolve(strict=True)
    db, script, record = (root / name for name in ("fixture.db", "model.jsonl", "requests.jsonl"))
    env = {k: v for k, v in os.environ.items() if not k.startswith("ADA_")}
    env.update(HOME=str(root), USERPROFILE=str(root), XDG_CONFIG_HOME=str(root / "config"),
               XDG_CACHE_HOME=str(root / "cache"), XDG_DATA_HOME=str(root / "data"),
               ADA_KEYCHAIN_FILE=str(root / "keys"), ADA_OFFLINE="1", ADA_NO_UPDATE="1",
               ADA_DB=str(db), ADA_MOCK_SCRIPT=str(script))
    script.write_text('{"text":"ok"}\n', encoding="utf-8")
    metrics = {"binary_bytes": binary.stat().st_size}

    def run(*argv, stdin="", **extra):
        return subprocess.run([binary, *argv], cwd=root, env={**env, **extra}, input=stdin,
                              text=True, encoding="utf-8", check=True, timeout=30,
                              stdout=subprocess.PIPE).stdout

    def sample(name, fn, reset=lambda: None):
        fn()
        reset()
        samples = []
        for _ in range(args.runs):
            start = perf_counter_ns()
            fn()
            samples.append((perf_counter_ns() - start) / 1e6)
            reset()
        metrics[name + "_ms"] = round(median(samples), 3)

    def initialize():
        response = run("--no-save", "acp", stdin=json.dumps({
            "jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {"protocolVersion": 2}
        }) + "\n")
        assert json.loads(response.splitlines()[0])["result"]["protocolVersion"] == 2

    sample("version", lambda: run("--version"))
    sample("doctor", lambda: run("--no-save", "doctor", "--json"))
    sample("acp_initialize", initialize)
    sample("prompt", lambda: run("--no-save", "-p", "hello", "--output-format", "json"))
    if not args.startup:
        assert not db.exists(), "--no-save created the session database"
        run("-p", "hello", "--output-format", "json", ADA_MOCK_RECORD=str(record))
        request = json.loads(record.read_text(encoding="utf-8").splitlines()[0])
        prefix = {k: request[k] for k in ("system", "tools")}
        metrics["initial_prompt_tokens_est"] = (len(json.dumps(
            prefix, ensure_ascii=False, separators=(",", ":")).encode()) + 3) // 4
        (root / "sample.txt").write_text("hello world\n" * 1000, encoding="utf-8")
        script.write_text('{"tool":"read","input":{"path":"sample.txt"}}\n{"text":"ok"}\n', encoding="utf-8")
        sample("read_tool", lambda: run("--no-save", "-p", "read", "--output-format", "json"))
        script.write_text('{"text":"ok"}\n', encoding="utf-8")
        for size in (10, 100, 1000):
            with closing(sqlite3.connect(db)) as conn, conn:
                sid = f"s_{size:024x}"
                conn.executemany("INSERT OR IGNORE INTO sessions(id,cwd,created_ns) VALUES(?,?,?)",
                                 [(f"s_{i:024x}", str(root), i) for i in range(1, size + 1)])
                head = None
                for i in range(size):
                    eid = f"e_{size:012x}{i:012x}"
                    conn.execute("INSERT INTO events(id,parent_id,session_id,ts_ns,kind,payload) VALUES(?,?,?,?,?,?)",
                                 (eid, head, sid, i, "user", b'{"text":"hello"}'))
                    head = eid
                conn.execute("UPDATE sessions SET head=? WHERE id=?", (head, sid))
            sample(f"list_{size}", lambda: run("sessions", "--json"))

            def resume(sid=sid):
                run("-s", sid, "-p", "continue", "--output-format", "json")

            def rewind(head=head, sid=sid):
                with closing(sqlite3.connect(db)) as conn, conn:
                    conn.execute("UPDATE sessions SET head=? WHERE id=?", (head, sid))

            sample(f"resume_{size}", resume, rewind)

        # Pin a reader so checkpoints cannot recycle WAL frames between samples.
        disk = root / "writes.db"
        wal = root / "writes.db-wal"
        (root / "short.txt").write_text("hello world\n" * 12, encoding="utf-8")
        run("sessions", "--json", ADA_DB=str(disk))
        with closing(sqlite3.connect(disk)) as reader:
            reader.execute("BEGIN")
            reader.execute("SELECT count(*) FROM sessions").fetchone()

            def wal_size():
                return wal.stat().st_size if wal.exists() else 0

            start = wal_size()
            run("sessions", "--json", ADA_DB=str(disk))
            assert wal_size() == start, "listing sessions wrote to the WAL"
            for name, reads in (("prompt", 0), ("read_10", 10)):
                script.write_text('{"tool":"read","input":{"path":"short.txt"}}\n' * reads
                                  + '{"text":"ok"}\n', encoding="utf-8")
                start = wal_size()
                for _ in range(5):
                    result = json.loads(run("-p", "hello", "--output-format", "json", ADA_DB=str(disk)))
                    assert result["result"] == "ok" and result["steps"] == reads + 1, result
                metrics[name + "_wal_bytes"] = round((wal_size() - start) / 5)

    if sys.platform != "win32":
        import resource
        peak = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss
        metrics["peak_rss_bytes"] = peak if sys.platform == "darwin" else peak * 1024
    return metrics


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--binary", type=Path, default=Path("build/ada"))
    parser.add_argument("--runs", type=int, default=5)
    parser.add_argument("--startup", action="store_true")
    parser.add_argument("--baseline", type=Path)
    parser.add_argument("--output", type=Path, default=Path("build/bench.json"))
    args = parser.parse_args()
    with TemporaryDirectory() as temp:
        metrics = measure(args, Path(temp))
    target = f"{sys.platform}-{platform.machine()}"
    report = {"target": target, "runs": args.runs, "metrics": metrics}
    limits = {"binary_bytes": .05, "peak_rss_bytes": .15, "initial_prompt_tokens_est": .10}
    failed = []
    if args.baseline:
        previous = json.loads(args.baseline.read_text(encoding="utf-8"))
        if previous["target"] != target:
            parser.error("baseline platform mismatch")
        for key, value in metrics.items():
            if key.endswith("_wal_bytes") and key not in previous["metrics"]:
                continue
            before = previous["metrics"][key]
            if value > before * (1 + limits.get(key, .20)):
                failed.append(f"{key} grew from {before} to {value}")
    args.output.write_text(json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, indent=2))
    if summary := os.getenv("GITHUB_STEP_SUMMARY"):
        with open(summary, "a", encoding="utf-8") as out:
            print(f"### Ada benchmarks ({target})\n\nMetric | Value\n---|---:", file=out)
            for name, value in metrics.items():
                print(f"{name} | {value}", file=out)
    if failed:
        sys.exit("\n".join(failed))


if __name__ == "__main__":
    main()
