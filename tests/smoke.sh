#!/usr/bin/env bash
# Check a scripted CLI turn and the ACP handshake on each release platform.
#   tests/smoke.sh ./ada [expected-version]
set -eu
ADA=$(cd "$(dirname "$1")" && pwd)/$(basename "$1")
T=$(mktemp -d "${TMPDIR:-/tmp}/ada-smoke.XXXXXX")
trap 'rm -rf "$T"' EXIT
# Git Bash on Windows: hand native paths to ada.exe
native() { if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi; }
N=$(native "$T")
export ADA_KEYCHAIN_FILE="$N/keys.json" XDG_DATA_HOME="$N/data" XDG_CONFIG_HOME="$N/config" XDG_CACHE_HOME="$N/cache" ADA_DB="$N/ada.db" ADA_OFFLINE=1 ADA_NO_UPDATE=1
unset ADA_PROVIDER
"$ADA" --version
test "$("$ADA" --licenses)" = $'MIT\nApache-2.0\nUnicode-3.0\nICU\nBSD-3-Clause'
if [ -n "${2:-}" ]; then [ "$("$ADA" --version)" = "ada $2" ] || { echo "expected version $2"; exit 1; }; fi
mkdir -p "$T/w"
cat > "$T/s.jsonl" <<'S'
{"tool":"write","input":{"path":"hello.txt","content":"hello from ada\n"}}
{"tool":"bash","input":{"command":"echo shell-$((6*7)); cat hello.txt"}}
{"tool":"read","input":{"path":"hello.txt"}}
{"text":"Done."}
S
out=$(cd "$T/w" && ADA_MOCK_SCRIPT="$N/s.jsonl" "$ADA" --yolo -p "smoke" 2>&1) || { echo "$out"; exit 1; }
grep -q "shell-42" <<<"$out" || { echo "$out"; echo "shell tool failed"; exit 1; }
grep -q "hello from ada" <<<"$out" || { echo "$out"; echo "read/write failed"; exit 1; }
"$ADA" sessions >/dev/null
for version in 1 2; do
  reply=$(cd "$T/w" && printf '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%s}}\n' "$version" | "$ADA" acp)
  grep -q "\"protocolVersion\":$version" <<<"$reply" || { echo "ACP v$version handshake failed: $reply" >&2; exit 1; }
done
if [ "$(uname -s)" = Darwin ]; then
  link="$(cd "$T" && pwd -P)/ada-link"
  log="$T/linked-shell.log"
  ln -s "$ADA" "$link"
  # Wait for the CLI to open the kernel before removing its launch link.
  {
    for _ in {1..100}; do
      if grep -Fq '› ' "$log" 2>/dev/null; then
        unlink "$link" && printf 'smoke\n/exit\n'
        break
      fi
      sleep 0.05
    done
  } | (
    cd "$T/w"
    ADA_SANDBOX_HELPER= ADA_MOCK_SCRIPT="$N/s.jsonl" "$link" --no-plugins --no-save --sandbox on --yolo >"$log" 2>&1
  )
  grep -q "shell-42" "$log" || {
    cat "$log" >&2
    echo "sandbox shell failed after the launch link was removed" >&2
    exit 1
  }
fi
echo "smoke ok"
