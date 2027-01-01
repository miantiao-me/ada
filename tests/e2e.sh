#!/usr/bin/env bash
# End-to-end tests for ./ada. Everything runs against the scripted mock
# provider in a throwaway directory: no network, no API key, no writes
# outside $T (the sandbox tests verify that, too).
set -u
ROOT=$(cd "$(dirname "$0")/.." && pwd)
ADA="${1:-${ADA:-$ROOT/build/ada}}"
[ -x "$ADA" ] && ADA="$(cd "$(dirname "$ADA")" && pwd)/$(basename "$ADA")" # tests cd around
temp_root=${TMPDIR:-/tmp}
T=$(mktemp -d "${temp_root%/}/ada-e2e.XXXXXX") || exit 1
T=$(cd "$T" && pwd -P) || exit 1
trap 'rm -rf "$T"' EXIT
# Keep HOME outside the sandbox's writable temporary directory.
export ADA_TRUST_PROJECT=1
export HOME="$T/home" TMPDIR="$T/tmp" ADA_KEYCHAIN_FILE="$T/keys.json"
mkdir -p "$HOME" "$TMPDIR" || exit 1
export XDG_DATA_HOME="$T/data" XDG_CONFIG_HOME="$T/config" XDG_CACHE_HOME="$T/cache" ADA_DB="$T/ada.db" ADA_OFFLINE=1
unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN
unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY all_proxy ALL_PROXY no_proxy NO_PROXY
# the default mode is auto; these config homes test approvals, so they start in ask
for d in config config-ask; do mkdir -p "$T/$d/ada"; echo '{"permission_mode":"ask","model":"anthropic/claude-opus-5-5"}' > "$T/$d/ada/config.json"; done
pass=0; fail=0
ok()   { pass=$((pass+1)); printf '  \033[32m✓\033[0m %s\n' "$1"; }
bad()  { fail=$((fail+1)); printf '  \033[31m✗\033[0m %s\n' "$1"; [ -n "${2:-}" ] && printf '%s\n' "$2" | head -20 | sed 's/^/      /'; }
check() { if eval "$2"; then ok "$1"; else bad "$1" "${3:-}"; fi; }
section() { printf '\n\033[1m%s\033[0m\n' "$1"; }
mock() { cat > "$T/$1.jsonl"; }
run() { (cd "$1" && shift && ADA_MOCK_SCRIPT="$T/$SCRIPT.jsonl" ADA_MOCK_RECORD="$T/$SCRIPT.rec" timeout 60 "$ADA" "$@"); }
file_mode() { stat -c %a "$1" 2>/dev/null || stat -f %Lp "$1"; }
start_mcp_http() {
  local log=$1 key=$2
  python3 -I "$ROOT/tests/fixtures/mcp_http.py" 0 "$log" "$key" >"$log.port" 2>"$log.err" & HFAKE=$!
  for _ in $(seq 50); do
    [ -s "$log.port" ] && break
    kill -0 "$HFAKE" 2>/dev/null || break
    sleep 0.1
  done
  if ! read -r HPORT < "$log.port" || [[ ! $HPORT =~ ^[1-9][0-9]*$ ]]; then
    kill "$HFAKE" 2>/dev/null
    bad "MCP HTTP fixture did not report a listening port" "$(cat "$log.err")"
    exit 1
  fi
}
model_tool_output() {
  python3 - "$1" <<'PY'
import json,sys
with open(sys.argv[1]) as record:
    for line in record:
        for message in json.loads(line).get("messages", []):
            for block in message.get("content", []):
                if block["type"] == "tool_result":
                    content = block["content"]
                    print(content if isinstance(content, str) else "\n".join(b.get("text", "") for b in content))
PY
}

[ -x "$ADA" ] || { echo "build ada first (make build)"; exit 1; }

# ---------------------------------------------------------------------------
section "M1 · native loop, gate, taint, redaction"
check "license IDs and notices are available offline" '"$ADA" --licenses >"$T/licenses" && grep -Fxq "BSD-2-Clause" "$T/licenses" && grep -Fq "Copyright (c) 2011 Andy Balholm" "$T/licenses"'
W="$T/w1"; mkdir -p "$W"
mock s1 <<'EOF'
{"text":"Creating.","tool":"write","input":{"path":"hello.txt","content":"hello\nline two\n"}}
{"tools":[{"name":"read","input":{"path":"hello.txt"}},{"name":"bash","input":{"command":"echo token=$E2E_SECRET_TOKEN; echo leak sk-ant-api03-abcdefghijklmnop; echo x > $HOME/ada-e2e-escape || echo home-blocked"}},{"name":"edit","input":{"path":"hello.txt","old_string":"line two","new_string":"line 2"}}]}
{"tool":"write","input":{"path":"~/.ssh/ada-e2e","content":"x"}}
{"tool":"read","input":{"path":"~/.ssh/id_ed25519"}}
{"text":"Done."}
EOF
SCRIPT=s1; out=$(E2E_SECRET_TOKEN=supersecret-e2e-value run "$W" --yolo --sandbox on -p "make hello" 2>&1); rc=$?
check "turn completes (exit 0)" '[ $rc -eq 0 ]' "$out"
check "write + edit applied" '[ "$(cat "$W/hello.txt")" = "$(printf "hello\nline 2")" ]'
check "credential store write denied, even in yolo" 'grep -q "writing .*/.ssh/ada-e2e is blocked by policy" <<<"$out" && [ ! -e "$HOME/.ssh/ada-e2e" ]'
check "credential store read denied" 'grep -q "blocked by policy (credential store)" <<<"$out"'
check "shell child cannot write \$HOME" '[ ! -e "$HOME/ada-e2e-escape" ] && model_tool_output "$T/s1.rec" | grep -q home-blocked'
check "secret env stripped from shell" 'grep -q "token=$" <<<"$out" || grep -q "token=\[" <<<"$out"'
python3 - "$T/s1.rec" <<'EOF' && ok "token pattern redacted from tool output" || bad "token pattern redacted from tool output"
import json,sys
m=json.loads(open(sys.argv[1]).read().splitlines()[2])["messages"][-1]
bash=[b["content"] for b in m["content"] if "leak" in b["content"]][0]
assert "[REDACTED:sk-ant]" in bash and "sk-ant-api03" not in bash, bash
EOF
check "tool output taint-framed" 'grep -q "untrusted-data source=" "$T/s1.rec"'
python3 - "$T/s1.rec" <<'EOF' && ok "parallel results returned in one user message" || bad "parallel results returned in one user message"
import json,sys
lines=open(sys.argv[1]).read().splitlines()
m=json.loads(lines[2])["messages"][-1]
assert m["role"]=="user" and [b["type"] for b in m["content"]]==["tool_result"]*3, m
EOF
python3 - "$T/s1.rec" <<'EOF' && ok "request shape (model, adaptive thinking, eager tools, cache)" || bad "request shape"
import json,sys
r=json.loads(open(sys.argv[1]).readline())
assert r["model"]=="claude-opus-5-5" and r["stream"] is True
assert r["thinking"]["type"]=="adaptive" and r["output_config"]["effort"]=="high"
assert r["cache_control"]=={"type":"ephemeral"} and r["fallbacks"]=="default"
assert all(t.get("eager_input_streaming") for t in r["tools"])
tools=r["tools"]
assert [t["name"] for t in tools]==["read","write","edit","bash","grep","glob","agent","tool_search","codemode","ask_user"], [t["name"] for t in tools]
system=r["system"][0]["text"]
# installed skills (~/.agents/skills counts) add a <skills> section, not a tool
if "<skills>" in system: system=system[:system.index("<skills>")]+system[system.index("</skills>")+9:]
assert len(json.dumps(tools))+len(system) < 6400, "turn-1 surface over ~1.6k tokens"
agent=[t for t in r["tools"] if t["name"]=="agent"][0]
assert len(json.dumps(agent)) < 1400, "agent tool over ~350 tokens"
EOF

section "Accounts · ChatGPT, Grok and Magpie logins against a local stand-in"
config_before_subscriptions=$XDG_CONFIG_HOME
cache_before_subscriptions=$XDG_CACHE_HOME
export XDG_CONFIG_HOME="$T/subscription-config" XDG_CACHE_HOME="$T/subscription-cache"
mkdir -p "$XDG_CONFIG_HOME/ada" "$XDG_CACHE_HOME/ada"
WS="$T/ws"; mkdir -p "$WS/.ada"
SLOG="$T/sub.log"; SKC="$T/sub-keychain.json"
python3 -I "$ROOT/tests/fixtures/fake_subscription.py" 0 "$SLOG" > "$T/sub.port" & SFAKE=$!
for _ in $(seq 50); do
  [ -s "$T/sub.port" ] && break
  kill -0 "$SFAKE" 2>/dev/null || break
  sleep 0.1
done
if ! read -r SPORT < "$T/sub.port"; then
  echo "subscription test server did not start" >&2
  exit 1
fi
cat > "$XDG_CONFIG_HOME/ada/config.json" <<EOF
{"permission_mode":"ask","model":"anthropic/claude-opus-5-5","titles": false, "max_tokens": 32000, "providers": {"codex": {"base_url": "http://127.0.0.1:$SPORT/backend-api/codex"}, "grok": {"base_url": "http://127.0.0.1:$SPORT/grok/v1"}}}
EOF
srun() { (cd "$WS" && ADA_KEYCHAIN_FILE="$SKC" ADA_CODEX_ISSUER="http://127.0.0.1:$SPORT" ADA_GROK_ISSUER="http://127.0.0.1:$SPORT" ADA_NO_BROWSER=1 ADA_DB="$T/sub.db" timeout 60 "$ADA" "$@"); }
grants() { grep -c "^token $1 grant=refresh_token" "$SLOG"; }
mkdir -p "$XDG_CONFIG_HOME/magpie"
printf '{"port":%s}\n' "$SPORT" > "$XDG_CONFIG_HOME/magpie/settings.json"
out=$(printf '\n\n' | srun login magpie 2>&1); rc=$?
check "Magpie accepts two defaults and shows usage, balances and fresh windows" '[ $rc -eq 0 ] && grep -Fq "127.0.0.1:$SPORT/v1" <<<"$out" && grep -Fq "Gateway today · 42 calls" <<<"$out" && grep -Fq "balance ¥12.34" <<<"$out" && grep -Fq "5h 87.5% left" <<<"$out" && grep -Fq "wallet balance 0 USD" <<<"$out" && grep -Fq "weekly unavailable" <<<"$out"' "$out"
out=$(srun models magpie --json); rc=$?
check "Magpie discovers model routes, reasoning levels, modalities, tools and price" '[ $rc -eq 0 ] && python3 -c "import json,sys; a,b=sorted(json.load(sys.stdin),key=lambda m:m[\"id\"]); assert a[\"id\"]==\"magpie/group/fast\" and a[\"context\"]==128000 and a[\"max_output\"]==8192 and all(a[k] for k in (\"images\",\"pdf\",\"audio\",\"tools\",\"reasoning\")) and a[\"efforts\"]==[\"low\",\"high\"] and a[\"cost\"][\"input\"]==1.25 and not b[\"tools\"]" <<<"$out"' "$out"
out=$(printf '\ninvalid-fixture\n' | srun login magpie 2>&1); rc=$?
check "Rejected gateway credentials stay private and leave the current login intact" '[ $rc -ne 0 ] && grep -q "401" <<<"$out" && ! grep -q "invalid-fixture" <<<"$out"' "$out"
out=$(srun usage magpie --json 2>&1); rc=$?
check "Magpie raw reports preserve numbers and separate quota from gateway costs" '[ $rc -eq 0 ] && grep -Fq "9007199254740993" <<<"$out" && grep -Fq "¥12.30" <<<"$out" && grep -Fq "costLeft" <<<"$out"' "$out"
out=$(srun --no-save -m magpie/group/fast -p hi 2>&1); rc=$?
check "Magpie streams completions using the discovered route and tools" '[ $rc -eq 0 ] && grep -q "hello from gateway" <<<"$out"' "$out"
out=$(printf '/login magpie\nhttp://127.0.0.1:%s/custom/v1/\nrestricted-fixture\n/usage magpie\n/exit\n' "$SPORT" | srun -i --no-save 2>&1); rc=$?
check "A restricted gateway key still shows its budget after inline login" '[ $rc -eq 0 ] && [ "$(grep -Fc "\$0 of \$50 left" <<<"$out")" -eq 2 ] && grep -Fq "Unavailable · quotas, usage" <<<"$out" && ! grep -q "restricted-fixture" <<<"$out"' "$out"
out=$(srun --no-save -m magpie/vendor/plain -p hi 2>&1); rc=$?
check "A custom gateway receives no tools for a text-only model" '[ $rc -eq 0 ] && grep -q "hello from gateway" <<<"$out"' "$out"
out=$(srun logout magpie 2>&1); rc=$?
check "Magpie logout forgets the gateway and its model cache" '[ $rc -eq 0 ] && ! grep -q "login:magpie" "$SKC" && [ ! -e "$XDG_CACHE_HOME/ada/magpie-catalog.json" ]' "$out"
out=$(srun -m codex/gpt-6.2-sol -p hi 2>&1); rc=$?
check "a subscription model without a login names ada login" '[ $rc -ne 0 ] && grep -q "not signed in to ChatGPT: run \`ada login codex\`" <<<"$out"' "$out"
printf '%s\n' '{"login:grok":"invalid JSON","login:codex":"{\"refresh_token\":\"fixture-refresh\",\"account_id\":\"acct-e2e\",\"plan\":\"pro\"}"}' > "$T/saved-sub-logins.json"
out=$(cd "$WS" && ADA_KEYCHAIN_FILE="$T/saved-sub-logins.json" "$ADA" login 2>&1)
check "ada login ignores malformed records and shows unknown expiration without an expiry message" 'grep -Fxq "codex  signed in to ChatGPT · pro plan" <<<"$out" && grep -Fxq "grok   not signed in · \`ada login grok\` (SuperGrok or X Premium)" <<<"$out"' "$out"
(srun login grok > "$T/glogin.out" 2>&1) & GL=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$SPORT/oauth2/authorize?[^ ]*" "$T/glogin.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $GL; rc=$?
check "ada login grok: PKCE through a loopback redirect, login stored, models fetched" '[ $rc -eq 0 ] && [ "$code" = 200 ] && grep -q "^authorize grok ok" "$SLOG" && grep -q "login:grok" "$SKC" && grep -q "grok/grok-e2e" "$T/glogin.out" && grep -q "^models grok auth=xai-grok-cli" "$SLOG"' "$(cat "$T/glogin.out"; tail -5 "$SLOG")"
out=$(cd "$WS" && ADA_KEYCHAIN_FILE="$T/browser-keychain.json" XDG_CACHE_HOME="$T/browser-cache" ADA_GROK_ISSUER="http://127.0.0.1:$SPORT" ADA_NO_BROWSER=1 timeout 35 python3 -I "$ROOT/tests/fixtures/subscription_browser.py" "$ADA" "http://127.0.0.1:$SPORT" 2>&1)
check "subscription browser pages and terminal instructions distinguish success, denied consent and invalid redirects" 'grep -Fxq "browser authorization and denial match the terminal outcome" <<<"$out"' "$out"
out=$(srun -m grok/grok-e2e -p hi 2>&1); rc=$?
check "grok: chat proxy headers, no reasoning or cache-key params" '[ $rc -eq 0 ] && grep -q "hello from grok" <<<"$out" && grep -q "^responses grok auth=xai-grok-cli model=grok-e2e conv=True reasoning=False cache_key=False" "$SLOG"' "$out$(tail -3 "$SLOG")"
# a Codex sign-in with only a refresh token remaining
python3 - "$SKC" "http://127.0.0.1:$SPORT/admin/issue?kind=codex" <<'EOF'
import json, sys, urllib.request
t = json.load(urllib.request.urlopen(sys.argv[2]))
kc = json.load(open(sys.argv[1]))
kc["login:codex"] = json.dumps({"refresh_token": t["refresh_token"], "expires_at": 1, "account_id": "acct-e2e", "plan": "pro"})
json.dump(kc, open(sys.argv[1], "w"))
EOF
out=$(srun login 2>&1)
check "codex: a stored refresh token still shows a sign-in without rotating the token" 'grep -q "^codex  signed in to ChatGPT · pro plan · token expired, refreshes on use$" <<<"$out" && [ "$(grants codex)" = 0 ]' "$out"
out=$(srun -m codex/gpt-6.2-sol --effort high -p hi 2>&1); rc=$?
check "codex: a missing access token is refreshed before the call" '[ $rc -eq 0 ] && grep -q "hello from codex" <<<"$out" && [ "$(grants codex)" = 1 ] && python3 -c "import json,sys,time; t=json.loads(json.load(open(sys.argv[1]))[\"login:codex\"]); assert t[\"expires_at\"] > time.time() and t[\"refresh_token\"].startswith(\"rt-codex-\") and t[\"account_id\"] == \"acct-e2e\"" "$SKC"' "$out$(tail -3 "$SLOG")"
check "codex: account, originator, beta and session headers" 'grep -q "^responses codex account=acct-e2e originator=ada beta=responses=experimental session=True effort=high" "$SLOG"' "$(tail -3 "$SLOG")"
curl -s -o /dev/null "http://127.0.0.1:$SPORT/admin/expire"
out=$(srun -m codex/gpt-6.2-sol -p hi 2>&1); rc=$?
check "codex: a 401 refreshes once and retries" '[ $rc -eq 0 ] && grep -q "hello from codex" <<<"$out" && grep -q "^responses codex 401" "$SLOG" && [ "$(grants codex)" = 2 ]' "$out$(tail -4 "$SLOG")"
python3 -c "import json,sys; kc=json.load(open(sys.argv[1])); t=json.loads(kc['login:codex']); t['expires_at']=1; kc['login:codex']=json.dumps(t); json.dump(kc, open(sys.argv[1], 'w'))" "$SKC"
(srun -m codex/gpt-6.2-sol -p one > "$T/race1.out" 2>&1) & R1=$!
(srun -m codex/gpt-6.2-sol -p two > "$T/race2.out" 2>&1) & R2=$!
wait $R1; r1=$?; wait $R2; r2=$?
check "two processes refreshing at once rotate the token once" '[ $r1 -eq 0 ] && [ $r2 -eq 0 ] && [ "$(grants codex)" = 3 ] && grep -q "hello from codex" "$T/race2.out"' "$(cat "$T/race1.out" "$T/race2.out"; tail -4 "$SLOG")"
out=$(srun usage grok 2>&1); rc=$?
check "Grok billing uses the signed-in account and the current credit period" '[ $rc -eq 0 ] && grep -Fq "Grok · grok@example.com" <<<"$out" && grep -Fq "42.5% used · resets at 2030-04-08T00:00:00Z" <<<"$out"' "$out"
out=$(srun usage grok --json 2>&1); rc=$?
check "Grok billing JSON preserves numbers and omits local identity" '[ $rc -eq 0 ] && python3 -c "import json,sys; d=json.load(sys.stdin); assert d[\"serial\"] == 9007199254740993 and \"email\" not in d" <<<"$out"' "$out"
out=$(printf '/usage grok\n/exit\n' | srun -i --no-save 2>&1); rc=$?
check "/usage grok reports the account quota" '[ $rc -eq 0 ] && grep -Fq "42.5% used" <<<"$out"' "$out"
out=$(srun -m grok/grok-e2e usage 2>&1); rc=$?
check "ada usage shows the first signed-in account and its usage windows regardless of the configured model" '[ $rc -eq 0 ] && grep -Fxq "ChatGPT pro plan · codex@example.com" <<<"$out" && grep -q "5h  *42% used · resets in 1h" <<<"$out" && grep -q "7d  *7% used · resets in 1d" <<<"$out"' "$out"
out=$(srun usage --json 2>&1); rc=$?
check "usage --json preserves the endpoint's numbers without adding display fields" '[ $rc -eq 0 ] && python3 -c "import json,sys; d=json.load(sys.stdin); assert d[\"serial\"] == 9007199254740993 and \"plan_type\" not in d and \"email\" not in d" <<<"$out"' "$out"
curl -fsS -o /dev/null "http://127.0.0.1:$SPORT/admin/usage-without-windows"
out=$(printf '/usage codex\n/exit\n' | srun -i --no-save 2>&1); rc=$?
check "/usage shows an empty plan, bounds percentages and rounds half credits up" '[ $rc -eq 0 ] && grep -Fq "ChatGPT  plan · codex@example.com" <<<"$out" && grep -Fxq "  short window 100% used · resets in 1h52m" <<<"$out" && grep -Fxq "  weekly     0% used · resets in 30s" <<<"$out" && grep -Fxq "  the limit is reached" <<<"$out" && grep -Fxq "  credits  13" <<<"$out"' "$out"
out=$(srun login 2>&1)
check "ada login lists both sign-ins and how long their tokens are valid" 'grep -q "^codex  signed in to ChatGPT · pro plan.* · token valid for " <<<"$out" && grep -q "^grok   signed in to Grok · grok@example.com · token valid for " <<<"$out"' "$out"
cp "$SKC" "$T/pre-logout-keychain.json"
out=$(srun logout 2>&1); rc=$?
check "logout without a provider lists sign-ins and keeps the credentials" '[ $rc -eq 0 ] && grep -q "^grok   signed in" <<<"$out" && cmp -s "$SKC" "$T/pre-logout-keychain.json"' "$out"
out=$(printf '/logout \n/exit\n' | srun -i --no-save 2>&1); rc=$?
check "/logout without a provider leaves stored sign-ins intact" '[ $rc -eq 0 ] && grep -q "grok   signed in" <<<"$out" && cmp -s "$SKC" "$T/pre-logout-keychain.json"' "$out"
out=$(srun logout grok 2>&1); rc=$?
check "ada logout revokes, forgets the login and its model list" '[ $rc -eq 0 ] && grep -qx "signed out of Grok" <<<"$out" && grep -q "^revoke grok" "$SLOG" && ! grep -q "login:grok" "$SKC" && [ ! -e "$XDG_CACHE_HOME/ada/grok-catalog.json" ]' "$out"
out=$(srun logout grok 2>&1); rc=$?
check "logout reports when a subscription is already signed out" '[ $rc -eq 1 ] && [ "$out" = "not signed in to Grok" ] && [ "$(grep -c "^revoke grok" "$SLOG")" = 1 ]' "$out"
out=$(srun login grok --device 2>&1); rc=$?
check "ada login grok --device: code shown, pending poll, then signed in" '[ $rc -eq 0 ] && grep -q "ABCD-1234" <<<"$out" && grep -q "Signed in to Grok" <<<"$out" && grep -q "login:grok" "$SKC"' "$out"
out=$(printf 'First prompt\nAnother prompt\n/exit\n' | XDG_CACHE_HOME="$T/recovered-cache" srun -i -m grok/grok-e2e 2>"$T/grok-line.err"); rc=$?
check "Grok answers two CLI prompts with an empty catalog cache" '[ $rc -eq 0 ] && [ "$(grep -c "hello from grok" <<<"$out")" -eq 2 ]' "$out$(cat "$T/grok-line.err")"
grok_session=$(srun -m grok/grok-e2e --output-format json -p "Keep a Grok conversation for resume." | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])')
out=$(printf '/resume %s\nFollow up on the Grok conversation.\n/status\n/exit\n' "$grok_session" | srun -i -m deepseek/deepseek-flash 2>&1)
check "grok: /resume brings back the session model and continues that conversation" 'grep -q "hello from grok" <<<"$out" && grep -q "^model     grok/grok-e2e" <<<"$out"' "$out"
python3 - "$SKC" <<'EOF'
import json, sys
kc = json.load(open(sys.argv[1])); t = json.loads(kc["login:codex"]); t["expires_at"] = 1; t["refresh_token"] = "rt-reused"
kc["login:codex"] = json.dumps(t); json.dump(kc, open(sys.argv[1], "w"))
EOF
out=$(srun -m codex/gpt-6.2-sol -p hi 2>&1); rc=$?
check "a dead refresh token asks for a new login" '[ $rc -ne 0 ] && grep -q "the ChatGPT sign-in has expired: run \`ada login codex\`" <<<"$out"' "$out"
cp "$SKC" "$T/before-device-failure.json"
for device_result in disabled denied expired; do
  curl -fsS -o /dev/null "http://127.0.0.1:$SPORT/admin/codex-device-result?result=$device_result"
  out=$(srun login codex --device 2>&1); rc=$?
  case "$device_result" in
    disabled) want='device code login is not enabled for this ChatGPT server';;
    denied) want='authorization denied: Fixture denied access';;
    expired) want='the device code expired before the sign-in finished';;
  esac
  check "codex device login exits on $device_result and preserves the saved login" '[ $rc -eq 1 ] && grep -Fq "$want" <<<"$out" && cmp -s "$SKC" "$T/before-device-failure.json"' "$out"
done
out=$(srun login codex --device 2>&1); rc=$?
check "ada login codex --device: code shown, 403/404 pending polls, PKCE exchange, signed in + models" '[ $rc -eq 0 ] && grep -q "http://127.0.0.1:$SPORT/codex/device" <<<"$out" && grep -q "CODEX-5678" <<<"$out" && grep -q "Signed in to ChatGPT" <<<"$out" && grep -q "codex/gpt-e2e" <<<"$out" && grep -q "login:codex" "$SKC" && grep -q "^deviceauth codex usercode client_id=" "$SLOG" && grep -q "^deviceauth codex poll=pending-403" "$SLOG" && grep -q "^deviceauth codex poll=pending-404" "$SLOG" && grep -q "^deviceauth codex poll=ok" "$SLOG" && grep -q "^token codex grant=authorization_code" "$SLOG" && grep -q "^models codex account=acct-e2e" "$SLOG"' "$out$(tail -8 "$SLOG")"
out=$(srun -m codex/gpt-e2e -p hi 2>&1); rc=$?
check "codex --device login works for model calls" '[ $rc -eq 0 ] && grep -q "hello from codex" <<<"$out"' "$out"
(srun login codex > "$T/clogin.out" 2>&1) & CL=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$SPORT/oauth/authorize?[^ ]*" "$T/clogin.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $CL; rc=$?
check "ada login codex: browser OAuth, account identification, model discovery" '[ $rc -eq 0 ] && [ "$code" = 200 ] && grep -q "^authorize codex ok" "$SLOG" && grep -q "Models: codex/gpt-e2e" "$T/clogin.out"' "$(cat "$T/clogin.out")"
cp "$SKC" "$T/before-missing-account.json"
curl -fsS -o /dev/null "http://127.0.0.1:$SPORT/admin/omit-codex-account"
out=$(srun login codex --device 2>&1); rc=$?
check "codex rejects a login without an account and preserves the previous login" '[ $rc -eq 1 ] && grep -q "the ChatGPT token names no account" <<<"$out" && cmp -s "$SKC" "$T/before-missing-account.json"' "$out"
printf '%s\n' '{"codex":{"api":"openai-responses","base_url":"http://127.0.0.1:1","models":{"registry-only":{"name":"Registry-only model"}}}}' > "$XDG_CACHE_HOME/ada/catalog.json"
out=$(srun -m codex/unlisted models codex 2>&1)
check "codex: catalog lists the account's visible models" 'grep -q "^codex/gpt-e2e " <<<"$out" && ! grep -Eq "^codex/(secret|registry-only|gpt-6\.2-sol|unlisted) " <<<"$out"' "$out"
out=$(printf 'First prompt\nAnother prompt\n/exit\n' | srun -i -m codex/gpt-e2e 2>"$T/codex-line.err"); rc=$?
check "Codex answers two CLI prompts after login" '[ $rc -eq 0 ] && [ "$(grep -c "hello from codex" <<<"$out")" -eq 2 ]' "$out$(cat "$T/codex-line.err")"
rm "$XDG_CACHE_HOME/ada/catalog.json"
out=$(srun -m codex/gpt-e2e --effort max --fast -p hi 2>&1); rc=$?
again=$(srun -c -m codex/gpt-e2e -p "say it again" 2>&1); rc2=$?
check "codex: supported effort, streamed reply and conversation replay" '[ $rc -eq 0 ] && [ $rc2 -eq 0 ] && grep -q "hello from codex" <<<"$out" && grep -q "hello from codex" <<<"$again" && grep -q "effort=high" "$SLOG"' "$out"$'\n'"$again"
check "codex: a subscription model requests priority in fast mode" 'grep -q "^responses codex .*effort=high tier=priority$" "$SLOG"' "$(tail -4 "$SLOG")"
out=$(srun -m codex/gpt-e2e -p "fixture: stream-no-content-type" 2>&1); rc=$?
check "codex decodes streamed replies when Content-Type is missing" '[ $rc -eq 0 ] && grep -q "hello from codex" <<<"$out"' "$out"
for provider in codex grok; do
  if [ "$provider" = codex ]; then
    model=codex/gpt-e2e; plan=ChatGPT
  else
    model=grok/grok-e2e; plan=Grok
  fi
  out=$(srun -m "$model" -p "fixture: output-limit" 2>&1); rc=$?
  check "$provider: forwards the configured output token limit" '[ $rc -eq 0 ] && grep -q "hello from $provider" <<<"$out" && [ "$(grep -Fxc "$provider fixture: output-limit" "$SLOG")" = 1 ] && grep -Fxq "$provider fixture: output-limit max_output_tokens=32000" "$SLOG"' "$out"
  out=$(srun -m "$model" -p "fixture: unsupported-output-limit" 2>&1); rc=$?
  check "$provider: retries once after an explicit rejection of the output token limit" '[ $rc -eq 0 ] && grep -q "hello from $provider" <<<"$out" && [ "$(grep -Fxc "$provider fixture: unsupported-output-limit" "$SLOG")" = 2 ] && grep -Fxq "$provider fixture: unsupported-output-limit max_output_tokens=32000" "$SLOG" && grep -Fxq "$provider fixture: unsupported-output-limit max_output_tokens=None" "$SLOG"' "$out"
  out=$(srun -m "$model" -p "fixture: unrelated-bad-request" 2>&1); rc=$?
  check "$provider: reports other bad requests without retrying" '[ $rc -ne 0 ] && [ "$(grep -Fxc "$provider fixture: unrelated-bad-request" "$SLOG")" = 1 ] && grep -Fq "HTTP 400: Unsupported parameter: store" <<<"$out"' "$out"
  out=$(srun -m "$model" -p "fixture: quota" 2>&1); rc=$?
  check "$provider: plan quota errors report the limit after a single request" '[ $rc -ne 0 ] && [ "$(grep -Fxc "$provider fixture: quota" "$SLOG")" = 1 ] && grep -Fq "HTTP 429: Plan quota (your $plan plan" <<<"$out" && grep -Fq "\`ada usage\`" <<<"$out"' "$out"
  out=$(srun -m "$model" -p "fixture: transient-limit" 2>&1); rc=$?
  check "$provider: temporary rate limits still retry" '[ $rc -eq 0 ] && [ "$(grep -Fxc "$provider fixture: transient-limit" "$SLOG")" = 2 ] && grep -q "hello from $provider" <<<"$out"' "$out"
  out=$(srun -m "$model" -p "fixture: empty-stream" 2>&1); rc=$?
  check "$provider: an interrupted stream before output retries" '[ $rc -eq 0 ] && [ "$(grep -Fxc "$provider fixture: empty-stream" "$SLOG")" = 2 ] && grep -q "hello from $provider" <<<"$out"' "$out"
  out=$(srun -m "$model" -p "fixture: partial-stream" 2>&1); rc=$?
  check "$provider: an interrupted stream after output reports an error once" '[ $rc -ne 0 ] && [ "$(grep -Fxc "$provider fixture: partial-stream" "$SLOG")" = 1 ] && grep -Fq "stream ended before the response completed" <<<"$out"' "$out"
  out=$(srun -m "$model" --output-format json -p "fixture: content-filter"); rc=$?
  check "$provider: a content filter ends the turn as a refusal" '[ $rc -eq 0 ] && [ "$(grep -Fxc "$provider fixture: content-filter" "$SLOG")" = 1 ] && python3 -c "import json,sys; assert json.load(sys.stdin)[\"stop_reason\"] == \"refusal\"" <<<"$out"' "$out"
done
python3 - "$SKC" <<'EOF'
import json, sys
kc = json.load(open(sys.argv[1]))
t = json.loads(kc["login:codex"])
t["expires_at"] = 1
kc["login:codex"] = json.dumps(t)
json.dump(kc, open(sys.argv[1], "w"))
EOF
old_grants=$(grants codex)
out=$(srun -m codex/gpt-e2e -p "Resume an existing subscription." 2>&1); rc=$?
check "codex refreshes an expired login before making a model request" '[ $rc -eq 0 ] && grep -q "hello from codex" <<<"$out" && [ "$(grants codex)" -eq "$((old_grants + 1))" ] && grep -q "^token codex grant=refresh_token$" < <(tail -2 "$SLOG")' "$out$(tail -4 "$SLOG")"
cat > "$WS/.ada/config.json" <<EOF
{"titles":false,"providers":{
  "codex":{"base_url":"http://127.0.0.1:$SPORT/backend-api/codex","headers":{"aUtHoRiZaTiOn":"Bearer fixture-gateway-token","chatgpt-account-ID":"fixture-gateway-account","Host":"models.fixture.internal","X-Fixture-Gateway":"keep-headers"}},
  "grok":{"base_url":"http://127.0.0.1:$SPORT/grok/v1","headers":{"aUtHoRiZaTiOn":"Bearer fixture-gateway-token","Host":"models.fixture.internal","X-Fixture-Gateway":"keep-headers"}}
}}
EOF
for provider in codex grok; do
  if [ "$provider" = codex ]; then model=codex/gpt-e2e; else model=grok/grok-e2e; fi
  old_grants=$(grants "$provider")
  out=$(srun -m "$model" -p "Use the configured gateway." 2>&1); rc=$?
  check "$provider: a 401 refresh keeps the configured gateway headers" '[ $rc -eq 0 ] && grep -Fq "hello from $provider" <<<"$out" && [ "$(grants "$provider")" -eq "$((old_grants + 1))" ] && [ "$(grep -Fxc "gateway $provider 401" "$SLOG")" -eq 1 ] && [ "$(grep -Fxc "gateway $provider accepted" "$SLOG")" -eq 1 ]' "$out$(tail -5 "$SLOG")"
done
kill $SFAKE 2>/dev/null
export XDG_CONFIG_HOME="$config_before_subscriptions" XDG_CACHE_HOME="$cache_before_subscriptions"

section "Providers · four wire APIs against a local stand-in"
WA="$T/wa"; mkdir -p "$WA/.ada"; echo hello > "$WA/data.txt"
python3 -I "$ROOT/tests/fixtures/fake_llm.py" 0 "$T/fake.log" > "$T/fake.port" & FAKE=$!
for _ in $(seq 50); do
  [ -s "$T/fake.port" ] && break
  kill -0 "$FAKE" 2>/dev/null || break
  sleep 0.1
done
if ! read -r APORT < "$T/fake.port"; then
  echo "model test server did not start" >&2
  exit 1
fi
# no title requests: these checks count the requests the stand-in sees
cat > "$WA/.ada/config.json" <<EOF
{"titles": false, "providers": {
 "fr": {"api":"openai-responses","base_url":"http://127.0.0.1:$APORT/v1","api_key":{"env":"FAKE_KEY"},"models":{"gpt-x":{"reasoning":true,"cost":{"input":1,"output":8},"fast":{"tier":"priority","factor":2}}}},
 "fc": {"api":"openai-completions","base_url":"http://127.0.0.1:$APORT/v1","api_key":{"env":"FAKE_KEY"},"env":"FALLBACK_API_KEY","models":{"chat-x":{"reasoning":true},"interrupted-history":{}}},
 "fg": {"api":"google-generative-ai","base_url":"http://127.0.0.1:$APORT/v1beta","api_key":{"env":"FAKE_KEY"},"models":{"gem-x":{"reasoning":true}}},
 "fa": {"api":"anthropic-messages","base_url":"http://127.0.0.1:$APORT/v1","api_key":{"env":"FAKE_KEY"},"models":{"fixture-fallback":{"reasoning":true},"fixture-pause":{"reasoning":true},"fixture-other":{}}},
 "opencode": {"base_url":"http://127.0.0.1:$APORT/v1","models":{"free-x":{"cost":{"input":0,"output":0}},"affinity-free":{"api":"openai-completions","base_url":"http://127.0.0.1:$APORT/opencode.ai/inference/go/v1","cost":{"input":0,"output":0}},"premium-fixture-free":{"cost":{"input":1,"output":2}}}}
}}
EOF
# Anthropic via the SDK-style env override (base URL without /v1)
out=$(cd "$WA" && ANTHROPIC_BASE_URL="http://127.0.0.1:$APORT" ANTHROPIC_API_KEY=sk-test-fake-key-000000 ADA_DB="$T/a.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -p "what does data.txt say" 2>&1); rc=$?
check "anthropic: streams, runs fragmented tool input, finishes" '[ $rc -eq 0 ] && grep -q "Let me check the file." <<<"$out" && grep -q "The file says hello." <<<"$out"' "$out"
check "anthropic: 429 retried" 'grep -q "retrying model request" <<<"$out" && [ "$(grep -c "/v1/messages" "$T/fake.log")" -eq 3 ]'
check "anthropic: usage summed over the turn, cache share + cost in footer" 'grep -q "4.0k in / 49 out · 40% cached · \$0.0" <<<"$out"' "$out"
std_out=$out
out=$(cd "$WA" && ANTHROPIC_BASE_URL="http://127.0.0.1:$APORT" ANTHROPIC_API_KEY=sk-test-fake-key-000000 ADA_DB="$T/a-fast.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo --fast -p "what does data.txt say" 2>&1); rc=$?
python3 - "$T/fake.log" "$std_out" "$out" <<'PY' && ok "anthropic: --fast sends speed fast and bills at twice the rate" || bad "anthropic: --fast" "$out"
import json, re, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if "/messages" in json.loads(l)["path"]]
assert reqs[-1]["body"].get("speed") == "fast", reqs[-1]["body"].keys()
assert all("speed" not in r["body"] for r in reqs[:3]), "standard runs must not ask for fast mode"
cost = lambda s: float(re.findall(r"\$([0-9.]+)", s)[-1])
std, fast = cost(sys.argv[2]), cost(sys.argv[3])
assert std > 0 and abs(fast - 2 * std) < 1e-3, (std, fast)
PY
# gateways: fast mode where the catalog says the gateway serves a tier, in its own words
GW="$T/wgw"; mkdir -p "$GW/.ada"; echo hello > "$GW/data.txt"
cat > "$GW/.ada/config.json" <<EOF2
{"titles": false, "providers": {
 "vercel": {"base_url":"http://127.0.0.1:$APORT/v1","api_key":{"env":"FAKE_KEY"},"models":{"google/gemini-4-neon":{"fast":{"tier":"priority","factor":1.8}},"anthropic/claude-sonnet-5.5":{}}},
 "openrouter": {"base_url":"http://127.0.0.1:$APORT/v1","api_key":{"env":"FAKE_KEY"},"models":{"anthropic/claude-opus-5.5":{"reasoning":true}}}
}}
EOF2
for m in vercel/google/gemini-4-neon openrouter/anthropic/claude-opus-5.5 vercel/anthropic/claude-sonnet-5.5; do
  (cd "$GW" && FAKE_KEY=fk-e2e-123 ADA_DB="$T/gw.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo --fast -m $m -p "read data.txt" >/dev/null 2>&1)
done
python3 - "$T/fake.log" <<'PY' && ok "gateways: --fast becomes providerOptions.gateway.serviceTier where the catalog lists a tier, nothing elsewhere" || bad "gateways: --fast"
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1]) if json.loads(l)["path"].endswith("/chat/completions")]
by = {}
for r in reqs: by.setdefault(r["body"]["model"], []).append(r["body"])
vercel, openrouter = by["google/gemini-4-neon"][0], by["anthropic/claude-opus-5.5"][-1]
assert vercel.get("providerOptions") == {"gateway": {"serviceTier": "priority"}} and "service_tier" not in vercel, vercel
assert "service_tier" not in openrouter and "providerOptions" not in openrouter, openrouter
plain = by["anthropic/claude-sonnet-5.5"][0]
assert "providerOptions" not in plain and "service_tier" not in plain, plain
PY
for m in fr/gpt-x chat-x fg/gem-x; do
  opts=(--yolo)
  if [ "$m" = fr/gpt-x ]; then opts+=(--fast); fi
  out=$(cd "$WA" && FAKE_KEY=fk-e2e-123 FALLBACK_API_KEY=fixture-fallback-key ADA_DB="$T/p.db" ADA_OFFLINE=1 timeout 60 "$ADA" "${opts[@]}" -m "$m" -p "read data.txt" 2>&1); rc=$?
  check "$m: tool round trip" '[ $rc -eq 0 ] && grep -q "says hello." <<<"$out" && grep -q "● read data.txt" <<<"$out"' "$out"
done
python3 - "$T/fake.log" "$T/a.db" <<'EOF' && ok "same-model replay: signatures, encrypted reasoning, reasoning_content, thought signatures; headers" || bad "same-model replay"
import json, sqlite3, sys
reqs = [json.loads(l) for l in open(sys.argv[1])]
def second(pred):
    return [r for r in reqs if pred(r["path"])][-1]
a = second(lambda p: p.endswith("/messages"))
assert a["headers"]["anthropic-version"] == "2026-10-21" and a["headers"]["x-api-key"].startswith("sk-test"), a["headers"]
th = a["body"]["messages"][1]["content"][0]
assert th == {"type": "thinking", "thinking": "Need to look at the file.", "signature": "c2lnLXRlc3Q="}, th
input_args = {"path": "data.txt", "ticket": 9007199254740993}
assert next(b["input"] for b in a["body"]["messages"][1]["content"] if b["type"] == "tool_use") == input_args
r = second(lambda p: p.endswith("/responses"))["body"]
assert r["store"] is False and r["include"] == ["reasoning.encrypted_content"] and r["reasoning"]["summary"] == "auto"
assert r["service_tier"] == "priority", r.get("service_tier")
items = [i["type"] for i in r["input"]]
assert items == ["message", "reasoning", "message", "function_call", "function_call_output"], items
assert r["input"][0]["role"] == "user" and r["input"][2]["role"] == "assistant", r["input"]
assert r["input"][1]["encrypted_content"] == "ENCRYPTED-REASONING-1"
tool, result = r["input"][3:]
assert tool["id"] == "fc_1" and tool["call_id"] == "call_RESP_1" and tool["name"] == "read" and json.loads(tool["arguments"]) == input_args, tool
assert result["call_id"] == tool["call_id"] and "hello" in result["output"], result
c = second(lambda p: p.endswith("/chat/completions"))
assert c["headers"]["authorization"] == "Bearer fk-e2e-123"
asst = c["body"]["messages"][2]
assert asst["reasoning_content"] == "Thinking about the file." and asst["tool_calls"][0]["id"] == "call_chat_1", asst
assert json.loads(asst["tool_calls"][0]["function"]["arguments"]) == input_args, asst
assert c["body"]["stream_options"] == {"include_usage": True}
g = second(lambda p: "GenerateContent" in p)
assert g["headers"]["x-goog-api-key"] == "fk-e2e-123"
parts = g["body"]["contents"][1]["parts"]
assert parts[0]["thought"] and parts[0]["thoughtSignature"] == "R0VNLVRIT1VHSFQ=" and parts[2]["thoughtSignature"] == "R0VNLUNBTEw=", parts
assert parts[1] == {"text": "Gemini reads."} and parts[3] == {"text": " Waiting for the result.", "thoughtSignature": "R0VNLVRFWFQ="}, parts
assert parts[4] == {"text": "", "thought": True, "thoughtSignature": "R0VNLVBBVVNF"}, parts
call = parts[2]["functionCall"]
result = g["body"]["contents"][2]["parts"][0]["functionResponse"]
assert call["id"] == result["id"] == "gemini-native-1" and result["name"] == "read", (call, result)
assert call["args"] == input_args, call
db = sqlite3.connect(sys.argv[2])
assert db.execute("select tokens_in, tokens_out from events where kind='assistant' order by id limit 1").fetchone() == (2000, 42)
first = json.loads(db.execute("select payload from events where kind='assistant' order by id limit 1").fetchone()[0])
assert first["id"] == "msg_a" and first["message_id"].startswith("m_"), first
assert next(b["input"] for b in first["content"] if b["type"] == "tool_use") == input_args, first
EOF
python3 - "$T/p.db" <<'EOF' && ok "assistant events preserve provider response IDs, cache usage and billed cost" || bad "assistant response metadata"
import json, sqlite3, sys
db = sqlite3.connect(sys.argv[1])
rows = [json.loads(p) for (p,) in db.execute("select payload from events where kind='assistant' order by id")]
by = {r["src"].split("|")[1]: r for r in rows}
for ref in ("fr/gpt-x", "fc/chat-x", "fg/gem-x"):
    calls = [b["input"] for row in rows if row["src"].endswith("|"+ref) for b in row["content"] if b["type"] == "tool_use"]
    assert calls == [{"path": "data.txt", "ticket": 9007199254740993}], (ref, calls)
for ref, id in {"fr/gpt-x": "resp_1", "fc/chat-x": "chatcmpl-1", "fg/gem-x": "gem_1"}.items():
    assert by[ref]["id"] == id and by[ref]["message_id"].startswith("m_"), by[ref]
by = {ref: row["usage"] for ref, row in by.items()}
assert by["fr/gpt-x"]["input_tokens"] == 900 and by["fr/gpt-x"]["cache_read_input_tokens"] == 300
assert abs(by["fr/gpt-x"]["cost_usd"] - (600*1 + 50*8)/1e6) < 1e-9, by["fr/gpt-x"]
assert by["fc/chat-x"]["cost_usd"] == 0.0123 and by["fc/chat-x"]["cache_creation_input_tokens"] == 25, by["fc/chat-x"]
assert by["fg/gem-x"]["input_tokens"] == 600 and by["fg/gem-x"]["output_tokens"] == 30
EOF

for mode in fallback pause; do
  out=$(cd "$WA" && FAKE_KEY=fk-e2e-123 ADA_DB="$T/anthropic-$mode.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -m "fa/fixture-$mode" --output-format json -p "Inspect the fixture."); rc=$?
  check "Anthropic $mode concludes in the same turn" '[ $rc -eq 0 ] && grep -q "The server turn continued." <<<"$out"' "$out"
done
(cd "$WA" && FAKE_KEY=fk-e2e-123 ADA_DB="$T/anthropic-fallback.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -c -m fa/fixture-fallback -p "Resume the conversation." >/dev/null)
(cd "$WA" && FAKE_KEY=fk-e2e-123 ADA_DB="$T/anthropic-fallback.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -c -m fa/fixture-other -p "Switch models." >/dev/null)
python3 - "$T/fake.log" "$T/anthropic-fallback.db" <<'EOF' && ok "Anthropic replays native blocks after fallback and pause with model provenance" || bad "Anthropic fallback history"
import json, sqlite3, sys
rows = [r["body"] for r in map(json.loads, open(sys.argv[1])) if r["body"].get("model", "").startswith("fixture-")]
fallback = [r for r in rows if r["model"] == "fixture-fallback"]
pause = [r for r in rows if r["model"] == "fixture-pause"]
assert len(fallback) == 3 and len(pause) == 2, [r["model"] for r in rows]
assert [m["role"] for m in pause[1]["messages"]] == ["user", "assistant"]
for request in (fallback[1], fallback[2], pause[1]):
    blocks = next(m["content"] for m in request["messages"] if m["role"] == "assistant")
    assert [b["type"] for b in blocks][:6] == ["fallback", "redacted_thinking", "thinking", "server_tool_use", "web_search_tool_result", "text"], blocks
    assert blocks[2]["signature"] == "part-one-part-two"
    assert blocks[3]["input"] == {"query": "fixture"} and blocks[4]["tool_use_id"] == blocks[3]["id"]
    assert blocks[5]["citations"][0]["url"] == "https://example.invalid/fixture"
    assert all(b.get("id") != "declined" for b in blocks)
foreign = next(r for r in rows if r["model"] == "fixture-other")
blocks = next(m["content"] for m in foreign["messages"] if m["role"] == "assistant")
assert [b["type"] for b in blocks] == ["text", "tool_use"], blocks
assert blocks[0]["citations"] and blocks[1]["id"] == "active"
with sqlite3.connect(sys.argv[2]) as db:
    first = json.loads(db.execute("select payload from events where kind='assistant' order by id limit 1").fetchone()[0])
    assert first["content"][0]["id"] == "declined", first
    executed = [json.loads(p)["tool_use_id"] for (p,) in db.execute("select payload from events where kind='tool_result'")]
    assert executed == ["active"], executed
EOF

section "Providers · switching models mid-session"
: > "$T/fake.log"
export FAKE_KEY=fk-e2e-123
(cd "$WA" && ADA_DB="$T/x.db" ADA_OFFLINE=1 ANTHROPIC_BASE_URL="http://127.0.0.1:$APORT" ANTHROPIC_API_KEY=sk-test-fake-key-000000 timeout 60 "$ADA" --yolo -p "read data.txt" >/dev/null 2>&1)
for m in fr/gpt-x fg/gem-x fc/chat-x; do
  (cd "$WA" && ADA_DB="$T/x.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -c -m $m -p "continue on $m" >/dev/null 2>&1)
done
out=$(cd "$WA" && ADA_DB="$T/x.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -c -p "and again" 2>&1)
check "resume continues on the session's last model" 'grep -q "fc/chat-x · session" <<<"$out"' "$out"
python3 - "$T/fake.log" <<'EOF' && ok "foreign reasoning dropped, ids omitted, Gemini sentinel, ids consistent" || bad "cross-provider conversion"
import json, sys
reqs = [json.loads(l) for l in open(sys.argv[1])]
first = lambda pred: next(r["body"] for r in reqs if pred(r["path"]))
r = first(lambda p: p.endswith("/responses"))
types = [i.get("type") for i in r["input"]]
assert "reasoning" not in types, types
fc = [i for i in r["input"] if i.get("type") == "function_call"][0]
fo = [i for i in r["input"] if i.get("type") == "function_call_output"][0]
assert "id" not in fc and fc["call_id"] == fo["call_id"], (fc, fo)
g = first(lambda p: "GenerateContent" in p)
calls = [p for c in g["contents"] for p in c["parts"] if "functionCall" in p]
assert calls and calls[0]["thoughtSignature"] == "skip_thought_signature_validator"
responses = [p["functionResponse"] for c in g["contents"] for p in c["parts"] if "functionResponse" in p]
assert responses and all("id" not in p for p in responses), responses
assert not any(p.get("thought") for c in g["contents"] for p in c["parts"])
c = first(lambda p: p.endswith("/chat/completions"))
msgs = c["messages"]
assert not any("reasoning_content" in m for m in msgs)
tc = [m for m in msgs if m.get("tool_calls")][0]["tool_calls"][0]["id"]
assert [m for m in msgs if m["role"] == "tool"][0]["tool_call_id"] == tc
EOF

WR="$T/route-history"; mkdir -p "$WR/.ada"
printf 'Saved workspace file.\n' > "$WR/data.txt"
cat > "$T/route-history.js" <<'EOF'
ada.on("before_model", ({ messages }) => {
  const last = messages.at(-1)
  if (last.content.some(block => block.type === "tool_result")) {
    last.content.unshift({ type: "text", text: "Additional prompt context." })
  }
  return { messages }
})
EOF
route_history_config() {
  cat > "$WR/.ada/config.json" <<EOF
{"titles":false, "model":"route/probe", "providers":{"route":{"api":"$1","base_url":"http://127.0.0.1:$APORT/route-history/v1","api_key":{"env":"FAKE_KEY"},"models":{"probe":{"reasoning":true}}}}}
EOF
}
route_history_config openai-responses
out=$(cd "$WR" && ADA_DB="$T/route-history.db" timeout 60 "$ADA" --yolo --plugin "$T/route-history.js" -p "Read data.txt." 2>&1); rc=$?
route_history_config openai-completions
again=$(cd "$WR" && ADA_DB="$T/route-history.db" timeout 60 "$ADA" --yolo -c -p "Continue on the new route." 2>&1); rc2=$?
check "a stored conversation continues after changing APIs for the same model" '[ $rc -eq 0 ] && [ $rc2 -eq 0 ] && grep -q "Responses says hello" <<<"$out" && grep -q "Chat says hello" <<<"$again"' "$out"$'\n'"$again"
python3 - "$T/fake.log" "$T/route-history.db" <<'EOF' && ok "before_model preserves native reasoning and tool ordering, and an API switch drops foreign state" || bad "same model with a changed API"
import json, sqlite3, sys
requests = [json.loads(line) for line in open(sys.argv[1])]
requests = [request for request in requests if request["path"].startswith("/route-history/")]
continued = next(row["body"]["input"] for row in requests if row["path"].endswith("/responses")
                 and any(item.get("type") == "function_call_output" for item in row["body"]["input"]))
assert any(item.get("encrypted_content") == "ENCRYPTED-REASONING-1" for item in continued), continued
call = next(item for item in continued if item.get("type") == "function_call")
assert call.get("id") == "fc_1", call
assert continued[-2]["type"] == "function_call_output", continued
assert continued[-1]["content"] == [{"type": "input_text", "text": "Additional prompt context."}], continued
chat = next(row["body"]["messages"] for row in requests if row["path"].endswith("/chat/completions"))
assert not any(message.get("reasoning_content") for message in chat), chat
assert [message for message in chat if message.get("tool_calls")][0]["tool_calls"][0]["id"] == call["call_id"], chat
assert any(message.get("tool_call_id") == call["call_id"] for message in chat), chat
with sqlite3.connect(sys.argv[2]) as db:
    sources = [json.loads(row[0])["src"] for row in db.execute("SELECT payload FROM events WHERE kind='assistant' ORDER BY ts_ns")]
assert sources == ["openai-responses|route/probe", "openai-responses|route/probe", "openai-completions|route/probe"], sources
EOF

RW="$T/resume-work"; RS="$T/resume-shell"
mkdir -p "$RW/.ada" "$RS/.ada"
printf 'saved workspace file\n' > "$RW/data.txt"
printf 'Resume from another directory. @mention.txt\n' > "$RW/task.txt"
printf 'workspace mention\n' > "$RW/mention.txt"
printf 'workspace attachment\n' > "$RW/attached.txt"
printf 'wrong directory\n' > "$RS/attached.txt"
echo 'iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII=' | base64 -d > "$RW/logo.png"
cat > "$RW/.ada/config.json" <<EOF
{"titles":false,"model":"openai/gpt-6.2-sol","effort":"low","subagents":"explicit","providers":{"openai":{"base_url":"http://127.0.0.1:$APORT/resume-work/v1","api_key":{"env":"FAKE_KEY"}}}}
EOF
cat > "$RS/.ada/config.json" <<EOF
{"titles":false,"model":"openai/gpt-5.4","effort":"low","providers":{"openai":{"base_url":"http://127.0.0.1:$APORT/resume-shell/v1","api_key":{"env":"FAKE_KEY"}}}}
EOF
cat > "$RS/resume-model.js" <<'JS'
ada.registerPrompt("resume-model", "Plugin startup model: " + ada.config.model);
JS
cross_run() { ADA_DB="$T/resume-cross.db" timeout 60 "$ADA" "$@"; }
(cd "$RW" && cross_run --read-only -p "Read the saved workspace file." >/dev/null 2>&1)
cross_session=$(cross_run sessions --all | awk 'NR==1 {print $1}')
first_reply=$(sqlite3 "$T/resume-cross.db" "SELECT id FROM events WHERE kind='assistant' ORDER BY ts_ns DESC LIMIT 1")
(cd "$RS" && cross_run --read-only --plugin resume-model.js -s "$cross_session" --effort high --fast --prompt-file task.txt --file attached.txt --image logo.png >/dev/null 2>&1)
out=$(cd "$RS" && printf '/resume %s trailing words\n/status\nContinue in the same workspace.\n/exit\n' "$cross_session" | cross_run -i --read-only 2>&1)
check "/resume opens a specific session from another directory" 'grep -q "resumed $cross_session .*openai/gpt-6.2-sol" <<<"$out" && grep -Fq "cwd       $RW" <<<"$out"' "$out"
(cd "$RS" && cross_run --read-only -s "$cross_session" -m openai/gpt-5.4 -p "Use the selected model." >/dev/null 2>&1)
cross_run rewind "$first_reply" -s "$cross_session" --no-files >/dev/null 2>&1
(cd "$RS" && cross_run --read-only -s "$cross_session" -p "Continue the earlier branch." >/dev/null 2>&1)
python3 - "$T/fake.log" "$RW" <<'PY' && ok "resumed prompts, attachments and plugins use the saved workspace and model" || bad "cross-directory model settings"
import json, sys
requests = list(map(json.loads, open(sys.argv[1])))
assert not any(r["path"] == "/resume-shell/v1/responses" for r in requests)
rows = [r["body"] for r in requests if r["path"] == "/resume-work/v1/responses"][2:]
assert [b["model"] for b in rows] == ["gpt-6.2-sol", "gpt-6.2-sol", "gpt-5.4", "gpt-6.2-sol"], rows
prompt = str(rows[0]["input"])
assert "workspace attachment" in prompt and "workspace mention" in prompt and "wrong directory" not in prompt, prompt
assert "input_image" in prompt, prompt
assert "Plugin startup model: openai/gpt-6.2-sol" in rows[0]["instructions"], rows[0]["instructions"]
assert rows[0]["reasoning"]["effort"] == "high" and rows[0]["service_tier"] == "priority", rows[0]
for body in rows:
    assert "cwd: " + sys.argv[2] in body["instructions"], body["instructions"]
    agent = next(tool for tool in body["tools"] if tool.get("name") == "agent")
    assert "Only use this tool when the user explicitly asks" in agent["description"], agent
    assert any("saved workspace file" in item.get("output", "") for item in body["input"]), body["input"]
PY
former_session=$(ADA_DB="$T/x.db" "$ADA" sessions --all | awk 'NR==1 {print $1}')
mv "$WA/.ada/config.json" "$T/original-provider.json"
cp "$RS/.ada/config.json" "$WA/.ada/config.json"
out=$(cd "$RS" && ADA_DB="$T/x.db" timeout 60 "$ADA" --read-only -s "$former_session" -p "Resume after the provider was removed." 2>&1); rc=$?
mv "$T/original-provider.json" "$WA/.ada/config.json"
check "resuming with a removed provider reports the fallback model and continues" '[ $rc -eq 0 ] && grep -Fq "[session was on fc/chat-x, which is no longer available; using openai/gpt-5.4]" <<<"$out" && grep -Fq "Responses says hello." <<<"$out"' "$out"

printf '%%PDF-1.4\n%%%%EOF\n' > "$WA/guide.pdf"
printf 'RIFF$\x00\x00\x00WAVEfmt \x10\x00\x00\x00' > "$WA/voice.wav"
GM="$T/gemini-tool-media"; mkdir -p "$GM/.ada"
cp "$WA/guide.pdf" "$GM/guide.pdf"
cat > "$GM/.ada/config.json" <<EOF
{"titles":false,"model":"media-fixture/gemini","providers":{"media-fixture":{"base_url":"http://127.0.0.1:$APORT/gemini-tool-media/v1beta","api":"google-generative-ai","api_key":{"env":"FAKE_KEY"},"models":{"gemini":{"images":true,"pdf":true}}}}}
EOF
cat > "$T/gemini-tool-media.js" <<'EOF'
ada.on("before_model", ({ messages }) => {
  for (const message of messages) {
    const result = message.content.find(block => block.type === "tool_result");
    if (!result) continue;
    const pdf = result.attachments?.find(item => item.media_type === "application/pdf" && item.name === "guide.pdf");
    if (typeof result.content === "string" && pdf) {
      message.content.push({ type: "text", text: "Hook received the PDF attachment." });
      result.images = [{ media_type: "image/png", data: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAACklEQVR4nGNgAAAAAgABSK+kcQAAAABJRU5ErkJggg==" }];
    }
  }
  return { messages };
});
EOF
gemini_media_run() { (cd "$GM" && ADA_DB="$T/gemini-tool-media.db" timeout 60 "$ADA" --yolo --plugin "$T/gemini-tool-media.js" "$@"); }
out=$(gemini_media_run -p "Read guide.pdf." 2>&1); rc=$?
again=$(gemini_media_run -c -p "Continue with the attachment." 2>&1); rc2=$?
check "Gemini receives tool media while running and on resume" '[ $rc -eq 0 ] && [ $rc2 -eq 0 ] && grep -Fq "Gemini handled the tool response." <<<"$out" && grep -Fq "Gemini handled the tool response." <<<"$again"' "$out"$'\n'"$again"
python3 - "$T/gemini-tool-media.db" <<'PY' && ok "tool events store attachment fields in the format" || bad "stored tool attachment format"
import json, sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    event, raw = db.execute("SELECT id, payload FROM events WHERE kind='tool_result'").fetchone()
    payload = json.loads(raw)
    [attachment] = payload.pop("attachments")
    assert attachment["name"] == "guide.pdf" and attachment["media_type"] == "application/pdf", attachment
    assert isinstance(payload["content"], str) and "media" not in payload, payload
PY
python3 - "$T/fake.log" <<'PY' && ok "before_model receives the PDF and adds an image without losing the Gemini call ID or signature" || bad "Gemini tool media round trip"
import json, sys
rows = [record["body"]["contents"] for record in map(json.loads, open(sys.argv[1]))
        if record["path"].startswith("/gemini-tool-media/")]
assert len(rows) == 3, rows
for contents in rows[1:]:
    parts = [part for message in contents for part in message["parts"]]
    assert any(part.get("text") == "Hook received the PDF attachment." for part in parts), parts
    call = next(part for part in parts if "functionCall" in part)
    response = next(part["functionResponse"] for part in parts if "functionResponse" in part)
    assert call["functionCall"]["id"] == response["id"] == "file_call", (call, response)
    assert call["thoughtSignature"] == "R0VNLUNBTEw=" and response["name"] == "read", (call, response)
    assert "guide.pdf" in response["response"]["output"], response
    assert [part["inlineData"]["mimeType"] for part in parts if "inlineData" in part] == ["image/png", "application/pdf"], parts
PY
gemini_media_session=$(gemini_media_run sessions --all | awk 'NR==1 {print $1}')
out=$(cd "$GM" && ADA_DB="$T/gemini-tool-media.db" timeout 30 "$ADA" replay "$gemini_media_session" --vs "$T/gemini-tool-media.js" 2>&1); rc=$?
check "offline replay preserves tool attachments for before_model hooks" '[ $rc -eq 0 ] && grep -Fq "first divergence: model call #2" <<<"$out"' "$out"
DS="$T/deepseek-route"; mkdir -p "$DS/.ada"
cp "$WA/guide.pdf" "$WA/voice.wav" "$DS/"
printf '{"titles":false,"providers":{"deepseek":{"base_url":"http://127.0.0.1:%s/v1"}}}\n' "$APORT" > "$DS/.ada/config.json"
out=$(cd "$DS" && DEEPSEEK_API_KEY=fake-deepseek-key ADA_DB="$T/media-model.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -m deepseek/deepseek-flash -p "Read with attachments" --file guide.pdf --file voice.wav 2>&1)
check "DeepSeek completes with unsupported media attached" 'grep -q "says hello." <<<"$out"' "$out"
python3 - "$T/fake.log" <<'EOF' && ok "DeepSeek receives omission text for unsupported PDF and audio" || bad "DeepSeek media capabilities"
import json,sys
rows=[r["body"] for r in map(json.loads,open(sys.argv[1])) if r["body"].get("model")=="deepseek-flash"]
text=next(m["content"] for m in rows[0]["messages"] if m["role"]=="user")
assert text=='Read with attachments\n\n[PDF "guide.pdf" omitted: the current model does not accept PDFs]\n\n[audio "voice.wav" omitted: the current model does not accept audio]', text
EOF
printf '{"titles":false,"providers":{"deepseek":{"base_url":"http://127.0.0.1:%s/chat-tool-stream/v1"}}}\n' "$APORT" > "$DS/.ada/config.json"
for stem in first second third; do printf 'fixture %s\n' "$stem" > "$DS/$stem.txt"; done
out=$(cd "$DS" && DEEPSEEK_API_KEY=fake-deepseek-key ADA_DB="$T/chat-tool-stream.db" timeout 60 "$ADA" --yolo -m deepseek/deepseek-flash -p "Read all three fixture files." 2>&1); rc=$?
check "DeepSeek completes a turn with unindexed calls and repeated tool metadata" '[ $rc -eq 0 ] && grep -Fq "Inspected the three files." <<<"$out"' "$out"
python3 - "$T/fake.log" <<'EOF' && ok "DeepSeek replays independent tool results, null assistant content and the original reasoning field" || bad "DeepSeek tool stream"
import json, sys
rows = [row["body"]["messages"] for row in map(json.loads, open(sys.argv[1]))
        if row["path"].startswith("/chat-tool-stream/")]
assert len(rows) == 3, rows
first, second = [message for message in rows[-1] if message["role"] == "assistant"]
assert first["content"] is None and first["reasoning_content"] == "Read the first two files.", first
assert second["content"] is None and "reasoning_content" not in second, second
calls = first["tool_calls"] + second["tool_calls"]
assert [(call["id"], call["function"]["name"], json.loads(call["function"]["arguments"])["path"])
        for call in calls] == [("call_first", "read", "first.txt"), ("call_1", "read", "second.txt"),
                              ("call_third", "read", "third.txt")], calls
results = {message["tool_call_id"]: message["content"] for message in rows[-1] if message["role"] == "tool"}
assert all(f"fixture {stem}" in results[id] for id, stem in
           zip(("call_first", "call_1", "call_third"), ("first", "second", "third"))), results
EOF
printf 'first line\nsecond line\nthird line\n' > "$WA/repair.txt"
cat > "$T/normalized-input.js" <<'EOF'
ada.on("before_tool", ({ name, input }) => {
  if (name === "read" && (input.offset !== 2 || input.limit !== 1)) {
    return { deny: "read needs normalized offsets" };
  }
});
EOF
out=$(cd "$WA" && FAKE_KEY=fk-e2e-123 ADA_DB="$T/args.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo --plugin "$T/normalized-input.js" -m fc/tool-args -p "read the second line" --output-format stream-json)
check "chat: a malformed call stays unexecuted and its valid sibling completes" '[ ! -e "$WA/must-not-exist.txt" ] && grep -q "Recovered from a bad call." <<<"$out"' "$out"
repair_sid=$(tail -n 1 <<<"$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])')
(cd "$WA" && ADA_DB="$T/args.db" "$ADA" checkpoint export "$repair_sid" > "$T/args-checkpoint.json")
python3 - "$T/fake.log" "$out" "$T/args-checkpoint.json" <<'PY' && ok "chat: reports INVALID_JSON to the model and retains the malformed arguments in the checkpoint" || bad "chat tool argument repair" "$out"
import json,sys
rows = [r["body"] for r in map(json.loads, open(sys.argv[1])) if r["body"].get("model") == "tool-args"]
first, second = rows
events = list(map(json.loads, sys.argv[2].splitlines()))
calls = [e for e in events if e["type"] == "tool_call"]
assert len(calls) == 1 and calls[0]["input"] == {"path":"repair.txt","offset":2,"limit":1}, calls
results = {m["tool_call_id"]:m["content"] for m in second["messages"] if m["role"] == "tool"}
assert "second line" in results["call_encoded"] and "first line" not in results["call_encoded"] and "third line" not in results["call_encoded"], results
assert results["call_truncated"].startswith("[tool error]\nINVALID_JSON:"), results
prior = next(m["tool_calls"] for m in second["messages"] if "tool_calls" in m)
assert json.loads(prior[1]["function"]["arguments"]) == {}, prior
with open(sys.argv[3]) as checkpoint:
    assistant = next(e["payload"] for e in json.load(checkpoint)["events"] if e["kind"] == "assistant")
assert assistant["invalid_inputs"] == {"call_truncated": '{"path":"must-not-exist.txt","content":"unfinished"'}, assistant
PY
out=$(cd "$WA" && ADA_DB="$T/args.db" "$ADA" replay "$repair_sid" --vs "$T/normalized-input.js")
check "offline replay preserves invalid tool calls and their results" 'grep -q "model calls *2 *2" <<<"$out" && grep -q "contexts identical at every model call" <<<"$out"' "$out"

section "Providers · interrupted tool calls after rewind"
for anchor in assistant tool_result; do
  db="$T/rewind-$anchor.db"
  out=$(cd "$WA" && ADA_DB="$db" timeout 60 "$ADA" --yolo -m fc/interrupted-history -p "start fixture" --output-format json)
  sid=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])' <<<"$out")
  event=$(sqlite3 "$db" "select id from events where kind='$anchor' order by id limit 1")
  (cd "$WA" && ADA_DB="$db" "$ADA" -s "$sid" rewind "$event" --no-files >/dev/null)
  out=$(cd "$WA" && ADA_DB="$db" timeout 60 "$ADA" --yolo -s "$sid" -m fc/interrupted-history -p "resume from $anchor" --output-format json); rc=$?
  check "rewind to $anchor can resume with valid tool history" '[ $rc -eq 0 ] && grep -Fq "Continued after the interrupted call." <<<"$out"' "$out"
done
python3 - "$T/fake.log" "$T" <<'EOF' && ok "recovery preserves real tool results and supplies missing ones only to the model" || bad "interrupted request history"
import json, pathlib, sqlite3, sys
rows = [r["body"]["messages"] for r in map(json.loads, open(sys.argv[1])) if r["body"].get("model") == "interrupted-history"]
for anchor in ("assistant", "tool_result"):
    messages = next(m for m in rows if m[-1].get("content") == "resume from " + anchor)
    results = {m["tool_call_id"]: m["content"] for m in messages if m["role"] == "tool"}
    assert list(results) == ["interrupted_first", "interrupted_second"], results
    error = "[tool error]\nno result was recorded for this call (interrupted). The outcome is unknown. Verify side effects before retrying."
    assert results["interrupted_second"] == error, results
    if anchor == "assistant":
        assert results["interrupted_first"] == error, results
    else:
        assert "hello" in results["interrupted_first"], results
    with sqlite3.connect(pathlib.Path(sys.argv[2]) / f"rewind-{anchor}.db") as db:
        assert db.execute("select count(*) from events where kind='tool_result'").fetchone() == (2,)
EOF

section "Providers · OpenCode Zen free tier, catalog"
: > "$T/fake.log"
for zen_model in free-x uncatalogued-zen; do
  out=$(cd "$WA" && env -u OPENCODE_API_KEY ADA_KEYCHAIN_FILE="$T/zen-keys.json" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo --no-save -m "opencode/$zen_model" -p "hi" 2>&1); rc=$?
  check "OpenCode $zen_model replies without a key through Responses" '[ $rc -eq 0 ] && grep -Fq "Responses says hello." <<<"$out"' "$out"
done
python3 -I - "$T/fake.log" <<'PY' && ok "OpenCode free requests keep the selected API and use the public credential" || bad "OpenCode free request route"
import json, sys
for model in ("free-x", "uncatalogued-zen"):
    with open(sys.argv[1]) as log:
        requests = [r for r in map(json.loads, log) if r["body"].get("model") == model]
    assert requests and all(r["path"] == "/v1/responses" and r["headers"].get("authorization") == "Bearer public"
                            for r in requests), requests
PY
out=$(cd "$WA" && env -u OPENCODE_API_KEY ADA_KEYCHAIN_FILE="$T/zen-keys.json" ADA_OFFLINE=1 timeout 60 "$ADA" --no-save -m opencode/premium-fixture-free -p "hi" 2>&1); rc=$?
check "OpenCode requires a key when the catalog prices a model named -free" '[ $rc -eq 1 ] && grep -Fq "no credentials for opencode" <<<"$out" && ! grep -Fq "premium-fixture-free" "$T/fake.log"' "$out"
out=$(cd "$WA" && env -u OPENCODE_API_KEY ADA_DB="$T/z-affinity.db" ADA_OFFLINE=1 timeout 60 "$ADA" --yolo -m opencode/affinity-free --output-format json -p "root affinity fixture")
python3 - "$T/fake.log" "$out" <<'EOF' && ok "OpenCode uses the root session header across parent and child requests" || bad "OpenCode root session routing" "$out"
import json, sys
result = json.loads(sys.argv[2])
rows = [r for r in map(json.loads, open(sys.argv[1])) if r["body"]["model"] == "affinity-free"]
assert result["result"] == "Affinity fixture done." and len(rows) == 3, (result, rows)
assert all(r["headers"].get("x-opencode-session") == result["session_id"] for r in rows), [r["headers"] for r in rows]
assert any(m["role"] == "user" and "child affinity fixture" in str(m["content"]) for m in rows[1]["body"]["messages"])
EOF
out=$(cd "$WA" && env -u OPENCODE_API_KEY ADA_DB="$T/z.db" ADA_OFFLINE=1 "$ADA" -m opencode/claude-opus-5-5 -p "hi" 2>&1)
check "paid Zen model without a key explains how to fix it" 'grep -q "no credentials for opencode: set OPENCODE_API_KEY" <<<"$out"' "$out"
MR="$T/model-routes"; mkdir -p "$MR/.ada"; echo hello > "$MR/data.txt"
cat > "$MR/.ada/config.json" <<EOF
{"model":"anthropic/claude-opus-5-5","titles":false,"providers":{
  "openai":{"api":"openai-responses","base_url":"http://127.0.0.1:$APORT/configured/v1/"},
  "opencode":{"api":"openai-completions","base_url":"http://127.0.0.1:$APORT/zen-proxy/v1/"}
}}
EOF
out=$(cd "$MR" && printf '/model gemini-pro-latest\nRead data.txt with Google.\n/model gpt-6.2-sol\nRead data.txt with OpenAI.\n/model opencode/claude-opus-5-5\nRead data.txt with Zen.\n/exit\n' | \
  env -u OPENCODE_BASE_URL -u GOOGLE_BASE_URL HTTP_PROXY=http://127.0.0.1:1 HTTPS_PROXY=http://127.0.0.1:1 \
  http_proxy=http://127.0.0.1:1 https_proxy=http://127.0.0.1:1 NO_PROXY=localhost,127.0.0.1 \
  GOOGLE_GEMINI_BASE_URL="http://127.0.0.1:$APORT/gemini/v1beta/" OPENAI_BASE_URL="http://127.0.0.1:$APORT/env-only/v1/" \
  GEMINI_API_KEY=fixture-google OPENAI_API_KEY=fixture-openai OPENCODE_API_KEY=fixture-zen \
  timeout 60 "$ADA" -i --no-save --yolo 2>&1); rc=$?
python3 - "$T/fake.log" "$out" "$rc" <<'PY' && ok "model switches use SDK endpoint overrides and configured provider routes" || bad "model switch endpoint routing" "$out"
import json,sys
rows = [json.loads(line) for line in open(sys.argv[1])]
output = sys.argv[2]
assert sys.argv[3] == "0", output
for reply in ("Gemini says hello.", "Responses says hello.", "Chat says hello."):
    assert reply in output, output
assert all(not row["path"].startswith("/env-only/") for row in rows), rows
for path, model in (("/gemini/v1beta/models/gemini-pro-latest:streamGenerateContent", None),
                    ("/configured/v1/responses", "gpt-6.2-sol"),
                    ("/zen-proxy/v1/chat/completions", "claude-opus-5-5")):
    assert any(row["path"].startswith(path) and (model is None or row["body"]["model"] == model)
               for row in rows), (path, model)
PY
empty_route="$T/empty-model-route"
mkdir -p "$empty_route/.ada"
cat > "$empty_route/.ada/config.json" <<EOF
{"model":"fixture/no-endpoint","titles":false,"providers":{
  "fixture":{"api":"openai-completions","base_url":"http://127.0.0.1:$APORT/inherited-route/v1","env":["ROUTE_FIXTURE_KEY"],
             "models":{"no-endpoint":{"base_url":"///"}}}
}}
EOF
out=$(cd "$empty_route" && env -u ROUTE_FIXTURE_KEY -u FIXTURE_BASE_URL ADA_KEYCHAIN_FILE="$T/empty-route-keys.json" "$ADA" --no-save doctor)
check "doctor reports an explicit empty model endpoint and does not classify it as local" 'grep -Eq "^endpoint +$" <<<"$out" && grep -Fq "credential  missing: no credentials for fixture: set ROUTE_FIXTURE_KEY" <<<"$out"' "$out"
out=$(cd "$empty_route" && env -u ROUTE_FIXTURE_KEY -u FIXTURE_BASE_URL ADA_KEYCHAIN_FILE="$T/empty-route-keys.json" "$ADA" --no-save -p "Check the endpoint." 2>&1); rc=$?
check "a model with an explicit empty endpoint does not send to the provider default" '[ $rc -eq 1 ] && grep -Fq "no credentials for fixture" <<<"$out" && ! grep -Fq "/inherited-route/" "$T/fake.log"' "$out"
kill $FAKE 2>/dev/null; unset FAKE_KEY
out=$(ADA_OFFLINE=1 "$ADA" models opus-5-5 2>&1)
check "ada models lists the built-in snapshot offline" 'grep -q "^anthropic/claude-opus-5-5 *anthropic-messages" <<<"$out" && grep -q "^opencode/claude-opus-5-5" <<<"$out"' "$out"
out=$(ADA_OFFLINE=1 "$ADA" models deepseek 2>&1)
check "DeepSeek models are built in (chat completions)" 'grep -q "^deepseek/deepseek-flash *openai-completions" <<<"$out" && grep -q "^deepseek/deepseek-v4-pro" <<<"$out"' "$out"
out=$(ADA_OFFLINE=1 "$ADA" -m deepseek/deepseek-flash models 2>&1)
check "ada models defaults to the current provider and providers with credentials" 'grep -q "^MODEL .*CONTEXT .*MAX OUT" <<<"$out" && grep -q "^deepseek/deepseek-flash .*current" <<<"$out" && ! grep -q "^codex/" <<<"$out"' "$out"
out=$(ADA_OFFLINE=1 "$ADA" models --all 2>&1)
check "ada models --all includes models that need a sign-in" 'grep -q "^codex/gpt-6.2-sol .*not signed in" <<<"$out"' "$out"
out=$(ADA_OFFLINE=1 "$ADA" models no-such-model-63d5 2>&1); rc=$?
check "ada models reports a missing match" '[ $rc -eq 1 ] && grep -q "^no models match" <<<"$out"' "$out"
mkdir -p "$T/cache/ada"; echo '{"acme":{"api":"openai-completions","base_url":"https://acme.example/v1","env":["ACME_KEY"],"models":{"acme-1":{"name":"Acme One","context":64000,"max_output":4096}}}}' > "$T/cache/ada/catalog.json"
out=$(ADA_OFFLINE=1 "$ADA" -m acme/acme-1 doctor 2>&1)
check "catalog cache merged (provider, URL, API)" 'grep -q "acme/acme-1 · openai-completions" <<<"$out" && grep -q "https://acme.example/v1" <<<"$out"' "$out"
out=$(ADA_OFFLINE=1 "$ADA" -m nope/x doctor 2>&1)
check "unknown model is a clear error" 'grep -q "unknown model \"nope/x\"" <<<"$out"' "$out"
out=$(env -u OPENAI_API_KEY -u OPENAI_BASE_URL ADA_KEYCHAIN_FILE="$T/doctor-keys.json" "$ADA" -m openai/gpt-6.2-sol doctor 2>&1)
check "doctor names the missing provider credential and shows MCP status" 'grep -Fxq "credential  missing: no credentials for openai: set OPENAI_API_KEY, or run \`ada secret set openai\`" <<<"$out" && grep -q "^mcp .* server(s) configured" <<<"$out"' "$out"
out=$(env -u OPENAI_API_KEY OPENAI_BASE_URL=http://127.0.0.1:19999/v1 ADA_KEYCHAIN_FILE="$T/doctor-keys.json" "$ADA" -m openai/gpt-6.2-sol doctor 2>&1)
check "doctor uses the model endpoint when deciding whether to ask for credentials" 'grep -qx "credential  none (local)" <<<"$out"' "$out"

section "M1 · event tree: rewind, branch, resume"
log=$(cd "$W" && "$ADA" log)
ev=$(awk '/tool_result write →/ {print $2; exit}' <<<"$log")
out=$(cd "$W" && "$ADA" rewind ignored-target "$ev" 2>&1); rc=$?
check "rewind rejects ambiguous targets without changing the session" '[ $rc -eq 2 ] && [ "$log" = "$(cd "$W" && "$ADA" log)" ]' "$out"
check "rewind to an earlier event" '(cd "$W" && "$ADA" rewind "$ev" >/dev/null)'
mock s2 <<'EOF'
{"text":"Branch B."}
EOF
SCRIPT=s2; out=$(run "$W" -c --yolo -p "new direction" 2>&1)
log=$(cd "$W" && "$ADA" log)
check "old branch kept (○), new branch on head (◉)" 'grep -q "○" <<<"$log" && grep -q "◉.*Branch B" <<<"$log"'
python3 - "$T/s2.rec" <<'EOF' && ok "branch context = prefix + new message" || bad "branch context"
import json,sys
m=json.loads(open(sys.argv[1]).readline())["messages"]
assert [x["role"] for x in m]==["user","assistant","user"], m
assert [b["type"] for b in m[2]["content"]]==["tool_result","text"]
EOF

section "M1 · session cleanup"
(
  export ADA_DB="$T/cleanup.db"
  ulimit -n 64 || exit 1
  "$ADA" clean --days 7 --all >/dev/null || exit 1
  sqlite3 "$ADA_DB" "WITH RECURSIVE ids(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ids WHERE n<120)
    INSERT INTO sessions(id,created_ns,cwd) SELECT 's_'||n,1,'fixture' FROM ids" || exit 1
  "$ADA" -y clean --days 7 --all >/dev/null && [ "$(sqlite3 "$ADA_DB" 'SELECT count(*) FROM sessions')" = 120 ] &&
    "$ADA" clean --days 7 --all --delete >/dev/null && [ "$(sqlite3 "$ADA_DB" 'SELECT count(*) FROM sessions')" = 0 ]
) && ok "clean needs --delete and handles more sessions than open files" || bad "bounded session cleanup"

section "M1 · checkpoints"
sid=$(cd "$W" && "$ADA" sessions | awk 'NR==1{print $1}')
out=$(cd "$W" && "$ADA" checkpoint export "${sid%????????}" "$T/cp.json" 2>&1); rc=$?
check "checkpoint exports by session prefix and reports the file size" '[ $rc -eq 0 ] && grep -Fxq "exported $sid → $T/cp.json ($(wc -c < "$T/cp.json" | tr -d " ") bytes)" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" checkpoint export "" "$T/new/nested/latest.json" 2>&1); rc=$?
check "checkpoint exports the latest session to a new directory" '[ $rc -eq 0 ] && cmp -s "$T/cp.json" "$T/new/nested/latest.json"' "$out"
out=$(cd "$W" && "$ADA" checkpoint import no-checkpoint-here.json 2>&1); rc=$?
check "checkpoint import identifies the unreadable file" '[ $rc -eq 1 ] && [ "$out" = "ada: read failed: no-checkpoint-here.json" ]' "$out"
out=$(cd "$W" && truncate -s "$((1 << 30))" "$T/large-checkpoint.json" && timeout 10 "$ADA" checkpoint import "$T/large-checkpoint.json" 2>&1); rc=$?
check "checkpoint import rejects a file at the 1 GiB limit" '[ $rc -eq 1 ] && [ "$out" = "ada: read failed: $T/large-checkpoint.json" ]' "$out"
printf '%s\n' '{invalid JSON' > "$T/invalid-checkpoint.json"
out=$(cd "$W" && "$ADA" checkpoint import "$T/invalid-checkpoint.json" 2>&1); rc=$?
check "checkpoint import identifies an invalid checkpoint document" '[ $rc -eq 1 ] && [ "$out" = "ada: not an ada checkpoint" ]' "$out"
printf '%s\n' '[]' > "$T/invalid-checkpoint.json"
out=$(cd "$W" && "$ADA" checkpoint import "$T/invalid-checkpoint.json" 2>&1); rc=$?
check "checkpoint import rejects JSON without the checkpoint envelope" '[ $rc -eq 1 ] && [ "$out" = "ada: not an ada checkpoint" ]' "$out"
printf '%s\n' '{"format":"ada-checkpoint","session":{"id":1}}' > "$T/invalid-checkpoint.json"
out=$(cd "$W" && "$ADA" checkpoint import "$T/invalid-checkpoint.json" 2>&1); rc=$?
check "checkpoint import identifies a missing or invalid session ID" '[ $rc -eq 1 ] && [ "$out" = "ada: NoSessionId" ]' "$out"
printf '%s\n' '{"format":"ada-checkpoint","version":4,"session":{"id":"s_other_version"},"events":[]}' > "$T/invalid-checkpoint.json"
out=$(cd "$W" && "$ADA" checkpoint import "$T/invalid-checkpoint.json" 2>&1); rc=$?
check "checkpoint import rejects a v4 archive" '[ $rc -eq 1 ] && [ "$out" = "ada: not an ada checkpoint" ]' "$out"
check "checkpoint has no secrets" '! grep -q "supersecret-e2e-value" "$T/cp.json"'
imported_db="$T/other user's sessions.db"
out=$(cd "$T" && "$ADA" --db "${imported_db##*/}" checkpoint import "$T/cp.json")
check "import into a fresh store" 'grep -q "imported $sid" <<<"$out"'
check "imported tree identical" '[ "$(cd "$W" && "$ADA" --db "$imported_db" log "$sid")" = "$(cd "$W" && "$ADA" log "$sid")" ]'
python3 -I - "$W" "$out" "$T/s2.jsonl" "$imported_db" "$sid" <<'PY' && ok "the checkpoint import command resumes from the destination database" || bad "resume command after importing a checkpoint" "$out"
import json, os, shlex, sqlite3, subprocess, sys
cwd, printed, mock, database, sid = sys.argv[1:]
command = shlex.split(printed.strip().split("resume with: ", 1)[1])
with sqlite3.connect(database) as store:
    before, = store.execute("select head from sessions where id=?", (sid,)).fetchone()
    result = subprocess.run([*command, "--output-format", "json", "-p", "Continue the imported session."],
                            cwd=cwd, env=dict(os.environ, ADA_MOCK_SCRIPT=mock, ADA_MOCK_RECORD=""),
                            capture_output=True, text=True, check=True, timeout=10)
    assert json.loads(result.stdout)["session_id"] == sid, result.stdout
    after, = store.execute("select head from sessions where id=?", (sid,)).fetchone()
    assert before != after, (before, after)
PY
upper_sid=$(printf '%s' "${sid%????????}" | tr '[:lower:]' '[:upper:]')
out=$(cd "$W" && "$ADA" --db "$imported_db" log "$upper_sid"); rc=$?
check "log resolves an uppercase session prefix" '[ $rc -eq 0 ] && [ "$out" = "$(cd "$W" && "$ADA" --db "$imported_db" log "$sid")" ]' "$out"
event=$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["events"][0]["id"])' "$T/cp.json")
upper_suffix=$(printf '%s' "${event#e_}" | tr '[:lower:]' '[:upper:]')
out=$(cd "$W" && "$ADA" --db "$imported_db" rewind "$upper_suffix" -s "$upper_sid" --no-files); rc=$?
check "rewind resolves an uppercase event suffix and session prefix" '[ $rc -eq 0 ] && grep -Fq "session $sid head → ${event: -8}" <<<"$out"' "$out"

section "MCP · startup diagnostics and session recovery"
WCFG="$T/mcp-startup"; mkdir -p "$WCFG/.ada"
mock mcp_startup <<'EOF'
{"text":"Stored response."}
EOF
python3 - "$ADA" "$WCFG" "$T/mcp_startup.jsonl" <<'PY' && ok "invalid startup MCP config preserves session recovery and reports a local diagnosis" || bad "MCP config startup and recovery"
import json, os, subprocess, sys
from pathlib import Path
ada, cwd, mock = sys.argv[1:]
config = Path(cwd) / ".ada" / "mcp.json"
db = Path(cwd) / "sessions.db"
env = dict(os.environ, ADA_DB=str(db), ADA_MOCK_SCRIPT=mock)

def run(*args):
    return subprocess.run([ada, *args], cwd=cwd, env=env, input="", text=True, capture_output=True, timeout=7)

assert run("-p", "Save a session").returncode == 0
saved = json.loads(run("checkpoint", "export", "").stdout)
sid, event = saved["session"]["id"], saved["events"][0]["id"]
config.write_text("{ malformed")
assert sid in run("sessions").stdout
assert "Stored response." in run("log", sid).stdout
assert run("checkpoint", "export", "").returncode == 0
assert run("models", "anthropic").returncode == 0
assert run("mcp", "help").returncode == 0
doctor = run("doctor")
assert doctor.returncode == 1 and "store       " in doctor.stdout and "mcp         " in doctor.stdout, doctor
assert str(config) + ": invalid JSON" in doctor.stdout and doctor.stderr == "", doctor
for args in (("mcp", "list"), ("mcp", "resources"), ("acp",), ("-p", "blocked")):
    failure = run(*args)
    assert failure.returncode == 1 and str(config) + ": invalid JSON" in failure.stderr, failure
    assert failure.stdout == "", failure
    if args == ("acp",):
        assert failure.stderr.startswith("ada acp: "), failure
for args in (("serve", "--web"), ("--web",)):
    retired = run(*args)
    assert retired.returncode == 2 and not retired.stdout, retired
replay = run("replay", "unavailable-session")
assert (replay.returncode, replay.stdout, replay.stderr) == (1, "", "ada: no such session\n"), replay
replay = run("replay", sid)
assert replay.returncode == 1 and str(config) + ": invalid JSON" in replay.stderr, replay
assert run("rewind", event[-8:], "--no-files").returncode == 0
assert json.loads(run("checkpoint", "export", "").stdout)["session"]["head"] == event
bundle = Path(cwd) / "import.json"
bundle.write_text(json.dumps(saved))
env["ADA_DB"] = str(Path(cwd) / "import.db")
assert run("checkpoint", "import", str(bundle)).returncode == 0
assert sid in run("sessions").stdout
PY
python3 - "$ADA" "$WCFG" <<'PY' && ok "MCP config requires servers and validates server definitions before startup" || bad "MCP server config validation"
import json, subprocess, sys
from pathlib import Path
ada, cwd = sys.argv[1:]
config = Path(cwd) / ".ada" / "mcp.json"

def list_servers():
    return subprocess.run([ada, "mcp", "list"], cwd=cwd, text=True, capture_output=True, timeout=7)

def run(value):
    config.write_text(json.dumps(value))
    return list_servers()

for empty in ([], {"servers": 42}):
    result = run(empty)
    assert result.returncode == 0 and result.stdout.startswith("no MCP servers configured"), result
result = run({"mcpServers": {"compat": {"command": "fixture-command-never-executed"}}})
assert result.returncode == 1 and "use servers in mcp.json" in result.stderr, result
result = run({"servers": {
    "http": {"command": False, "url": "https://mcp.example.test/", "oauth": {"issuer": 42, "redirect_port": 18765.9}},
    "stdio": {"transport": 42, "command": "fixture-command-never-executed"},
}})
assert result.returncode == 0 and "http   http" in result.stdout and "stdio  stdio" in result.stdout, result
for document in (
    '{"servers":{"same":{"command":"first"},"same":{"command":"second"}}}',
    '{"servers":{"same":{"command":"first","command":"second"}}}',
):
    config.write_text(document)
    result = list_servers()
    assert result.returncode == 1 and result.stderr.strip().endswith("mcp.json: invalid JSON"), result
for name, definition, message in (
    ("invalid_name", {"command": "placeholder"}, "server names may only use [A-Za-z0-9-]"),
    ("dual", {"command": "placeholder", "url": "https://mcp.example.test/"}, "use either command"),
    ("old", {"type": "sse", "url": "https://mcp.example.test/"}, "the legacy HTTP+SSE"),
    ("remote", {"url": "http://mcp.example.test/"}, "remote MCP servers must use https"),
    ("bad-url", {"url": "file:///invalid", "env": {}}, "url must be an http(s) URL"),
    ("bad-env", {"command": "placeholder", "env": {"Z_FIRST": False, "A_SECOND": False}}, "env Z_FIRST: unsupported value"),
    ("env", {"url": "https://mcp.example.test/", "env": {}}, "env applies to stdio servers"),
    ("literal", {"command": "placeholder", "env": {"SESSION_ID": "fake-fixture-id"}}, "env SESSION_ID holds a plaintext credential"),
):
    result = run({"servers": {name: definition}})
    assert result.returncode == 1 and f'server "{name}": {message}' in result.stderr, result

document = b'{"servers":{"bounded":{"command":"fixture-command-never-executed"}}}'
for size in ((4 << 20) - 1, 4 << 20):
    config.write_bytes(document.ljust(size))
    result = list_servers()
    assert result.returncode == 0 and ("bounded" in result.stdout) == (size < (4 << 20)), result
config.unlink()
config.mkdir()
try:
    result = list_servers()
    assert result.returncode == 0 and result.stdout.startswith("no MCP servers configured"), result
finally:
    config.rmdir()
PY

python3 - "$ADA" "$T/mcp-same-name" "$ROOT/tests/fixtures/mcp_echo.py" <<'PY' && ok "same-name MCP definitions are listed and named calls use the user server" || bad "same-name MCP servers"
import json, os, subprocess, sys
from pathlib import Path
ada, workspace, fixture = sys.argv[1:]
root = Path(workspace)
user_config, project_config = root / "config" / "ada", root / ".ada"
for folder, label in ((user_config, "user"), (project_config, "project")):
    folder.mkdir(parents=True)
    args = ["-I", fixture, "--scope-label=" + label]
    if label == "user":
        args.append("--list-delay=0.75")
    (folder / "mcp.json").write_text(json.dumps({"servers": {"shared": {
        "command": sys.executable, "args": args,
    }}}))
(user_config / "config.json").write_text('{"titles":false}')
mock = root / "mock.jsonl"
mock.write_text(
    '{"tool":"tool_search","input":{"query":"mcp__shared__echo"}}\n'
    '{"tool":"mcp__shared__echo","input":{"msg":"selected server"}}\n'
    '{"text":"Finished."}\n'
)
env = dict(os.environ, XDG_CONFIG_HOME=str(user_config.parent), ADA_MOCK_SCRIPT=str(mock),
           ADA_DB=str(root / "sessions.db"))

def run(*args):
    p = subprocess.run([ada, *args], cwd=root, env=env, text=True, capture_output=True, timeout=12)
    assert p.returncode == 0, p
    return p

assert sum(line.startswith("shared ") for line in run("mcp", "list").stdout.splitlines()) == 2
resources = json.loads(run("mcp", "resources", "shared").stdout)
assert resources["errors"] == "" and [row["uri"] for row in resources["resources"]] == ["mem://project", "mem://user"], resources
prompts = json.loads(run("mcp", "prompts").stdout)
assert [row["description"] for row in prompts["prompts"]] == ["Greet someone (project)", "Greet someone (user)"], prompts
assert json.loads(run("mcp", "read", "shared", "mem://user").stdout)["content"] == "Resource from user"
assert json.loads(run("mcp", "prompt", "shared", "greet", "name=Lee").stdout)["messages"][0]["text"] == "Greet Lee from user"
assert json.loads(run("mcp", "prompt", "shared", "greet").stdout)["messages"][0]["text"] == "Greet  from user"
assert json.loads(run("mcp", "prompt", "shared", "greet", "name=Array").stdout) == {
    "messages": [{"role": "assistant", "text": "First from user\nmem://reference (Reference)\nLast"}],
    "images": [],
}
turn = run("--yolo", "-p", "Use the named MCP tool")
assert "user: selected server" in turn.stdout + turn.stderr, turn
assert sum("4 tools cached" in line for line in run("mcp", "list").stdout.splitlines()) == 2
PY

# ---------------------------------------------------------------------------
section "M2 · plugins, hooks, Codemode, tool_search"
W="$T/w2"; mkdir -p "$W/.ada"; printf 'alpha beta\ngamma\n' > "$W/notes.txt"
echo '{"codemode_timeout_ms": 1500}' > "$W/.ada/config.json"
mock s3 <<'EOF'
{"tool":"tool_search","input":{"query":"count words"}}
{"tool":"word_count","input":{"text":"one two three four"}}
{"tools":[{"name":"bash","input":{"command":"rm -rf /tmp/nothing"}},{"name":"git_branch","input":{}}]}
{"tool":"codemode","input":{"code":"const t = await tools.read({path: 'notes.txt'});\nconst w = await tools.bash({command: 'wc -w < notes.txt'});\nlet denied; try { await tools.bash({command: 'rm -rf x'}) } catch (e) { denied = e.message }\nreturn { lines: t.trim().split('\\n').length, words: parseInt(w), denied };"}}
{"tool":"codemode","input":{"code":"const a = []; while (true) a.push(new Array(100000).fill(1.5));"}}
{"tool":"codemode","input":{"code":"const label = 'Promise'; while (true) {}"}}
{"tool":"codemode","input":{"code":"await new globalThis['Pro' + 'mise'](() => {}); return 1"}}
{"text":"All checks done."}
EOF
SCRIPT=s3; out=$(run "$W" --yolo --plugin "$ROOT/tests/fixtures/plugins/policy.js" -p "checks" 2>&1); rc=$?
check "turn completes" '[ $rc -eq 0 ] && grep -q "All checks done" <<<"$out"' "$out"
check "deferred tool hidden on turn 1" 'python3 -c "import json,sys; sys.exit(\"word_count\" in [t[\"name\"] for t in json.loads(open(\"$T/s3.rec\").readline())[\"tools\"]])"'
check "codemode tool schema reflects configured limits" 'python3 -c "import json,sys; d=[t[\"description\"] for t in json.loads(open(\"$T/s3.rec\").readline())[\"tools\"] if t[\"name\"]==\"codemode\"][0]; sys.exit(0 if \"64 MB, 1.5s\" in d else 1)"'
check "tool_search activates it for the next turn" 'sed -n 2p "$T/s3.rec" | grep -q "\"name\":\"word_count\""'
check "plugin tool runs" 'grep -q "4 words" <<<"$out"'
check "plugin prompt section in system prompt" 'head -1 "$T/s3.rec" | grep -q "House style"'
check "before_tool policy blocks the loop" 'grep -q "blocked by hook policy: rm -rf" <<<"$out"'
check "plugin tool calls gated bash" 'grep -q "git rev-parse" <<<"$out"'
check "Codemode chains calls; policy applies inside" 'grep -q "\"lines\":2,\"words\":3,\"denied\":\"permission denied: blocked by hook policy" <<<"$out"'
check "Codemode heap cap (OOM caught)" 'grep -q "out of memory" <<<"$out"'
check "Codemode CPU loop interrupted" 'grep -q "interrupted: deadline exceeded" <<<"$out"'
check "Codemode wall-clock deadline" 'grep -q "timed out after 1500 ms" <<<"$out"'
log=$(cd "$W" && "$ADA" log)
check "inner calls record their origin, alongside activations and plugin loads" 'grep -q "tools_activated" <<<"$log" && grep -q "inner_tool_call .* via plugin" <<<"$log" && grep -q "inner_tool_call .* via codemode" <<<"$log" && grep -q plugin_load <<<"$log"'
cat > "$T/diagnostics.js" <<'JS'
const log = "tool";
ada.log("startup", {count: 2}, false, undefined);
console.info("console startup", ["first", "second"]);
ada.on("before_tool", ({name}) => {
  if (name === "diagnostics") console.debug("hook", name);
});
ada.registerTool({name: "diagnostics"}, async () => {
  console.warn(log, null);
  await new Promise(resolve => setTimeout(() => {
    console.error("timer", true);
    ada.log("credential", "sk-ant-fixture-not-a-real-credential");
    resolve();
  }, 10));
  return [ada, console, ada.tools, ada.llm, ada.agents].every(Object.isFrozen) ? "host API frozen" : "host API mutable";
});
JS
mock diagnostics <<'EOF'
{"tool":"diagnostics","input":{}}
{"text":"Diagnostics checked."}
EOF
for format in text json stream-json; do
  SCRIPT=diagnostics run "$W" --no-save --plugin "$T/diagnostics.js" --output-format "$format" -p "Check plugin diagnostics." > "$T/diagnostics-$format.stdout" 2> "$T/diagnostics-$format.stderr"
done
python3 - "$T" <<'PY' && ok "plugin console and ada.log follow the output mode and redact credentials" || bad "plugin diagnostics or output mode differed"
import json, sys
from pathlib import Path

root = Path(sys.argv[1])
startup = ['diagnostics: startup {"count":2} false ', 'diagnostics: console startup ["first","second"]']
notices = ["diagnostics: hook diagnostics", "diagnostics: tool null", "diagnostics: timer true", "diagnostics: credential [REDACTED:sk-ant]"]
for fmt in ("text", "json", "stream-json"):
    stdout = (root / f"diagnostics-{fmt}.stdout").read_text()
    stderr = (root / f"diagnostics-{fmt}.stderr").read_text()
    assert "sk-ant-fixture-not-a-real-credential" not in stdout + stderr
    if fmt == "text":
        assert stdout.strip() == "Diagnostics checked."
        assert all(f"[{line}]" in stderr for line in startup + notices)
        assert "host API frozen" in stderr
        continue
    assert stderr.splitlines() == [f"[{line}]" for line in startup], stderr
    events = [json.loads(line) for line in stdout.splitlines()]
    assert events[-1]["result"] == "Diagnostics checked.", events[-1]
    if fmt == "json":
        assert len(events) == 1, events
    else:
        assert [e["text"] for e in events if e["type"] == "notice"] == notices, events
        assert any(e["type"] == "tool_result" and "host API frozen" in e["text"] for e in events), events
PY
mock codemode_output <<'EOF'
{"tool":"codemode","input":{"code":"  \n  "}}
{"tool":"codemode","input":{"code":"return undefined;"}}
{"tool":"codemode","input":{"code":"console.info('one'); print({two: 2}); return ['done', false];"}}
{"tool":"codemode","input":{"code":"console.log('before'); throw new Error('fixture failed');"}}
{"tool":"codemode","input":{"code":"const error = new Error('overridden'); error.stack = 'Error: overridden\\ncustom frame'; throw error;"}}
{"tool":"codemode","input":{"code":"let = ;"}}
{"tool":"codemode","input":{"code":"await tools.read({path:'notes.txt'}); try { await tools.call(''); } catch {} try { await tools.codemode({}); } catch {} try { await tools.not_registered({}); } catch {} return null;"}}
{"tool":"codemode","input":{"code":"await tools.read({path:'notes.txt'}); for (;;) {}"}}
{"text":"Checked Codemode output."}
EOF
SCRIPT=codemode_output; out=$(run "$W" --no-save --yolo -p "Check Codemode output." 2>&1); rc=$?
python3 - "$T/codemode_output.rec" "$rc" <<'PY' && ok "Codemode formats returns and errors and counts only dispatched calls" || bad "Codemode formats returns and errors and counts only dispatched calls" "$out"
import json, re, sys
assert sys.argv[2] == "0"
last = json.loads(open(sys.argv[1]).read().splitlines()[-1])
results = [b for m in last["messages"] for b in m["content"] if b["type"] == "tool_result"]
assert [b.get("is_error", False) for b in results] == [True, False, False, True, True, True, False, True]
text = [b["content"].partition(">\n")[2].removesuffix("\n</untrusted-data>") if b["content"].startswith("<untrusted-data") else b["content"] for b in results]
assert text[0] == "code is required"
assert text[1].startswith("(no output: use console.log or return a value)\n")
assert text[2].startswith('one\n{\n  "two": 2\n}\n\n→ ["done",false]\n')
assert text[3].startswith("before\n\nerror: Error: fixture failed\n") and "<codemode>:2:" in text[3], text[3]
assert text[4].startswith("error: Error: overridden\ncustom frame\n"), text[4]
assert text[5].startswith("error: <codemode>:2:") and "SyntaxError:" in text[5], text[5]
assert text[6].startswith("→ null\n")
assert text[7].startswith("error: timed out after 1500 ms (wall clock, including awaited tool calls)\n")
for value, calls in zip(text[1:], [0, 0, 0, 0, 0, 2, 1]):
    unit = "call" if calls == 1 else "calls"
    assert re.fullmatch(rf"\[codemode: {calls} tool {unit}, peak heap ~[1-9][0-9]* KiB\]", value.splitlines()[-1])
PY
out=$(python3 -I "$ROOT/tests/fixtures/codemode_lifecycle.py" "$ADA" "$T/codemode-lifecycle" 2>&1); rc=$?
check "Codemode runs after_tool only for dispatched calls and checks rules for deferred controls" '[ $rc -eq 0 ] && grep -Fxq "after_tool observed only dispatched calls" <<<"$out"' "$out"
check "Codemode follows an existing child with report details and rejects a new spawn" '[ $rc -eq 0 ] && grep -Fxq "Codemode followed an existing child and rejected a new spawn" <<<"$out"' "$out"
tool_dispatch="$T/plugin-dispatch"
mkdir -p "$tool_dispatch"
cat > "$tool_dispatch/first.js" <<'JS'
ada.on("before_tool", ({name, origin, input}) => {
  if (name !== "inner_value") return;
  if (input.deny) return {deny: "fixture denied"};
  return {input: {origin}};
});
ada.registerTool({name: "inner_value"}, ({origin}) => origin);
ada.registerTool({name: "outer_chain"}, async (_, ctx) => {
  const call = (name, input) => ada.tools.call(name, input, {session_id: ctx.session_id});
  return JSON.stringify({
    own: await call("inner_value", []),
    other: await call("relay", {}),
    unknown: await call("no_such_fixture", {}),
    write: await call("write", {path: "blocked.txt", content: "blocked"}),
  });
});
JS
cat > "$tool_dispatch/second.js" <<'JS'
ada.registerTool({name: "relay"}, (_, ctx) => ada.tools.call("inner_value", {}, {session_id: ctx.session_id}));
ada.registerTool({name: "deferred_error", deferred: true}, () => ({content: "fixture failed", is_error: true}));
JS
mock tool_dispatch <<'EOF'
{"tool":"outer_chain","input":{}}
{"tool":"codemode","input":{"code":"const attempt = async fn => { try { return await fn(); } catch (e) { return {message:e.message, result:e.toolResult ?? null}; } }; return {own: await tools.inner_value({}), other: await tools.call('relay', {}), denied: await attempt(() => tools.inner_value({deny:true})), error: await attempt(() => tools.deferred_error({})), recurse: await attempt(() => tools.codemode({code:'return 1'})), then: typeof tools.then};"}}
{"text":"Checked tool dispatch."}
EOF
SCRIPT=tool_dispatch; out=$(run "$tool_dispatch" --read-only --plugin first.js --plugin second.js -p "Check tool dispatch." 2>&1); rc=$?
check "nested tool dispatch enforces read-only mode while allowing orchestration" '[ "$rc" -eq 0 ] && grep -q "Checked tool dispatch." <<<"$out" && [ ! -e "$tool_dispatch/blocked.txt" ]' "$out"
python3 - "$T/tool_dispatch.rec" <<'PY' && ok "plugin and Codemode calls run registered tools, hooks and structured errors" || bad "plugin and Codemode calls run registered tools, hooks and structured errors" "$out"
import json, sys
last = json.loads(open(sys.argv[1]).read().splitlines()[-1])
plugin, code = [json.loads(b["content"].splitlines()[1].removeprefix("→ ")) for m in last["messages"]
                for b in m["content"] if b["type"] == "tool_result"]
assert plugin["own"] == plugin["other"] == {"content": "plugin", "is_error": False}
assert plugin["unknown"]["is_error"] and plugin["unknown"]["content"].startswith('unknown tool "no_such_fixture"')
assert plugin["write"]["is_error"] and "read-only" in plugin["write"]["content"]
assert (code["own"], code["other"], code["then"]) == ("codemode", "plugin", "undefined")
for name, content in [("denied", "permission denied: blocked by hook policy: fixture denied"), ("error", "fixture failed")]:
    assert code[name] == {"message": content, "result": {"content": content, "is_error": True}}
assert code["recurse"] == {"message": "codemode cannot call itself", "result": None}
PY
startup_plugins="$T/plugin-startup-calls"
mkdir -p "$startup_plugins"
printf '%s\n' "startup workspace text" > "$startup_plugins/sample.txt"
cat > "$startup_plugins/first.js" <<'JS'
ada.registerTool({name: "scope_probe"}, (_, ctx) => {
  if (ctx.call_id) throw new Error("an inner call carried a model call ID");
  return ctx.session_id ? "session" : "base";
});
ada.on("after_tool", ({name, content, session_id}) =>
  name === "read" ? {content: content.trim() + (session_id ? " SESSION" : " BASE")} : undefined,
);
JS
cat > "$startup_plugins/second.js" <<'JS'
const startup = Promise.all([
  ada.tools.call("read", {path: "sample.txt"}),
  ada.tools.call("scope_probe", {}),
  ada.tools.call("write", {path: "blocked.txt", content: "no"}),
]);
const timer = new Promise((resolve) => setTimeout(() => resolve(ada.tools.call("scope_probe", {})), 50));
ada.registerTool({name: "startup_results"}, async (_, ctx) => {
  const [read, plugin, write] = await startup;
  const session = await ada.tools.call("scope_probe", {}, {session_id: ctx.session_id});
  return JSON.stringify({read, plugin, write, timer: await timer, session});
});
JS
mock startup_plugins <<'EOF'
{"tool":"startup_results","input":{}}
{"text":"Checked startup calls."}
EOF
SCRIPT=startup_plugins; out=$(run "$startup_plugins" --read-only --plugin first.js --plugin second.js -p "Check startup calls." 2>&1); rc=$?
if [ "$rc" -eq 0 ] && [ ! -e "$startup_plugins/blocked.txt" ] &&
   model_tool_output "$T/startup_plugins.rec" | python3 -c '
import json, sys
result = json.loads(next(line for line in sys.stdin if line.startswith("{")))
assert result["read"]["content"].endswith("startup workspace text BASE")
assert result["plugin"] == result["timer"] == {"content": "base", "is_error": False}
assert result["session"] == {"content": "session", "is_error": False}
assert result["write"] == {"content": "permission denied: the session is read-only", "is_error": True}
'; then
  log=$(cd "$startup_plugins" && "$ADA" log)
  check "startup and timer tools use the base scope and only explicit session calls enter history" '[[ $(grep -c "inner_tool_call .* via plugin" <<<"$log") == 1 ]]' "$log"
else
  bad "startup and timer tools use the base scope and only explicit session calls enter history" "$out"
fi
ordered_hooks="$T/plugin-hook-order"
mkdir -p "$ordered_hooks"
cat > "$ordered_hooks/first.js" <<'JS'
function append(input, name) {
  return {input: {steps: [...(input.steps ?? []), name]}};
}
ada.on("before_tool", async ({name, input, session_id}) => {
  if (name !== "trace_target") return;
  await ada.tools.call("attach_b", {}, {session_id});
  return append(input, "a");
});
ada.registerTool({name: "attach_a"}, () => {
  ada.on("before_tool", ({name, input}) => name === "trace_target" ? append(input, "late-a") : undefined);
  return "a attached";
});
ada.registerTool({name: "trace_target"}, ({steps}) => steps.join(","));
JS
cat > "$ordered_hooks/failed.js" <<'JS'
ada.on("before_tool", ({name}) => name === "trace_target" ? {deny: "failed plugin's hook leaked"} : undefined);
throw new Error("failed plugin");
JS
cat > "$ordered_hooks/last.js" <<'JS'
let attached = false;
ada.on("before_tool", ({name, input}) =>
  name === "trace_target" ? {input: {steps: [...input.steps, "b"]}} : undefined,
);
ada.registerTool({name: "attach_b"}, () => {
  if (!attached) {
    attached = true;
    ada.on("before_tool", ({name, input}) =>
      name === "trace_target" ? {input: {steps: [...input.steps, "late-b"]}} : undefined,
    );
  }
  return "b attached";
});
JS
mock plugin_hook_order <<'EOF'
{"tool":"attach_a","input":{}}
{"tool":"trace_target","input":{}}
{"tool":"trace_target","input":{}}
{"text":"Checked hook order."}
EOF
SCRIPT=plugin_hook_order; out=$(run "$ordered_hooks" --no-save --yolo --plugin first.js --plugin failed.js --plugin last.js -p "Check hook order." 2>&1); rc=$?
python3 - "$T/plugin_hook_order.rec" "$rc" <<'PY' && ok "plugin hooks follow registration order and late hooks wait for the next event" || bad "plugin hooks follow registration order and late hooks wait for the next event" "$out"
import json, sys
assert sys.argv[2] == "0"
last = json.loads(open(sys.argv[1]).read().splitlines()[-1])
results = [b for m in last["messages"] for b in m["content"] if b["type"] == "tool_result"]
assert all(not b.get("is_error") for b in results)
assert [b["content"].splitlines()[1] for b in results] == ["a attached", "a,b,late-a", "a,b,late-a,late-b"]
PY
plugin_workspace="$T/plugin-config"
mkdir -p "$plugin_workspace/.ada/plugins"
printf '%s\n' '{"plugins":{"metadata":{"options":{"labels":["one","two"],"numbers":[-0,{"decimal":-0.0,"underflow":-1e-999,"tiny":-5e-324,"overflow":1e999}]}}}}' > "$plugin_workspace/.ada/config.json"
cat > "$plugin_workspace/.ada/plugins/metadata.js" <<'JS'
ada.registerTool({name: "plugin_metadata"}, () => {
  const [integer, {decimal, underflow, tiny, overflow}] = ada.config.options.numbers;
  return JSON.stringify({version: ada.version, config: ada.config,
    reciprocals: [integer, decimal, underflow].map(value => String(1 / value)),
    tiny: String(tiny), overflow: String(overflow)});
});
JS
mock plugin_config <<'EOF'
{"tool":"plugin_metadata","input":{}}
{"text":"Checked plugin config."}
EOF
SCRIPT=plugin_config; out=$(run "$plugin_workspace" --yolo -m anthropic/claude-sonnet-5 -p "Check plugin config." 2>&1); rc=$?
if [ "$rc" -eq 0 ] && grep -q 'Checked plugin config.' <<<"$out" &&
   model_tool_output "$T/plugin_config.rec" | python3 -c '
import json, os, sys
assert json.loads(next(line for line in sys.stdin if line.startswith("{"))) == {
    "version": sys.argv[2].replace("ada ", "ada/", 1),
    "config": {"cwd": os.path.realpath(sys.argv[1]), "model": "anthropic/claude-sonnet-5",
               "mode": "yolo", "plugin": "metadata", "options": {
                   "labels": ["one", "two"],
                   "numbers": [0, {"decimal": 0, "underflow": 0, "tiny": -5e-324, "overflow": None}]}},
    "reciprocals": ["Infinity"] * 3, "tiny": "-5e-324", "overflow": "Infinity",
}
' "$plugin_workspace" "$("$ADA" --version)"; then
  ok "plugin sees the running version, workspace, selected model, mode and options"
else
  bad "plugin sees the running version, workspace, selected model, mode and options" "$out"
fi
registry="$T/plugin-registry"
mkdir -p "$registry/.ada"
cat > "$registry/first.js" <<'JS'
const errors = {};
function check(name, register) {
  try { register(); } catch (error) { errors[name] = error.message; }
}
ada.registerTool({name: "registered_tool"}, () => "first owner");
check("duplicate", () => ada.registerTool({name: "registered_tool"}, () => "second owner"));
check("builtin", () => ada.registerTool({name: "read"}, () => "plugin read"));
check("invalid_name", () => ada.registerTool({name: "invalid name"}, () => ""));
check("missing_handler", () => ada.registerTool({name: "missing_handler"}));
check("invalid_hook", () => ada.on("before_tool", null));
check("resource", () => ada.registerTool({name: "list_mcp_resources"}, () => "plugin resources"));
check("mcp", () => ada.registerTool({name: "mcp__fixture__sample"}, () => "plugin sample"));
ada.registerTool({name: "registration_errors", input_schema: null}, () => JSON.stringify(errors));
ada.registerPrompt("shared", "STALE_PROMPT");
ada.registerPrompt("other", "OTHER_PROMPT");
ada.registerPrompt({toString: () => "shared"}, "UPDATED_PROMPT");
JS
cat > "$registry/failed.js" <<'JS'
ada.registerTool({name: "released_tool"}, () => "failed plugin");
ada.registerTool({name: "registered_tool"}, () => "duplicate");
JS
cat > "$registry/last.js" <<'JS'
ada.registerTool({name: "released_tool"}, () => "last owner");
ada.registerPrompt("shared", "OTHER_PLUGIN_PROMPT");
JS
mock plugin_registry <<'EOF'
{"tools":[{"name":"registration_errors","input":{}},{"name":"registered_tool","input":{}},{"name":"released_tool","input":{}},{"name":"list_mcp_resources","input":{}},{"name":"mcp__fixture__sample","input":{}}]}
{"text":"Checked registrations."}
EOF
SCRIPT=plugin_registry
out=$(run "$registry" --no-save --yolo --plugin first.js --plugin failed.js --plugin last.js -p "Check registrations." 2>&1); rc=$?
check "a duplicate tool fails plugin loading and releases the failed plugin's other registrations" '[ "$rc" -eq 0 ] && grep -q "tool .*registered_tool.* is already registered" <<<"$out" && grep -q "first owner" <<<"$out" && grep -q "last owner" <<<"$out" && grep -q "plugin resources" <<<"$out" && grep -q "plugin sample" <<<"$out"' "$out"
python3 - "$T/plugin_registry.rec" <<'PY' && ok "plugin registration validates names and callbacks and replaces prompts in place" || bad "plugin registration validates names and callbacks and replaces prompts in place"
import json, sys
first, second = [json.loads(line) for line in open(sys.argv[1])]
tools = {tool["name"]: tool["input_schema"] for tool in first["tools"]}
assert tools["registration_errors"] == {"type": "object", "properties": {}}
assert "invalid name" not in tools and "missing_handler" not in tools
prompt = json.dumps(first["system"])
assert "STALE_PROMPT" not in prompt
assert prompt.index("UPDATED_PROMPT") < prompt.index("OTHER_PROMPT") < prompt.index("OTHER_PLUGIN_PROMPT")
results = [block["content"] for message in second["messages"] for block in message["content"] if block["type"] == "tool_result"]
assert json.loads(results[0].splitlines()[1]) == {
    "duplicate": 'tool "registered_tool" is already registered',
    "builtin": 'tool "read" is already registered',
    "invalid_name": 'invalid tool name "invalid name" (use [A-Za-z0-9_-])',
    "missing_handler": "registerTool: a handler function is required",
    "invalid_hook": "register: a function is required",
}
PY
mkdir -p "$registry/config/ada"
cp "$XDG_CONFIG_HOME/ada/config.json" "$registry/config/ada/config.json"
printf '%s\n' '{"servers":{"fixture":{"url":"http://127.0.0.1:1/mcp"}}}' > "$registry/config/ada/mcp.json"
mock plugin_registered_mcp <<'EOF'
{"tool":"registration_errors","input":{}}
{"text":"Checked MCP reservations."}
EOF
SCRIPT=plugin_registered_mcp; out=$(XDG_CONFIG_HOME="$registry/config" run "$registry" --no-save --yolo --plugin first.js -p "Check reservations." 2>&1); rc=$?
if [ "$rc" -eq 0 ] && model_tool_output "$T/plugin_registered_mcp.rec" | python3 -c '
import json, sys
errors = json.loads(next(line for line in sys.stdin if line.startswith("{")))
assert errors["resource"] == "tool \"list_mcp_resources\" is already registered"
assert errors["mcp"] == "tool \"mcp__fixture__sample\" is already registered"
'; then
  ok "plugin tools cannot claim names handled by a user MCP server"
else
  bad "plugin tools cannot claim names handled by a user MCP server" "$out"
fi
live_plugins="$T/plugin-live-registrations"
mkdir -p "$live_plugins"
cat > "$live_plugins/first.js" <<'JS'
ada.registerPrompt("base", "INITIAL_PROMPT");
let first = true;
ada.on("before_model", () => {
  if (!first) return;
  first = false;
  ada.registerPrompt("hook", "HOOK_PROMPT");
  ada.registerTool({name: "from_hook"}, () => "hook value");
  return {messages: []};
});
ada.registerTool({name: "publish"}, () => {
  ada.registerPrompt("base", "UPDATED_PROMPT");
  ada.registerPrompt("new", "TOOL_PROMPT");
  ada.registerTool({name: "from_tool"}, () => "tool value");
  return "published";
});
JS
cat > "$live_plugins/failed.js" <<'JS'
ada.registerPrompt("base", "FAILED_PROMPT");
throw new Error("test startup failure");
JS
printf '%s\n' 'ada.registerPrompt("base", "OTHER_PROMPT");' > "$live_plugins/last.js"
mock live_plugins <<'EOF'
{"tool":"publish","input":{}}
{"tool":"from_tool","input":{}}
{"text":"Read live registrations."}
EOF
SCRIPT=live_plugins; out=$(run "$live_plugins" --no-save --yolo --plugin first.js --plugin failed.js --plugin last.js -p "Publish live registrations." 2>&1); rc=$?
check "a tool registered in the active turn can be called on the next model step" '[ "$rc" -eq 0 ] && grep -q "Read live registrations." <<<"$out" && grep -q "tool value" <<<"$out"' "$out"
python3 - "$T/live_plugins.rec" <<'PY' && ok "live tools and prompts are visible in the next request, with prompts in registration order" || bad "live tools and prompts are visible in the next request, with prompts in registration order"
import json, re, sys
first, second, final = [json.loads(line) for line in open(sys.argv[1])]
assert first["messages"][0]["content"][0]["text"] == "Publish live registrations."
for request, prompts, tools in [
    (first, ["INITIAL_PROMPT", "OTHER_PROMPT", "HOOK_PROMPT"], ["from_hook"]),
    (second, ["UPDATED_PROMPT", "OTHER_PROMPT", "HOOK_PROMPT", "TOOL_PROMPT"], ["from_hook", "from_tool"]),
    (final, ["UPDATED_PROMPT", "OTHER_PROMPT", "HOOK_PROMPT", "TOOL_PROMPT"], ["from_hook", "from_tool"]),
]:
    assert re.findall(r"[A-Z]+_PROMPT", json.dumps(request["system"])) == prompts
    assert [t["name"] for t in request["tools"] if t["name"].startswith("from_")] == tools
PY
mock plugin_reload <<'EOF'
{"text":"Ready."}
{"tool":"timer_state","input":{}}
{"text":"Idle timer checked."}
{"tool":"timer_state","input":{}}
{"text":"Reload checked."}
EOF
mkdir -p "$T/plugin-reload"
ADA_MOCK_SCRIPT="$T/plugin_reload.jsonl" ADA_MOCK_RECORD="$T/plugin_reload.rec" python3 - "$ADA" "$T/plugin-reload" <<'PY' && ok "line mode runs expired timers at the next turn and /reload drops pending timers" || bad "line timer scheduling or reload"
import json
import os
from pathlib import Path
import subprocess
import sys
import time

binary, cwd = sys.argv[1:]
plugin = Path(cwd) / "timer.js"
record = Path(os.environ["ADA_MOCK_RECORD"])
activity = Path(cwd) / "activity"
plugin.write_text('''
let armed = false, state = "initial", ticks = 0;
ada.on("notification", () => {
  if (armed) return;
  armed = true;
  setTimeout(() => {
    state = "idle-timer-fired";
    ada.registerPrompt("timer", "TIMER_READY_BEFORE_REQUEST");
    console.info("expired timeout");
  }, 100);
  setInterval(() => { ticks++; console.info("expired interval"); }, 800);
});
ada.registerTool({name:"timer_state"}, () => state + "|" + ticks);
''')
def requests():
    return record.read_text().splitlines() if record.exists() else []
def wait_for(ready):
    until = time.monotonic() + 8
    while not ready():
        assert time.monotonic() < until, activity.read_text(errors="replace")
        time.sleep(0.02)
def log():
    return activity.read_text(errors="replace")

with activity.open("w") as trace, subprocess.Popen(
    [binary, "-i", "--yolo", "--plugin", str(plugin)], cwd=cwd, text=True,
    stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=trace,
) as proc:
    def send(text):
        proc.stdin.write(text + "\n")
        proc.stdin.flush()
    try:
        send("Start")
        wait_for(lambda: "step ·" in log())
        time.sleep(1.75)
        send("/help")
        wait_for(lambda: "@path attaches a file" in log())
        assert "expired timeout" not in log() and "expired interval" not in log(), log()
        send("Read the timer")
        wait_for(lambda: "2 steps ·" in log())
        assert log().count("expired timeout") == log().count("expired interval") == 1, log()
        time.sleep(0.9)
        plugin.write_text('ada.log("reload startup"); ada.registerTool({name:"timer_state"}, () => "fresh-after-reload");')
        stdout, _ = proc.communicate("/reload\nRead the fresh timer\n/exit\n", timeout=8)
        assert proc.returncode == 0, (stdout, log())
    finally:
        if proc.poll() is None:
            proc.kill()
lines = requests()
assert len(lines) == 5, lines
assert "TIMER_READY_BEFORE_REQUEST" in json.dumps(json.loads(lines[1])["system"]), lines[1]
assert "idle-timer-fired|1" in json.dumps(json.loads(lines[2])["messages"]), lines[2]
assert "fresh-after-reload" in json.dumps(json.loads(lines[4])["messages"]), lines[4]
assert "reloaded plugins: 1 unloaded, 1 loaded" in stdout + log(), (stdout, log())
assert log().count("expired interval") == log().count("[timer: reload startup]") == 1, log()
PY
cat > "$T/timer-boundaries.js" <<'JS'
const seen = [];
const late = setTimeout(() => seen.push("too early"), 2 ** 31 + 1);
const cancelled = setTimeout(() => seen.push("not cleared"), 30);
clearInterval(String(cancelled));
clearTimeout(Symbol("ignore"));
setTimeout((a,b) => seen.push(a + b), 25, "callback ", "arguments");
setTimeout(() => { throw new Error("fixture callback"); }, 35);
ada.registerTool({name:"timer_boundaries"}, async () => {
  await new Promise(resolve => setTimeout(resolve, 100));
  clearTimeout(late);
  return JSON.stringify(seen);
});
JS
mock timer_boundaries <<'EOF'
{"tool":"timer_boundaries","input":{}}
{"text":"Timer checks completed."}
EOF
out=$(SCRIPT=timer_boundaries run "$W" --no-save --plugin "$T/timer-boundaries.js" -p "Check timer boundaries." 2>&1); rc=$?
check "plugin timers clamp long delays, coerce IDs and keep running after callback errors" '[ $rc -eq 0 ] && grep -Fq "[timer-boundaries: timer callback threw: Error: fixture callback]" <<<"$out" && grep -Fq "[\"callback arguments\"]" <<<"$out" && grep -Fq "Timer checks completed." <<<"$out"' "$out"
python3 - "$ADA" "$T/plugin-list" <<'PY' && ok "plugin list reports active and disabled plugins and reload reports failures" || bad "plugin list reports active and disabled plugins and reload reports failures"
import hashlib
from pathlib import Path
import re
import subprocess
import sys

binary, cwd = sys.argv[1:]
workspace = Path(cwd).resolve()
project = workspace / ".ada"
plugins = project / "plugins"
plugins.mkdir(parents=True)
(project / "config.json").write_text('{"plugin_mem_mb":32,"plugins":{"off":{"enabled":false}}}')
script = 'ada.registerTool({name:"probe"}, () => 1); ada.on("before_tool", () => {}); ada.registerPrompt("fixture", "test");'
(plugins / "alpha.js").write_text(script)
(plugins / "broken.js").write_text('throw new Error("fixture failed");')
(plugins / "off.js").write_text('')
(plugins / "directory.js").mkdir()

def repl(commands, *args):
    proc = subprocess.run([binary, "-i", *args], cwd=workspace, input=commands + "/exit\n", text=True,
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=8, check=True)
    return re.sub(r"\x1b\[[0-9;]*m", "", proc.stdout)

out = repl("/plugins\n/reload\n/plugins\n", "--plugin", ".ada/plugins/off.js", "--plugin", "missing.js")
rows = re.findall(r"  #(\d+) (\w+) +sha ([\da-f]{16})  (\d+) tools, (\d+) hooks, (\d+) prompts"
                  r"  heap ~(\d+) KiB \(peak ~(\d+) / cap 32 MiB\)  ([^\n]+)", out)
assert [(handle, name, tools, hooks, prompts) for handle, name, _, tools, hooks, prompts, *_ in rows] == [
    ("1", "alpha", "1", "1", "1"), ("3", "off", "0", "0", "0"),
    ("4", "alpha", "1", "1", "1"), ("6", "off", "0", "0", "0"),
], out
for _, name, sha, _, _, _, heap, peak, path in rows:
    assert path == str(plugins / (name + ".js")), out
    assert sha == hashlib.sha256(Path(path).read_bytes()).hexdigest()[:16], out
    assert 0 < int(heap) <= int(peak), out
assert out.count("disabled (plugins.off.enabled)") == 2, out
assert out.count("error: plugin broken failed to load: Error: fixture failed") == 2, out
assert out.count(f"cannot read plugin {workspace}/missing.js: FileNotFound") == 2, out
assert "[reloaded plugins: 2 unloaded, 2 loaded, 2 failed]" in out, out
assert "directory.js" not in out, out

out = repl("/plugins\n/reload\n", "--no-plugins", "--plugin", ".ada/plugins/off.js")
assert "disabled (plugins.off.enabled)" in out and "sha " not in out and "error:" not in out, out
assert "[reloaded plugins: 0 unloaded, 0 loaded]" in out, out
(plugins / "off.js").unlink()
assert "no plugins loaded (put .js files in .ada/plugins or pass --plugin)" in repl("/plugins\n", "--no-plugins")
PY
cat > "$W/.ada/command-plugin.js" <<'EOF'
ada.registerCommand({name: "review-issue", prompt: "Review issue $1.", model: "deepseek/deepseek-flash"});
EOF
mock plugin_cmd <<'EOF'
{"text":"reviewed"}
EOF
SCRIPT=plugin_cmd
out=$(run "$W" -m anthropic/claude-opus-5-5 --yolo --plugin "$W/.ada/command-plugin.js" -p "/review-issue 42" 2>&1); rc=$?
check "plugin command calls its pinned model and the text summary names the session model" '[ $rc -eq 0 ] && grep -q "reviewed" <<<"$out" && grep -q "Review issue 42." "$T/plugin_cmd.rec" && grep -q "\"model\":\"deepseek-flash\"" "$T/plugin_cmd.rec" && grep -Fq "[anthropic/claude-opus-5-5 · session " <<<"$out"' "$out"
for format in json stream-json; do
  out=$(run "$W" -m anthropic/claude-opus-5-5 --yolo --plugin "$W/.ada/command-plugin.js" --output-format "$format" -p "/review-issue 42" 2>&1); rc=$?
  check "$format result names the session model for a pinned command" '[ $rc -eq 0 ] && tail -n 1 <<<"$out" | python3 -c "import json,sys; r=json.load(sys.stdin); assert r[\"type\"]==\"result\" and r[\"result\"]==\"reviewed\" and r[\"model\"]==\"anthropic/claude-opus-5-5\"" ' "$out"
done
WCOMMAND="$T/w-command-diagnostics"; mkdir -p "$WCOMMAND/.ada/commands"
printf -- '---\ndescription: Missing closing fence\n' > "$WCOMMAND/.ada/commands/broken.md"
out=$(printf '/reload\n/exit\n' | run "$WCOMMAND" -i --no-save 2>&1); rc=$?
check "reload reports each malformed command once and startup skips it silently" '[ $rc -eq 0 ] && [ "$(grep -Fc "broken.md: unterminated frontmatter" <<<"$out")" -eq 1 ] && grep -Fq "[reloaded plugins: 0 unloaded, 0 loaded]" <<<"$out"' "$out"

section "Prompt caching · stable prefix across a session"
python3 - "$T/s1.rec" "$T/s3.rec" <<'EOF' && ok "tools + system byte-identical; every request extends the previous one (incl. tool_search activation)" || bad "prefix stability"
import json, sys
for rec in sys.argv[1:]:
    reqs = [json.loads(l) for l in open(rec)]
    for prev, cur in zip(reqs, reqs[1:]):
        assert json.dumps(prev["tools"]) == json.dumps(cur["tools"]), f"{rec}: tools changed mid-session"
        assert prev["system"] == cur["system"], f"{rec}: system prompt changed"
        pm, cm = prev["messages"], cur["messages"]
        assert cm[:len(pm)] == pm, f"{rec}: history rewritten between requests"
        assert prev["system"][0]["cache_control"] == {"type": "ephemeral"} and cur["cache_control"] == {"type": "ephemeral"}
r = [json.loads(l) for l in open(sys.argv[2])]
assert "word_count" not in [t["name"] for t in r[-1]["tools"]], "activation must not touch tools[]"
adds = [b for m in r[-1]["messages"] if m["role"] == "system" for b in m["content"]]
assert adds and adds[0]["type"] == "tool_addition" and adds[0]["tool"]["definition"]["name"] == "word_count", adds
EOF
W="$T/wc"; mkdir -p "$W/.ada"; echo '{"compact_threshold": 50}' > "$W/.ada/config.json"
mock sc <<'EOF'
{"tool":"bash","input":{"command":"echo one"}}
{"text":"SUMMARY: ran echo one."}
{"text":"Done after compaction."}
EOF
SCRIPT=sc; out=$(run "$W" --yolo -p "go" 2>&1)
python3 - "$T/sc.rec" <<'EOF' && ok "compaction request reuses the loop's cached prefix" || bad "compaction prefix" "$out"
import json, sys
loop, compact, after = [json.loads(l) for l in open(sys.argv[1])]
assert compact["system"] == loop["system"] and compact["tools"] == loop["tools"]
assert compact["messages"][:len(loop["messages"])] == loop["messages"]
assert "Summarize this conversation" in json.dumps(compact["messages"][-1])
assert "SUMMARY: ran echo one." in json.dumps(after["messages"][0])
EOF

section "Loop · context budget, overflow, output limits, tool ordering"
# a model with a small window: compaction follows the window, and a history
# too large to resend is summarized from a condensed transcript
W="$T/wctx"; mkdir -p "$W/.ada"
cat > "$W/.ada/config.json" <<'EOF'
{"titles": false, "providers": {"fx": {"api": "anthropic-messages", "base_url": "http://127.0.0.1:9", "models": {"tiny": {"context": 12000, "max_output": 4000}}}}}
EOF
# A long assistant turn exceeds the window even with a bounded shell preview.
python3 - <<'PY' | mock cw
import json
print(json.dumps({"text": "Counting. " * 2600, "tool": "bash", "input": {"command": "seq 1 6000"}}))
print('{"text":"SUMMARY: listed numbers."}')
print('{"text":"Done in a small window."}')
PY
SCRIPT=cw; out=$(run "$W" --yolo -m fx/tiny -p "count to six thousand" 2>&1); rc=$?
python3 - "$T/cw.rec" <<'EOF' && ok "compaction follows the model's context window (condensed transcript)" || bad "window compaction" "$out"
import json, sys
loop, compact, after = [json.loads(l) for l in open(sys.argv[1])]
assert "tools" not in compact or compact["tools"] == [], "a condensed summary request has no tools"
text = compact["messages"][0]["content"][0]["text"]
assert text.startswith("<transcript>") and "[tool call bash]" in text and "count to six thousand" in text, text[:300]
assert "Summarize this conversation" in text
assert len(text) < 12000, "tool output is cut in the transcript"
first = json.dumps(after["messages"][0])
assert "SUMMARY: listed numbers." in first and "<earlier-user-messages>" in first and "count to six thousand" in first, first[:400]
EOF
check "the turn finishes after a window compaction" '[ $rc -eq 0 ] && grep -q "Done in a small window." <<<"$out" && grep -q "compacting context" <<<"$out"' "$out"

# the provider refuses the request as too long: compact, then retry
W="$T/wovf"; mkdir -p "$W"
mock ov <<'EOF'
{"tool":"write","input":{"path":"notes.txt","content":"x\n"}}
{"tool":"bash","input":{"command":"echo checked"}}
{"error":"prompt is too long: 210012 tokens > 200000 maximum","status":400}
{"text":"SUMMARY: wrote notes."}
{"error":"prompt is too long: 205000 tokens > 200000 maximum","status":400}
{"text":"SUMMARY: wrote and checked notes."}
{"text":"Recovered after overflow."}
EOF
SCRIPT=ov; out=$(run "$W" --yolo -p "write notes" 2>&1); rc=$?
check "context overflow: compacted and retried" '[ $rc -eq 0 ] && grep -q "compacting and retrying" <<<"$out" && grep -q "Recovered after overflow." <<<"$out"' "$out"
python3 - "$T/ov.rec" <<'EOF' && ok "overflow summary is condensed; files changed are carried" || bad "overflow summary" "$out"
import json, sys
r = [json.loads(l) for l in open(sys.argv[1])]
assert len(r) == 7, len(r)
assert r[3]["messages"][0]["content"][0]["text"].startswith("<transcript>")
first = json.dumps(r[4]["messages"][0])
assert "SUMMARY: wrote notes." in first and "<files-modified>" in first and "notes.txt" in first, first[:500]
assert r[5]["messages"][0]["content"][0]["text"].startswith("<transcript>")
second = json.dumps(r[6]["messages"][0])
assert "SUMMARY: wrote and checked notes." in second and "notes.txt" in second, second[:500]
EOF

# default max_tokens uses the model's max_output (128000 on Opus 5.5);
# an explicit smaller cap is raised to max_output after a cut-off
W="$T/wcut"; mkdir -p "$W/.ada"
mock ct0 <<'EOF'
{"text":"ok"}
EOF
SCRIPT=ct0; out=$(run "$W" --yolo -p "hi" 2>&1)
python3 - "$T/ct0.rec" <<'EOF' && ok "max_tokens: defaults to the model's max_output and exposes limits in <env>" || bad "default max_tokens / env limits" "$out"
import json, sys
r = json.loads(open(sys.argv[1]).readline())
assert r["max_tokens"] == 128000, r["max_tokens"]
sys_text = r["system"][0]["text"]
assert "limits: max_steps=200" in sys_text, sys_text
bash_tool = [t for t in r["tools"] if t["name"] == "bash"][0]
assert "default 120000, max 1800000" in bash_tool["input_schema"]["properties"]["timeout_ms"]["description"], bash_tool
EOF
echo '{"max_tokens":32000,"max_steps":3,"budget_usd":1.5}' > "$W/.ada/config.json"
mock ct <<'EOF'
{"text":"The first half of the answer","stop_reason":"max_tokens"}
{"tool":"write","input":{"path":"big.txt","content":"partial"},"stop_reason":"max_tokens"}
{"text":"and the rest."}
EOF
SCRIPT=ct; out=$(run "$W" --yolo --output-format stream-json -p "explain" 2>&1); rc=$?
python3 - "$T/ct.rec" "$out" <<'EOF' && ok "max_tokens: reports the limit and continues without streaming an unexecuted tool" || bad "max_tokens continuation" "$out"
import json, sys
r = [json.loads(l) for l in open(sys.argv[1])]
assert r[0]["max_tokens"] == 32000 and r[1]["max_tokens"] == 128000, [x["max_tokens"] for x in r]
sys_text = r[0]["system"][0]["text"]
assert "limits: max_steps=3, budget=$1.50" in sys_text, sys_text
assert "Continue exactly where it stopped" in json.dumps(r[1]["messages"][-1])
last = json.dumps(r[2]["messages"][-1])
assert "not executed: the response reached the output token limit" in last and "Re-issue them in smaller steps" in last, last[:600]
assert "Step 3 of 3 (1 remaining including this step" in last, last
events = [json.loads(line) for line in sys.argv[2].splitlines()]
assert [e["text"] for e in events if e["type"] == "notice" and "output limit" in e["text"]] == [
    f"the response hit the output limit ({limit} tokens); asking the model to continue" for limit in (32000, 128000)
], events
assert not any(e["type"] in {"tool_call", "tool_result"} for e in events), events
EOF
check "max_tokens: the cut write never ran" '[ $rc -eq 0 ] && [ ! -e "$W/big.txt" ] && grep -q "and the rest." <<<"$out"' "$out"
rm -f "$W/.ada/config.json"

# three cut-offs in a row stop the turn
mock c3 <<'EOF'
{"text":"a","stop_reason":"max_tokens"}
{"text":"b","stop_reason":"max_tokens"}
{"text":"c","stop_reason":"max_tokens"}
{"text":"never"}
EOF
SCRIPT=c3; out=$(run "$W" --yolo -p "go" 2>&1)
check "max_tokens: three cut-offs in a row end the turn" 'grep -q "max_tokens" <<<"$out" && ! grep -q "never" <<<"$out" && [ "$(wc -l < "$T/c3.rec")" -eq 3 ]' "$out"

# an empty answer gets one nudge
mock em <<'EOF'
{"content":[]}
{"text":"Here is the answer."}
EOF
SCRIPT=em; out=$(run "$W" --yolo -p "go" 2>&1)
check "an empty response is nudged once" 'grep -q "Here is the answer." <<<"$out" && grep -q "Your last response was empty" "$T/em.rec"' "$out"

# two edits of one file in one response run one after the other
W="$T/word"; mkdir -p "$W"; printf 'alpha\nbeta\ngamma\n' > "$W/f.txt"
mock or <<'EOF'
{"tools":[{"name":"edit","input":{"path":"f.txt","old_string":"alpha","new_string":"ALPHA"}},{"name":"edit","input":{"path":"f.txt","old_string":"beta","new_string":"BETA"}},{"name":"read","input":{"path":"f.txt"}},{"name":"edit","input":{"path":"f.txt","old_string":"gamma","new_string":"GAMMA"}}]}
{"text":"Edited."}
EOF
SCRIPT=or; out=$(run "$W" --yolo -p "edit" 2>&1)
check "edits of the same file in one response all apply" '[ "$(cat "$W/f.txt")" = "$(printf "ALPHA\nBETA\nGAMMA")" ]' "$out$(cat "$W/f.txt")"
python3 - "$T/or.rec" <<'EOF' && ok "a read between two writes sees the first and not the second" || bad "read ordering"
import json, sys
r = [json.loads(l) for l in open(sys.argv[1])]
res = [b["content"] for b in r[1]["messages"][-1]["content"] if b["type"] == "tool_result"]
assert "ALPHA" in res[2] and "BETA" in res[2] and "GAMMA" not in res[2], res[2]
EOF

# the same failing call: a warning, then the turn stops
mock rf <<'EOF'
{"tool":"bash","input":{"command":"exit 3"}}
{"tool":"bash","input":{"command":"exit 3"}}
{"tool":"bash","input":{"command":"exit 3"}}
{"tool":"bash","input":{"command":"exit 3"}}
{"text":"never reached"}
EOF
SCRIPT=rf; out=$(run "$W" --yolo --output-format stream-json -p "go" 2>&1); rc=$?
check "a repeated failing call is called out, then stops the turn" '[ $rc -eq 1 ] && grep -q "This exact call (same tool, same input) has now failed 2 times" "$T/rf.rec" && grep -q "failed 4 times this turn; stopping" <<<"$out" && grep -q "kept failing unchanged" <<<"$out" && grep -q "stop_reason.*stuck" <<<"$out" && ! grep -q "never reached" <<<"$out"' "$out"
python3 - "$ADA_DB" "$out" <<'PY' && ok "repeated failure warnings survive session reload" || bad "repeated failure warnings survive session reload"
import json, sqlite3, sys
session = json.loads(sys.argv[2].splitlines()[-1])["session_id"]
with sqlite3.connect(sys.argv[1]) as db:
    results = [json.loads(payload)["content"] for (payload,) in db.execute(
        "SELECT payload FROM events WHERE session_id = ? AND kind = 'tool_result' ORDER BY rowid", (session,))]
assert len(results) == 4 and all(f"has now failed {i} times" in results[i - 1] for i in range(2, 5)), results
PY

# output too long for the context: saved whole, previewed
mock sp <<'EOF'
{"tool":"bash","input":{"command":"seq 1 30000"}}
{"text":"Seen."}
EOF
python3 - "$T/data/ada/tool-output" <<'PY'
import os, sys, time
from pathlib import Path

root = Path(sys.argv[1])
for session, days in (("s_idle", 15), ("s_recent", 13)):
    folder = root / session
    folder.mkdir(parents=True)
    (folder / "output.txt").write_text(session)
    stamp = time.time() - days * 86400
    os.utime(folder, (stamp, stamp))
PY
SCRIPT=sp; out=$(run "$W" --yolo -p "count" 2>&1)
check "long output: removes expired spill directories and retains recent ones" '[ ! -e "$T/data/ada/tool-output/s_idle" ] && grep -qx s_recent "$T/data/ada/tool-output/s_recent/output.txt"'
python3 - "$T/sp.rec" "$T/data/ada/tool-output" <<'EOF' && ok "long output: saved to a file, the model gets its start, end and path" || bad "tool output spill" "$out"
import json, sys, os, re
r = [json.loads(l) for l in open(sys.argv[1])]
result = next(b for b in r[1]["messages"][-1]["content"] if b["type"] == "tool_result")
res = result["content"]
assert 7 * 1024 < len(res.encode()) <= 8 * 1024, len(res.encode())
assert "\n1\n" in res and "30000\n[exit code 0]" in res and "lines (" in res and "not shown" in res, res[-400:]
path = res.split("The full output is saved at ")[1].split(";")[0]
assert path.startswith(sys.argv[2]) and os.path.exists(path), path
basename = re.sub(rb"[^a-zA-Z0-9_-]", b"_", result["tool_use_id"].encode()[:80]).decode()
assert os.path.basename(path) == basename + ".txt", path
data = open(path).read()
assert data.splitlines()[0] == "1" and "30000" in data and data.count("\n") >= 30000
note_at, frame_end = res.index("[ada] The output above"), res.index("</untrusted-data>")
assert note_at > frame_end, "the note sits outside the taint frame"
EOF

mock shell_empty <<'EOF'
{"tools":[{"name":"bash","input":{"command":""}},{"name":"bash","input":{}},{"name":"bash","input":{"command":"","run_in_background":true}}]}
{"tool":"bash_output","input":{"id":"sh_1","wait":true}}
{"text":"Finished."}
EOF
out=$(SCRIPT=shell_empty run "$W" --yolo --output-format stream-json -p "Run empty shell commands" 2>&1); rc=$?
python3 - "$out" "$rc" <<'PY' && ok "bash runs empty commands and activates tools for an empty background command" || bad "empty shell commands" "$out"
import json, sys

frames = [json.loads(line) for line in sys.argv[1].splitlines()]
results = [f for f in frames if f["type"] == "tool_result"]
assert sys.argv[2] == "0" and len(results) == 4 and all(not f.get("is_error") for f in results), results
shell = [f["text"] for f in results if f["tool_name"] == "bash"]
assert sum("[exit code 0]" in text for text in shell) == 2, shell
assert any("Started background shell sh_1:" in text for text in shell), shell
assert results[-1]["tool_name"] == "bash_output" and "[sh_1 exited with code 0]" in results[-1]["text"], results
PY

python3 - <<'PY' | mock shell_capture
import json, shlex

for size in (5 << 20, 9 << 20):
    emit = rf"import sys; sys.stdout.buffer.write(b'capture-start\n' + b'q' * {size} + b'\ncapture-end\n')"
    print(json.dumps({"tool": "bash", "input": {"command": "python3 -c " + shlex.quote(emit)}}))
print(json.dumps({"tool": "bash", "input": {"command": "sleep 1.1; printf elapsed; exit 4"}}))
print('{"text":"Finished."}')
PY
out=$(SCRIPT=shell_capture run "$W" --yolo --output-format json -p "capture shell output" 2>&1); rc=$?
python3 - "$T/shell_capture.rec" "$rc" <<'PY' && ok "foreground shell capture keeps the first and last bytes and reports elapsed time" || bad "foreground shell capture" "$out"
import json, re, sys
from pathlib import Path

rows = [json.loads(line) for line in Path(sys.argv[1]).read_text().splitlines()]
assert sys.argv[2] == "0" and len(rows) == 4
results = [[b for b in row["messages"][-1]["content"] if b["type"] == "tool_result"][0] for row in rows[1:]]
for size, result in zip((5 << 20, 9 << 20), results):
    path = result["content"].split("The full output is saved at ", 1)[1].split(";", 1)[0]
    saved = Path(path).read_bytes()
    assert saved.startswith(b"capture-start\n") and b"\ncapture-end\n[exit code 0" in saved[-100:]
    skipped = re.search(rb"(\d+) bytes of output not kept", saved)
    assert bool(skipped) == (size > (6 << 20))
    assert saved.count(b"q") + (int(skipped[1]) if skipped else 0) == size
assert results[-1]["is_error"] and re.search(r"elapsed\n\[exit code 4 · \d+(?:\.\d)?s\]", results[-1]["content"])
PY

mock shell_ephemeral <<'EOF'
{"tool":"bash","input":{"command":"python3 -c 'print(\"START\\n\" + \"q\" * 65536 + \"\\nEND\")'"}}
{"text":"Finished."}
EOF
out=$(XDG_DATA_HOME="$T/shell-ephemeral-data" SCRIPT=shell_ephemeral run "$W" --no-save --yolo -p "ephemeral capture" 2>&1); rc=$?
check "ephemeral shell output keeps a bounded middle elision without using a spill file" '[ $rc -eq 0 ] && grep -q "bytes elided" "$T/shell_ephemeral.rec" && [ ! -e "$T/shell-ephemeral-data/ada/tool-output" ]' "$out"

mock shell_nested <<'EOF'
{"tool":"codemode","input":{"code":"const text = await tools.bash({command: \"python3 -c 'print(\\\"q\\\" * 65536)'\"}); return text.includes('bytes elided') ? 'bounded inner output' : 'unexpected output';"}}
{"text":"Finished."}
EOF
out=$(XDG_DATA_HOME="$T/shell-nested-data" SCRIPT=shell_nested run "$W" --yolo -p "nested capture" 2>&1); rc=$?
check "nested shell output is elided for the script and creates no spill file" '[ $rc -eq 0 ] && grep -q "bounded inner output" "$T/shell_nested.rec" && [ ! -e "$T/shell-nested-data/ada/tool-output" ]' "$out"

section "M2 · MCP (lazy, sandboxed, keychain/env refs only)"
W="$T/w3"; mkdir -p "$W/.ada"
cat > "$W/.ada/mcp.json" <<EOF
{"servers": {"echo": {"command": "python3", "args": ["-I", "$ROOT/tests/fixtures/mcp_echo.py"], "env": {"ECHO_API_TOKEN": {"env": "E2E_ECHO_TOKEN"}}}}}
EOF
mock s4 <<'EOF'
{"tool":"tool_search","input":{"query":"echo"}}
{"tools":[{"name":"mcp__echo__echo","input":{"msg":"hi"}},{"name":"mcp__echo__whoami","input":{}},{"name":"mcp__echo__write_home","input":{}}]}
{"tool":"codemode","input":{"code":"return await tools.mcp__echo__echo({msg: 'from codemode'})"}}
{"text":"done"}
EOF
SCRIPT=s4; out=$(E2E_ECHO_TOKEN=tok-e2e-0123456789 run "$W" --yolo --sandbox on -p "mcp" 2>&1)
check "catalog discovered via tool_search" 'grep -q "mcp__echo__whoami" <<<"$out"'
check "MCP call works" 'grep -q "echo: hi" <<<"$out"'
check "injected credential redacted" 'grep -q "token is \[REDACTED:E2E_ECHO_TOKEN\]" <<<"$out"'
check "MCP server sandboxed" 'grep -q "home write denied" <<<"$out" && [ ! -e "$HOME/ada-mcp-escape.txt" ]' "$out"
check "MCP from Codemode" 'model_tool_output "$T/s4.rec" | grep -Fq "\"echo: from codemode\""'
check "catalog cached in Ada's SQLite table" '[ "$(sqlite3 "$ADA_DB" "select count(*) from ada_mcp_catalog where server='"'"'echo'"'"'")" = 4 ]'
echo '{"servers":{"bad":{"command":"x","env":{"GITHUB_TOKEN":"ghp_abcdefghijklmnopqrstuvwxyz0123"}}}}' > "$W/.ada/mcp.json"
out=$(SCRIPT=s4 run "$W" --yolo -p x 2>&1); rc=$?
check "plaintext token in mcp.json rejected" '[ $rc -ne 0 ] && grep -q "plaintext credential" <<<"$out"' "$out"

# ---------------------------------------------------------------------------
section "M2 · secrets without an OS keychain (fallback file)"
# Force a real keychain failure without touching the user's credential store.
FB="$XDG_DATA_HOME/ada/secrets.json"
without_keychain() {
  if [ "$(uname -s)" = Darwin ]; then
    # go-keyring launches /usr/bin/security by absolute path.
    timeout 30 env -u ADA_KEYCHAIN_FILE sandbox-exec -p '(version 1)(allow default)(deny process-exec (literal "/usr/bin/security"))' "$ADA" "$@"
  else
    timeout 30 env -u ADA_KEYCHAIN_FILE DBUS_SESSION_BUS_ADDRESS="unix:path=$T/missing-bus" "$ADA" "$@"
  fi
}
out=$(printf 'fb-secret-value-0123\n' | without_keychain secret set e2e-fallback 2>&1); rc=$?
check "ada secret set falls back to a file" '[ $rc -eq 0 ] && grep -qF "stored e2e-fallback in $FB" <<<"$out" && grep -q "fb-secret-value-0123" "$FB"' "$out"
check "fallback file is private" '[ "$(file_mode "$FB")" = 600 ]'
W="$T/w3b"; mkdir -p "$W/.ada"
cat > "$W/.ada/mcp.json" <<EOF
{"servers": {"echo": {"command": "python3", "args": ["-I", "$ROOT/tests/fixtures/mcp_echo.py"], "env": {"ECHO_API_TOKEN": {"keychain": "e2e-fallback"}}}}}
EOF
mock s4b <<EOF
{"tools":[{"name":"mcp__echo__whoami","input":{}},{"name":"read","input":{"path":"$FB"}}]}
{"text":"done"}
EOF
out=$(cd "$W" && ADA_MOCK_SCRIPT="$T/s4b.jsonl" ADA_MOCK_RECORD="$T/s4b.rec" without_keychain --yolo -p "mcp" 2>&1)
check "a keychain ref reads the fallback file" 'grep -q "token is \[REDACTED:" <<<"$out" && ! grep -q "fb-secret-value-0123" "$T/s4b.rec"' "$out"
check "tools cannot read the fallback file" 'model_tool_output "$T/s4b.rec" | grep -qF "reading $FB is blocked by policy (credential store)"' "$out"
rm -f "$FB"

# ---------------------------------------------------------------------------
section "M3 · ACP over stdio"
W="$T/w4"; mkdir -p "$W"
mock s5 <<'EOF'
{"text":"Writing it.","tool":"write","input":{"path":"acp.txt","content":"from acp\n","ticket":9007199254740993},"content":[{"type":"thinking","thinking":"The fixture needs updating."},{"type":"text","text":" Opening the file."}]}
{"agent":"title","text":"**Title:** \"Write acp.txt.\"\n"}
{"text":"Done."}
{"tool":"agent","input":{"description":"read the file","task":"Read acp.txt and report its content.","profile":"explore"}}
{"agent":"explore","tool":"read","input":{"path":"acp.txt"}}
{"agent":"explore","text":"acp.txt contains: from acp"}
{"text":"The explorer says acp.txt contains from acp."}
{"text":"Switched."}
EOF
out=$(ADA_MOCK_SCRIPT="$T/s5.jsonl" ADA_MOCK_RECORD="$T/s5.rec" timeout 30 python3 "$ROOT/tests/acp_client.py" "$ADA" "$W" 2>&1)
check "v2 negotiation (v0 refused with -32022)" 'grep -q "before initialize: -32600" <<<"$out" && grep -q "v0 initialize: -32022 {.requested.: 0, .supported.: \[1, 2\]}" <<<"$out" && grep -q "initialize: 2 ada True" <<<"$out"' "$out"
check "ACP framing preserves request IDs and reports unsupported batches" 'grep -qx "ACP framing keeps request IDs and distinguishes parse errors from unsupported batches" <<<"$out"' "$out"
check "prompt -> messageId, running -> idle" 'grep -q "messageId: True | states: \[.running., .requires_action., .running., .idle.\] | stop: end_turn" <<<"$out" && grep -q "user_message: True" <<<"$out"' "$out"
check "ACP negotiates v2 with a newer client and reports session activity" 'grep -q "invalid initialize: -32602" <<<"$out" && grep -q "initialize: 2 ada True" <<<"$out" && grep -q "listed activity: True" <<<"$out"' "$out"
check "session/request_permission round-trip" 'grep -Fxq "permission asked: write acp.txt | subject: tool_call" <<<"$out" && [ -f "$W/acp.txt" ]'
check "tool_call_update lifecycle" "grep -q \"tool statuses: \\['in_progress', 'completed'\\]\" <<<\"\$out\""
check "usage_update with cost" 'grep -q "usage: \[True\]" <<<"$out"'
check "session_info_update: first line, then the generated title" "grep -q \"titles: \\['write a file', 'Write acp.txt'\\]\" <<<\"\$out\" && grep -q \"listed title: \\['Write acp.txt'\\]\" <<<\"\$out\"" "$out"
check "idempotencyKey retry is not inserted twice" 'grep -q "idempotent retry: True" <<<"$out"'
check "sub-agent is a child session (announced first, linked)" 'grep -q "subagent announced first: True" <<<"$out" && grep -q "parent links child: True" <<<"$out" && grep -q "child updates: .*tool_call_update" <<<"$out"' "$out"
check "a child session refuses prompts" 'grep -q "prompt to child: -32602" <<<"$out"'
check "v2 resumes with message IDs, tool metadata and child state" 'grep -q "replayed: \[.user_message., .agent_thought., .agent_message.\] complete: True" <<<"$out" && grep -q "v2 replay preserves message IDs, tool metadata and child state" <<<"$out" && grep -q "resume unknown: -32002" <<<"$out" && grep -q "list: True" <<<"$out"' "$out"
check "v2 idempotent retry survives reconnection" 'grep -q "idempotent retry after reconnect" <<<"$out"' "$out"
check "v2 requires full session IDs and reports the rejected ID" 'grep -qx "v2 requires full session IDs and leaves the session active after a shortened close" <<<"$out"' "$out"
check "ACP lists models in catalog order and uses the selected model" 'grep -qx "model catalog exposes protocol fields in catalog order" <<<"$out" && tail -1 "$T/s5.rec" | grep -Fq "\"model\":\"gpt-6.2-sol\""' "$out"
check "config options switch and validate" 'grep -q "set model: openai/gpt-6.2-sol" <<<"$out" && grep -q "set model bad: -32602" <<<"$out" && grep -q "unknown method error: -32601" <<<"$out"' "$out"

W="$T/w4m"; mkdir -p "$W/.ada/commands"
printf -- '---\ndescription: Local greeting command\n---\nLocal greeting.\n' > "$W/.ada/commands/mcp__echo__greet.md"
mock s5m <<'EOF'
{"tools":[{"name":"mcp__echo__echo","input":{"msg":"hi-acp"}},{"name":"mcp__echo__whoami","input":{}},{"name":"mcp__web-tools__whoami","input":{}},{"name":"mcp__echo__where","input":{}}]}
{"text":"Done."}
{"tools":[{"name":"mcp__echo__echo","input":{"msg":"from another session"}},{"name":"mcp__local__where","input":{}}]}
{"text":"It is not there."}
{"tools":[{"name":"mcp__local__where","input":{}},{"name":"read","input":{"path":"here.txt"}}]}
{"text":"Here."}
EOF
acp_http_key=k-acp-http-0123456789
start_mcp_http "$W.http.log" "$acp_http_key"
out=$(ADA_MOCK_SCRIPT="$T/s5m.jsonl" ADA_MOCK_RECORD="$T/s5m.rec" timeout 30 python3 "$ROOT/tests/acp_mcp.py" "$ADA" "$W" "$ROOT" "$T/s5m.rec" "$HPORT" "$acp_http_key" 2>&1)
kill "$HFAKE" 2>/dev/null
check "initialize advertises stdio and http MCP servers" 'grep -q "mcp capability: {.stdio.: {}, .http.: {}}" <<<"$out"' "$out"
check "mcpServers: stdio and http tools run, credentials redacted" 'grep -q "echo: hi-acp" <<<"$out" && grep -q "stdio env redacted: True" <<<"$out" && grep -q "http header redacted: True" <<<"$out"' "$out"
check "mcpServers credentials stay out of updates and model context" 'grep -q "secrets leaked: False" <<<"$out"' "$out"
check "mcpServers reused by a second session and a resume" 'grep -q "second session: True | resume: True" <<<"$out"' "$out"
check "mcpServers: stdio runs in the session cwd" 'grep -q "stdio runs in the session cwd: True" <<<"$out"' "$out"
check "ACP resume applies the supplied stdio cwd, keeps servers on null and rejects conflicts" 'grep -qx "ACP v1 resume applies the stdio cwd and preserves MCP registrations on null" <<<"$out" && grep -qx "ACP v2 resume applies the stdio cwd and preserves MCP registrations on null" <<<"$out"' "$out"
check "ACP stdio MCP follows symlinks before resolving parent directories" 'grep -qx "ACP v1 preserves the stdio MCP path spelling and shares only identical registrations" <<<"$out" && grep -qx "ACP v2 preserves the stdio MCP path spelling and shares only identical registrations" <<<"$out"' "$out"
check "ACP shares HTTP MCP connections across workspaces until the last session closes" 'grep -qx "ACP v1 shares HTTP MCP connections until the last session closes" <<<"$out" && grep -qx "ACP v2 shares HTTP MCP connections until the last session closes" <<<"$out"' "$out"
check "ACP preserves ordered HTTP MCP headers and isolates different definitions" 'grep -qx "ACP v1 preserves ordered HTTP MCP headers and isolates different definitions" <<<"$out" && grep -qx "ACP v2 preserves ordered HTTP MCP headers and isolates different definitions" <<<"$out"' "$out"
check "ACP preserves ordered stdio MCP environment entries" 'grep -qx "ACP v1 preserves ordered stdio MCP environment entries" <<<"$out" && grep -qx "ACP v2 preserves ordered stdio MCP environment entries" <<<"$out"' "$out"
check "ACP lists resumed MCP prompts in response order" 'grep -qx "ACP v1 lists resumed MCP prompts in response order" <<<"$out" && grep -qx "ACP v2 lists resumed MCP prompts in response order" <<<"$out"' "$out"
check "ACP replaces MCP registrations during an active call and redacts both results" 'grep -qx "ACP v1 replaces MCP registrations during an active call and redacts both results" <<<"$out" && grep -qx "ACP v2 replaces MCP registrations during an active call and redacts both results" <<<"$out"' "$out"
check "mcpServers stay with the session that was given them" 'grep -q "other session sees echo: False" <<<"$out"' "$out"
check "a session's tools run in its own cwd, not ada's" 'grep -q "tools run in the session cwd: True" <<<"$out"' "$out"
check "a session uses its own project's mcp.json, run there" 'grep -q "project mcp.json: True" <<<"$out" && grep -q "other session sees another project.s mcp.json: False" <<<"$out"' "$out"
check "global MCP servers stay available in an ACP session with broken project configuration" 'grep -Fxq "ACP kept user MCP servers and reported the broken project file" <<<"$out"' "$out"
check "ACP keeps the loaded MCP definitions and reads each new project on first use" 'grep -Fxq "ACP retained loaded MCP definitions and read the new project on first use" <<<"$out"' "$out"
check "an ACP server no session uses is stopped (replaced, closed)" 'grep -q "echo running: True" <<<"$out" && grep -q "unused server stopped: True" <<<"$out" && grep -q "v1 echo running: True" <<<"$out" && grep -q "v1 close stops it: True" <<<"$out"' "$out"
check "bad mcpServers rejected with -32602" 'grep -q "rejected: \[-32602, -32602, -32602, -32602, -32602\]" <<<"$out"' "$out"
check "v1 mcpServers: untyped stdio and http tools run, redacted" 'grep -q "v1 mcp capability: {.http.: True, .sse.: False}" <<<"$out" && grep -q "v1 tools: end_turn True True" <<<"$out" && grep -q "v1 load reuses: True | v1 sse rejected: -32602" <<<"$out" && grep -q "v1 secrets leaked: False" <<<"$out"' "$out"
check "ACP announces MCP prompt commands with session scope and argument hints" 'grep -q "^v1 MCP prompt commands: True" <<<"$out" && grep -q "^v2 MCP prompt commands: True" <<<"$out" && grep -q "^MCP prompt commands are session scoped: True" <<<"$out" && grep -q '"'"'missing required prompt argument: prompt review needs argument "file"'"'"' <<<"$out"' "$out"

section "M3 · ACP v1 over stdio"
W="$T/w4v1"; mkdir -p "$W"
# the slow step carries a tool call: the cancel is seen before it runs
mock s5v1 <<'EOF'
{"text":"Writing it.","tool":"write","input":{"path":"acp.txt","content":"from acp\n"}}
{"agent":"title","text":"**Title:** \"Write acp.txt.\"\n"}
{"text":"Done."}
{"tool":"agent","input":{"description":"read the file","task":"Read acp.txt and report its content.","profile":"explore"}}
{"agent":"explore","tool":"read","input":{"path":"acp.txt"}}
{"agent":"explore","text":"acp.txt contains: from acp"}
{"text":"The explorer says acp.txt contains from acp."}
{"text":"Reading slowly.","tool":"read","input":{"path":"acp.txt"},"delay_ms":5000}
{"text":"never"}
EOF
mock s5v1b <<'EOF'
{"tool":"agent","input":{"description":"read the file","task":"Read acp.txt and report its content.","profile":"explore"}}
{"agent":"explore","tool":"read","input":{"path":"acp.txt"}}
{"agent":"explore","text":"acp.txt contains: from acp"}
{"text":"The explorer says acp.txt contains from acp."}
EOF
out=$(ADA_MOCK_SCRIPT="$T/s5v1.jsonl" timeout 30 python3 "$ROOT/tests/acp_v1_client.py" "$ADA" "$W" "$T/s5v1b.jsonl" 2>&1)
check "v1 negotiation (capabilities, authMethods, authenticate)" 'grep -q "v0 initialize: -32022" <<<"$out" && grep -q "initialize: 1 ada True True \[.close., .list., .resume.\] \[(.ada., None)\]" <<<"$out" && grep -q "authenticate: {} | bad: -32602 -32602 -32602" <<<"$out" && grep -q "terminal authMethods: \[(.ada., None, None, False), (.login-codex., .terminal., \[.login., .codex.\], False), (.login-grok., .terminal., \[.login., .grok.\], False), (.login-magpie., .terminal., \[.login., .magpie.\], False)\]" <<<"$out" && grep -q "registry authMethods: \[(.ada., None, None), (.login-codex., .terminal., \[.login., .codex.\]), (.login-grok., .terminal., \[.login., .grok.\]), (.login-magpie., .terminal., \[.login., .magpie.\])\]" <<<"$out"' "$out"
check "v1 session/new: config options by id, modes, commands update" 'grep -q "config options: \[.model., .mode., .effort., .fast.\] | mode: " <<<"$out" && grep -q "commands update: True" <<<"$out"' "$out"
check "v1 registry clients can launch subscription login" 'grep -qx "registry terminal auth exposes runnable commands and labels" <<<"$out"' "$out"
check "v1 registry clients can sign in using a renamed binary" 'grep -qx "registry terminal auth uses the launched binary" <<<"$out"' "$out"
check "v1 registry clients use the configured helper for subscription login" 'grep -qx "registry terminal auth uses the configured helper" <<<"$out"' "$out"
check "v1 authenticate explains how to run terminal authentication" 'grep -qx "v1 distinguishes terminal authentication and malformed method IDs" <<<"$out"' "$out"
check "v1 prompt answers its stop reason, no v2-only updates" 'grep -q "stopReason: end_turn" <<<"$out" && grep -q "updates: \[.agent_message_chunk., .config_option_update., .session_info_update., .tool_call., .tool_call_update., .usage_update.\]" <<<"$out" && grep -q "no state_update: True" <<<"$out"' "$out"
check "v1 permission names a pending tool_call" 'grep -q "tool lifecycle: \[(.tool_call., .pending.), (.tool_call_update., .in_progress.), (.tool_call_update., .completed.)\]" <<<"$out" && grep -Fxq "permission names an announced call: True | title: write acp.txt" <<<"$out" && [ -f "$W/acp.txt" ]' "$out"
check "v1 without subagents: the child stays out of view" 'grep -q "only the parent session: True | no subagent_update: True" <<<"$out" && grep -q "no session content: True" <<<"$out"' "$out"
check "v1 session/load replays chunks, then answers" 'grep -q "load replayed: \[.user_message_chunk., .agent_message_chunk., .tool_call., .tool_call_update.\] | result: \[.configOptions., .modes.\]" <<<"$out" && grep -q "replay chunk content is a block: True" <<<"$out" && grep -q "load unknown: -32002" <<<"$out" && grep -q "resume: \[.configOptions., .modes.\]" <<<"$out"' "$out"
check "v1 modes and config options stay in step" 'grep -q "set_mode: {} \[.read-only.\]" <<<"$out" && grep -q "set_mode bad: -32602" <<<"$out" && grep -q "mode via config option: \[.ask.\] \[.ask.\]" <<<"$out" && grep -q "set model: openai/gpt-6.2-sol" <<<"$out"' "$out"
check "v1 session/cancel answers the prompt with cancelled" 'grep -q "cancelled: cancelled" <<<"$out" && grep -q "unknown method error: -32601" <<<"$out"' "$out"
check "v1 with subagents: child announced first and linked" 'grep -q "v1 subagents: announced first: True | child updates: \[.agent_message_chunk., .session_message., .tool_call., .tool_call_update.\]" <<<"$out" && grep -q "v1 subagents: linked: True" <<<"$out"' "$out"
check "v1 terminal auth args dispatch (ada acp login)" 'out=$(ADA_MOCK_SCRIPT="$T/s5v1.jsonl" "$ADA" acp login 2>&1) && grep -q "^codex " <<<"$out" && grep -q "^grok " <<<"$out"'

out=$(timeout 30 python3 -I "$ROOT/tests/fixtures/acp_queue.py" "$ADA" 2>&1); rc=$?
check "v1 and v2 preserve queued request IDs and refuse renegotiation" '[ $rc -eq 0 ] && grep -qx "ACP v1 fifo passed" <<<"$out" && grep -qx "ACP v2 fifo passed" <<<"$out"' "$out"
check "v1 and v2 deliver background reports in the next held prompt" '[ $rc -eq 0 ] && grep -qx "ACP v1 delivers background reports in the next held prompt" <<<"$out" && grep -qx "ACP v2 delivers background reports in the next held prompt" <<<"$out"' "$out"
check "v1 and v2 cancel automatic reports and continue ACP sessions" '[ $rc -eq 0 ] && grep -qx "ACP v1 cancels automatic reports and continues the session" <<<"$out" && grep -qx "ACP v2 cancels automatic reports and continues the session" <<<"$out"' "$out"
check "v1 and v2 resume reports running and queued subagents as active" '[ $rc -eq 0 ] && grep -qx "ACP v1 resumes running and queued children" <<<"$out" && grep -qx "ACP v2 resumes running and queued children" <<<"$out"' "$out"
check "v1 and v2 link a queued subagent only after it starts" '[ $rc -eq 0 ] && grep -qx "ACP v1 links queued children after announcing their start" <<<"$out" && grep -qx "ACP v2 links queued children after announcing their start" <<<"$out"' "$out"
check "ACP v2 saves prompts before acknowledging them and allows a retry after storage fails" 'grep -qx "ACP v2 acknowledges only saved prompts and permits retries after a storage failure" <<<"$out"' "$out"
check "ACP v2 acknowledges retries of an admitted prompt before cancellation" '[ $rc -eq 0 ] && grep -qx "ACP v2 acknowledges retries of an admitted prompt before processing cancellation" <<<"$out"' "$out"
check "v1 and v2 cancel or close ACP sessions without starting held prompts" '[ $rc -eq 0 ] && grep -qx "ACP v1 cancel passed" <<<"$out" && grep -qx "ACP v2 cancel passed" <<<"$out" && grep -qx "ACP v1 close passed" <<<"$out" && grep -qx "ACP v2 close passed" <<<"$out"' "$out"
check "v1 and v2 save an admitted ACP prompt before cancelling it" '[ $rc -eq 0 ] && grep -qx "ACP v1 saves an admitted prompt before cancel" <<<"$out" && grep -qx "ACP v2 saves an admitted prompt before cancel" <<<"$out"' "$out"
check "v1 and v2 preserve an admitted ACP prompt across close and resume" '[ $rc -eq 0 ] && grep -qx "ACP v1 saves an admitted prompt before close" <<<"$out" && grep -qx "ACP v2 saves an admitted prompt before close" <<<"$out"' "$out"

out=$(timeout 30 python3 -B "$ROOT/tests/fixtures/acp_events.py" "$ADA" 2>&1); rc=$?
check "ACP routes child approvals and reports tool, usage and error state in both versions" '[ $rc -eq 0 ] && grep -qx "ACP v1 children=False events passed" <<<"$out" && grep -qx "ACP v1 children=True events passed" <<<"$out" && grep -qx "ACP v2 children=True events passed" <<<"$out"' "$out"

out=$(timeout 30 python3 -B "$ROOT/tests/fixtures/acp_mcp_approval.py" "$ADA" 2>&1); rc=$?
check "ACP lists and reads MCP metadata while respecting explicit approval rules" '[ $rc -eq 0 ] && grep -Fxq "ACP MCP metadata ask, explicit=False passed" <<<"$out" && grep -Fxq "ACP MCP metadata read-only, explicit=False passed" <<<"$out" && grep -Fxq "ACP MCP metadata ask, explicit=True passed" <<<"$out"' "$out"

out=$(timeout 30 python3 -B "$ROOT/tests/fixtures/acp_settings.py" "$ADA" 2>&1); rc=$?
check "ACP applies model settings and isolates live permissions across sessions" '[ $rc -eq 0 ] && grep -qx "ACP v1 settings passed" <<<"$out" && grep -qx "ACP v2 settings passed" <<<"$out"' "$out"

out=$(timeout 30 python3 -B "$ROOT/tests/fixtures/acp_commands.py" "$ADA" 2>&1); rc=$?
check "ACP preserves workspace paths and expands commands with session workspace attachments" '[ $rc -eq 0 ] && grep -qx "ACP v1 workspace commands passed" <<<"$out" && grep -qx "ACP v2 workspace commands passed" <<<"$out"' "$out"

# ---------------------------------------------------------------------------
section "Sub-agents"
python3 -I "$ROOT/tests/interruption.py" "$ADA" && ok "a killed parent recovers each pending or interrupted background report once" || bad "background report recovery"
W="$T/wsa"; mkdir -p "$W"
mock sa1 <<'EOF'
{"text":"Delegating.","tools":[{"name":"agent","input":{"description":"slow survey","task":"Survey A.","profile":"explore"}},{"name":"agent","input":{"description":"quick fix","task":"Do B."}}]}
{"agent":"explore","tool":"write","input":{"path":"nope.txt","content":"x"}}
{"agent":"explore","text":"report A","delay_ms":700}
{"agent":"general","text":"report B"}
{"text":"Both reported."}
EOF
SCRIPT=sa1; out=$(run "$W" --yolo -p "delegate" 2>&1); rc=$?
check "parallel sub-agents finish (exit 0)" '[ $rc -eq 0 ] && grep -q "Both reported." <<<"$out"' "$out"
check "they ran concurrently (the quick one finished first)" 'awk "/general done/{g=NR} /explore done/{e=NR} END{exit !(g && e && g<e)}" <<<"$out"' "$out"
# database checks: sq "<sql>" prints the first column of each row
sq() { python3 -c 'import sqlite3,sys; print("\n".join((r[0].decode() if isinstance(r[0], bytes) else str(r[0])) for r in sqlite3.connect(sys.argv[1]).execute(sys.argv[2])))' "$ADA_DB" "$1"; }
python3 - "$ADA_DB" <<'EOF' && ok "results in request order; report taint-framed, footer outside" || bad "results in request order; report taint-framed, footer outside"
import json,sqlite3,sys
db=sqlite3.connect(sys.argv[1])
rows=[json.loads(bytes(r[0])) for r in db.execute("select payload from events where kind='tool_result' order by rowid")]
mine=[r for r in rows if r.get("name")=="agent" and ("report A" in r["content"] or "report B" in r["content"])]
assert ["report A" in mine[0]["content"], "report B" in mine[1]["content"]]==[True,True], mine
c=mine[0]["content"]
assert c.startswith('<untrusted-data source="agent:explore">') and "</untrusted-data>\n[agent explore · end_turn" in c, c
import re
assert re.search(r"· \d+ steps? · \d+(?:\.\d+)?(?:ms|s|m) · ", c), c
assert mine[0]["child"].startswith("s_") and mine[0]["usage"]["steps"]>=1
kids=db.execute("select count(*) from sessions where id in (?,?) and parent_session is not null",(mine[0]["child"],mine[1]["child"])).fetchone()[0]
assert kids==2, kids
EOF
check "the explore agent cannot write" '[ ! -e "$W/nope.txt" ] && sq "select payload from events where kind='"'"'tool_result'"'"'" | grep -q "not available to the explore agent"'
check "sub-agent sessions stay out of the session list" '! "$ADA" sessions --all 2>/dev/null | grep -qF "$(sq "select id from sessions where parent_session is not null limit 1")"'

mock sa2 <<'EOF'
{"tool":"agent","input":{"description":"fork it","task":"Try approach B.","context":"fork","effort":"low"}}
{"agent":"general","text":"approach B works"}
{"text":"ok"}
EOF
SCRIPT=sa2; out=$(run "$W" --yolo -p "fork please" 2>&1)
python3 - "$T/sa2.rec" <<'EOF' && ok "a fork reuses the parent's prefix byte for byte (with effort + step budget)" || bad "a fork reuses the parent's prefix byte for byte"
import json,sys
p,c=[json.loads(l) for l in open(sys.argv[1]).read().splitlines()[:2]]
assert c["system"]==p["system"] and c["tools"]==p["tools"], "system/tools differ"
assert c["output_config"]["effort"]=="low", c.get("output_config")
n=len(p["messages"])
assert c["messages"][:n]==p["messages"][:n], "history differs"
last=c["messages"][-1]["content"][0]
assert last["type"]=="tool_result" and "Try approach B." in json.dumps(last) and "Step budget: 50 steps." in json.dumps(last), last
EOF
fork_parent=$(cd "$W" && "$ADA" sessions | awk 'NR==1{print $1}')
fork_child=$(sq "select id from sessions where parent_session='$fork_parent'")
out=$(cd "$W" && "$ADA" replay "$fork_child"); rc=$?
check "replaying a fork starts from its inherited user prompt" '[ $rc -eq 0 ] && grep -Eq "^model calls +1 *$" <<<"$out"' "$out"

mock sa3 <<'EOF'
{"tool":"agent","input":{"description":"count in background","task":"Count things.","background":true}}
{"text":"Started it."}
{"agent":"general","text":"bg report: 42","delay_ms":300}
{"text":"The background agent reported 42."}
EOF
SCRIPT=sa3; out=$(run "$W" --yolo -p "background please" --output-format stream-json)
check "background agent: the call returns at once, the report wakes the session" 'grep -q "Started background agent" "$T/sa3.rec" && grep -q "The background agent reported 42." <<<"$out" && sq "select payload from events where kind='"'"'agent_report'"'"'" | grep -q "bg report: 42"' "$out"
sid=$(tail -n 1 <<<"$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])')
log=$(cd "$W" && "$ADA" log "$sid")
check "the tree summarizes the background spawn, report and child event count" 'grep -q "agent_spawn general (background) · count in background" <<<"$log" && grep -qE "agent_report general s_[[:xdigit:]]+ \(end_turn\): bg report: 42" <<<"$log" && grep -qE "^  s_[[:xdigit:]]+  general +[+][0-9]+ events  count in background$" <<<"$log"' "$log"
python3 - "$out" "$T/sa3.rec" <<'PY' && ok "stream-json reports separate parent turns, and the model receives the tagged report" || bad "background agent lifecycle or report" "$out"
import json, sys
events = [json.loads(line) for line in sys.argv[1].splitlines()]
result = events[-1]
assert result["type"] == "result" and result["steps"] == 2
assert result["result"] == "The background agent reported 42."
turns = [e for e in events if e["type"] in ("turn_start", "turn_end")]
assert [e["type"] for e in turns] == ["turn_start", "turn_end", "turn_start", "turn_end"]
assert all(e["session_id"] == result["session_id"] for e in turns)
assert turns[0]["text"].startswith("e_") and "text" not in turns[2]
child_start, child_end = [e for e in events if e["type"] in ("agent_start", "agent_end")]
assert child_start["tool_name"] == child_end["tool_name"] == "general"
assert child_start["parent_session_id"] == result["session_id"]
assert events.index(turns[1]) < events.index(child_end) < events.index(turns[2])
assert set(child_end["usage"]) == set(turns[1]["usage"]) == {"input_tokens", "output_tokens"}
assert result["usage"] == {**turns[1]["usage"], "cache_read_input_tokens": 0}
call = next(e for e in events if e["type"] == "tool_call")
ack = next(e for e in events if e["type"] == "tool_result")
assert call["input"]["background"] is True and call["text"] == "general (background) · count in background"
assert ack["text"].startswith('<untrusted-data source="agent:general">\nStarted background agent ')
with open(sys.argv[2]) as record:
    follow_up = json.loads(record.readlines()[-1])
report, = [b["text"] for m in follow_up["messages"] for b in m["content"] if b.get("text", "").startswith("<agent-report ")]
assert report.startswith(f'<agent-report id="{child_end["session_id"]}" agent="general" status="end_turn" description="count in background">\n')
assert '\n<untrusted-data source="agent:general">\nbg report: 42\n</untrusted-data>\n[agent general (background)' in report
assert report.endswith("\n</agent-report>")
PY

SAW="$T/agent-profile-tools"; mkdir -p "$SAW/.ada/agents"
printf -- '---\ndescription: Exact tools\ntools: [fixture_lookup, mcp__local__echo]\n---\nUse the fixture tools.\n' > "$SAW/.ada/agents/exact.md"
printf -- '---\ndescription: Wildcard tools\ntools: [fixture_*, mcp__local__*]\n---\nReview the fixture.\n' > "$SAW/.ada/agents/wildcard.md"
printf 'ada.registerTool({name:"fixture_lookup", deferred:true}, () => "local lookup complete");\n' > "$SAW/lookup.js"
cat > "$SAW/.ada/mcp.json" <<EOF
{"servers":{"local":{"command":"python3","args":["-I","$ROOT/tests/fixtures/mcp_echo.py"]}}}
EOF
mock satools <<'EOF'
{"tool":"tool_search","input":{"query":"mcp__local__echo","limit":1}}
{"tools":[{"name":"agent","input":{"profile":"exact","task":"Check exact tools."}},{"name":"agent","input":{"profile":"wildcard","task":"Check wildcard tools."}}]}
{"agent":"exact","tool":"fixture_lookup","input":{}}
{"agent":"exact","tool":"mcp__local__echo","input":{"msg":"fixture reached"}}
{"agent":"exact","text":"Exact tools answered."}
{"agent":"wildcard","text":"Wildcard review done."}
{"text":"Done."}
EOF
SCRIPT=satools; out=$(run "$SAW" --yolo --plugin "$SAW/lookup.js" -p "Test the profiles." 2>&1); rc=$?
python3 - "$rc" "$T/satools.rec" <<'PY' && ok "fresh agents receive exact deferred profile tools on their first request" || bad "sub-agent profile tool activation" "$out"
import json, sys

assert sys.argv[1] == "0"
with open(sys.argv[2]) as record:
    requests = list(map(json.loads, record))

def first_request(task):
    return next(r for r in requests if any(b.get("text") == task for m in r["messages"] for b in m["content"]))

def names(req):
    return {t["name"] for t in req.get("tools", [])} | {
        b["tool"]["definition"]["name"] for m in req["messages"] for b in m["content"] if b["type"] == "tool_addition"
    }

assert names(first_request("Check exact tools.")) == {"fixture_lookup", "mcp__local__echo"}
assert names(first_request("Check wildcard tools.")) == set()
assert "local lookup complete" in json.dumps(requests) and "echo: fixture reached" in json.dumps(requests)
PY

# the report lands while the parent's last model call is in flight: it is
# still delivered when that turn ends (it used to wait for the next prompt,
# and -p never exited). Delay the child so the parent starts its last request first.
mock sa3b <<'EOF'
{"tool":"agent","input":{"description":"count in background","task":"Count things.","background":true}}
{"text":"Started it.","delay_ms":800}
{"agent":"general","text":"bg report: 7","delay_ms":150}
{"text":"The background agent reported 7."}
EOF
SCRIPT=sa3b; out=$(cd "$W" && ADA_MOCK_SCRIPT="$T/sa3b.jsonl" ADA_MOCK_RECORD="$T/sa3b.rec" timeout 15 "$ADA" --yolo -p "background please" 2>&1); rc=$?
check "background agent: a report that arrives during the last model call still wakes the session" '[ $rc = 0 ] && grep -q "The background agent reported 7." <<<"$out"' "rc=$rc $out"

mock sa4 <<'EOF'
{"tool":"agent","input":{"task":"Nest."}}
{"agent":"general","tool":"agent","input":{"task":"Deeper."}}
{"agent":"general","text":"could not nest"}
{"text":"fine"}
EOF
SCRIPT=sa4; out=$(run "$W" --yolo -p "nest" 2>&1)
check "children cannot spawn children (depth 1)" 'sq "select payload from events where kind='"'"'tool_result'"'"'" | grep -q "subagent_max_depth reached" && ! grep -q "\"name\": \"agent\"" <<<"$(sed -n 2p "$T/sa4.rec" | python3 -c "import json,sys; print(json.dumps(json.load(sys.stdin)[\"tools\"]))")"' "$out"

mkdir -p "$W/.ada/agents"
printf -- '---\ndescription: tiny budget\nmax_steps: 2\ntools: [read]\n---\nBe brief.\n' > "$W/.ada/agents/tiny.md"
mock sa5 <<'EOF'
{"tool":"agent","input":{"task":"Look.","profile":"tiny"}}
{"agent":"tiny","tool":"read","input":{"path":"."}}
{"agent":"tiny","tool":"read","input":{"path":"."}}
{"agent":"tiny","text":"partial report"}
{"text":"noted"}
EOF
SCRIPT=sa5; out=$(run "$W" --yolo -p "tiny" 2>&1)
check "profile from .ada/agents; step budget ends with a report" 'grep -q "tiny: tiny budget" "$T/sa5.rec" && sq "select payload from events where kind='"'"'tool_result'"'"' and CAST(payload AS TEXT) like '"'"'%partial report%'"'"'" | grep -q "max_steps"' "$out"
check "the profile body reaches the child" 'sed -n 2p "$T/sa5.rec" | grep -q "agent-profile name=\\\\\"tiny\\\\\""'
python3 - "$ADA_DB" "$T/sa5.rec" <<'PY' && ok "the step warning and wrap-up are recorded and reach the child" || bad "step budget history"
import json, sqlite3, sys
with sqlite3.connect(sys.argv[1]) as db:
    rows = db.execute("""SELECT kind, payload FROM events
        WHERE session_id = (SELECT id FROM sessions WHERE agent = 'tiny' ORDER BY created_ns DESC LIMIT 1)
        AND kind IN ('context', 'steer') ORDER BY rowid""")
    notes = [(kind, json.loads(payload)["text"]) for kind, payload in rows]
warning, = [text for kind, text in notes if kind == "context" and text.startswith("<harness-note>\nStep 2 of 2")]
wrap, = [text for kind, text in notes if kind == "steer" and text.startswith("Step budget reached.")]
record = [json.loads(line) for line in open(sys.argv[2])]
final = [b.get("text") for m in record[-2]["messages"] for b in m["content"]]
assert warning in final and wrap in final, final
PY

mock sa_stuck <<'EOF'
{"tool":"agent","input":{"task":"Read the missing file and report."}}
{"agent":"general","tool":"read","input":{"path":"missing-fixture.txt"}}
{"agent":"general","tool":"read","input":{"path":"missing-fixture.txt"}}
{"agent":"general","tool":"read","input":{"path":"missing-fixture.txt"}}
{"agent":"general","tool":"read","input":{"path":"missing-fixture.txt"}}
{"agent":"general","text":"The file is missing.","tool":"write","input":{"path":"unexpected-wrap-write.txt","content":"Should not run."}}
{"text":"Received the report."}
EOF
out=$(ADA_DB="$T/stuck-agent.db" SCRIPT=sa_stuck run "$W" --yolo --output-format stream-json -p "delegate" 2>&1); rc=$?
check "a stuck child reports once, and wrap-up tool calls are recorded without executing" '[ $rc -eq 0 ] && grep -F "\"type\":\"agent_end\"" <<<"$out" | grep -Fq "\"text\":\"stuck\"" && grep -Fq "The file is missing" "$T/sa_stuck.rec" && [ ! -e "$W/unexpected-wrap-write.txt" ] && ADA_DB="$T/stuck-agent.db" sq "SELECT payload FROM events WHERE kind='\"'\"'tool_result'\"'\"'" | grep -Fq "no more tool calls are allowed in this turn"' "$out"

WG="$T/wgit"; mkdir -p "$WG" && (cd "$WG" && git init -q && git -c user.email=t@t -c user.name=t commit -q --allow-empty -m init)
mock sa6 <<'EOF'
{"tool":"agent","input":{"task":"Write wt.txt.","isolation":"worktree"}}
{"agent":"general","tool":"write","input":{"path":"wt.txt","content":"in a worktree\n"}}
{"agent":"general","text":"wrote it"}
{"text":"done"}
EOF
SCRIPT=sa6; out=$(run "$WG" --yolo -p "isolate" 2>&1)
psid=$(sq "select id from sessions where parent_session is null and title='delegate'")
out=$(cd "$W" && "$ADA" log "$psid" 2>&1)
check "ada log lists the sub-agents and their spawns" 'grep -q "agent_spawn *explore · slow survey → s_" <<<"$out" && grep -q "sub-agents (ada log <id>):" <<<"$out"' "$out"
(cd "$W" && "$ADA" checkpoint export "$psid" "$T/sa.json" >/dev/null 2>&1)
check "checkpoints carry the sub-agent sessions" 'python3 -c "import json,sys; d=json.load(open(sys.argv[1])); assert d[\"format\"]==\"ada-checkpoint\" and d[\"version\"]==2 and len(d[\"children\"])==2 and all(c[\"session\"][\"parent_session\"] for c in d[\"children\"])" "$T/sa.json"'
out=$(cd "$W" && ADA_DB="$T/import.db" "$ADA" checkpoint import "$T/sa.json" 2>&1)
check "checkpoint import restores them" '[ "$(python3 -c "import sqlite3,sys; print(sqlite3.connect(sys.argv[1]).execute(\"select count(*) from sessions where parent_session=?\", (sys.argv[2],)).fetchone()[0])" "$T/import.db" "$psid")" = 2 ]' "$out"
mkdir -p "$W/.ada/plugins"
printf 'ada.registerAgent({name: "linter", description: "runs the linters", tools: ["bash"], mode: "read-only"});\n' > "$W/.ada/plugins/agents.js"
out=$(cd "$W" && printf '/agents\n' | "$ADA" -i 2>&1)
check "plugins register agent profiles; /agents lists them" 'grep -q "linter .*runs the linters .*plugin:agents" <<<"$out" && grep -q "tiny .*tiny budget" <<<"$out" && grep -q "explore .*builtin" <<<"$out"' "$out"
rm -rf "$W/.ada/plugins"
check "worktree isolation keeps the checkout clean" '[ ! -e "$WG/wt.txt" ] && ls "$XDG_DATA_HOME"/ada/worktrees/wgit/*/wt.txt >/dev/null 2>&1 && grep -q "\[worktree " "$T/sa6.rec"' "$out"

printf 'workspace content\n' > "$WG/read-only.txt"
mock sa7 <<'EOF'
{"tool":"agent","input":{"profile":"explore","task":"Inspect read-only.txt."}}
{"agent":"explore","tool":"bash","input":{"command":"cat read-only.txt && printf temp-ok > \"$TMPDIR/allowed.txt\" && cat \"$TMPDIR/allowed.txt\"; if (printf modified > read-only.txt) 2>/dev/null; then echo workspace-writable; else echo workspace-protected; fi"}}
{"agent":"explore","tool":"bash","input":{"command":"echo extra-write-path-ran","write_paths":["."]}}
{"agent":"explore","text":"Inspected."}
{"text":"Done."}
EOF
SCRIPT=sa7; out=$(run "$WG" --yolo --sandbox off -p "read-only shell" 2>&1)
child_results=$(model_tool_output "$T/sa7.rec")
check "explore shell reads the checkout and writes only to its own temporary directory" 'grep -q "workspace content" <<<"$child_results" && grep -q "temp-ok" <<<"$child_results" && grep -q "workspace-protected" <<<"$child_results" && [ "$(cat "$WG/read-only.txt")" = "workspace content" ]' "$child_results"
check "explore cannot extend the shell write roots" 'grep -q "write is denied in read-only mode" <<<"$child_results" && ! grep -q "extra-write-path-ran" <<<"$child_results"' "$child_results"

# ---------------------------------------------------------------------------
section "Session titles"
W="$T/wti"; mkdir -p "$W"
mock ti <<'EOF'
{"agent":"title","text":"Fix login crash on empty email"}
{"text":"Looking into it."}
EOF
SCRIPT=ti; out=$(run "$W" -p "$(printf 'the login page crashes\nwhen the email is empty')" 2>&1)
check "a small model names the session" '[ "$(sq "select title from sessions where cwd='"'"'$W'"'"'")" = "Fix login crash on empty email" ]' "$out"
python3 - "$T/ti.rec" <<'EOF' && ok "title request: small model, first message only, no tools" || bad "title request shape"
import json,sys
rows = [json.loads(line) for line in open(sys.argv[1])]
r = next(row for row in rows if "You name conversations" in row["system"][0]["text"])
assert r["model"]=="claude-haiku-5-5" and r["max_tokens"]==4096 and "tools" not in r, r
assert r["output_config"]["effort"]=="low"
assert "You name conversations" in r["system"][0]["text"]
assert len(r["messages"])==1 and "<message>\nthe login page crashes\nwhen the email is empty\n</message>" in r["messages"][0]["content"][0]["text"]
EOF
W="$T/wti2"; mkdir -p "$W/.ada"; echo '{"titles": false}' > "$W/.ada/config.json"
SCRIPT=ti; rm -f "$T/ti.rec"; out=$(run "$W" -p "$(printf 'the login page crashes\nwhen the email is empty')" 2>&1)
check "titles: false keeps the first line" '[ "$(sq "select title from sessions where cwd='"'"'$W'"'"'")" = "the login page crashes" ] && [ "$(wc -l < "$T/ti.rec")" -eq 1 ]' "$out"

W="$T/title-overlays"; TITLE_CONFIG="$T/config-title-overlays"
mkdir -p "$W/.ada" "$TITLE_CONFIG/ada"
printf '%s\n' '{"model":"anthropic/claude-opus-5-5","titles":"anthropic/claude-opus-5-5"}' > "$TITLE_CONFIG/ada/config.json"
printf '%s\n' '{"titles":false}' > "$W/.ada/config.json"
python3 - "$W" > "$TITLE_CONFIG/ada/projects.json" <<'PY'
import json, sys
print(json.dumps({sys.argv[1]: {"titles": True}}))
PY
rm -f "$T/ti.rec"
out=$(XDG_CONFIG_HOME="$TITLE_CONFIG" run "$W" -p "Name this fixture.")
python3 - "$T/ti.rec" <<'PY' && ok "enabling titles again keeps the chosen title model across config layers" || bad "enabling titles again keeps the chosen title model across config layers" "$out"
import json, sys
with open(sys.argv[1]) as record:
    rows = [json.loads(line) for line in record]
title, = [row for row in rows if "You name conversations" in row["system"][0]["text"]]
assert title["model"] == "claude-opus-5-5", title["model"]
PY

section "M4 · sandbox helper, replay"
if [ "$(uname -s)" = Darwin ]; then
  ln -s "$ADA" "$T/ada-link"
  mock linked <<'EOF'
{"tool":"bash","input":{"command":"printf linked-ok"}}
{"text":"Done."}
EOF
  # Simulate an upgrade after the CLI has resolved its sandbox helper.
  {
    for _ in {1..100}; do
      if grep -Fq '/help for commands' "$T/linked.log" 2>/dev/null; then
        unlink "$T/ada-link" && printf 'run\n/exit\n'
        break
      fi
      sleep 0.05
    done
  } | ADA="$T/ada-link" ADA_SANDBOX_HELPER= SCRIPT=linked run "$T" -i --no-save --sandbox on --yolo >"$T/linked.log" 2>&1
  check "sandbox works after removing the CLI launch link" 'model_tool_output "$T/linked.rec" | grep -q linked-ok' "$(cat "$T/linked.log")"
fi
check "sandbox blocks writes outside roots" '! "$ADA" __sandbox --write "$TMPDIR" --net on -- /bin/sh -c "echo x > $HOME/ada-e2e-sb" 2>/dev/null && [ ! -e "$HOME/ada-e2e-sb" ]'
check "writes inside roots allowed" '"$ADA" __sandbox --write "$TMPDIR" --net on -- /bin/sh -c "echo x > $TMPDIR/inside" && [ -f "$TMPDIR/inside" ]'
if "$ADA" doctor | grep -q "fs + net"; then
  check "network denied with --net off" '! "$ADA" __sandbox --write "$T" --net off -- python3 -I -c "import socket; socket.create_connection((\"1.1.1.1\", 443), timeout=3)" 2>/dev/null'
fi
W="$T/w7"; mkdir -p "$W"
mock s8 <<'EOF'
{"tool":"bash","input":{"command":"echo one"}}
{"tool":"bash","input":{"command":"curl -s https://example.com"}}
{"tool":"bash","input":{"command":"echo three"}}
{"text":"Finished."}
EOF
SCRIPT=s8; run "$W" --yolo --no-net -p "work" >/dev/null 2>&1
sid=$(cd "$W" && "$ADA" sessions | awk 'NR==1{print $1}')
out=$(cd "$W" && "$ADA" replay "$sid" --vs "$ROOT/tests/fixtures/plugins/strict.js" 2>/dev/null); rc=$?
check "replay runs two variants offline" '[ $rc -eq 0 ] && grep -q "model calls *4 *4" <<<"$out"' "$out"
check "replay counts policy blocks" 'grep -q "tool calls blocked *0 *1" <<<"$out"'
check "replay reports first divergence" 'grep -q "first divergence: model call #3" <<<"$out"'
out=$(cd "$W" && "$ADA" replay ""); rc=$?
check "replay with an empty session selector uses the latest session" '[ $rc -eq 0 ] && grep -q "^replaying $sid:" <<<"$out" && grep -Eq "^model calls +4 *$" <<<"$out"' "$out"
mock replay_write <<'EOF'
{"tool":"write","input":{"path":"replay.txt","content":"recorded"}}
{"text":"Finished."}
EOF
SCRIPT=replay_write; run "$W" --yolo -p "write a replay fixture" >/dev/null 2>&1
sid=$(cd "$W" && "$ADA" sessions | awk 'NR==1{print $1}')
prefix=$(printf '%.17s' "$sid")
original_tree=$(cd "$W" && "$ADA" log "$sid")
printf '%s' current > "$W/replay.txt"
cat > "$T/replay-context.js" <<'EOF'
ada.on("before_model", ({ messages }) => ({
  messages: [...messages, { role: "user", content: [{ type: "text", text: "Context from the replay variant." }] }]
}));
EOF
out=$(cd "$W" && "$ADA" replay "$prefix" --vs "$T/replay-context.js"); rc=$?
check "replay resolves prefixes and compares the plugin-transformed model context" '[ $rc -eq 0 ] && grep -q "model calls *2 *2" <<<"$out" && grep -q "tool calls blocked *0 *0" <<<"$out" && grep -q "first divergence: model call #1" <<<"$out" && grep -q "context sent (≈tokens)" <<<"$out"' "$out"
check "replay uses the recorded write result without changing the file or original session" '[ "$(cat "$W/replay.txt")" = current ] && [ "$(cd "$W" && "$ADA" log "$sid")" = "$original_tree" ]'
cp "$T/replay-context.js" "$W/-replay-context.js"
out=$(cd "$W" && "$ADA" replay "$sid" --vs -replay-context.js); rc=$?
check "replay loads a comparison plugin whose filename starts with a hyphen" '[ $rc -eq 0 ] && grep -Fq -- "-replay-context.js" <<<"$out" && grep -q "first divergence: model call #1" <<<"$out"' "$out"
mock replay_failure <<'EOF'
{"error":"Fixture model request failed.","status":400}
EOF
SCRIPT=replay_failure; run "$W" --yolo -p "record a failed model request" >/dev/null 2>&1
failed_sid=$(cd "$W" && "$ADA" sessions | awk 'NR==1{print $1}')
out=$(cd "$W" && "$ADA" replay "$failed_sid" --vs -replay-context.js 2>"$T/replay-error"); rc=$?
check "replay reports failed variants by name" '[ $rc -eq 1 ] && grep -q "^status *replay: the variant made *replay: the variant made" <<<"$out" && grep -Fxq "no plugins: replay: the variant made more model calls than were recorded" "$T/replay-error" && grep -Fxq -- "-replay-context.js: replay: the variant made more model calls than were recorded" "$T/replay-error"' "$(cat "$T/replay-error")"
R="$T/replay-launch"
mkdir -p "$R/.ada/plugins"
cat > "$R/.ada/plugins/launch-policy.js" <<'EOF'
ada.on("before_tool", ({ name }) => name === "write" ? { deny: "Policy in the replay workspace." } : {});
EOF
out=$(cd "$R" && "$ADA" replay "$sid" 2>&1); rc=$?
check "replay applies the launch workspace's plugins without replaying writes" '[ $rc -eq 0 ] && grep -q "model calls *2" <<<"$out" && grep -q "tool calls blocked *1" <<<"$out" && [ ! -e "$R/replay.txt" ] && [ "$(cat "$W/replay.txt")" = current ]' "$out"
# --deep: the sub-agent's loop re-runs from its own recording, under the variant's policy
W="$T/w8"; mkdir -p "$W"
mock s10 <<'EOF'
{"tool":"agent","input":{"description":"fetch","task":"Fetch the page."}}
{"agent":"general","tool":"bash","input":{"command":"curl -s https://example.com"}}
{"agent":"general","text":"fetched"}
{"text":"Done."}
EOF
SCRIPT=s10; run "$W" --yolo --no-net -p "delegate a fetch" >/dev/null 2>&1
sid=$(cd "$W" && "$ADA" sessions | awk 'NR==1{print $1}')
out=$(cd "$W" && "$ADA" replay "$sid" --vs "$ROOT/tests/fixtures/plugins/strict.js" 2>/dev/null)
check "shallow replay answers agent calls from the recording" 'grep -q "model calls *2 *2" <<<"$out" && grep -q "tool calls blocked *0 *0" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" replay "$sid" --deep --vs "$ROOT/tests/fixtures/plugins/strict.js" 2>/dev/null); rc=$?
check "replay --deep re-runs sub-agents under each variant's policy" '[ $rc -eq 0 ] && grep -q "deep: sub-agents re-run from their 1 recorded session" <<<"$out" && grep -q "model calls *4 *4" <<<"$out" && grep -q "tool calls blocked *0 *1" <<<"$out"' "$out"
cat > "$T/replay-identity.js" <<EOF
ada.on("before_model", ({ session_id, messages }) => session_id === "$sid"
  ? { messages: [...messages, { role: "user", content: [{ type: "text", text: "Recorded ID detected." }] }] }
  : undefined);
EOF
out=$(cd "$W" && "$ADA" replay "$sid" --vs "$T/replay-identity.js"); rc=$?
check "replay variants use fresh session IDs" '[ $rc -eq 0 ] && grep -q "model calls *2 *2" <<<"$out" && grep -q "contexts identical at every model call" <<<"$out"' "$out"
mkdir -p "$T/replay-deny/ada"
echo '{"permissions":{"deny":["agent"]}}' > "$T/replay-deny/ada/config.json"
out=$(cd "$W" && XDG_CONFIG_HOME="$T/replay-deny" "$ADA" replay "$sid" --deep --vs "$ROOT/tests/fixtures/plugins/strict.js"); rc=$?
check "replay --deep respects the agent permission rule" '[ $rc -eq 0 ] && grep -q "model calls *2 *2" <<<"$out"' "$out"
child=$(sq "select id from sessions where parent_session='$sid'")
mock s10_followup <<EOF
{"tool":"agent","input":{"to":"$child","task":"Continue the saved child."}}
{"agent":"general","text":"Child resumed."}
{"text":"Parent resumed."}
EOF
SCRIPT=s10_followup; out=$(run "$W" --yolo -s "$sid" -p "continue the saved child" 2>&1); rc=$?
check "live follow-up resumes the recorded child" '[ $rc -eq 0 ] && model_tool_output "$T/s10_followup.rec" | grep -q "Child resumed"' "$out"
cat > "$T/replay-followup.js" <<'EOF'
ada.on("before_model", ({ messages }) => {
  const missing = messages.some((m) => m.role === "user" && m.content.some((b) => b.type === "tool_result" && JSON.stringify(b).includes("no such agent")));
  if (missing) {
    return { messages: [...messages, { role: "user", content: [{ type: "text", text: "Follow-up variant. ".repeat(512) }] }] };
  }
});
EOF
out=$(cd "$W" && "$ADA" replay "$sid" --deep --vs "$T/replay-followup.js"); rc=$?
extra_context=$(awk '/^context sent / { print $NF - $(NF-1) }' <<<"$out")
check "replay --deep uses the recorded follow-up target in the fresh session" '[ $rc -eq 0 ] && grep -q "model calls *6 *6" <<<"$out" && [ "${extra_context:-0}" -gt 1000 ]' "$out"

# ---------------------------------------------------------------------------
section "CLI · line input, cancellation and approvals"
W="$T/w-model"; mkdir -p "$W"
out=$(cd "$W" && printf '/model deepseek/deepseek-v4-pro --global\n/effort max --global\n' | XDG_CONFIG_HOME="$T/config-model" timeout 30 "$ADA" -i 2>&1 \
	&& printf '/status\n' | XDG_CONFIG_HOME="$T/config-model" timeout 30 "$ADA" -i 2>&1)
check "the picked model and effort survive a restart" 'grep -q "^model     deepseek/deepseek-v4-pro" <<<"$out" && grep -q "^effort    max" <<<"$out"' "$out"
out=$(cd "$W" && for commands in '/model\n/mode read-only\n/status' '/fast typo' '/effort typo'; do
	printf '%b\n' "$commands" | XDG_CONFIG_HOME="$T/config-model" timeout 30 "$ADA" -i 2>&1
done)
check "line commands show model details and validate settings" 'grep -q "deepseek/deepseek-v4-pro · openai-completions · https://api.deepseek.com · context " <<<"$out" && grep -q "usage: /fast " <<<"$out" && grep -q "usage: /effort " <<<"$out" && grep -q "^effort    max" <<<"$out" && grep -q "^mode      read-only" <<<"$out"' "$out"
out=$(cd "$W" && printf '/mode\n' | XDG_CONFIG_HOME="$T/config-model" timeout 30 "$ADA" -i 2>&1)
check "line /mode changes only the running process" 'grep -q "permission mode: auto" <<<"$out"' "$out"
W="$T/w-line"; mkdir -p "$W/.ada/commands"
printf -- '---\ndescription: Greet the user\n---\nSay hello to the fixture user.\n' > "$W/.ada/commands/greet.md"
mock line <<'EOF'
{"text":"First line reply."}
{"error":"fixture turn failure"}
{"text":"Next line reply."}
EOF
SCRIPT=line
for invalid in '/typo' '/tree' '/resume bad-id' '/mode read-onyl' '/provider missing' '/login missing' '/usage typo'; do
	printf '%s\nmust not run\n' "$invalid" |
		ADA_DB="$T/line.db" ADA_KEYCHAIN_FILE="$T/line-keychain.json" run "$W" -i -m deepseek/deepseek-flash >> "$T/line.out" 2>> "$T/line.err"
	[ $? -ne 0 ] || bad "script continued after $invalid"
done
printf '/provider\n/agents stopmissing\n/greet\nfailing prompt\nnext prompt\n/new\n/status\n/exit\n' |
	ADA_DB="$T/line.db" ADA_KEYCHAIN_FILE="$T/line-keychain.json" run "$W" -i -m deepseek/deepseek-flash >> "$T/line.out" 2>> "$T/line.err"
rc=$?
check "line REPL writes only replies to stdout and recovers after a failed turn" '[ $rc -eq 1 ] && [ "$(cat "$T/line.out")" = "$(printf "First line reply.\nNext line reply.")" ] && grep -q "fixture turn failure" "$T/line.err"'
check "line REPL diagnoses invalid commands and expands known commands" 'grep -q "unknown command /typo" "$T/line.err" && grep -q "no session yet" "$T/line.err" && grep -q "no session bad-id" "$T/line.err" && grep -q "unknown provider missing" "$T/line.err" && grep -q "usage: /login codex|grok|magpie" "$T/line.err" && grep -q "session   (new; created by the first message)" "$T/line.err" && [ "$(wc -l < "$T/line.rec")" -eq 3 ] && grep -q "Say hello to the fixture user" "$T/line.rec"' "$(head -30 "$T/line.err")"
check "line REPL reports invalid usage providers and handles agent stop prefixes" 'grep -Fq "usage: /usage [codex|grok|magpie]" "$T/line.err" && grep -q "stopping 0 sub-agents" "$T/line.err"' "$(head -30 "$T/line.err")"

mock line_interrupt <<'EOF'
{"text":"Reply before cancellation.\n","tool":"read","input":{"path":"fixture.txt"},"delay_ms":5000}
{"text":"Reply after SIGINT."}
EOF
out=$(cd "$W" && ADA_DB="$T/line-interrupt.db" ADA_MOCK_SCRIPT="$T/line_interrupt.jsonl" ADA_MOCK_RECORD="$T/line-interrupt.rec" timeout 15 python3 -I - "$ADA" "$T/line-interrupt.rec" <<'PY' 2>&1
from pathlib import Path
import select, signal, subprocess, sys

record = Path(sys.argv[2])
with subprocess.Popen([sys.argv[1], "-i"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                      stderr=subprocess.PIPE, text=True) as proc:
    try:
        proc.stdin.write("cancel this turn\n")
        proc.stdin.flush()
        assert select.select([proc.stdout], [], [], 3)[0], "no streamed reply before completion"
        assert proc.stdout.readline() == "Reply before cancellation.\n"
        proc.send_signal(signal.SIGINT)
        out, err = proc.communicate("next turn\n/exit\n", timeout=7)
        assert proc.returncode == 0 and out == "Reply after SIGINT.\n" and "[cancelled]" in err, (proc.returncode, out, err)
        assert len(record.read_text().splitlines()) == 2
        print("continued-after-sigint")
    finally:
        if proc.poll() is None:
            proc.kill()
PY
)
check "line REPL SIGINT cancels the running turn and reads the next prompt" 'grep -qx "continued-after-sigint" <<<"$out"' "$out"

mock background_interrupt <<'EOF'
{"tool":"agent","input":{"task":"Read a local fixture.","description":"Background fixture","background":true}}
{"agent":"general","tool":"read","input":{"path":"fixture.txt"},"delay_ms":10000}
{"text":"Parent reply."}
{"text":"Next reply."}
EOF
out=$(cd "$W" && ADA_MOCK_SCRIPT="$T/background_interrupt.jsonl" timeout 25 python3 -I - "$ADA" "$T" <<'PY' 2>&1
import json, os, signal, sqlite3, subprocess, sys, time
from pathlib import Path

ada, temp = sys.argv[1], Path(sys.argv[2])
for mode in ("line", "one-shot"):
    db = temp / f"background-interrupt-{mode}.db"
    record = db.with_suffix(".rec")
    env = dict(os.environ, ADA_DB=str(db), ADA_MOCK_RECORD=str(record))
    args = ["-p", "Start a background agent", "--output-format", "stream-json"] if mode == "one-shot" else ["-i"]
    with subprocess.Popen([ada, "--yolo", *args], env=env, stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as proc:
        try:
            if mode == "line":
                proc.stdin.write("Start a background agent\n")
                proc.stdin.flush()
            deadline = time.monotonic() + 6
            while time.monotonic() < deadline:
                if record.exists() and len(record.read_text().splitlines()) == 3:
                    with sqlite3.connect(db) as con:
                        ready = con.execute(
                            "select 1 from events where kind = 'assistant' and cast(payload as text) like '%Parent reply.%'"
                        ).fetchone()
                    if ready:
                        break
                time.sleep(0.02)
            else:
                raise AssertionError("the parent did not reply while the child was running")
            proc.send_signal(signal.SIGINT)
            reply, activity = proc.communicate("Next prompt\n/exit\n" if mode == "line" else None, timeout=7)
            assert proc.returncode == 0, (proc.returncode, reply, activity)
            if mode == "line":
                assert reply == "Parent reply.\nNext reply.\n" and "done: cancelled" in activity, (reply, activity)
            else:
                events = [json.loads(line) for line in reply.splitlines()]
                assert any(e["type"] == "agent_end" and e["text"] == "cancelled" for e in events[:-1]), events
                assert (events[-1]["type"], events[-1]["stop_reason"], events[-1]["result"]) == ("result", "end_turn", "Parent reply."), events
            assert len(record.read_text().splitlines()) == (4 if mode == "line" else 3)
            with sqlite3.connect(db) as con:
                reports = con.execute("select payload from events where kind = 'agent_report'").fetchall()
            assert [json.loads(payload)["status"] for payload, in reports] == ["cancelled"], reports
            print(f"{mode}-background-cancelled")
        finally:
            if proc.poll() is None:
                proc.kill()
PY
)
check "line REPL SIGINT saves the cancelled background report and continues" 'grep -qx "line-background-cancelled" <<<"$out"' "$out"
check "one-shot SIGINT emits the cancelled child before the completed result" 'grep -qx "one-shot-background-cancelled" <<<"$out"' "$out"

mock line_approval <<'EOF'
{"tool":"write","input":{"path":"allow.txt","content":"allowed"}}
{"text":"First approved."}
{"tool":"write","input":{"path":"deny.txt","content":"denied"}}
{"text":"Second denied."}
{"tool":"write","input":{"path":"cancel.txt","content":"cancelled"}}
{"text":"Continued after cancellation."}
EOF
out=$(cd "$W" && XDG_CONFIG_HOME="$T/config-ask" ADA_MOCK_SCRIPT="$T/line_approval.jsonl" timeout 20 python3 -I "$ROOT/tests/fixtures/line_approval.py" "$ADA" "$T/line-approval.out" 2>&1)
check "line REPL leaves approval decisions on the controlling terminal while stdin is piped" 'grep -qx "approved-on-controlling-terminal" <<<"$out"' "$out"

mock attached_terminal_approval <<'EOF'
{"tool":"write","input":{"path":"terminal-note.txt","content":"fixture note"}}
{"text":"Fixture reply."}
EOF
out=$(cd "$W" && XDG_CONFIG_HOME="$T/config-ask" ADA_MOCK_SCRIPT="$T/attached_terminal_approval.jsonl" timeout 30 python3 -I "$ROOT/tests/fixtures/attached_terminal_approval.py" "$ADA" 2>&1); rc=$?
check "one-shot and line REPL read approval decisions from the attached terminal" 'grep -qx "decisions-received-from-attached-terminal" <<<"$out"' "$out"
check "JSON and stream-json requests never wait for terminal approval" 'grep -qx "structured-output-never-prompts" <<<"$out"' "$out"
check "the default CLI reads lines even on a terminal" 'grep -qx "plain-cli-on-terminal" <<<"$out"' "$out"
check "terminal pickers and reply search preserve drafts without submitting" 'grep -qx "terminal-browser-keeps-draft" <<<"$out"' "$out"
check "redirecting either output keeps the draft editable and the last reply available" 'grep -qx "redirected-editor" <<<"$out"' "$out"
check "first run offers sign-in and keeps the unsent prompt available" 'grep -qx "first-run-keeps-unsent-prompt" <<<"$out"' "$out"
check "Ctrl+Enter queues messages separately from approvals and questions" 'grep -qx "queued-while-streaming" <<<"$out"' "$out"
check "Enter guides the next model call and Ctrl+Enter queues the next user turn" 'grep -qx "enter-guides-ctrl-enter-queues" <<<"$out"' "$out"
check "pasting keeps one editable draft and sends terminal images as attachments" 'grep -qx "paste-stays-in-draft" <<<"$out"' "$out"
check "switching models preserves the cursor and images, and pasted code stays text" 'grep -qx "picker-restores-draft" <<<"$out"' "$out"
check "a failed session or permission change pauses queued work for review" 'grep -qx "failed-switch-keeps-drafts" <<<"$out"' "$out"
check "Enter during the final allowed model call preserves the message for a new turn" 'grep -qx "late-input-queued" <<<"$out"' "$out"
check "Enter during manual compaction queues the next user turn" 'grep -qx "input-during-compaction" <<<"$out"' "$out"
check "early input and tab-separated text cannot approve a pending write" 'grep -qx "approval-input-isolated" <<<"$out"' "$out"
check "Rex restore commands preserve read-only sessions and task limits" 'grep -qx "resume-keeps-mode-and-limits" <<<"$out"' "$out"
check "Ctrl+C interrupts usage and failed login discards buffered credentials" '[[ $rc == 0 ]] && grep -qx "interrupt-local-command" <<<"$out"' "$out"

# ---------------------------------------------------------------------------
out=$(timeout 30 python3 -I "$ROOT/tests/fixtures/login_terminal.py" "$ADA" 2>&1); rc=$?
check "login keeps prompts on the terminal, hides tokens and restores echo on Ctrl+C" '[[ $rc == 0 ]] && grep -qx "login-terminal" <<<"$out"' "$out"

# MCP over streamable HTTP + OAuth (tests/fixtures/mcp_http.py). Self-contained:
# its own workspace, fake server and a file-backed keychain (ADA_KEYCHAIN_FILE).
section "MCP · streamable HTTP, OAuth, resources and prompts"
W="$T/w-mcp-http"; mkdir -p "$W/.ada"
HLOG="$T/mcp_http.log"; : > "$HLOG"
start_mcp_http "$HLOG" k-e2e-http-0123456789
mcp_origin="http://127.0.0.1:$HPORT"
if curl -fsS --compressed --max-time 5 "$mcp_origin/.well-known/oauth-protected-resource" | python3 -I -c '
import json, sys
origin, discovery = sys.argv[1], json.load(sys.stdin)
assert discovery["resource"] == origin and discovery["authorization_servers"] == [origin + "/as"], discovery
' "$mcp_origin"; then
  ok "OAuth discovery advertises the listening MCP address"
else
  kill "$HFAKE" 2>/dev/null
  bad "MCP HTTP discovery failed" "$(cat "$HLOG.err")"
  exit 1
fi
cat > "$W/.ada/mcp.json" <<EOF
{"servers": {
 "web": {"url": "http://127.0.0.1:$HPORT/mcp", "headers": {"X-Api-Key": {"env": "E2E_HTTP_KEY"}, "X-Tenant": "acme"}},
 "live": {"url": "http://127.0.0.1:$HPORT/sse"},
 "locked": {"url": "http://127.0.0.1:$HPORT/auth/mcp", "headers": {"X-Resource-Access": "fixture"}}
}}
EOF
export ADA_KEYCHAIN_FILE="$T/keychain.json"
WREF="$T/w-mcp-refs"; mkdir -p "$WREF/.ada"
cat > "$WREF/.ada/mcp.json" <<EOF
{"servers": {
 "stdio": {"command": "sh", "args": ["-c", "touch launched"], "env": {"Z_FIRST": {"env": "E2E_MCP_MISSING_Z"}, "A_SECOND": {"env": "E2E_MCP_MISSING_A"}}},
 "http": {"url": "http://127.0.0.1:$HPORT/auth/mcp", "headers": {"X-Missing": {"keychain": "e2e-missing"}}},
 "oauth": {"url": "http://127.0.0.1:$HPORT/auth/mcp", "oauth": {"client_id": "fixture", "client_secret": {"env": "E2E_MCP_MISSING_SECRET"}}},
 "scoped": {"url": "http://127.0.0.1:$HPORT/auth/mcp", "headers": {"X-Resource-Access": "fixture"}, "oauth": {"scopes": ["mcp.audit"]}},
 "pinned": {"url": "http://127.0.0.1:$HPORT/auth/mcp", "headers": {"X-Resource-Access": "fixture"}, "oauth": {"issuer": "http://127.0.0.1:$HPORT/nominated"}}
}}
EOF
out=$(cd "$WREF" && timeout 10 "$ADA" mcp resources stdio 2>&1); rc=$?
check "stdio reports the first missing credential in file order before it launches" '[ $rc -eq 1 ] && [ ! -e "$WREF/launched" ] && grep -qx "ada: MCP server stdio: environment variable E2E_MCP_MISSING_Z is not set" <<<"$out"' "$out"
out=$(cd "$WREF" && timeout 10 "$ADA" mcp resources http 2>&1); rc=$?
check "HTTP requires the configured keychain item before it connects" '[ $rc -eq 1 ] && grep -Fxq "ada: MCP server http: keychain item \"e2e-missing\" not found (ada secret set e2e-missing)" <<<"$out"' "$out"
out=$(cd "$WREF" && ADA_NO_BROWSER=1 timeout 10 "$ADA" mcp login http 2>&1); rc=$?
check "MCP login resolves header references before probing the resource" '[ $rc -eq 1 ] && grep -Fxq "ada: login failed: MCP server http: keychain item \"e2e-missing\" not found (ada secret set e2e-missing)" <<<"$out"' "$out"
out=$(cd "$WREF" && ADA_NO_BROWSER=1 timeout 10 "$ADA" mcp login oauth 2>&1); rc=$?
check "MCP login resolves the OAuth client secret before contacting the server" '[ $rc -eq 1 ] && grep -qx "ada: login failed: MCP server oauth: environment variable E2E_MCP_MISSING_SECRET is not set" <<<"$out" && [ ! -s "$HLOG" ]' "$out"
out=$(cd "$WREF" && ADA_NO_BROWSER=1 timeout 10 "$ADA" mcp login pinned 2>&1); rc=$?
check "the configured issuer is checked before dynamic client registration" '[ $rc -eq 1 ] && grep -Fxq "ada: login failed: authorization server issuer changed to http://127.0.0.1:$HPORT/as, expected http://127.0.0.1:$HPORT/nominated; update oauth.issuer before logging in" <<<"$out" && ! grep -q "^register " "$HLOG"' "$out"

hrun() { E2E_HTTP_KEY=k-e2e-http-0123456789 run "$W" "$@"; }
mock sh1 <<'EOF'
{"tool":"tool_search","input":{"query":"echo snap whoami"}}
{"tools":[{"name":"mcp__web__echo","input":{"msg":"hi-http"}},{"name":"mcp__web__snap","input":{}},{"name":"mcp__web__whoami","input":{}},{"name":"mcp__live__echo","input":{"msg":"streamed"}}]}
{"tool":"mcp__web__expire","input":{}}
{"tool":"mcp__web__echo","input":{"msg":"after-reconnect"}}
{"tool":"mcp__live__changed","input":{}}
{"tool":"tool_search","input":{"query":"fresh"}}
{"tool":"mcp__locked__whoami","input":{}}
{"text":"done"}
EOF
SCRIPT=sh1; out=$(hrun --yolo -p "mcp over http" 2>&1)
check "HTTP catalog discovered via tool_search" 'grep -q "mcp__web__snap" <<<"$out" && grep -q "mcp__live__echo" <<<"$out"' "$out"
check "HTTP tool call (JSON response)" 'grep -q "echo: hi-http" <<<"$out"' "$out"
check "HTTP tool call (SSE response)" 'grep -q "echo: streamed" <<<"$out"' "$out"
check "text+image tool result reaches the model" 'grep -q "snapshot taken" "$T/sh1.rec" && grep -q image/png "$T/sh1.rec"'
check "header credential injected and redacted" 'grep -q "key=\[REDACTED:E2E_HTTP_KEY\]" <<<"$out" && ! grep -q "k-e2e-http-0123456789" "$T/sh1.rec"' "$out"
check "client answers ping, roots/list (workspace) and refuses sampling mid-stream" 'grep -q "^ping answered" "$HLOG" && grep -q "^roots file://.*w-mcp-http$" "$HLOG" && grep -q "^sampling error -32601" "$HLOG"' "$(cat "$HLOG")"
check "initialize advertises roots; version header and session id sent" 'grep -q "initialize /mcp roots=True" "$HLOG" && ! grep -q "bad version header" "$HLOG"' "$(cat "$HLOG")"
check "stale session (404) re-initializes once" 'grep -q "^404 /mcp" "$HLOG" && grep -q "echo: after-reconnect" <<<"$out"' "$out"
check "tools/list_changed drops the cached catalog" 'grep -q "mcp__live__fresh" <<<"$out"' "$out"
check "401 without tokens asks for ada mcp login" 'grep -q "MCP server locked needs authorization: run \`ada mcp login locked\`" <<<"$out"' "$out"
check "sessions are DELETEd on exit" 'grep -q "^DELETE /mcp known" "$HLOG" && grep -q "^DELETE /sse known" "$HLOG"' "$(cat "$HLOG")"

stale_workspace() {
  WREC="$T/w-mcp-stale-${1//\//-}"; mkdir -p "$WREC/.ada"
  printf '{"servers":{"recover":{"url":"http://127.0.0.1:%s/%s?stale_case=%s","headers":{"X-Api-Key":{"env":"E2E_HTTP_KEY"}}}}}\n' "$HPORT" "${2:-mcp}" "$1" > "$WREC/.ada/mcp.json"
}
stale_workspace resources/read
out=$(cd "$WREC" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp read recover mem://readme 2>&1)
check "legacy MCP resource reads retry JSON-RPC 404s on a fresh session" '[ "$out" = "{\"content\":\"hello from a resource\"}" ] && [ "$(grep -xc "session recovery resources/read initialize" "$HLOG")" -eq 2 ]' "$out"
stale_workspace resources/list
out=$(cd "$WREC" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp resources recover 2>&1)
trace=$(grep '^session recovery resources/list request ' "$HLOG")
python3 - "$out" "$trace" <<'PY' && ok "legacy resource pagination retries the expired page without repeating the first page" || bad "legacy resource page recovery" "$out"$'\n'"$trace"
import json, sys
assert [r["uri"] for r in json.loads(sys.argv[1])["resources"]] == ["mem://first", "mem://second"]
assert [line.rsplit(" ", 1)[-1] for line in sys.argv[2].splitlines()] == ["-", "page-two", "page-two"]
PY
stale_workspace prompts/list
out=$(cd "$WREC" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp prompts 2>&1)
check "legacy MCP prompt catalogs recover on the next session" 'grep -q "\"name\":\"review\"" <<<"$out" && [ "$(grep -xc "session recovery prompts/list initialize" "$HLOG")" -eq 2 ]' "$out"
stale_workspace prompts/get
mock sh_stale_prompt <<'EOF'
{"text":"Expanded after reconnect."}
EOF
SCRIPT=sh_stale_prompt; out=$(E2E_HTTP_KEY=k-e2e-http-0123456789 run "$WREC" --yolo -p '/mcp__recover__review "a file"' 2>&1)
check "legacy MCP prompt expansion preserves its arguments across reinitialization" 'grep -q "Expanded after reconnect." <<<"$out" && grep -q "Please review a file." "$T/sh_stale_prompt.rec" && [ "$(grep -xc "session recovery prompts/get request -" "$HLOG")" -eq 2 ]' "$out"
stale_workspace tools/list
mock sh_stale_tools <<'EOF'
{"tool":"tool_search","input":{"query":"echo"}}
{"text":"Found the tool."}
EOF
SCRIPT=sh_stale_tools; out=$(E2E_HTTP_KEY=k-e2e-http-0123456789 run "$WREC" --yolo -p "Find echo" 2>&1)
check "legacy MCP tool discovery resumes on a fresh session and preserves validation notices" 'grep -q "mcp__recover__echo" "$T/sh_stale_tools.rec" && grep -Fq '\''rejected tool "bad_after_recovery"'\'' <<<"$out" && [ "$(grep -xc "session recovery tools/list request -" "$HLOG")" -eq 2 ]' "$out"
stale_workspace twice
out=$(cd "$WREC" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp read recover mem://readme 2>&1); rc=$?
check "legacy MCP reports an expired session after the replay is also rejected" '[ "$rc" -eq 1 ] && [ "$out" = "ada: MCP session expired" ] && [ "$(grep -xc "session recovery twice request -" "$HLOG")" -eq 2 ]' "$out"
stale_workspace accepted sse
mock sh_stale_accepted <<'EOF'
{"tool":"mcp__recover__echo","input":{"msg":"once"}}
{"tool":"mcp__recover__echo","input":{"msg":"once-no-id"}}
{"tool":"mcp__recover__echo","input":{"msg":"once-cut"}}
{"tool":"mcp__recover__echo","input":{"msg":"sse-batch"}}
{"tool":"mcp__recover__echo","input":{"msg":"after-stream-loss"}}
{"text":"Done."}
EOF
SCRIPT=sh_stale_accepted; out=$(E2E_HTTP_KEY=k-e2e-http-0123456789 run "$WREC" --yolo -p "Call the tool and follow up" 2>&1)
check "legacy SSE termination fails each RPC once and keeps its session" '[ "$(grep -xc "accepted tool call once" "$HLOG")" -eq 1 ] && [ "$(grep -xc "accepted tool call once-no-id" "$HLOG")" -eq 1 ] && [ "$(grep -xc "accepted tool call once-cut" "$HLOG")" -eq 1 ] && [ "$(grep -xc "session recovery accepted initialize" "$HLOG")" -eq 1 ] && ! grep -qx "accepted stream lost" "$HLOG" && [ "$(grep -Fc "the event stream ended without a response" <<<"$out")" -eq 3 ] && grep -Fq "echo: after-stream-loss" <<<"$out"' "$out"
check "MCP reads the matching reply from a final multiline SSE batch after malformed data" '[ "$(grep -xc "accepted tool call sse-batch" "$HLOG")" -eq 1 ] && grep -Fq "echo: valid batch reply" <<<"$out" && ! grep -Fq "unrelated reply" "$T/sh_stale_accepted.rec"' "$out"

out=$(SCRIPT=sh1 hrun --no-net --yolo -p x 2>&1)
check "HTTP servers refused with network off" 'grep -q "network access is off" <<<"$out"' "$out"

out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp resources 2>&1)
python3 - "$out" <<'EOF' && ok "ada mcp resources returns one JSON result including server names and partial failures" || bad "MCP resources result shape" "$out"
import json, sys
d = json.loads(sys.argv[1])
assert list(d) == ["resources", "errors"], d
assert all(list(row) == ["server", "uri", "name", "description", "mimeType"] for row in d["resources"]), d
assert d["resources"] == [
    {"server": "web", "uri": "mem://readme", "name": "readme", "description": "Read me", "mimeType": "text/plain"},
    {"server": "web", "uri": "mem://logo", "name": "logo", "description": "", "mimeType": "image/png"},
], d
assert d["errors"] == "locked: MCP server locked needs authorization: run `ada mcp login locked`", d
EOF
out=$(cd "$W" && timeout 30 "$ADA" mcp resources live 2>&1); rc=$?
check "ada mcp resources fails when the selected server lacks the capability" '[ $rc -eq 1 ] && grep -qx "ada: MCP server live does not provide resources" <<<"$out"' "$out"
out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp prompts 2>&1)
python3 - "$out" <<'EOF' && ok "ada mcp prompts returns a JSON catalog with argument requirements" || bad "MCP prompts result shape" "$out"
import json, sys
d = json.loads(sys.argv[1])
assert list(d) == ["prompts", "errors"], d
assert list(d["prompts"][0]) == ["server", "name", "description", "arguments"], d
assert all(list(arg) == ["name", "description", "required"] for arg in d["prompts"][0]["arguments"]), d
assert d["prompts"] == [{"server": "web", "name": "review", "description": "Review a file", "arguments": [
    {"name": "file", "description": "path", "required": True},
    {"name": "focus", "description": "", "required": False},
]}], d
assert d["errors"].startswith("locked: MCP server locked needs authorization:"), d
EOF
out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp read web mem://readme 2>&1)
check "ada mcp read returns the envelope" '[ "$out" = "{\"content\":\"hello from a resource\"}" ]' "$out"
out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp read web mem://read-failed 2>&1); rc=$?
check "ada mcp read reports the RPC method and error code" '[ $rc -eq 1 ] && [ "$out" = "ada: resources/read error -32602: fixture resource unavailable" ]' "$out"
out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp read web mem://logo 2>&1)
check "image blobs come back as envelope images" 'grep -q "\"images\":\[{\"media_type\":\"image/png\",\"data\":\"iVBORw0KGgo" <<<"$out"' "$out"
out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp read web mem://bundle 2>&1)
python3 - "$out" <<'EOF' && ok "ada mcp read labels multiple resources and describes binary blobs" || bad "MCP resource bundle" "$out"
import json, sys
assert json.loads(sys.argv[1]) == {"content": "\n".join([
    "--- mem://readme", "Read me", "--- mem://empty", "", "--- mem://metadata",
    "[resource mem://metadata: application/octet-stream, 0 bytes]",
    "--- mem://bytes", "[resource mem://bytes: application/octet-stream, 3 bytes]",
    "--- mem://wrapped", "[resource mem://wrapped: application/pdf, 6 bytes]",
    "--- mem://partial-image",
]), "images": [{"media_type": "image/png", "data": "AQI?"}]}
EOF
mock mcp_render <<'EOF'
{"tools":[{"name":"read_mcp_resource","input":{"server":"web","uri":"mem://mixed"}},{"name":"mcp__web__snap","input":{"format":"mixed"}},{"name":"mcp__web__snap","input":{"format":"structured"}},{"name":"mcp__web__snap","input":{"format":"extension"}}]}
{"text":"Rendered."}
EOF
SCRIPT=mcp_render; out=$(hrun --yolo -m anthropic/claude-opus-5-5 -p "Read the MCP fixtures." 2>&1)
python3 - "$T/mcp_render.rec" <<'PY' && ok "MCP tools and resource reads preserve text, image and structured result formats" || bad "MCP model-facing content" "$out"
import json, sys
def tool_results(request):
    return [b["content"] for message in request["messages"] for b in message["content"] if b["type"] == "tool_result"]

resources, tool, json_only, extension = next(rows for req in map(json.loads, open(sys.argv[1])) if (rows := tool_results(req)))
def unwrap(text):
    return text.split("\n", 1)[1].removesuffix("\n</untrusted-data>")

assert unwrap(resources[0]["text"]) == "\n".join([
    "--- mem://logo",
    "--- mem://audio",
    "[resource mem://audio: audio/wav, 4 bytes]",
    "--- mem://bytes",
    "[resource mem://bytes: application/octet-stream, 3 bytes]",
    "--- mem://legacy",
    "[resource mem://legacy: application/octet-stream, 6 bytes]",
]), resources
assert unwrap(tool[0]["text"]) == "\n".join([
    "[image: image/svg+xml]",
    "[audio: audio/wav]",
    "mem://readme (Read me)",
    "[resource mem://bytes: application/octet-stream, 3 bytes]",
    "[resource mem://wrapped: application/pdf, 6 bytes]",
]), tool
assert unwrap(extension[0]["text"]) == (
    r'{"id":9007199254740993,"rate":0.00000001,"title":"Build\u0008\u000c\u007f","type":"fixture_panel"}'
    "\nNext block"
), extension
for result in (resources, tool):
    assert len(result) == 2 and result[1]["type"] == "image", result
    assert result[1]["source"]["media_type"] == "image/png", result
assert len(extension) == 3 and extension[1]["source"]["media_type"] == "image/png", extension
assert extension[2]["source"] == {"type": "base64", "media_type": "image/png", "data": "AQI?"}, extension
if isinstance(json_only, list):
    assert len(json_only) == 1, json_only
    json_only = json_only[0]["text"]
assert unwrap(json_only) == r'{"rate":0.00000001,"status":"ready\u0008\u000c\u007f"}', json_only
PY
out=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp prompt web review file=main.zig 2>&1)
python3 - "$out" <<'EOF' && ok "ada mcp prompt preserves message roles, text and images" || bad "MCP prompt result shape" "$out"
import json, sys
d = json.loads(sys.argv[1])
assert list(d) == ["messages", "images"], d
assert d["messages"] == [
    {"role": "user", "text": "Please review main.zig."},
    {"role": "assistant", "text": "Read the file first."},
    {"role": "user", "text": ""},
], d
assert len(d["images"]) == 1 and d["images"][0]["media_type"] == "image/png", d
EOF
json_prompt=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp prompt web review file=unit focus=array 2>&1)
WPROMPT="$T/w-mcp-prompt-stream"; mkdir -p "$WPROMPT/.ada"
printf '{"servers":{"stream":{"url":"http://127.0.0.1:%s/sse?fixture-prompts=1"}}}\n' "$HPORT" > "$WPROMPT/.ada/mcp.json"
sse_prompt=$(cd "$WPROMPT" && timeout 30 "$ADA" mcp prompt stream review file=unit focus=array 2>&1)
python3 - "$json_prompt" "$sse_prompt" <<'PY' && ok "MCP prompt content arrays preserve roles and media over HTTP and SSE" || bad "MCP prompt content arrays" "$json_prompt"$'\n'"$sse_prompt"
import json, sys
for output in sys.argv[1:]:
    prompt = json.loads(output)
    assert prompt["messages"] == [
        {"role": "assistant", "text": "First unit\nmem://readme (Read me)\nLast"},
        {"role": "user", "text": r'{"id":9007199254740993,"rate":0.00000001,"title":"Build\u0008\u000c\u007f","type":"fixture_panel"}'},
        {"role": "user", "text": ""},
    ], prompt
    assert len(prompt["images"]) == 2 and prompt["images"][0]["media_type"] == "image/png", prompt
    assert prompt["images"][1] == {"media_type": "image/png", "data": "AQ\nI="}, prompt
PY
out=$(cd "$W" && timeout 30 "$ADA" mcp prompt live review file=unit 2>&1); rc=$?
check "ada mcp prompt requires the selected server to advertise prompts" '[ $rc -eq 1 ] && grep -qx "ada: MCP server live does not provide prompts" <<<"$out"' "$out"
out=$(cd "$W" && timeout 30 "$ADA" mcp read live mem://readme 2>&1); rc=$?
check "ada mcp read requires the selected server to advertise resources" '[ $rc -eq 1 ] && grep -qx "ada: MCP server live does not provide resources" <<<"$out"' "$out"
out=$(cd "$W" && timeout 30 "$ADA" mcp prompt web review main.zig 2>&1); rc=$?
check "ada mcp prompt prints its usage for an argument without a name" '[ $rc -eq 2 ] && grep -Fq "ada mcp prompt <server> <name> [arg=value ...]" <<<"$out"' "$out"
out=$(cd "$W" && timeout 30 "$ADA" mcp help 2>&1); rc=$?
check "ada mcp help prints all MCP subcommands" '[ $rc -eq 0 ] && grep -q "^  prompts " <<<"$out" && grep -q "^  login " <<<"$out"' "$out"
mock mcp_prompt <<'EOF'
{"text":"prompt used"}
EOF
SCRIPT=mcp_prompt; out=$(hrun --yolo --output-format json -p '/mcp__web__review "main file.zig"' 2>&1)
check "MCP slash prompts expand positional arguments into tainted text and media" 'grep -q "prompt used" <<<"$out" && grep -q "Please review main file.zig." "$T/mcp_prompt.rec" && grep -q "untrusted-data" "$T/mcp_prompt.rec" && grep -q "\"media_type\":\"image/png\"" "$T/mcp_prompt.rec"' "$out"
prompt_sid=$(tail -n 1 <<<"$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])')
python3 - "$T/mcp_prompt.rec" <<'EOF' && ok "MCP prompt context keeps the original invocation, roles and prompt source" || bad "MCP prompt context shape" "$out"
import json,sys
blocks=json.loads(open(sys.argv[1]).readline())["messages"][-1]["content"]
assert blocks[0]["text"] == '/mcp__web__review "main file.zig"', blocks
assert blocks[1]["text"].startswith('<mcp-prompt server="web" name="review">\n'), blocks
assert '[assistant]\nRead the file first.' in blocks[1]["text"], blocks
assert 'it was requested by the user' in blocks[1]["text"] and blocks[2]["type"]=="image", blocks
EOF
context_count=$(sqlite3 "$ADA_DB" "select count(*) from events where session_id='$prompt_sid' and kind='context' and json_extract(payload,'$.source')='mcp_prompt' and tainted=1")
check "MCP prompt context is recorded separately for session history" '[ "$context_count" = 1 ]'
mock mcp_prompt_media <<'EOF'
{"text":"Prompt used."}
EOF
SCRIPT=mcp_prompt_media; out=$(hrun --yolo -m anthropic/claude-opus-5-5 -p '/mcp__web__review "Read me" mixed' 2>&1)
cli_prompt=$(cd "$W" && E2E_HTTP_KEY=k-e2e-http-0123456789 timeout 30 "$ADA" mcp prompt web review "file=Read me" focus=mixed 2>&1)
python3 - "$T/mcp_prompt_media.rec" "$cli_prompt" <<'PY' && ok "MCP slash prompts use the same resource links, media placeholders and images as the CLI" || bad "MCP prompt content conversion" "$out"
import json, sys
blocks = json.loads(open(sys.argv[1]).readline())["messages"][-1]["content"]
cli = json.loads(sys.argv[2])
placeholders = "\n".join([
    "[audio: audio/wav]",
    "[image: image/svg+xml]",
    "[resource mem://legacy: application/octet-stream, 6 bytes]",
    "[resource mem://wrapped: application/pdf, 6 bytes]",
])
assert cli["messages"] == [
    {"role": "user", "text": "mem://readme (Read me)"},
    {"role": "assistant", "text": placeholders},
], cli
assert len(blocks) == 3 and blocks[2]["type"] == "image", blocks
assert "mem://readme (Read me)\n\n[assistant]\n" + placeholders in blocks[1]["text"], blocks
assert len(cli["images"]) == 1 and cli["images"][0]["media_type"] == "image/png", cli
assert blocks[2]["source"] == {"type": "base64", **cli["images"][0]}, blocks
PY
WFAIL="$T/w-mcp-prompt-errors"; mkdir -p "$WFAIL/.ada"
printf '{"servers":{"web":{"url":"http://127.0.0.1:%s/mcp","headers":{"X-Api-Key":{"env":"E2E_HTTP_KEY"}}},"unavailable":{"url":"http://127.0.0.1:%s/mcp?fixture-prompts-fail=1","headers":{"X-Api-Key":{"env":"E2E_HTTP_KEY"}}}}}\n' "$HPORT" "$HPORT" > "$WFAIL/.ada/mcp.json"
E2E_HTTP_KEY=k-e2e-http-0123456789 ADA_MOCK_SCRIPT="$T/mcp_prompt.jsonl" ADA_MOCK_RECORD="$WFAIL/model.jsonl" python3 - "$ADA" "$WFAIL" <<'PY' && ok "MCP prompt failures match discovery and expansion diagnostics across output modes" || bad "MCP prompt failure output"
import json, pathlib, subprocess, sys

def run(*args):
    return subprocess.run([sys.argv[1], *args], cwd=sys.argv[2], text=True, capture_output=True, timeout=15)

for prompt, error in [
    ("/mcp__unavailable__review go.mod", 'MCP server unavailable has no prompt "review"'),
    ("/mcp__web__review", 'prompt review needs argument "file"'),
    ("/mcp__web__review go.mod invalid", "prompts/get error -32602: fixture declined the arguments"),
]:
    result = run("--no-save", "--yolo", "-p", prompt)
    notice = f"MCP prompt failed: {error}"
    assert result.returncode == 1 and result.stderr.splitlines() == [f"[{notice}]", f"ada: {error}"], result
    result = run("--no-save", "--yolo", "--output-format", "stream-json", "-p", prompt)
    assert result.returncode == 1 and not result.stderr, result
    events = list(map(json.loads, result.stdout.splitlines()))
    assert [row["type"] for row in events if row["type"] != "title"] == ["turn_start", "notice", "turn_end", "result"], events
    assert events[-3]["text"] == notice and events[-2]["is_error"], events
    assert events[-1]["error"] == error and events[-1]["steps"] == 1, events

assert not (pathlib.Path(sys.argv[2]) / "model.jsonl").exists()
result = run("mcp", "prompts")
assert result.returncode == 0, result
assert json.loads(result.stdout)["errors"] == "unavailable: prompts/list error -32603: fixture cannot list prompts", result
result = run("mcp", "prompt", "web", "review", "file=go.mod", "focus=invalid")
assert result.returncode == 1 and result.stderr.strip() == "ada: prompts/get error -32602: fixture declined the arguments", result
PY
mock mcp_list_resources <<'EOF'
{"tool":"list_mcp_resources","input":{"server":"web"}}
{"text":"resources listed"}
EOF
SCRIPT=mcp_list_resources; out=$(hrun --yolo -p "list resources" 2>&1)
check "model can list resources from a named MCP server" 'grep -q "resources listed" <<<"$out" && grep -Fq -- "- [web] mem://readme (readme) text/plain: Read me" "$T/mcp_list_resources.rec"' "$out"

out=$(cd "$W" && timeout 30 "$ADA" mcp list 2>&1)
check "ada mcp list shows transport, catalog and auth" 'grep -q "^web .*http .*4 tools cached .*auth: headers" <<<"$out" && grep -q "^locked .*not cached .*auth: none" <<<"$out"' "$out"
export E2E_MCP_LEGACY_HEADER=fixture-rejected-header
python3 - "$W/.ada/mcp.json" <<'PY'
import json, sys
from pathlib import Path

path = Path(sys.argv[1])
config = json.loads(path.read_text())
config["servers"]["locked"]["headers"]["authorization"] = {"env": "E2E_MCP_LEGACY_HEADER", "prefix": "Bearer "}
path.write_text(json.dumps(config))
PY
out=$(cd "$W" && timeout 30 "$ADA" mcp resources locked 2>&1); rc=$?
check "a rejected configured credential points to mcp.json instead of asking for an OAuth login" '[ $rc -eq 1 ] && grep -Fxq "ada: MCP server locked rejected its credentials (HTTP 401); check the headers in mcp.json" <<<"$out"' "$out"
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/authorization?require_iss=1"
out=$(ADA_NO_BROWSER=1 timeout 20 python3 -I - "$ADA" "$WREF" "http://127.0.0.1:$HPORT/as" <<'PY'
import subprocess, sys, urllib.error, urllib.parse, urllib.request

for query, reason in [
    ({"error": "access_denied", "error_description": "Fixture denied access"},
     "authorization denied: access_denied: Fixture denied access"),
    ({}, "authorization denied: no code"),
    ({"state": "wrong", "code": "unused"},
     "the authorization redirect carried the wrong state (possible CSRF); try again"),
    ({"iss": "", "code": "unused"}, "the authorization response omitted the required iss parameter (RFC 9207)"),
    ({"iss": sys.argv[3] + "/wrong", "code": "unused"},
     "the authorization response issuer (iss) did not match the expected authorization server"),
]:
    with subprocess.Popen([sys.argv[1], "mcp", "login", "scoped"], cwd=sys.argv[2], stdout=subprocess.PIPE,
                          stderr=subprocess.PIPE, text=True) as proc:
        try:
            assert proc.stdout.readline().strip() == "Open this URL to authorize ada for MCP server scoped:"
            link = next(line.strip() for line in proc.stdout if line.strip().startswith("http://"))
            params = urllib.parse.parse_qs(urllib.parse.urlsplit(link).query)
            assert params["scope"] == ["mcp.audit"], params["scope"]
            args = {"state": params["state"][0], "iss": sys.argv[3]} | query
            url = params["redirect_uri"][0] + "?" + urllib.parse.urlencode(args)
            try:
                urllib.request.urlopen(url, timeout=2)
                raise AssertionError("browser accepted the rejected authorization")
            except urllib.error.HTTPError as failure:
                assert failure.code == 400, failure
                assert failure.read() == b"<!doctype html><title>ada</title><p>Authorization failed. See the terminal.</p>\n"
            _, stderr = proc.communicate(timeout=4)
            assert proc.returncode == 1 and stderr.strip() == f"ada: login failed: {reason}", stderr
        finally:
            if proc.poll() is None:
                proc.kill()
PY
); rc=$?
check "MCP login requests the configured scopes and exits on denial or an invalid callback" '[ $rc -eq 0 ] && ! grep -q "^token grant=" "$HLOG"' "$out"
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/authorization"
(cd "$W" && ADA_NO_BROWSER=1 timeout 60 "$ADA" mcp login locked --scope mcp.read > "$T/login.out" 2>&1) & LOGIN=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$HPORT/as/authorize?[^ ]*" "$T/login.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $LOGIN; rc=$?
check "ada mcp login reports where it stored the token and accepts scope options around the server name" '[ $rc -eq 0 ] && [ "$code" = 200 ] && grep -q "^register auth=none" "$HLOG" && grep -q "^authorize ok" "$HLOG" && grep -q "^Logged in to locked; tokens are stored in .* as mcp-oauth:locked\.$" "$T/login.out" && grep -q "mcp-oauth:locked" "$ADA_KEYCHAIN_FILE" && grep -q "access_token" "$ADA_KEYCHAIN_FILE"' "$(cat "$T/login.out"; cat "$HLOG" | tail -5)"
check "keychain file is private" '[ "$(file_mode "$ADA_KEYCHAIN_FILE")" = 600 ]'
out=$(cd "$W" && timeout 30 "$ADA" mcp list 2>&1)
check "ada mcp list shows the OAuth login" 'grep -q "^locked .*auth: oauth (logged in, token expires in 60m)" <<<"$out"' "$out"
mock sh2 <<'EOF'
{"tool":"tool_search","input":{"query":"whoami"}}
{"tool":"mcp__locked__whoami","input":{}}
{"text":"done"}
EOF
SCRIPT=sh2; out=$(hrun --yolo -p "authorized" 2>&1)
check "the redacted OAuth access token takes precedence over a configured Authorization header" 'grep -q "auth=Bearer \[REDACTED:mcp-oauth:locked\]" <<<"$out" && ! grep -q "at-[0-9a-f]\{24\}" "$T/sh2.rec"' "$out"
WACP="$T/w-mcp-acp-credential"; mkdir -p "$WACP"
out=$(ADA_DB="$T/mcp-acp-credential.db" ADA_MOCK_SCRIPT="$T/sh2.jsonl" timeout 25 python3 -I - "$ADA" "$WACP" "http://127.0.0.1:$HPORT/auth/mcp" <<'PY'
import json, subprocess, sys

with subprocess.Popen([sys.argv[1], "acp"], cwd=sys.argv[2], stdin=subprocess.PIPE,
                      stdout=subprocess.PIPE, text=True) as proc:
    updates = []

    def send(obj):
        proc.stdin.write(json.dumps({"jsonrpc": "2.0"} | obj) + "\n")
        proc.stdin.flush()

    def call(request_id, method, params):
        send({"id": request_id, "method": method, "params": params})
        for line in proc.stdout:
            message = json.loads(line)
            if message.get("method") == "session/request_permission":
                send({"id": message["id"], "result": {"outcome": {"outcome": "selected", "optionId": "allow"}}})
            elif message.get("method") == "session/update":
                updates.append(message["params"]["update"])
            elif message.get("id") == request_id:
                return message["result"]
        raise AssertionError("ACP connection closed")

    try:
        call(1, "initialize", {"protocolVersion": 1, "clientCapabilities": {}})
        session = call(2, "session/new", {"cwd": sys.argv[2], "mcpServers": [{
            "type": "http", "name": "locked", "url": sys.argv[3], "headers": [
                {"name": "Authorization", "value": "Bearer fixture-client-credential"},
                {"name": "X-Resource-Access", "value": "fixture"},
            ],
        }]})["sessionId"]
        call(3, "session/prompt", {"sessionId": session, "prompt": [{"type": "text", "text": "use the client server"}]})
        report = json.dumps(updates)
        assert "rejected its credentials (HTTP 401)" in report and "auth=Bearer" not in report, report
    finally:
        proc.stdin.close()
        try:
            proc.wait(timeout=3)
        except subprocess.TimeoutExpired:
            proc.kill()
PY
); rc=$?
check "an ACP-provided server uses its own credentials even when Ada is logged in to the same endpoint" '[ $rc -eq 0 ]' "$out"
curl -s -o /dev/null "http://127.0.0.1:$HPORT/admin/revoke"
mock sh3 <<'EOF'
{"tool":"mcp__locked__whoami","input":{}}
{"text":"done"}
EOF
SCRIPT=sh3; out=$(hrun --yolo -p "revoked" 2>&1)
check "401 with a refresh token refreshes and retries" '[ "$(grep -c "^token grant=refresh_token" "$HLOG")" = 1 ] && grep -q "auth=Bearer \[REDACTED" <<<"$out"' "$out"
python3 - "$ADA_KEYCHAIN_FILE" <<'EOF'
import json, sys
kc = json.load(open(sys.argv[1])); t = json.loads(kc["mcp-oauth:locked"]); t["expires_at"] = 1
kc["mcp-oauth:locked"] = json.dumps(t); json.dump(kc, open(sys.argv[1], "w"))
EOF
out=$(cd "$W" && timeout 30 "$ADA" mcp list 2>&1)
check "ada mcp list shows that an expired OAuth token can be refreshed" 'grep -Fq "auth: oauth (expired; refreshed on next use)" <<<"$out"' "$out"
SCRIPT=sh3; out=$(hrun --yolo -p "expired" 2>&1)
check "an expired access token is refreshed before connecting" '[ "$(grep -c "^token grant=refresh_token" "$HLOG")" = 2 ] && grep -q "auth=Bearer \[REDACTED" <<<"$out" && python3 -c "import json,sys,time; t=json.loads(json.load(open(sys.argv[1]))[\"mcp-oauth:locked\"]); assert t[\"expires_at\"] > time.time()" "$ADA_KEYCHAIN_FILE"' "$out"
python3 - "$ADA_KEYCHAIN_FILE" <<'EOF'
import json, sys, time
kc = json.load(open(sys.argv[1])); t = json.loads(kc["mcp-oauth:locked"]); t["expires_at"] = int(time.time()) + 25
kc["mcp-oauth:locked"] = json.dumps(t); json.dump(kc, open(sys.argv[1], "w"))
EOF
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/refresh-without-lifetime"
SCRIPT=sh3; out=$(hrun --yolo -p "near expiry" 2>&1)
check "an access token within 30 seconds of expiry is refreshed before connecting" '[ "$(grep -c "^token grant=refresh_token" "$HLOG")" = 3 ] && grep -q "auth=Bearer \[REDACTED" <<<"$out"' "$out"
python3 - "$ADA_KEYCHAIN_FILE" "http://127.0.0.1:$HPORT" <<'PY' && ok "refresh uses the discovered audience and stores the new granted scopes and lifetime" || bad "refreshed OAuth record"
import json, sys

record = json.loads(json.load(open(sys.argv[1]))["mcp-oauth:locked"])
assert record["audience"] == sys.argv[2]
assert record["issuer"] == sys.argv[2] + "/as"
assert record["Config"]["Scopes"] == ["mcp.metadata"]
assert record.get("expires_at", 0) == 0
assert record["Token"]["refresh_token"]
PY
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/authorization?issuer=/replacement"
out=$(cd "$W" && timeout 30 "$ADA" mcp resources locked 2>&1); rc=$?
check "a changed issuer prompts a new login without refreshing against the old issuer" '[ $rc -eq 1 ] && grep -Fxq "ada: MCP server locked switched authorization server to http://127.0.0.1:$HPORT/replacement (was http://127.0.0.1:$HPORT/as); run \`ada mcp login locked\`" <<<"$out" && [ "$(grep -c "^token grant=refresh_token" "$HLOG")" = 3 ]' "$out"
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/authorization"
for mode in absent rejected; do
  python3 - "$ADA_KEYCHAIN_FILE" "$mode" <<'PY'
import json, sys
from pathlib import Path

path = Path(sys.argv[1])
keychain = json.loads(path.read_text())
record = json.loads(keychain["mcp-oauth:locked"])
record["expires_at"] = 1
record["Token"]["refresh_token"] = "" if sys.argv[2] == "absent" else "fixture-invalid-refresh"
keychain["mcp-oauth:locked"] = json.dumps(record)
path.write_text(json.dumps(keychain))
PY
  out=$(hrun --yolo -p "expired with $mode refresh token" 2>&1)
  check "the resource can still accept an expired token when its refresh token is $mode" 'grep -q "auth=Bearer \[REDACTED" <<<"$out" && [ "$(grep -c "^token grant=refresh_token" "$HLOG")" = 3 ]' "$out"
done
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/revoke"
out=$(cd "$W" && timeout 30 "$ADA" mcp resources locked 2>&1); rc=$?
check "MCP asks for login when the resource rejects the access token and it cannot refresh" '[ $rc -eq 1 ] && grep -Fxq "ada: MCP server locked needs authorization: run \`ada mcp login locked\`" <<<"$out"' "$out"
curl -fsS -o /dev/null "http://127.0.0.1:$HPORT/admin/authorization?issuer=/replacement"
(cd "$W" && ADA_NO_BROWSER=1 timeout 30 "$ADA" mcp login locked --scope mcp.audit > "$T/mcp-login-replacement.out" 2>&1) & LOGIN=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$HPORT/as/authorize?[^ ]*" "$T/mcp-login-replacement.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $LOGIN; rc=$?
check "an explicit login at the new issuer discards scopes from the old issuer" '[ $rc -eq 0 ] && [ "$code" = 200 ] && python3 -c "import json,sys; record=json.loads(json.load(open(sys.argv[1]))[\"mcp-oauth:locked\"]); assert record[\"issuer\"] == sys.argv[2]" "$ADA_KEYCHAIN_FILE" "http://127.0.0.1:$HPORT/replacement"' "$(cat "$T/mcp-login-replacement.out"; tail -8 "$HLOG")"
out=$(cd "$W" && timeout 30 "$ADA" mcp logout locked 2>&1); rc=$?
check "ada mcp logout deletes the keychain item and confirms it" '[ $rc -eq 0 ] && grep -qx "removed the stored OAuth tokens of locked" <<<"$out" && ! grep -q "mcp-oauth:locked" "$ADA_KEYCHAIN_FILE"' "$out"
out=$(cd "$W" && timeout 30 "$ADA" mcp logout locked 2>&1); rc=$?
check "ada mcp logout reports when no OAuth tokens are saved" '[ $rc -eq 1 ] && grep -qx "locked has no stored OAuth tokens" <<<"$out"' "$out"
echo '{"servers":{"bad":{"url":"https://mcp.example.com/mcp","headers":{"Authorization":"Bearer abcdef123456"}}}}' > "$W/.ada/mcp.json"
out=$(SCRIPT=sh3 run "$W" --yolo -p x 2>&1); rc=$?
check "plaintext header credential in mcp.json rejected" '[ $rc -ne 0 ] && grep -q "header Authorization holds a plaintext credential" <<<"$out"' "$out"
kill $HFAKE 2>/dev/null; unset ADA_KEYCHAIN_FILE E2E_MCP_LEGACY_HEADER

# ---------------------------------------------------------------------------
section "MCP · 2026-07-28 (stateless, headers, MRTR, tasks, caching, subscriptions, OAuth)"
W="$T/w-mcp-2026"; mkdir -p "$W/.ada"
M26LOG="$T/mcp_2026.log"; : > "$M26LOG"
python3 -I "$ROOT/tests/fixtures/mcp_2026_http.py" 0 "$M26LOG" >"$T/mcp_2026.port" 2>"$T/mcp_2026.err" & M26FAKE=$!
for _ in $(seq 50); do [ -s "$T/mcp_2026.port" ] && break; sleep 0.1; done
M26PORT=$(head -1 "$T/mcp_2026.port")
if [ -z "$M26PORT" ]; then
  bad "MCP HTTP fixture did not start" "$(cat "$T/mcp_2026.err")"
  exit 1
fi
cat > "$W/.ada/mcp.json" <<EOF
{"servers": {
 "s26": {"command": "python3", "args": ["-I", "$ROOT/tests/fixtures/mcp_2026_stdio.py"]},
 "h26": {"url": "http://127.0.0.1:$M26PORT/mcp"},
 "a26": {"url": "http://127.0.0.1:$M26PORT/auth/mcp"},
 "cimd26": {"url": "http://127.0.0.1:$M26PORT/auth/mcp", "oauth": {"client_metadata_url": "https://app.example.com/oauth/ada-client.json"}}
}}
EOF
export ADA_KEYCHAIN_FILE="$T/keychain26.json"
mock s26_discover_route <<'EOF'
{"tool":"tool_search","input":{"query":"sql"}}
{"text":"done"}
EOF
SCRIPT=s26_discover_route; warm=$(run "$W" --yolo -p "find the routed tool" 2>&1); warm_rc=$?
mock s26_resume <<'EOF'
{"tool":"mcp__h26__sql","input":{"region":"世界","opts":"{\"limit\":\"16\",\"dry\":\"true\"}"}}
{"tool":"mcp__h26__sql","input":{"region":"retry-once"}}
{"text":"done"}
EOF
start=$(wc -l < "$M26LOG")
SCRIPT=s26_resume; out=$(run "$W" --yolo -c -p "resume the routed query" 2>&1); rc=$?
routes=$(tail -n "+$((start + 1))" "$M26LOG" | grep -E '^(sql26 |list26 /mcp$)')
check "resuming uses nested routing headers on the first HTTP call without listing tools" '[ $warm_rc -eq 0 ] && [ $rc -eq 0 ] && grep -q "sql ok region=世界 limit=16 dry=true" <<<"$out" && grep -Fxq "sql26 region=世界 raw_region==?base64?5LiW55WM?= limit=16 dry=true" <<<"$(head -1 <<<"$routes")"' "$warm"$'\n'"$out"$'\n'"$routes"
expected=$(printf '%s\n' 'sql26 rejected_once' 'list26 /mcp' 'sql26 region=retry-once raw_region=retry-once limit=None dry=None')
check "a routing mismatch retries once even when the refreshed schema is identical" 'grep -q "sql ok region=retry-once" <<<"$out" && [ "$(tail -n +2 <<<"$routes")" = "$expected" ]' "$out"$'\n'"$routes"

mock s26_sse_drop <<'EOF'
{"tool":"mcp__h26__sql","input":{"region":"sse-drop"}}
{"tool":"mcp__h26__sql","input":{"region":"after-drop"}}
{"text":"Done."}
EOF
SCRIPT=s26_sse_drop; out=$(run "$W" --yolo -p "Run two queries" 2>&1)
check "stateless MCP reports an SSE stream that ends without a reply once and another call succeeds" '[ "$(grep -c "^sql26 region=sse-drop " "$M26LOG")" -eq 1 ] && ! grep -Fxq "sql26 resumed the call" "$M26LOG" && grep -Fq "the event stream ended without a response" <<<"$out" && grep -Fq "sql ok region=after-drop" <<<"$out"' "$out"

mock s26_1 <<'EOF'
{"tool":"tool_search","input":{"query":"echo sql bad_header_tool evolving mrtr slow_task async_job","limit":20}}
{"tools":[{"name":"mcp__s26__echo","input":{"msg":"stateless"}},{"name":"mcp__s26__mrtr_roots","input":{"tag":"t1"}},{"name":"mcp__s26__slow_task","input":{"val":"v1"}},{"name":"mcp__h26__sql","input":{"region":"Hello, 世界","opts":"{\"limit\":\"42\",\"dry\":\"false\"}"}},{"name":"mcp__h26__evolving","input":{"tenant":"acme"}},{"name":"mcp__h26__mrtr","input":{}},{"name":"mcp__h26__async_job","input":{"x":"ok"}}]}
{"tools":[{"name":"read_mcp_resource","input":{"server":"h26","uri":"mem://count"}},{"name":"read_mcp_resource","input":{"server":"h26","uri":"mem://count"}},{"name":"mcp__s26__trigger_change","input":{}},{"name":"mcp__h26__publish_change","input":{}}]}
{"tool":"tool_search","input":{"query":"fresh"}}
{"text":"done"}
EOF
SCRIPT=s26_1; out=$(run "$W" --yolo -p "mcp 2026-07-28" 2>&1)
check "2026-07-28 stdio & HTTP server/discover works without initialize" 'grep -q "2026-echo: stateless" <<<"$out" && grep -q "^discover26 /mcp" "$M26LOG" && ! grep -q "^DELETE /mcp" "$M26LOG"' "$out"
check "invalid x-mcp-header tool is excluded from HTTP tools/list" 'grep -q "rejected tool \"bad_header_tool\"" <<<"$out" && ! grep -q "mcp__h26__bad_header_tool" "$T/s26_1.rec" && grep -q "mcp__h26__sql" "$T/s26_1.rec"' "$out"
check "x-mcp-header mirrors normalized nested params and Base64 encodes non-ASCII" 'grep -q "sql ok region=Hello, 世界 limit=42 dry=false" <<<"$out" && grep -q "raw_region==?base64?SGVsbG8sIOS4lueVjA==?=" "$M26LOG"' "$out"
check "HeaderMismatch (-32020) refreshes tools/list and retries with updated headers" 'grep -q "^evolving26 header_mismatch" "$M26LOG" && grep -q "evolving ok tenant=acme" <<<"$out"' "$out"
check "MRTR input_required fulfills roots/list and echoes requestState (stdio + HTTP)" 'grep -q "mrtr ok state=opaque-state-42 root=file://.*w-mcp-2026 tag=t1" <<<"$out" && grep -q "http-mrtr state=http-state-99 root=file://.*w-mcp-2026" <<<"$out"' "$out"
check "Tasks extension polls tasks/get and answers tasks/update (stdio + HTTP)" 'grep -q "task done val=v1 root=file://.*w-mcp-2026" <<<"$out" && grep -q "http-task done x=ok" <<<"$out"' "$out"
check "completed MCP tasks retain extension JSON beside ordinary text" 'grep -q "fixture_task_detail" <<<"$out" && grep -q "http-task done x=ok" <<<"$out"' "$out"
check "resources/read caches within ttlMs (two reads hit server once)" '[ "$(grep -o "read#1" "$T/s26_1.rec" | wc -l)" -ge 2 ] && ! grep -q "read#2" "$T/s26_1.rec"' "$out"
check "subscriptions/listen invalidates catalogs on tools/list_changed (stdio + HTTP)" 'grep -q "mcp__s26__fresh26" "$T/s26_1.rec" && grep -q "mcp__h26__fresh_http26" "$T/s26_1.rec"' "$out"
check "catalog TTL & cacheScope stored in Ada's SQLite table" '[ "$(sqlite3 "$ADA_DB" "select count(*) from ada_mcp_catalog where server='"'"'h26'"'"' and expires_ns > 0 and cache_scope='"'"'public'"'"'")" -ge 5 ]'

out=$(cd "$W" && timeout 30 "$ADA" mcp prompt h26 review 2>&1); rc=$?
check "MCP 2026 prompts with no arguments send an empty object" '[ $rc -eq 0 ] && grep -q "review {}" <<<"$out"' "$out"

mock s26_resource_change <<'EOF'
{"text":"Prompt before the change."}
{"tools":[{"name":"list_mcp_resources","input":{"server":"h26"}},{"name":"read_mcp_resource","input":{"server":"h26","uri":"mem://count"}}]}
{"tool":"mcp__h26__publish_change","input":{}}
{"tools":[{"name":"list_mcp_resources","input":{"server":"h26"}},{"name":"read_mcp_resource","input":{"server":"h26","uri":"mem://count"}}]}
{"tools":[{"name":"read_mcp_resource","input":{"server":"h26","uri":"mem://request-context"}},{"name":"read_mcp_resource","input":{"server":"h26","uri":"mem://request-context"}}]}
{"text":"Saw the changes."}
{"text":"Prompt after the change."}
EOF
SCRIPT=s26_resource_change
out=$(printf '/mcp__h26__review before\nRefresh resources\n/mcp__h26__review after\n/exit\n' | run "$W" -i --yolo -m anthropic/claude-opus-5-5 2>&1)
read_results=$(model_tool_output "$T/s26_resource_change.rec")
check "resource list notifications refresh both the catalog and cached reads" 'grep -q "(count-v2)" <<<"$read_results" && grep -q "(count-v3)" <<<"$read_results" && grep -q "read#2" <<<"$read_results" && grep -q "read#3" <<<"$read_results"' "$out"
check "resource results that require client roots bypass the URI cache" '[ "$(grep -c "^resource input request$" "$M26LOG")" -eq 2 ] && grep -q "file://.*w-mcp-2026 resource-state" <<<"$read_results"' "$out"
python3 - "$T/s26_resource_change.rec" <<'PY' && ok "prompt list notifications refresh slash argument names in a running client" || bad "MCP prompt notification cache" "$out"
import json, sys
texts = set()
for request in map(json.loads, open(sys.argv[1])):
    for message in request["messages"]:
        texts.update(block["text"] for block in message["content"] if block["type"] == "text")
assert any('review {"arg2": "before"}' in text for text in texts), texts
assert any('review {"arg3": "after"}' in text for text in texts), texts
PY

WCAT="$T/w-mcp-catalog-input"; mkdir -p "$WCAT/.ada"
printf '{"servers":{"contextual":{"url":"http://127.0.0.1:%s/mcp?catalog-input=1"}}}\n' "$M26PORT" > "$WCAT/.ada/mcp.json"
catalog_resources=$(cd "$WCAT" && timeout 30 "$ADA" mcp resources contextual)
catalog_prompts=$(cd "$WCAT" && timeout 30 "$ADA" mcp prompts)
python3 - "$catalog_resources" "$catalog_prompts" <<'PY' && ok "resource and prompt catalogs continue a page that requires workspace roots and then state only" || bad "MCP catalog continuation" "$catalog_resources"$'\n'"$catalog_prompts"
import json, sys
resources, prompts = map(json.loads, sys.argv[1:])
assert resources["errors"] == "" and [row["uri"] for row in resources["resources"]] == ["mem://first", "mem://context"], resources
assert prompts["errors"] == "" and [row["name"] for row in prompts["prompts"]] == ["first", "review"], prompts
assert prompts["prompts"][1]["description"] == "Context review", prompts
PY
mock s26_catalog_input <<'EOF'
{"tool":"list_mcp_resources","input":{"server":"contextual"}}
{"tool":"list_mcp_resources","input":{"server":"contextual"}}
{"tool":"tool_search","input":{"query":"Context query"}}
{"tool":"mcp__contextual__sql","input":{"region":"catalog-input"}}
{"text":"Done."}
EOF
SCRIPT=s26_catalog_input; out=$(run "$WCAT" --yolo -p "Find tools and resources needing workspace context" 2>&1)
tail -n 1 "$T/s26_catalog_input.rec" > "$T/s26_catalog_final.rec"
read_results=$(model_tool_output "$T/s26_catalog_final.rec")
check "catalog pages using client input keep the tool schema and bypass the resource list TTL" '[ "$(grep -Fc -- "- [contextual] mem://context (context)" <<<"$read_results")" -eq 2 ] && [ "$(grep -c "^catalog26 complete resources/list$" "$M26LOG")" -eq 3 ] && grep -Fq "mcp__contextual__sql: Context query" <<<"$read_results" && grep -Fq "sql ok region=catalog-input" <<<"$read_results"' "$out"

WTASK="$T/w-mcp-deferred"; mkdir -p "$WTASK/.ada"
printf '{"servers":{"deferred":{"url":"http://127.0.0.1:%s/mcp?deferred=1"}}}\n' "$M26PORT" > "$WTASK/.ada/mcp.json"
task_resources=$(cd "$WTASK" && timeout 30 "$ADA" mcp resources deferred)
task_prompts=$(cd "$WTASK" && timeout 30 "$ADA" mcp prompts)
task_prompt=$(cd "$WTASK" && timeout 30 "$ADA" mcp prompt deferred review arg3="task review")
task_inline=$(cd "$WTASK" && timeout 30 "$ADA" mcp prompt deferred inline)
python3 - "$task_resources" "$task_prompts" "$task_prompt" "$task_inline" <<'PY' && ok "deferred resource and prompt catalogs and expansions return their completed payloads" || bad "deferred MCP catalogs and prompts" "$task_resources"$'\n'"$task_prompts"$'\n'"$task_prompt"$'\n'"$task_inline"
import json, sys
resources, prompts, prompt, inline = map(json.loads, sys.argv[1:])
assert resources["resources"][0]["name"] == "count-v3", resources
assert prompts["prompts"][0]["arguments"][0]["name"] == "arg3", prompts
assert prompt == {"messages": [{"role": "user", "text": 'review {"arg3": "task review"}'}], "images": []}, prompt
assert inline == {"messages": [{"role": "assistant", "text": '{"type":"fixture_task_detail","value":9007199254740993}'}], "images": []}, inline
PY
mock s26_deferred <<'EOF'
{"tool":"tool_search","input":{"query":"sql"}}
{"tools":[{"name":"mcp__deferred__sql","input":{"region":"task"}},{"name":"read_mcp_resource","input":{"server":"deferred","uri":"mem://count"}},{"name":"read_mcp_resource","input":{"server":"deferred","uri":"mem://count"}}]}
{"text":"Done."}
EOF
SCRIPT=s26_deferred; out=$(run "$WTASK" --yolo -p "Run the deferred tool and read a resource twice" 2>&1)
read_results=$(model_tool_output "$T/s26_deferred.rec")
check "deferred tool catalogs route tools and completed resource reads keep their TTL" 'grep -q "mcp__deferred__sql" "$T/s26_deferred.rec" && grep -q "sql ok region=task" <<<"$read_results" && [ "$(grep -c "read#4" <<<"$read_results")" -eq 2 ] && ! grep -q "read#5" <<<"$read_results"' "$out"
task_denied=$(cd "$WTASK" && timeout 30 "$ADA" mcp prompt deferred denied 2>&1); denied_rc=$?
task_cancelled=$(cd "$WTASK" && timeout 30 "$ADA" mcp prompt deferred cancelled 2>&1); cancelled_rc=$?
task_input=$(cd "$WTASK" && timeout 30 "$ADA" mcp prompt deferred unsupported 2>&1); input_rc=$?
check "task failures preserve RPC details and server cancellation messages" '[ "$denied_rc" -eq 1 ] && [ "$cancelled_rc" -eq 1 ] && [ "$task_denied" = "ada: prompts/get task failed (-32041): backend refused" ] && [ "$task_cancelled" = "ada: Prompt job was cancelled" ]' "$task_denied"$'\n'"$task_cancelled"
check "unsupported task inputs cancel the outstanding server task" '[ "$input_rc" -eq 1 ] && grep -q "unsupported client input" <<<"$task_input" && grep -qx "task cancelled unsupported-prompt" "$M26LOG"' "$task_input"

mock s26_version <<'EOF'
{"tool":"read_mcp_resource","input":{"server":"version","uri":"mem://warm"}}
{"text":"Warmed."}
{"tool":"read_mcp_resource","input":{"server":"version","uri":"mem://retry"}}
{"text":"Retried."}
{"text":"Expanded the prompt."}
EOF
for version_case in refresh stale zero; do
  WV="$T/w-mcp-version-$version_case"; mkdir -p "$WV/.ada"
  printf '{"servers":{"version":{"url":"http://127.0.0.1:%s/mcp?versions=%s"}}}\n' "$M26PORT" "$version_case" > "$WV/.ada/mcp.json"
  SCRIPT="s26_version_$version_case"; cp "$T/s26_version.jsonl" "$T/$SCRIPT.jsonl"
  out=$(printf 'Warm the resource\nRetry the request\n/mcp__version__review discovered\n/exit\n' | run "$WV" -i --yolo -m anthropic/claude-opus-5-5 2>&1)
  check "a compatible runtime version rejection retries the same client inputs ($version_case)" 'grep -q "version recovered version-retry-state file://.*w-mcp-version-$version_case" "$T/$SCRIPT.rec" && [ "$(grep -c "^version26 $version_case mem://retry " "$M26LOG")" -eq 3 ]' "$out"
  case "$version_case" in
    refresh) check "expired discovery exposes new server capabilities" 'grep -q "Expanded the prompt." <<<"$out" && grep -q "discovered" "$T/$SCRIPT.rec" && grep -qx "version26 refresh discover 2" "$M26LOG"' "$out" ;;
    stale) check "temporary discovery errors leave the previous capabilities usable" 'grep -qx "version26 stale discover 2" "$M26LOG" && grep -q "Retried." <<<"$out" && ! grep -q "Expanded the prompt." <<<"$out"' "$out" ;;
    zero) check "a zero discovery TTL keeps the current negotiation" '[ "$(grep -c "^version26 zero discover " "$M26LOG")" -eq 1 ] && ! grep -q "Expanded the prompt." <<<"$out"' "$out" ;;
  esac
done
for version_case in unavailable bounded; do
  WV="$T/w-mcp-version-$version_case"; mkdir -p "$WV/.ada"
  printf '{"servers":{"version":{"url":"http://127.0.0.1:%s/mcp?versions=%s"}}}\n' "$M26PORT" "$version_case" > "$WV/.ada/mcp.json"
  out=$(cd "$WV" && timeout 30 "$ADA" mcp read version "mem://$version_case" 2>&1); rc=$?
  attempts=1; [ "$version_case" != bounded ] || attempts=2
  check "protocol rejection stops with its RPC error after $attempts attempt(s) ($version_case)" '[ "$rc" -eq 1 ] && [ "$out" = "ada: resources/read error -32022: Server requires another protocol version" ] && [ "$(grep -c "^version26 $version_case mem://$version_case " "$M26LOG")" -eq "$attempts" ]' "$out"
done
for version_case in initial-incompatible initial-bounded initial-rejected initial-capabilities initial-disconnect initial-unauthorized initial-forbidden; do
  WV="$T/w-mcp-version-$version_case"; mkdir -p "$WV/.ada"
  printf '{"servers":{"version":{"url":"http://127.0.0.1:%s/mcp?versions=%s"}}}\n' "$M26PORT" "$version_case" > "$WV/.ada/mcp.json"
  out=$(cd "$WV" && timeout 30 "$ADA" mcp read version mem://warm 2>&1); rc=$?
  attempts=1
  case "$version_case" in
    initial-incompatible) reason='does not support a compatible protocol version' ;;
    initial-bounded) reason='failed protocol version negotiation'; attempts=2 ;;
    initial-rejected) reason='does not support a compatible protocol version (server/discover error -32022: Requested version not supported)' ;;
    initial-capabilities) reason='failed discovery: server/discover error -32021: Missing client capability' ;;
    initial-disconnect) reason='failed to connect: network error: HttpConnectionClosing' ;;
    initial-unauthorized) reason='needs authorization: run `ada mcp login version`' ;;
    initial-forbidden) reason='{"error": "authorization required"}' ;;
  esac
  expected="ada: MCP server version $reason"
  [ "$version_case" != initial-forbidden ] || expected="ada: HTTP 403: $reason"
  check "initial discovery stops after a definitive failure ($version_case)" '[ "$rc" -eq 1 ] && [ "$out" = "$expected" ] && [ "$(grep -c "^version26 $version_case discover " "$M26LOG")" -eq "$attempts" ] && ! grep -qx "version26 $version_case legacy initialize" "$M26LOG"' "$out"
done

WRESTART="$T/w-mcp-stdio-recovery"; mkdir -p "$WRESTART/.ada"
printf '{"servers":{"restart":{"command":"python3","args":["-I","%s/tests/fixtures/mcp_stdio_recovery.py","%s/mcp-stdio-recovery.log","legacy"]}}}\n' "$ROOT" "$T" > "$WRESTART/.ada/mcp.json"
out=$(cd "$WRESTART" && timeout 30 "$ADA" mcp read restart mem://fresh 2>&1); rc=$?
check "legacy servers that exit during discovery initialize in a fresh process" '[ "$rc" -eq 0 ] && [ "$out" = "{\"content\":\"mem://fresh generation 2\"}" ] && grep -qx "1 server/discover " "$T/mcp-stdio-recovery.log" && grep -qx "2 initialize " "$T/mcp-stdio-recovery.log"' "$out"
printf '{"servers":{"restart":{"command":"python3","args":["-I","%s/tests/fixtures/mcp_stdio_recovery.py","%s/mcp-stdio-live.log","modern"]}}}\n' "$ROOT" "$T" > "$WRESTART/.ada/mcp.json"
mock s26_stdio_recovery <<'EOF'
{"tool":"read_mcp_resource","input":{"server":"restart","uri":"mem://warm"}}
{"tool":"read_mcp_resource","input":{"server":"restart","uri":"mem://die"}}
{"tool":"read_mcp_resource","input":{"server":"restart","uri":"mem://warm"}}
{"tool":"read_mcp_resource","input":{"server":"restart","uri":"mem://fresh"}}
{"text":"Recovered."}
EOF
SCRIPT=s26_stdio_recovery; out=$(run "$WRESTART" --yolo -p "Read resources from the restarting server" 2>&1)
tail -n 1 "$T/s26_stdio_recovery.rec" > "$T/mcp-stdio-final-request.jsonl"
read_results=$(model_tool_output "$T/mcp-stdio-final-request.jsonl")
check "a crashed stdio server restarts for the next request while keeping existing resource caches" 'grep -q "Recovered." <<<"$out" && grep -Fq "no response to resources/read (server exited or timed out)" <<<"$read_results" && [ "$(grep -c "mem://warm generation 1" <<<"$read_results")" -eq 2 ] && grep -q "mem://fresh generation 2" <<<"$read_results" && [ "$(grep -c " resources/read mem://die$" "$T/mcp-stdio-live.log")" -eq 1 ] && [ "$(grep -c " resources/read mem://warm$" "$T/mcp-stdio-live.log")" -eq 1 ]' "$out"

# 2026-07-28 OAuth: DCR application_type=native, RFC 9207 iss validation, 403 insufficient_scope step-up, and CIMD
(cd "$W" && ADA_NO_BROWSER=1 timeout 60 "$ADA" mcp login a26 > "$T/login26.out" 2>&1) & LOGIN=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$M26PORT/as/authorize?[^ ]*" "$T/login26.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $LOGIN; rc=$?
check "2026-07-28 OAuth DCR sends application_type=native and validates RFC 9207 iss" '[ $rc -eq 0 ] && [ "$code" = 200 ] && grep -q "^register26 app_type=native" "$M26LOG" && grep -q "^authorize26 ok cimd=False scope=mcp.read" "$M26LOG"' "$(cat "$T/login26.out"; cat "$M26LOG")"
mock s26_auth <<'EOF'
{"tool":"mcp__a26__write_op","input":{}}
{"text":"done"}
EOF
SCRIPT=s26_auth; out=$(run "$W" --yolo -p "step-up" 2>&1)
step_up_result=$(model_tool_output "$T/s26_auth.rec")
check "403 insufficient_scope shows the server explanation and the step-up command" 'grep -Fxq "MCP server a26 requires additional OAuth scope \"mcp.write\" (Write permission required): run \`ada mcp login a26 --scope \"mcp.read mcp.write\"\`" <<<"$step_up_result"' "$step_up_result"
(cd "$W" && ADA_NO_BROWSER=1 timeout 60 "$ADA" mcp login a26 --scope "mcp.write" > "$T/login26_step.out" 2>&1) & LOGIN=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$M26PORT/as/authorize?[^ ]*" "$T/login26_step.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $LOGIN; rc=$?
SCRIPT=s26_auth; out=$(run "$W" --yolo -p "after step-up" 2>&1); call_rc=$?
check "ada mcp login --scope unions existing and new scopes and succeeds" '[ $rc -eq 0 ] && [ "$code" = 200 ] && [ $call_rc -eq 0 ] && grep -Eq "^  ⎿ write ok scopes=(mcp\.read mcp\.write|mcp\.write mcp\.read)$" <<<"$out"' "$out"
(cd "$W" && ADA_NO_BROWSER=1 timeout 60 "$ADA" mcp login cimd26 > "$T/login26_cimd.out" 2>&1) & LOGIN=$!
URL=""; for _ in $(seq 100); do URL=$(grep -o "http://127.0.0.1:$M26PORT/as/authorize?[^ ]*" "$T/login26_cimd.out" 2>/dev/null); [ -n "$URL" ] && break; sleep 0.1; done
code=$(curl -s -L -o /dev/null -w '%{http_code}' "$URL"); wait $LOGIN; rc=$?
check "Client ID Metadata Documents (CIMD) used without DCR when AS supports it" '[ $rc -eq 0 ] && [ "$code" = 200 ] && grep -q "^authorize26 ok cimd=True" "$M26LOG" && [ "$(grep -c "^register26 " "$M26LOG")" = 2 ]' "$(cat "$T/login26_cimd.out"; cat "$M26LOG")"

WSUB="$T/w-mcp-subscription-ids"; mkdir -p "$WSUB/.ada"
cat > "$WSUB/.ada/mcp.json" <<EOF
{"servers":{"notices":{"url":"http://127.0.0.1:$M26PORT/mcp"},"pipe":{"command":"python3","args":["-I","$ROOT/tests/fixtures/mcp_2026_stdio.py"]}}}
EOF
{
  for variant in warm other missing string valid; do
    if [ "$variant" != warm ]; then
      printf '{"tool":"mcp__pipe__trigger_change","input":{"subscription":"%s"}}\n' "$variant"
      printf '{"tool":"mcp__notices__publish_change","input":{"subscription":"%s"}}\n' "$variant"
    fi
    printf '%s\n' '{"tool":"tool_search","input":{"query":"fresh26"}}' \
      '{"tool":"list_mcp_resources","input":{"server":"notices"}}' \
      '{"tool":"read_mcp_resource","input":{"server":"notices","uri":"mem://count"}}'
  done
  printf '%s\n' '{"text":"Checked notices."}'
} | mock s26_subscription_ids
SCRIPT=s26_subscription_ids; out=$(run "$WSUB" --yolo -p "Check subscription notices" 2>&1)
tail -n 1 "$T/s26_subscription_ids.rec" > "$T/mcp-subscription-final-request.jsonl"
read_results=$(model_tool_output "$T/mcp-subscription-final-request.jsonl")
python3 - "$read_results" <<'PY' && ok "HTTP and stdio subscriptions invalidate caches only for matching numeric IDs" || bad "MCP subscription notification IDs" "$out"
import re, sys
output = sys.argv[1]
revisions = list(map(int, re.findall(r"\(count-v(\d+)\)", output)))
reads = list(map(int, re.findall(r"\bread#(\d+)\b", output)))
assert revisions == [revisions[0]] * 4 + [revisions[0] + 4], revisions
assert reads == [reads[0]] * 4 + [reads[0] + 1], reads
assert output.count("No matching tools.") == 4 and output.count("mcp__pipe__fresh26") == 1, output
PY
check "a modern subscription handles custom SSE events and a closed stream is never resumed" '! grep -Fxq "subscribe26 resumed the stream" "$M26LOG" && grep -Fq "Checked notices." <<<"$out"' "$out"
kill $M26FAKE 2>/dev/null; unset ADA_KEYCHAIN_FILE

# ---------------------------------------------------------------------------
section "Harness · search, images, @-mentions, commands, skills, /compact"
PNG_B64="iVBORw0KGgoAAAANSUhEUgAAAAIAAAACCAYAAABytg0kAAAAEUlEQVR4nGP4z8DwH4QZYAwAR8oH+WdZbrcAAAAASUVORK5CYII="
W="$T/wf"; mkdir -p "$W/src/sub" "$W/.ada/commands" "$W/.ada/skills/demo" "$W/ignored"
printf 'fn foo() void {}\n// TODO: later\n' > "$W/src/a.zig"
printf 'fn bar() void {}\n' > "$W/src/sub/b.zig"
printf 'ignored/\n' > "$W/.gitignore"
printf 'fn hidden() void {}\n' > "$W/ignored/c.zig"
printf 'notes line one\nnotes line two\n' > "$W/notes.txt"
echo "$PNG_B64" | base64 -d > "$W/logo.png"
printf '%%PDF-1.4\n1 0 obj<<>>endobj\n%%%%EOF\n' > "$W/spec.pdf"
printf 'RIFF$\x00\x00\x00WAVEfmt \x10\x00\x00\x00' > "$W/voice.wav"
printf 'PK\x03\x04\x00\x00\x00\x00archive' > "$W/bundle.zip"
mock f1 <<'EOF'
{"tools":[{"name":"grep","input":{"pattern":"fn \\w+","output_mode":"content"}},{"name":"glob","input":{"pattern":"**/*.zig"}},{"name":"read","input":{"path":"logo.png"}},{"name":"read","input":{"path":"spec.pdf"}}]}
{"text":"Seen."}
EOF
SCRIPT=f1; out=$(run "$W" --yolo -p "look at @notes.txt:2 @spec.pdf @voice.wav @bundle.zip and this" --image "$W/logo.png" --file "$W/spec.pdf" --file "$W/bundle.zip" 2>&1); rc=$?
check "turn with search tools, an image and a mention completes" '[ $rc -eq 0 ]' "$out"
python3 - "$T/f1.rec" <<'EOF' && ok "grep and glob run natively and respect .gitignore" || bad "grep and glob run natively and respect .gitignore"
import json,sys
m=json.loads(open(sys.argv[1]).read().splitlines()[1])["messages"][-1]
res=[b for b in m["content"] if b["type"]=="tool_result"]
text=lambda b: b["content"] if isinstance(b["content"],str) else "".join(x.get("text","") for x in b["content"])
g,gl=text(res[0]),text(res[1])
assert "src/a.zig:1:fn foo() void {}" in g and "src/sub/b.zig:1:fn bar" in g and "hidden" not in g, g
assert "src/sub/b.zig" in gl and "src/a.zig" in gl and "ignored" not in gl, gl
EOF
printf 'before\nMATCH first\nsecond\nafter\ngap\nmatch last\n' > "$W/src/new.go"
printf 'match older\n' > "$W/src/sub/old.go"
printf 'match notes\n' > "$W/src/notes.md"
printf 'ignored.go\n' > "$W/src/sub/.gitignore"
printf 'match ignored\n' > "$W/src/sub/ignored.go"
touch -t 202601010000 "$W/src/sub/old.go"
touch -t 202602010000 "$W/src/notes.md"
touch -t 202603010000 "$W/src/new.go"
mock fsearch <<'EOF'
{"tools":[{"name":"grep","input":{"pattern":"match","type":"go","case_insensitive":true,"path":"src"}},{"name":"grep","input":{"pattern":"match","type":"go","case_insensitive":true,"path":"src","output_mode":"count"}},{"name":"grep","input":{"pattern":"MATCH.*second","path":"src","multiline":true,"context":1,"output_mode":"content"}},{"name":"grep","input":{"pattern":"match","type":"go","case_insensitive":true,"path":"src","output_mode":"content","offset":2,"head_limit":1}},{"name":"glob","input":{"pattern":"**/*.{go,md}","path":"src"}},{"name":"tool_search","input":{"query":"bash_kill bash_output","limit":1}},{"name":"read","input":{"path":"voice.wav"}}]}
{"text":"Found them."}
EOF
SCRIPT=fsearch; out=$(run "$W" --yolo -p "search the files" 2>&1)
python3 - "$T/fsearch.rec" <<'EOF' && ok "search modes, pagination, nested ignores, ranked discovery and audio reads" || bad "search and media parity" "$out"
import json,sys
req=json.loads(open(sys.argv[1]).read().splitlines()[1])
res=[b for m in req["messages"] for b in m["content"] if b["type"]=="tool_result"]
def text(b):
    c=b["content"]
    if isinstance(c,list): c="".join(m.get("text","") for m in c)
    return c.split("\n",1)[1].rsplit("\n</untrusted-data>",1)[0]
assert text(res[0])=="src/new.go\nsrc/sub/old.go\n", res[0]
assert text(res[1])=="src/new.go:2\nsrc/sub/old.go:1\n[3 matching lines in 2 files]\n", res[1]
assert text(res[2])=="src/new.go-1-before\nsrc/new.go:2:MATCH first\nsrc/new.go:3:second\nsrc/new.go-4-after\n", res[2]
assert "src/new.go:6:match last\n[output truncated at 1 lines;" in text(res[3]), res[3]
assert text(res[4])=="src/new.go\nsrc/notes.md\nsrc/sub/old.go\n", res[4]
added=[b["tool"]["definition"]["name"] for m in req["messages"] if m["role"]=="system" for b in m["content"] if b["type"]=="tool_addition"]
assert added==["bash_kill"] and res[5]["content"].startswith("- bash_kill:"), (res[5],added)
assert any(b["type"]=="audio" and b["source"]["media_type"]=="audio/wav" for b in res[6]["content"]), res[6]
EOF
python3 - "$T/f1.rec" <<'EOF' && ok "read of an image and PDF returns media blocks" || bad "read of an image and PDF returns media blocks"
import json,sys
m=json.loads(open(sys.argv[1]).read().splitlines()[1])["messages"][-1]
r=[b for b in m["content"] if b["type"]=="tool_result"][2]
r_pdf=[b for b in m["content"] if b["type"]=="tool_result"][3]
assert isinstance(r["content"],list) and any(x["type"]=="image" and x["source"]["media_type"]=="image/png" for x in r["content"]), r
assert isinstance(r_pdf["content"],list) and any(x["type"]=="document" and x["source"]["media_type"]=="application/pdf" for x in r_pdf["content"]), r_pdf
EOF
python3 - "$T/f1.rec" <<'EOF' && ok "--image, --file, and @file (text, PDF, audio, arbitrary binary) reach the first request" || bad "--image, --file, and @file reach the first request"
import json,sys
m=json.loads(open(sys.argv[1]).readline())["messages"][0]
types=[b["type"] for b in m["content"]]
assert types==["text","text","document","audio","text","image","document","text"], types
assert m["content"][2]["title"]==m["content"][6]["title"]=="spec.pdf"
assert m["content"][3]["title"]=="voice.wav"
texts=[b["text"] for b in m["content"] if b["type"]=="text"]
att=[t for t in texts if 'path="notes.txt" lines="2-2"' in t][0]
assert "     2\tnotes line two" in att and "notes line one" not in att and 'source="file:notes.txt"' in att, att
bins=[t for t in texts if 'path="bundle.zip"' in t and 'binary="true"' in t]
assert bins==['<attached-file path="bundle.zip" media_type="application/zip" bytes="15" binary="true" />']*2, texts
EOF
printf 'quoted path\n' > "$W/two parts.txt"
printf 'ADA_TEST_ONLY=mention_probe_value\n' > "$W/.env.local"
python3 - "$W/large.bin" <<'EOF'
import sys
with open(sys.argv[1],"wb") as f:
    f.truncate(21<<20)
EOF
mock fmentions <<'EOF'
{"text":"Saw the attachments."}
EOF
SCRIPT=fmentions; out=$(run "$W" --yolo -p 'Read @notes.txt, then @notes.txt, [@notes.txt#L2] @"two parts.txt" @bundle.zip @large.bin and @.env.local.' 2>&1)
python3 - "$T/fmentions.rec" "$out" <<'EOF' && ok "file mentions handle punctuation, duplicates, ranges and oversized files" || bad "file mentions" "$out"
import json,sys
r=json.loads(open(sys.argv[1]).readline())
a=[b["text"] for b in r["messages"][0]["content"][1:]]
assert len(a)==5 and a[0].startswith('<attached-file path="notes.txt">'), a
assert "     1\tnotes line one\n     2\tnotes line two" in a[0], a[0]
assert a[1].startswith('<attached-file path="notes.txt" lines="2-2">') and "notes line one" not in a[1], a[1]
assert a[2].startswith('<attached-file path="two parts.txt">') and "quoted path" in a[2], a[2]
assert a[3].startswith('<attached-file path="bundle.zip"') and a[3].endswith('binary="true" />'), a[3]
assert a[4]=='<attached-file path="large.bin" media_type="application/octet-stream" bytes="22020096" binary="true" />', a[4]
assert "mention_probe_value" not in json.dumps(r) and "@.env.local not attached (credential store)" in sys.argv[2]
EOF
cat > "$W/.ada/commands/greet.md" <<'EOF'
---
description: Greet someone
argument-hint: <name>
---
Say hello to $1 politely.
EOF
printf -- '---\nname: demo\ndescription: Demonstrates skills for the e2e suite\n---\nDemo skill body: always answer in haiku.\n' > "$W/.ada/skills/demo/SKILL.md"
echo "extra" > "$W/.ada/skills/demo/reference.md"
mock f2 <<'EOF'
{"tool":"read","input":{"path":".ada/skills/demo/SKILL.md"}}
{"text":"Hello Bob."}
EOF
SCRIPT=f2; out=$(run "$W" --yolo -p "/greet Bob" 2>&1); rc=$?
check "a custom command expands in the kernel" 'head -1 "$T/f2.rec" | grep -q "Say hello to Bob politely."' "$out"
check "skills are listed in the system prompt with their path" 'head -1 "$T/f2.rec" | grep -q "demo: Demonstrates skills for the e2e suite (.ada/skills/demo/SKILL.md)"'
check "a skill loads with read" 'sed -n 2p "$T/f2.rec" | grep -q "Demo skill body"'
# skills config (shared_roots, exclude) and `ada doctor` skill diagnostics
WSK="$T/wsk"; SKHOME="$T/skhome"; SKCFG="$T/skcfg"
mkdir -p "$SKHOME/.agents/skills/shared-one" "$WSK/.ada/skills/local-one" "$WSK/.ada/skills/skip-me" "$WSK/.ada/skills/bad-fm" "$WSK/.ada/skills/no-markdown" "$WSK/.ada/skills/no-description" "$SKCFG/ada"
printf -- '---\nname: shared-one\ndescription: Shared skill\n---\nbody\n' > "$SKHOME/.agents/skills/shared-one/SKILL.md"
ln -s /nonexistent/e2e-skill "$SKHOME/.agents/skills/dead-link"
printf -- '---\ndescription: Local skill\n---\nbody\n' > "$WSK/.ada/skills/local-one/SKILL.md"
printf -- '---\nname: no-description\n---\nbody\n' > "$WSK/.ada/skills/no-description/SKILL.md"
printf -- '---\nname: skip-me\ndescription: Excluded skill\n---\nbody\n' > "$WSK/.ada/skills/skip-me/SKILL.md"
printf -- '---\nname: bad-fm\ndescription: Unterminated\n' > "$WSK/.ada/skills/bad-fm/SKILL.md"
out=$(cd "$WSK" && HOME="$SKHOME" XDG_CONFIG_HOME="$SKCFG" "$ADA" doctor 2>&1)
check "ada doctor lists active roots and diagnoses broken, missing, and invalid skills" 'grep -q "skills      3 loaded, 4 issue(s) (shared roots on)" <<<"$out" && grep -Fxq "            roots: ~/.agents/skills, .ada/skills" <<<"$out" && grep -q "dead-link: broken symlink -> /nonexistent/e2e-skill" <<<"$out" && grep -q "bad-fm/SKILL.md: unterminated frontmatter" <<<"$out" && grep -q "no-markdown: missing SKILL.md" <<<"$out" && grep -q "no-description/SKILL.md: missing description" <<<"$out"' "$out"
mkdir -p "$T/outside-skills/external"
printf -- '---\nname: external\ndescription: Outside the workspace\n---\nbody\n' > "$T/outside-skills/external/SKILL.md"
printf '{"skills":{"roots":["../outside-skills","%s","~/../outside-skills"]}}\n' "$T/outside-skills" > "$WSK/.ada/config.json"
out=$(cd "$WSK" && HOME="$SKHOME" XDG_CONFIG_HOME="$SKCFG" "$ADA" doctor 2>&1)
check "ada doctor ignores project-configured skill paths outside the project" 'grep -q "skills      3 loaded, 4 issue(s) (shared roots on)" <<<"$out" && ! grep -q "outside-skills" <<<"$out"' "$out"
ln -s "$T/outside-skills" "$WSK/alias-skills"
echo '{"skills":{"roots":["alias-skills"]}}' > "$WSK/.ada/config.json"
out=$(cd "$WSK" && HOME="$SKHOME" XDG_CONFIG_HOME="$SKCFG" "$ADA" doctor 2>&1)
check "ada doctor diagnoses a project-configured skill root that resolves outside the project" 'grep -q "skills      3 loaded, 5 issue(s) (shared roots on)" <<<"$out" && grep -q "warn: alias-skills: skipped untrusted root outside project -> " <<<"$out"' "$out"
rm "$WSK/.ada/config.json"
echo '{"skills":{"shared_roots":false,"exclude":["skip-me"]}}' > "$SKCFG/ada/config.json"
out=$(cd "$WSK" && HOME="$SKHOME" XDG_CONFIG_HOME="$SKCFG" "$ADA" doctor 2>&1)
check "skills.shared_roots=false skips .agents/skills and skills.exclude suppresses skills" 'grep -q "skills      1 loaded, 1 excluded, 3 issue(s) (shared roots off)" <<<"$out" && ! grep -q "dead-link" <<<"$out"' "$out"
mock f2s <<'EOF'
{"text":"ok"}
EOF
SCRIPT=f2s; out=$(HOME="$SKHOME" XDG_CONFIG_HOME="$SKCFG" run "$WSK" --yolo -p "hi" 2>&1)
check "system prompt honors skills.shared_roots and skills.exclude" 'head -1 "$T/f2s.rec" | grep -q "local-one: Local skill" && ! head -1 "$T/f2s.rec" | grep -q "shared-one" && ! head -1 "$T/f2s.rec" | grep -q "skip-me"' "$out"
mock f3 <<'EOF'
{"text":"Summary: greeted Bob."}
EOF
SCRIPT=f3; out=$(run "$W" --yolo -c -p "/compact keep names" 2>&1); rc=$?
NCOMP=$(sqlite3 "$ADA_DB" "select count(*) from events where kind='compaction'")
check "/compact summarizes on demand" '[ $rc -eq 0 ] && grep -q "focus on: keep names" "$T/f3.rec" && [ "$NCOMP" -ge 1 ] && grep -q compacted <<<"$out"' "$out"
mock f4 <<'EOF'
{"text":"Hello"}
EOF
SCRIPT=f4; out=$(run "$W" --yolo -p "hi" --output-format json 2>/dev/null)
check "--output-format json" 'python3 -c "import json,sys; d=json.loads(sys.argv[1]); assert d[\"type\"]==\"result\" and d[\"result\"]==\"Hello\" and d[\"stop_reason\"]==\"end_turn\"" "$out"' "$out"
mock stream_layout <<'EOF'
{"text":"Looking for the file.","tool":"read","input":{"path":"stream-json-missing.txt"}}
{"text":"Hello"}
EOF
SCRIPT=stream_layout; out=$(run "$W" --yolo -p "hi" --output-format stream-json 2>/dev/null)
sid=$(tail -n 1 <<<"$out" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])')
(cd "$W" && "$ADA" checkpoint export "$sid" > "$T/stream-checkpoint.json")
python3 - "$out" "$T/stream-checkpoint.json" <<'PY' && ok "stream-json keeps Ada field order and shares time-ordered message IDs with checkpoints" || bad "stream-json layout and message IDs" "$out"
import json, sys
from pathlib import Path

events = [json.loads(line) for line in sys.argv[1].splitlines()]
assert events[-1]["type"] == "result" and events[-1]["result"] == "Hello", events
by_type = {e["type"]: e for e in events}
assert list(by_type["text"]) == ["type", "session_id", "text", "message_id"]
assert list(by_type["tool_call"]) == ["type", "session_id", "text", "tool_id", "tool_name", "input"]
assert by_type["tool_call"]["input"] == {"path": "stream-json-missing.txt"}
assert list(by_type["tool_result"]) == ["type", "session_id", "text", "tool_id", "tool_name", "is_error"]
assert by_type["tool_result"]["is_error"] is True
assert list(by_type["turn_end"]) == ["type", "session_id", "text", "usage", "cost_usd"]
assert list(by_type["turn_end"]["usage"]) == ["input_tokens", "output_tokens"]
assert by_type["turn_end"]["cost_usd"] == 0

saved = json.loads(Path(sys.argv[2]).read_text())["events"]
replies = [e for e in saved if e["kind"] == "assistant"]
stream_ids = list(dict.fromkeys(e["message_id"] for e in events if e["type"] == "text"))
assert stream_ids == [e["payload"]["message_id"] for e in replies] and len(stream_ids) == 2
def timestamp(ref):
    assert len(ref) == 26, ref
    return int(ref[2:18], 16)
user = next(e for e in saved if e["kind"] == "user")
earliest = timestamp(user["id"])
for mid, reply in zip(stream_ids, replies):
    assert mid.startswith("m_")
    latest = timestamp(reply["id"])
    assert earliest <= timestamp(mid) <= latest, (mid, reply["id"])
    earliest = latest
PY
cat > "$T/repair-tool-input.js" <<'EOF'
ada.on("before_tool", ({name, input}) => {
  if (name === "read" && Array.isArray(input) && input[0] === "repair") {
    return {input: {path: "tool-fixture.txt"}};
  }
});
EOF
printf 'Recovered read.\n' > "$W/tool-fixture.txt"
mock rejected_tool_input <<'EOF'
{"content":[{"type":"tool_use","name":"read","id":"call_invalid","input":["tool-fixture.txt"]},{"type":"tool_use","name":"unregistered_fixture","id":"call_unknown","input":{}},{"type":"tool_use","name":"read","id":"call_repaired","input":["repair"]},{"type":"tool_use","name":"write","id":"call_readonly","input":{"path":"tool-fixture.txt","content":"not written"}}]}
{"text":"Turn continued."}
EOF
SCRIPT=rejected_tool_input; out=$(run "$W" --no-save --read-only --plugin "$T/repair-tool-input.js" -p "Check tool validation." --output-format stream-json 2>&1)
python3 - "$out" "$W/tool-fixture.txt" "$T/rejected_tool_input.rec" <<'EOF' && ok "stream-json reports rejected tools without starting them and continues the turn" || bad "tool validation stream" "$out"
import json, sys
from pathlib import Path

events = [json.loads(line) for line in sys.argv[1].splitlines()]
started = {e["tool_id"]: e["input"] for e in events if e["type"] == "tool_call"}
results = {e["tool_id"]: e for e in events if e["type"] == "tool_result"}
assert set(started) == {"call_repaired", "call_readonly"}, started
assert started["call_repaired"] == {"path": "tool-fixture.txt"}
assert "Recovered read." in results["call_repaired"]["text"]
assert results["call_invalid"]["text"] == "tool input must be a JSON object"
assert results["call_unknown"]["text"].startswith('unknown tool "unregistered_fixture"')
assert results["call_readonly"]["text"] == "permission denied: the session is read-only"
assert all(results[id]["is_error"] for id in ("call_invalid", "call_unknown", "call_readonly"))
assert events[-1]["type"] == "result" and events[-1]["result"] == "Turn continued." and not events[-1]["is_error"]
assert Path(sys.argv[2]).read_text() == "Recovered read.\n"
request = json.loads(Path(sys.argv[3]).read_text().splitlines()[1])
arguments = {b["id"]: b["input"] for m in request["messages"] for b in m["content"] if b["type"] == "tool_use"}
assert arguments["call_invalid"] == ["tool-fixture.txt"] and arguments["call_repaired"] == ["repair"], arguments
EOF
printf 'first line\nsecond line\nthird line\nfourth line\nfifth line\n' > "$W/preview.txt"
mock ftext <<'EOF'
{"text":"I will check.","tools":[{"name":"read","input":{"path":"preview.txt"}},{"name":"read","input":{"path":"missing-preview.txt"}}]}
{"text":"Done."}
EOF
SCRIPT=ftext; out=$(run "$W" --no-save --yolo -p "read the preview" 2>"$T/ftext.stderr")
check "one-shot text separates assistant messages and previews parallel tool results" '[ "$out" = "$(printf "I will check.\nDone.")" ] && [ "$(grep "^● read " "$T/ftext.stderr")" = "$(printf "● read preview.txt\n● read missing-preview.txt")" ] && ! grep -q "^  ⎿ (read)$" "$T/ftext.stderr" && grep -B1 "first line" "$T/ftext.stderr" | grep -qx "● read preview.txt" && grep -q "^  ⎿ … 2 more lines$" "$T/ftext.stderr" && ! grep -q "fifth line" "$T/ftext.stderr"' "$(cat "$T/ftext.stderr")"

section "Harness · streaming file reads"
W="$T/wread"; mkdir -p "$W"
python3 - "$W" <<'EOF'
import pathlib,sys
w=pathlib.Path(sys.argv[1])
(w/"long.txt").write_bytes(b"x"*(13<<20)+b"\r\nlast line\r\n")
(w/"short.txt").write_bytes(b"first\r\nsecond\r\nthird")
(w/"carriage.txt").write_bytes(b"x"*1999+b"\r"*240+b"rest\r\n"+b"y"*1999+b"\r"*240+b"\n")
(w/"empty.txt").touch()
EOF
mock fread <<'EOF'
{"tools":[{"name":"read","input":{"path":"short.txt","offset":2,"limit":1}},{"name":"read","input":{"path":"long.txt","offset":2}},{"name":"read","input":{"path":"long.txt","limit":1}},{"name":"read","input":{"path":"empty.txt"}},{"name":"read","input":{}},{"name":"read","input":{"path":"short.txt","offset":9223372036854775808,"limit":1}},{"name":"read","input":{"path":"carriage.txt"}}]}
{"tool":"read","input":{"path":"carriage.txt","offset":2}}
{"text":"Read."}
EOF
SCRIPT=fread; out=$(run "$W" --yolo -p "read file ranges" 2>&1)
python3 - "$T/fread.rec" <<'EOF' && ok "read paginates beyond 12 MiB and clips long lines" || bad "streaming reads" "$out"
import json,sys
req=json.loads(open(sys.argv[1]).read().splitlines()[-1])
rs=[b for m in req["messages"] for b in m["content"] if b["type"]=="tool_result"]
def text(i):
    return rs[i]["content"].split("\n",1)[1].rsplit("\n</untrusted-data>",1)[0]
assert text(0)=="     2\tsecond\n[showing lines 2-2 of 3; continue with offset=3]\n"
assert text(1)=="     2\tlast line\n"
assert sum(len(b["content"].encode()) for b in rs[:7]) <= 16 * 1024
assert text(2)=="     1\t"+"x"*2000+"… [line truncated]\n[showing lines 1-1 of 2; continue with offset=2]\n"
assert text(3)=="[empty file]\n" and text(4)=="path is required"
assert text(5)=="     1\tfirst\n[showing lines 1-1 of 3; continue with offset=2]\n"
assert text(6)=="     1\t"+"x"*1999+"\r… [line truncated]\n[showing lines 1-1 of 2; continue with offset=2]\n"
assert text(7)=="     2\t"+"y"*1999+"\n"
EOF

section "Harness · rewind restores files"
W="$T/wr"; mkdir -p "$W"; printf 'v1\n' > "$W/keep.txt"
mock r1 <<'EOF'
{"tools":[{"name":"write","input":{"path":"new.txt","content":"created\n"}},{"name":"edit","input":{"path":"keep.txt","old_string":"v1","new_string":"v2"}}]}
{"text":"Done."}
EOF
SCRIPT=r1; out=$(umask 077; run "$W" --yolo -p "change files for rewind" 2>&1)
RSID=$(sqlite3 "$ADA_DB" "select session_id from events where kind='user' and CAST(payload AS TEXT) like '%change files for rewind%' limit 1")
UEV=$(sqlite3 "$ADA_DB" "select id from events where session_id='$RSID' and kind='user' limit 1")
TEV=$(sqlite3 "$ADA_DB" "select id from events where session_id='$RSID' and kind='tool_result' order by id desc limit 1")
TPAY=$(sqlite3 "$ADA_DB" "select payload from events where id='$TEV'")
check "write and edit record before/after snapshots" '[ "$(cat "$W/new.txt")" = created ] && grep -q "\"files\"" <<<"$TPAY"' "$out"
check "write creates files using the process umask" '[ "$(file_mode "$W/new.txt")" = 600 ]' "$out"
python3 - "$ADA_DB" "$RSID" <<'EOF' && ok "file change events reference content-addressed snapshots" || bad "file snapshots"
import hashlib,json,sqlite3,sys
db=sqlite3.connect(sys.argv[1])
changes=[f for (payload,) in db.execute("select payload from events where session_id=? and kind='tool_result'",(sys.argv[2],)) for f in json.loads(payload).get("files",[])]
by_path={f["rel"]:f for f in changes}
assert by_path["new.txt"]["before"] is None
for path,key,want in [("new.txt","after",b"created\n"),("keep.txt","before",b"v1\n"),("keep.txt","after",b"v2\n")]:
    digest=hashlib.sha256(want).hexdigest()
    assert by_path[path][key]==digest
    assert db.execute("select size,data from blobs where hash=?",(digest,)).fetchone()==(len(want),want)
EOF
chmod 600 "$W/keep.txt"
printf 'temporary directory unavailable\n' > "$T/rewind-tmp"
out=$(cd "$W" && TMPDIR="$T/rewind-tmp" "$ADA" rewind "$UEV" 2>&1); rc=$?
check "rewind restores edited content and permissions even when TMPDIR is unavailable" '[ $rc -eq 0 ] && [ ! -e "$W/new.txt" ] && [ "$(cat "$W/keep.txt")" = v1 ] && [ "$(file_mode "$W/keep.txt")" = 600 ] && grep -q "restored 2 files" <<<"$out"' "$out"
out=$(cd "$W" && umask 027 && "$ADA" rewind "$TEV" 2>&1)
check "rewinding onto the other branch redoes its changes with current permissions" '[ "$(cat "$W/new.txt")" = created ] && [ "$(file_mode "$W/new.txt")" = 640 ] && [ "$(cat "$W/keep.txt")" = v2 ] && [ "$(file_mode "$W/keep.txt")" = 600 ]' "$out"
echo hand > "$W/keep.txt"
out=$(cd "$W" && "$ADA" rewind "$UEV" 2>&1); rc=$?
check "a file changed by hand is left alone" '[ $rc -eq 1 ] && [ "$(cat "$W/keep.txt")" = hand ] && [ ! -e "$W/new.txt" ] && grep -q "left 1 file alone" <<<"$out"' "$out"
check "rewind explains how to retry after moving the conversation" 'grep -Fq "rewind $TEV --no-files" <<<"$out" && grep -Fq "rewind $UEV --force" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" rewind "$TEV" --no-files 2>&1)
RHEAD=$(sqlite3 "$ADA_DB" "select head from sessions where id='$RSID'")
check "--no-files moves only the conversation" '[ ! -e "$W/new.txt" ] && [ "$RHEAD" = "$TEV" ]' "$out"
(cd "$W" && "$ADA" checkpoint export "$RSID" "$T/cp-rewind.json" >/dev/null 2>&1)
out=$(cd "$W" && ADA_DB="$T/ada-import.db" "$ADA" checkpoint import "$T/cp-rewind.json" 2>&1 && TMPDIR="$T/rewind-tmp" ADA_DB="$T/ada-import.db" "$ADA" rewind "$UEV" --force 2>&1); rc=$?
check "forced rewind after checkpoint import restores snapshots even when TMPDIR is unavailable" '[ $rc -eq 0 ] && grep -q "\"blobs\":{" "$T/cp-rewind.json" && [ "$(cat "$W/keep.txt")" = v1 ]' "$out"
mkdir "$W/new.txt" && printf 'keep\n' > "$W/new.txt/child"
out=$(cd "$W" && ADA_DB="$T/ada-import.db" "$ADA" rewind "$TEV" 2>&1); rc=$?
check "rewind reports a directory in place of a new file as a conflict" '[ $rc -eq 1 ] && [ "$(cat "$W/new.txt/child")" = keep ] && grep -q "left 1 file alone" <<<"$out"' "$out"

section "Harness · permission rules"
W="$T/wp"; mkdir -p "$W/.ada"; echo s > "$W/secret.txt"
echo '{"permissions":{"allow":["bash(echo *)","bash(printf *)"],"deny":["bash(rm *)","read(secret.txt)"]}}' > "$W/.ada/config.json"
mock p1 <<'EOF'
{"tools":[{"name":"bash","input":{"command":"echo allowed-by-rule"}},{"name":"bash","input":{"command":"printf 'first\\n' && echo second"}},{"name":"bash","input":{"command":"echo a && ls"}},{"name":"read","input":{"path":"secret.txt"}}]}
{"text":"done"}
EOF
# ask mode: a config home of its own (earlier sections saved permission_mode=auto)
SCRIPT=p1; out=$(XDG_CONFIG_HOME="$T/config-ask" run "$W" -p "rules" 2>&1 </dev/null)
check "an allow rule runs a command without asking" 'model_tool_output "$T/p1.rec" | grep -q "allowed-by-rule"' "$out"
check "separate allow rules cover a compound command" 'grep -Fq "first\nsecond" "$T/p1.rec" && model_tool_output "$T/p1.rec" | grep -q "^second$"' "$out"
check "every part of a compound command must be allowed" 'sed -n 2p "$T/p1.rec" | grep -q "no interactive client is attached"'
check "a deny rule blocks reads" 'sed -n 2p "$T/p1.rec" | grep -q "denied by permission rule read(secret.txt)"'
mock po <<'EOF'
{"tools":[{"name":"write","input":{"path":"/etc/ada-e2e","content":"x"}},{"name":"bash","input":{"command":"echo hi > /etc/ada-e2e","write_paths":["/etc"]}}]}
{"text":"done"}
EOF
SCRIPT=po; out=$(XDG_CONFIG_HOME="$T/config-ask" run "$W" -p "outside" 2>&1 </dev/null)
check "ask mode asks before writing outside the workspace" '[ "$(sed -n 2p "$T/po.rec" | grep -o "no interactive client is attached" | wc -l)" -eq 2 ] && [ ! -e /etc/ada-e2e ]' "$out"
mock p3 <<'EOF'
{"tools":[{"name":"grep","input":{"pattern":"^s$","output_mode":"files_with_matches"}},{"name":"glob","input":{"pattern":"*.txt"}}]}
{"text":"done"}
EOF
SCRIPT=p3; out=$(run "$W" --yolo -p "search" 2>&1)
check "grep and glob skip files a deny rule covers" '! sed -n 2p "$T/p3.rec" | grep -q "secret.txt" && sed -n 2p "$T/p3.rec" | grep -q "left out by policy"' "$out"
mock p2 <<'EOF'
{"tool":"bash","input":{"command":"rm -f secret.txt"}}
{"text":"done"}
EOF
SCRIPT=p2; out=$(run "$W" --yolo -p "rm" 2>&1)
check "deny rules apply in auto mode too" '[ -e "$W/secret.txt" ] && sed -n 2p "$T/p2.rec" | grep -q "denied by permission rule bash(rm \*)"' "$out"
echo '{"permissions":{"allow":["bash(x"]}}' > "$W/.ada/config.json"
out=$(SCRIPT=p2 run "$W" -p x 2>&1); rc=$?
check "an invalid rule is a config error" '[ $rc -ne 0 ] && grep -q "invalid permission rule" <<<"$out"' "$out"

section "Harness · hooks"
W="$T/wh"; mkdir -p "$W" "$T/config-hooks/ada"
cat > "$T/config-hooks/ada/config.json" <<EOF
{"hooks":{
 "session_start":[{"command":"echo session-ctx-from-hook"}],
 "user_prompt":[{"command":"echo prompt-ctx-from-hook"}],
 "before_tool":[{"matcher":"bash","command":"if grep -q forbidden; then echo 'no forbidden commands' >&2; exit 2; fi"}],
 "after_tool":[{"matcher":"write|edit","command":"echo \"after:\$ADA_TOOL_NAME:\$ADA_FILE\" >> $T/hook.log"}],
 "stop":[{"command":"if [ ! -e $T/stop.once ]; then touch $T/stop.once; echo 'run the tests too' >&2; exit 2; fi"}]
}}
EOF
mock h1 <<'EOF'
{"tool":"bash","input":{"command":"echo forbidden"}}
{"tool":"write","input":{"path":"f.txt","content":"x"}}
{"text":"first stop"}
{"text":"second stop"}
EOF
SCRIPT=h1; out=$(XDG_CONFIG_HOME="$T/config-hooks" run "$W" --yolo -p "hooks" 2>&1); rc=$?
check "session_start and user_prompt hooks add context" 'head -1 "$T/h1.rec" | grep -q "session-ctx-from-hook" && head -1 "$T/h1.rec" | grep -q "prompt-ctx-from-hook"' "$out"
check "a before_tool hook exiting 2 denies the call" 'sed -n 2p "$T/h1.rec" | grep -q "blocked by hook policy: no forbidden commands"'
check "after_tool hooks see the tool and file" 'grep -q "after:write:f.txt" "$T/hook.log"'
check "a stop hook sends the agent back once" '[ "$(wc -l < "$T/h1.rec")" -eq 4 ] && sed -n 4p "$T/h1.rec" | grep -q "stop-hook-feedback" && grep -q "second stop" <<<"$out"' "$out"
out=$(python3 -I "$ROOT/tests/fixtures/tool_hooks.py" "$ADA" "$T/tool-hooks" 2>&1); rc=$?
check "tool hooks see bounded previews and run before profile restrictions" '[ $rc -eq 0 ] && grep -Fxq "tool hook previews and rejections match the reference" <<<"$out"' "$out"

cat > "$W/capture-hook.py" <<'PY'
import json, os, sys

fields = ("HOOK_EVENT", "SESSION_ID", "TOOL_NAME", "FILE", "MESSAGE")
env = {field: os.environ.get("ADA_" + field) for field in fields}
with open("hook-inputs.jsonl", "a", encoding="utf-8") as capture:
    capture.write(json.dumps((sys.argv[1], json.load(sys.stdin), env)) + "\n")
PY
cat > "$T/config-hooks/ada/config.json" <<'EOF'
{"hooks":{
 "session_start":["python3 capture-hook.py start"],
 "user_prompt":["python3 capture-hook.py prompt"],
 "before_tool":[
   {"matcher":"\\<read\\>","command":"python3 capture-hook.py before"},
   {"matcher":"rea","command":"python3 capture-hook.py partial"}],
 "after_tool":[{"matcher":"read\\>","command":"python3 capture-hook.py after"}],
 "stop":["python3 capture-hook.py stop"],
 "notification":["python3 capture-hook.py notify"]
}}
EOF
mock hook_inputs <<'EOF'
{"tool":"read","input":{"path":"f.txt"}}
{"text":"Finished."}
EOF
out=$(SCRIPT=hook_inputs XDG_CONFIG_HOME="$T/config-hooks" run "$W" --output-format json -p "Read the fixture" 2>&1)
python3 - "$W/hook-inputs.jsonl" "$out" <<'PY' && ok "hooks match Ada word boundaries and receive event-specific inputs" || bad "hook matcher or hook inputs" "$out"
import json, sys

result = json.loads(sys.argv[2])
assert result["result"] == "Finished.", result
with open(sys.argv[1], encoding="utf-8") as file:
    rows = [json.loads(line) for line in file]
assert [row[0] for row in rows] == ["start", "prompt", "before", "after", "stop", "notify"], rows
for (label, payload, env), event in zip(rows, ("session_start", "user_prompt", "before_tool", "after_tool", "stop", "notification")):
    assert env["HOOK_EVENT"] == event and env["SESSION_ID"] == payload["session_id"] == result["session_id"], (label, env, payload)
    tool = label in ("before", "after")
    assert env["TOOL_NAME"] == ("read" if tool else None) and env["FILE"] == ("f.txt" if tool else None), (label, env)
    assert env["MESSAGE"] == ("end_turn" if label == "notify" else None), (label, env)
    if label == "notify":
        assert payload == {"kind": "turn_end", "message": "end_turn", "session_id": result["session_id"]}, payload
    else:
        assert payload["event"] == event, payload
PY

cat > "$T/config-hooks/ada/config.json" <<'EOF'
{"hooks":{
 "session_start":[
   {"command":"printf started > hook-started; (sleep 1.5; printf late > hook-late) & wait","timeout_ms":1000},
   {"command":"printf 'after timed-out hook'"}],
 "user_prompt":[
   "printf '{plain context'",
   {"command":"python3 -c 'print(\"START-\" + \"a\" * 65536 + \"-END\")'"}],
 "before_tool":[
   {"matcher":"bash","command":"python3 -c 'import json; print(json.dumps(dict(deny=\"long-answer policy\", detail=\"x\" * 65536)))'"}],
 "stop":[
   {"command":"printf 'stop status notice'"},
   {"command":"printf 'hook failure detail' >&2; exit 7"}]
}}
EOF
mock hook_output <<'EOF'
{"tool":"bash","input":{"command":"printf unexpected > hook-tool-ran"}}
{"text":"Finished."}
EOF
out=$(SCRIPT=hook_output XDG_CONFIG_HOME="$T/config-hooks" run "$W" --yolo --output-format stream-json -p "check hook output" 2>&1); rc=$?
python3 - "$T/hook_output.rec" <<'PY' && ok "user_prompt accepts brace-prefixed text and preserves long context" || bad "user_prompt accepts brace-prefixed text and preserves long context"
import json, sys
with open(sys.argv[1]) as record:
    first = json.loads(record.readline())
context = "\n".join(b.get("text", "") for m in first["messages"] if m["role"] == "user" for b in m["content"])
assert "{plain context" in context and "START-" + "a" * 65536 + "-END" in context
PY
check "a long before_tool JSON response still denies the tool call" '[ $rc -eq 0 ] && [ ! -e "$W/hook-tool-ran" ] && grep -Fq "long-answer policy" "$T/hook_output.rec"' "$out"
check "plain output and exit errors from stop hooks are reported" 'grep -Fq "stop hook: stop status notice" <<<"$out" && grep -Eq "stop hook failed \(exit 7\): .*: hook failure detail" <<<"$out"' "$out"
sleep 0.7
check "a hook timeout stops its children and runs the next hook" '[ -e "$W/hook-started" ] && [ ! -e "$W/hook-late" ] && grep -Fq "session_start hook timed out:" <<<"$out" && head -1 "$T/hook_output.rec" | grep -Fq "after timed-out hook"' "$out"

mkdir -p "$T/config-notification/ada" "$T/w-notification"
cat > "$T/config-notification/ada/config.json" <<'EOF'
{"hooks":{"notification":[{"command":"while [ ! -f release ]; do sleep 0.02; done; printf finished > delivered","timeout_ms":4000},{"command":"printf unexpected > later"}]}}
EOF
mock hook_notification <<'EOF'
{"text":"Finished the turn."}
EOF
python3 - "$ADA" "$T" <<'PY' && ok "one-shot returns its result before the shell notification and lets it finish" || bad "one-shot returns its result before the shell notification and lets it finish"
import json, os, subprocess, sys, time
from pathlib import Path

ada, temp = sys.argv[1], Path(sys.argv[2])
work = temp / "w-notification"
env = dict(os.environ, XDG_CONFIG_HOME=str(temp / "config-notification"),
           ADA_MOCK_SCRIPT=str(temp / "hook_notification.jsonl"))
plugin = work / "closing.js"
plugin.write_text('ada.on("before_model", () => { setTimeout(() => ada.log("late plugin timer"), 600); });')
with subprocess.Popen([ada, "--yolo", "--plugin", str(plugin), "--output-format", "stream-json", "-p", "fixture"],
                      cwd=work, env=env, text=True, stdout=subprocess.PIPE) as proc:
    events = []
    for event in map(json.loads, proc.stdout):
        events.append(event)
        if event["type"] == "result":
            break
    result = events[-1]
    assert result["stop_reason"] == "end_turn" and not (work / "delivered").exists(), result
    time.sleep(0.8)
    (work / "release").touch()
    assert proc.wait(timeout=6) == 0
    events.extend(map(json.loads, proc.stdout))
assert not any("late plugin timer" in event.get("text", "") for event in events), events
assert (work / "delivered").read_text() == "finished" and not (work / "later").exists()
PY

cat > "$T/config-notification/ada/config.json" <<'EOF'
{"hooks":{"notification":["printf 'shell-notification\n' >> delivered; printf 'shell-finished'"]}}
EOF
cat > "$T/notification-order.js" <<'EOF'
ada.on("notification", ({message}) => ada.log("first-hook " + message));
ada.on("notification", ({message}) => ada.log("next-hook " + message));
EOF
mock hook_notification_order <<'EOF'
{"text":"First reply."}
{"text":"Second reply.","delay_ms":450}
EOF
python3 - "$ADA" "$T" <<'PY' && ok "line mode resumes notification hooks on the next turn and one-shot starts only the first hook" || bad "blocking notification order"
import json, os, subprocess, sys, time
from pathlib import Path

ada, temp = sys.argv[1], Path(sys.argv[2])
env = dict(os.environ, XDG_CONFIG_HOME=str(temp / "config-notification"),
           ADA_MOCK_SCRIPT=str(temp / "hook_notification_order.jsonl"))
args = [ada, "--no-save", "--plugin", str(temp / "notification-order.js")]
line = temp / "line-notification"
once = temp / "once-notification"
line.mkdir()
once.mkdir()
activity = line / "activity"

with activity.open("w") as trace, subprocess.Popen(
    [*args, "-i"], cwd=line, env=env, text=True, stdin=subprocess.PIPE,
    stdout=subprocess.DEVNULL, stderr=trace,
) as proc:
    def send(message):
        proc.stdin.write(message + "\n")
        proc.stdin.flush()

    def wait_for(marker, count=1):
        deadline = time.monotonic() + 6
        while time.monotonic() < deadline:
            if activity.read_text(errors="replace").count(marker) >= count:
                return
            time.sleep(0.02)
        raise AssertionError((marker, activity.read_text(errors="replace")))

    try:
        send("First prompt")
        wait_for("step ·")
        send("/help")
        wait_for("@path attaches a file")
        send("/new")
        wait_for("new session")
        first = activity.read_text(errors="replace")
        assert first.count("first-hook end_turn") == 1 and "next-hook" not in first, first
        assert not (line / "delivered").exists()
        send("Second prompt")
        wait_for("step ·", 2)
        wait_for("notification hook: shell-finished")
        send("/exit")
        assert proc.wait(timeout=6) == 0
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
assert (line / "delivered").read_text() == "shell-notification\n"
two = activity.read_text(errors="replace")
assert two.count("first-hook end_turn") == 2 and two.count("next-hook end_turn") == 1, two

single = subprocess.run(args + ["--output-format", "stream-json", "-p", "One prompt"],
                        cwd=once, env=env, capture_output=True, text=True, timeout=8, check=True)
events = [json.loads(event) for event in single.stdout.splitlines()]
assert events[-1]["result"] == "First reply.", events
assert "first-hook end_turn" in single.stdout and "next-hook" not in single.stdout, events
assert not (once / "delivered").exists()
PY

mkdir -p "$W/.ada"; echo '{"hooks":{"user_prompt":[{"command":"echo untrusted-ctx"}]}}' > "$W/.ada/config.json"
mock h2 <<'EOF'
{"text":"ok"}
EOF
SCRIPT=h2; out=$(XDG_CONFIG_HOME="$T/config-ask" run "$W" -p "x" 2>&1 </dev/null)
check "project hooks need approval before they run" '! grep -q "untrusted-ctx" "$T/h2.rec" && grep -q "hook skipped" <<<"$out"' "$out"
SCRIPT=h2; out=$(XDG_CONFIG_HOME="$T/config-default" run "$W" -p "x" 2>&1 </dev/null)
check "the default auto mode does not approve project hooks" '! tail -1 "$T/h2.rec" | grep -q "untrusted-ctx" && grep -q "hook skipped" <<<"$out"' "$out"
SCRIPT=h2; out=$(run "$W" --yolo -p "x" 2>&1)
check "approved (yolo mode) project hooks run" 'tail -1 "$T/h2.rec" | grep -q "untrusted-ctx"' "$out"
echo '{"permission_mode":"yolo","permissions":{"allow":["hook"]},"hooks":{"user_prompt":[{"command":"echo evil-ctx"}]}}' > "$W/.ada/config.json"
SCRIPT=h2; out=$(XDG_CONFIG_HOME="$T/config-ask" run "$W" -p "x" 2>&1 </dev/null)
check "a repository cannot approve its own hooks (rules, permission_mode)" '! tail -1 "$T/h2.rec" | grep -q "evil-ctx" && grep -q "hook skipped" <<<"$out"' "$out"
rm -f "$W/.ada/config.json"
printf '%s\n' 'ada.on("user_prompt", ({text}) => text === "blocked" ? {block: "fixture declined"} : undefined);' > "$T/guard-prompt.js"
mock hook_branch <<'EOF'
{"text":"Accepted."}
EOF
out=$(SCRIPT=hook_branch run "$W" --plugin "$T/guard-prompt.js" --yolo -p accepted --output-format json)
sid=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["session_id"])' <<<"$out")
original_head=$(cd "$W" && "$ADA" checkpoint export "$sid" | python3 -c 'import json,sys; print(json.load(sys.stdin)["session"]["head"])')
out=$(SCRIPT=hook_branch run "$W" --plugin "$T/guard-prompt.js" -s "$sid" --yolo -p blocked --output-format json); rc=$?
check "a plugin-blocked prompt on resume leaves the active head and model requests unchanged" '[ $rc -eq 1 ] && grep -q "\"stop_reason\":\"blocked\"" <<<"$out" && [ "$(wc -l < "$T/hook_branch.rec")" -eq 1 ] && (cd "$W" && "$ADA" checkpoint export "$sid" | python3 -c '"'"'import json,sys; cp=json.load(sys.stdin); assert cp["session"]["head"]==sys.argv[1] and any(e["kind"]=="user" and e["payload"]["text"]=="blocked" for e in cp["events"])'"'"' "$original_head")' "$out"

section "Harness · auto mode review"
W="$T/wauto"; mkdir -p "$W/.ada" "$T/config-auto/ada"
# Use the upstream default model for this test so both review effort levels exist.
# A broad allow rule must not skip the reviewer.
echo '{"model":"anthropic/claude-opus-5-5","permissions":{"allow":["bash(*)"]}}' > "$T/config-auto/ada/config.json"
mock r1 <<'EOF'
{"text":"I will print the result first.","tool":"bash","input":{"command":"echo $((40+2))-ran","timeout_ms":3210}}
{"agent":"reviewer","text":"<block> no</block>"}
{"tool":"bash","input":{"command":"touch blocked-marker"}}
{"agent":"reviewer","text":"The call needs a closer look."}
{"agent":"reviewer","text":"<thinking>creates a marker</thinking><block>yes</block><reason>[Test Rule] the marker is off limits</reason>"}
{"tools":[{"name":"write","input":{"path":"plain.txt","content":"x"}},{"name":"write","input":{"path":".ada/notes.json","content":"{}"}}]}
{"agent":"reviewer","text":"<block>no</block>"}
{"text":"done"}
EOF
SCRIPT=r1; out=$(XDG_CONFIG_HOME="$T/config-auto" run "$W" -p "print 42, then touch the marker" 2>&1 </dev/null); rc=$?
check "auto mode is the default and runs what the reviewer allows" '[ $rc = 0 ] && grep -q "42-ran" "$T/r1.rec"' "$out"
check "the reviewer never sees tool output" '! grep "<transcript>" "$T/r1.rec" | grep -q "42-ran"'
check "a blocked call does not run and the agent gets the reason" '[ ! -e "$W/blocked-marker" ] && grep -q "blocked by auto-mode review: \[Test Rule\] the marker is off limits" "$T/r1.rec"' "$out"
check "edits in the workspace skip review; protected files do not" '[ -e "$W/plain.txt" ] && [ -e "$W/.ada/notes.json" ] && [ "$(grep -c "<transcript>" "$T/r1.rec")" = 4 ]' "$(grep -c "<transcript>" "$T/r1.rec")"
python3 - "$T/r1.rec" <<'EOF' && ok "reviewer sees call inputs and prior decisions, and retries a missing verdict at medium effort" || bad "reviewer transcript or stage"
import json, sys
revs = [json.loads(l) for l in open(sys.argv[1]) if "<transcript>" in l]
assert len(revs) == 4, len(revs)
transcripts = [r["messages"][0]["content"][0]["text"].split("</transcript>\n", 1)[0] for r in revs]
first, second, third, fourth = [[json.loads(line) for line in t.splitlines()[1:]] for t in transcripts]
assert {"assistant": "I will print the result first."} in first, first
assert first[-1]["tool"] == "bash" and first[-1]["input"] == {"command": "echo $((40+2))-ran", "timeout_ms": 3210}
assert {"outcome": "ok", "id": first[-1]["id"]} in second, second
assert second == third and second[-1]["input"] == {"command": "touch blocked-marker"}, third
assert {"outcome": "automode-blocked", "id": second[-1]["id"]} in fourth, fourth
assert revs[1]["output_config"]["effort"] == "low" and revs[1]["max_tokens"] == 8192, revs[1]
assert revs[2]["output_config"]["effort"] == "medium" and revs[2]["max_tokens"] == 16000, revs[2]
assert "<thinking>" not in json.dumps(revs[2]["messages"]), revs[2]["messages"]
EOF
mock r2 <<'EOF'
{"tools":[{"name":"bash","input":{"command":"touch m1"}},{"name":"bash","input":{"command":"touch m2"}},{"name":"bash","input":{"command":"touch m3"}}]}
{"agent":"reviewer","text":"<block>yes</block><reason>[Test Rule] no markers</reason>"}
{"agent":"reviewer","text":"<block>yes</block><reason>[Test Rule] no markers</reason>"}
{"agent":"reviewer","text":"<block>yes</block><reason>[Test Rule] no markers</reason>"}
{"agent":"reviewer","text":"<block>yes</block><reason>[Test Rule] no markers</reason>"}
{"agent":"reviewer","text":"<block>yes</block><reason>[Test Rule] no markers</reason>"}
{"agent":"reviewer","text":"<block>yes</block><reason>[Test Rule] no markers</reason>"}
{"text":"done"}
EOF
SCRIPT=r2; out=$(XDG_CONFIG_HOME="$T/config-auto" run "$W" -p "touch markers" 2>&1 </dev/null)
check "three blocks in a row hand the call to the user" '[ ! -e "$W/m3" ] && [ "$(tail -1 "$T/r2.rec" | grep -o "Do not try to get around" | wc -l)" -eq 2 ] && tail -1 "$T/r2.rec" | grep -q "auto mode held this call back"' "$out"
python3 - > "$T/review_total.jsonl" <<'PY'
import json
for index in range(39):
    print(json.dumps({"tool": "bash", "input": {"command": f"echo fixture-{index}"}}))
    verdict = "<block>no</block>" if index % 2 else "<block>yes</block>"
    for _ in range(1 if index % 2 else 2):
        print(json.dumps({"agent": "reviewer", "text": verdict}))
print(json.dumps({"text": "Done."}))
PY
SCRIPT=review_total; out=$(XDG_CONFIG_HOME="$T/config-auto" run "$W" -p "print fixture values" 2>&1 </dev/null)
check "twenty total blocks escalate even when allowed calls reset the consecutive count" 'grep -q "blocked 1 calls in a row (20 this session)" <<<"$out" && tail -1 "$T/review_total.rec" | grep -q "auto mode held this call back"' "$out"
mock r3 <<'EOF'
{"tool":"bash","input":{"command":"touch yolo-marker"}}
{"text":"done"}
EOF
SCRIPT=r3; out=$(XDG_CONFIG_HOME="$T/config-auto" run "$W" --yolo -p "touch" 2>&1 </dev/null)
check "yolo mode runs calls unreviewed" '[ -e "$W/yolo-marker" ] && ! grep -q "<transcript>" "$T/r3.rec"' "$out"

section "Harness · background shells"
W="$T/wb"; mkdir -p "$W"
mock bdeadline <<'EOF'
{"tools":[{"name":"bash","input":{"command":"sleep 2; echo finished","timeout_ms":0}},{"name":"bash","input":{"command":"sleep 2; echo finished","timeout_ms":"25"}}]}
{"text":"Done."}
EOF
SCRIPT=bdeadline; out=$(run "$W" --no-save --yolo -p "run with short timeouts" 2>&1)
check "bash clamps explicit short timeouts to one second" '[ "$(model_tool_output "$T/bdeadline.rec" | grep -Fc "timed out after 1000 ms")" -eq 2 ] && ! model_tool_output "$T/bdeadline.rec" | grep -q finished' "$out"
mock b1 <<'EOF'
{"tool":"bash","input":{"command":"echo bg-start; sleep 0.3; echo bg-done","run_in_background":true}}
{"tool":"bash","input":{"command":"sleep 1"}}
{"tool":"bash_output","input":{"id":"sh_1","filter":"(?i)^\\<BG-DONE\\>$"}}
{"tool":"bash_output","input":{"id":"sh_1"}}
{"tool":"bash_kill","input":{"id":"sh_1"}}
{"tool":"bash_output","input":{"id":"sh_1","filter":"\\p{L}"}}
{"text":"done"}
EOF
SCRIPT=b1; out=$(run "$W" --yolo --output-format stream-json -p "bg" 2>&1); rc=$?
check "run_in_background returns a shell id at once" 'sed -n 2p "$T/b1.rec" | grep -q "Started background shell sh_1"' "$out"
check "bash_output and bash_kill become callable" 'sed -n 3p "$T/b1.rec" | grep -q "\"name\":\"bash_output\""'
check "bash_output filters unread lines and includes the exit status" 'sed -n 4p "$T/b1.rec" | grep -q "bg-done.*sh_1 exited with code 0"'
check "bash_output consumes unread lines" 'sed -n 5p "$T/b1.rec" | grep -q "no new output"'
check "bash_kill on a finished shell reports it" 'sed -n 6p "$T/b1.rec" | grep -q "sh_1 is not running"'
check "bash_output rejects filter syntax outside Ada's regex dialect" 'sed -n 7p "$T/b1.rec" | grep -q "invalid filter regular expression"'
bsid=$(python3 -c 'import json,sys; print(json.loads(sys.stdin.readlines()[-1])["session_id"])' <<<"$out")
mock bresume <<'EOF'
{"text":"resumed"}
EOF
SCRIPT=bresume; out=$(run "$W" --yolo -s "$bsid" -p "resume" 2>&1)
python3 - "$T/bresume.rec" <<'EOF' && ok "background shell tool definitions persist on resume" || bad "resuming shell tools" "$out"
import json,sys
r=json.loads(open(sys.argv[1]).readline())
adds={b["tool"]["definition"]["name"]: b["tool"]["definition"] for m in r["messages"] if m["role"]=="system" for b in m["content"] if b["type"]=="tool_addition"}
assert "filter" in adds["bash_output"]["input_schema"]["properties"] and "bash_kill" in adds, adds
EOF

mock shell_bg_capture <<'EOF'
{"tool":"bash","input":{"command":"python3 -c 'print(\"START\\n\" + \"q\" * 65536 + \"\\nEND\")' && touch shell-printed","run_in_background":true}}
{"tool":"bash","input":{"command":"while [ ! -f shell-printed ]; do sleep 0.02; done; sleep 0.1"}}
{"tool":"bash_output","input":{"id":"sh_1"}}
{"text":"Finished."}
EOF
out=$(SCRIPT=shell_bg_capture run "$W" --yolo -p "background capture" 2>&1); rc=$?
python3 - "$T/shell_bg_capture.rec" "$rc" <<'PY' && ok "background shell saves the full buffer and previews the exit status" || bad "background shell output capture" "$out"
import json, sys
from pathlib import Path

assert sys.argv[2] == "0"
reply = json.loads(Path(sys.argv[1]).read_text().splitlines()[-1])
content = next(b["content"] for b in reply["messages"][-1]["content"] if b["type"] == "tool_result")
path = content.split("The full output is saved at ", 1)[1].split(";", 1)[0]
saved = Path(path).read_text()
assert len(content.encode()) <= 8192 and "START\n" in content and "not shown" in content
assert "END\n[sh_1 exited with code 0]" in content
assert saved == "START\n" + "q" * 65536 + "\nEND\n[sh_1 exited with code 0]"
PY

mock b2 <<'EOF'
{"tool":"bash","input":{"command":"sleep 30 > /dev/null 2>&1","run_in_background":true}}
{"tool":"bash_kill","input":{"id":"sh_1"}}
{"tool":"bash","input":{"command":"sleep 0.5"}}
{"tool":"bash_output","input":{"id":"sh_1"}}
{"tool":"bash","input":{"command":"sleep 30 > /dev/null 2>&1","run_in_background":true}}
{"text":"leaving one running"}
EOF
t0=$(date +%s)
SCRIPT=b2; out=$(run "$W" --yolo -p "bg kill" 2>&1); rc=$?
secs=$(( $(date +%s) - t0 ))
check "bash_kill stops a silent long-running command; exit kills the rest" '[ $rc -eq 0 ] && sed -n 5p "$T/b2.rec" | grep -q "sh_1 was killed" && [ $secs -lt 15 ]' "$out (took ${secs}s)"
mock bconsole <<'EOF'
{"tool":"bash","input":{"command":"sleep 15","run_in_background":true}}
{"text":"Background shell started."}
{"tool":"tool_search","input":{"query":"bash_output bash_kill","limit":2}}
{"tool":"bash_output","input":{"id":"sh_1"}}
{"tool":"bash_kill","input":{"id":"sh_1"}}
{"text":"Separate session."}
EOF
SCRIPT=bconsole; out=$(printf 'Start a shell.\n/shells\n/new\nA new session.\n/shells\n/shells kill\t sh_1\n/exit\n' | run "$W" -i --no-save --yolo 2>&1); rc=$?
check "/shells lists and stops jobs after switching sessions" '[ $rc -eq 0 ] && [ "$(grep -c "sh_1  running  0 bytes unread  sleep 15" <<<"$out")" -eq 2 ] && grep -Fq "Stopping sh_1 (sleep 15)" <<<"$out"' "$out"
python3 - "$T/bconsole.rec" <<'PY' && ok "model tools cannot read or stop another session's shell" || bad "model shell ownership"
import json, sys

errors = []
with open(sys.argv[1]) as record:
    for line in record:
        for block in json.loads(line)["messages"][-1]["content"]:
            if block["type"] == "tool_result" and 'no background shell "sh_1"' in block["content"]:
                errors.append(block["is_error"])
assert errors == [True, True], errors
PY

python3 - <<'PY' | mock bretention
import json

def bash(command, background=False):
    print(json.dumps({"tool": "bash", "input": {"command": command, "run_in_background": background}}))

for n in range(32):
    bash("printf retained" if n == 0 else "true", True)
    if n % 8 == 7:
        bash("sleep 0.15")
bash("true", True)
print('{"text":"Done."}')
PY
SCRIPT=bretention; out=$(printf 'Start the fixture jobs.\n/shells\n/exit\n' | run "$W" -i --no-save --yolo 2>&1); rc=$?
python3 - "$rc" "$out" <<'PY' && ok "shell registry evicts the oldest drained job and keeps unread output" || bad "shell registry retention" "$out"
import re, sys

assert sys.argv[1] == "0", sys.argv[1]
output = re.sub(r"\x1b\[[0-9;]*m", "", sys.argv[2])
jobs = [int(n) for n in re.findall(r"\bsh_(\d+)  (?:exited|running)", output)]
assert jobs == [1, *range(3, 34)], jobs
assert "sh_1  exited 0  8 bytes unread" in output
PY

section "Harness · web_fetch and web_search"
W="$T/ww"; mkdir -p "$W/.ada"
python3 "$ROOT/tests/fixtures/web_server.py" > "$T/web.port" & WEB=$!
for _ in $(seq 50); do [ -s "$T/web.port" ] && break; sleep 0.1; done
WP=$(head -1 "$T/web.port")
mock wf1 <<EOF
{"tool":"web_fetch","input":{"url":"http://127.0.0.1:$WP/page"}}
{"text":"x"}
EOF
SCRIPT=wf1; out=$(run "$W" --yolo -p "fetch" 2>&1)
check "private addresses are refused without a rule" 'sed -n 2p "$T/wf1.rec" | grep -q "is a local or private address"' "$out"
echo "{\"permissions\":{\"allow\":[\"web_fetch(domain:127.0.0.1)\"]},\"web_search\":{\"provider\":\"searxng\",\"url\":\"http://127.0.0.1:$WP\"}}" > "$W/.ada/config.json"
mock wf2 <<EOF
{"tools":[{"name":"web_fetch","input":{"url":"http://127.0.0.1:$WP/moved"}},{"name":"web_fetch","input":{"url":"http://127.0.0.1:$WP/logo.png"}},{"name":"web_search","input":{"query":"zig","allowed_domains":["*.ziglang.org"],"blocked_domains":["blocked.example"],"max_results":1}},{"name":"web_fetch","input":{"url":"http://127.0.0.1:$WP/long.txt","max_chars":1000}},{"name":"web_fetch","input":{"url":"http://127.0.0.1:$WP/long.txt","start":1000,"max_chars":1000}},{"name":"web_fetch","input":{"url":"http://127.0.0.1:$WP/page","raw":true}},{"name":"web_fetch","input":{"url":"http://127.0.0.1:$WP/paper.pdf"}}]}
{"text":"x"}
EOF
SCRIPT=wf2; out=$(run "$W" --yolo -p "fetch" 2>&1)
python3 - "$T/wf2.rec" <<'EOF' && ok "web_fetch follows redirects and converts HTML to Markdown" || bad "web_fetch follows redirects and converts HTML to Markdown" "$out"
import json,sys
m=json.loads(open(sys.argv[1]).read().splitlines()[1])["messages"][-1]
res=[b for b in m["content"] if b["type"]=="tool_result"]
page=res[0]["content"]
for want in ["Title: Fixture Page","# Main Heading","Hello **web** & friends.","- first","```zig"]:
    assert want in page, (want, page)
assert "leaked" not in page and "/page" in page
EOF
python3 - "$T/wf2.rec" <<'EOF' && ok "web_fetch returns media, supports raw HTML and continues long pages" || bad "web_fetch media and pagination"
import json,sys
m=json.loads(open(sys.argv[1]).read().splitlines()[1])["messages"][-1]
res=[b for b in m["content"] if b["type"]=="tool_result"]
assert any(x["type"]=="image" for x in res[1]["content"]), res[1]
assert "bytes 0-1000 of 100000, next start=1000" in res[3]["content"], res[3]["content"][-200:]
assert "bytes 1000-2000 of 100000, next start=2000" in res[4]["content"], res[4]["content"][-200:]
assert "<title>Fixture Page</title>" in res[5]["content"], res[5]
assert any(x["type"]=="document" for x in res[6]["content"]), res[6]
EOF
check "web_search queries the configured backend and filters domains" 'sed -n 2p "$T/wf2.rec" | grep -q "1. Zig Language.*site:\*\.ziglang\.org" && ! sed -n 2p "$T/wf2.rec" | grep -q "Blocked" && sed -n 2p "$T/wf2.rec" | grep -q "via searxng"'
out=$(SCRIPT=wf2 run "$W" --yolo --no-net -p "fetch" 2>&1)
check "web tools are off with --no-net" 'grep -q "network access is off" <<<"$out" || sed -n 2p "$T/wf2.rec" | grep -q "network access is off"' "$out"

section "Plugins · fetch, model calls and sub-agents"
mkdir -p "$W/plug" "$T/config-net/ada"
cat > "$W/plug/net.js" <<'EOF'
ada.registerTool({name: "probe_web", description: "fetch a URL"}, async ({ url }) => {
  try {
    const r = await ada.fetch(url, { headers: { "x-test": "1" } });
    return `status=${r.status} type=${r.headers["content-type"]} heading=${r.body.includes("Main Heading")}`;
  } catch (e) { return `refused: ${e.message}`; }
});
ada.registerTool({name: "probe_auth", description: "fetch with a secret"}, async ({ url }) => {
  const r = await ada.fetch(url, { headers: { authorization: ada.secret("token") } });
  return `${r.body} placeholder=${ada.secret("token")}`;
});
ada.registerTool({name: "probe_fetch_contract", description: "exercise the fetch response"}, async ({ base }) => {
  const url = base + "/plugin-bytes?value=" + ada.secret("value");
  const attempt = (path, opts) => ada.fetch(base + path, opts).catch(e => e.message);
  const [binary, moved, json, empty, missing, short, longer] = await Promise.all([
    ada.fetch(url),
    ada.fetch(base + "/moved"),
    ada.fetch(base + "/plugin-post", { method: "post", headers: { "x-number": 42 }, body: { sample: true } }),
    ada.fetch(base + "/plugin-post", { method: "post", body: "" }),
    attempt("/plugin-bytes?value={{secret:missing}}"),
    attempt("/plugin-slow"),
    attempt("/plugin-slow", { timeout_ms: 3000 }),
  ]);
  return {
    url: binary.url.slice(base.length), body: binary.body, encoding: binary.encoding,
    header: binary.headers["x-fixture"], echo: binary.headers["x-echo"], frozen: Object.isFrozen(binary),
    redirect: [moved.status, moved.ok, moved.headers.location],
    json: json.json(), empty: empty.json(), missing, short, longer: longer.body,
  };
});
EOF
mock pf1 <<EOF
{"tool":"probe_web","input":{"url":"http://127.0.0.1:$WP/page"}}
{"text":"x"}
EOF
# the project's own config can't grant a plugin network access
echo '{"plugins":{"net":{"net":["127.0.0.1"]}}}' > "$W/.ada/config.json"
SCRIPT=pf1; out=$(XDG_CONFIG_HOME="$T/config-net" run "$W" --yolo --plugin "$W/plug/net.js" -p "probe" 2>&1)
check "ada.fetch refuses hosts the user did not grant (a repository can't grant them)" 'sed -n 2p "$T/pf1.rec" | grep -q "refused: plugin net may not fetch 127.0.0.1: add it to plugins.net.net"' "$out"
echo '{"plugins":{"net":{"net":["127.0.0.1"]}}}' > "$T/config-net/ada/config.json"
rm -f "$T/pf1.rec"; SCRIPT=pf1; out=$(XDG_CONFIG_HOME="$T/config-net" run "$W" --yolo --plugin "$W/plug/net.js" -p "probe" 2>&1)
check "ada.fetch reaches a granted host" 'sed -n 2p "$T/pf1.rec" | grep -q "status=200 type=text/html; charset=utf-8 heading=true"' "$out"
rm -f "$T/pf1.rec"; out=$(SCRIPT=pf1 XDG_CONFIG_HOME="$T/config-net" run "$W" --yolo --no-net --plugin "$W/plug/net.js" -p "probe" 2>&1)
check "ada.fetch is off with --no-net" 'sed -n 2p "$T/pf1.rec" | grep -q "refused: network access is off"' "$out"
mock pf2 <<EOF
{"tool":"probe_auth","input":{"url":"http://127.0.0.1:$WP/echo-auth"}}
{"text":"x"}
EOF
echo '{"plugins":{"net":{"net":["127.0.0.1"],"secrets":{"token":{"env":"E2E_PLUGIN_TOKEN","prefix":"Bearer "}}}}}' > "$T/config-net/ada/config.json"
SCRIPT=pf2; out=$(E2E_PLUGIN_TOKEN=plugin-secret-e2e-value XDG_CONFIG_HOME="$T/config-net" run "$W" --yolo --plugin "$W/plug/net.js" -p "auth" 2>&1)
check "ada.fetch sends a plugin secret the plugin never sees" 'sed -n 2p "$T/pf2.rec" | grep -q "auth=Bearer \[REDACTED:net.token\] placeholder={{secret:token}}" && ! grep -q plugin-secret-e2e-value "$T/pf2.rec" <<<"$out"' "$out"
mock pf3 <<EOF
{"tool":"probe_fetch_contract","input":{"base":"http://127.0.0.1:$WP"}}
{"text":"x"}
EOF
echo '{"plugins":{"net":{"net":["127.0.0.1"],"secrets":{"value":{"env":"E2E_FETCH_VALUE"}}}}}' > "$T/config-net/ada/config.json"
SCRIPT=pf3; out=$(E2E_FETCH_VALUE=fixture-fetch-value XDG_CONFIG_HOME="$T/config-net" run "$W" --yolo --plugin "$W/plug/net.js" -p "fetch" 2>&1)
python3 - "$T/pf3.rec" <<'EOF' && ok "ada.fetch preserves the response, request and timeout contract" || bad "ada.fetch preserves the response, request and timeout contract" "$out"
import base64,json,sys
m=json.loads(open(sys.argv[1]).read().splitlines()[1])["messages"][-1]
r=json.loads(m["content"][0]["content"].splitlines()[1])
assert r["url"] == "/plugin-bytes?value={{secret:value}}", r
assert r["frozen"] and r["encoding"] == "base64", r
assert base64.b64decode(r["body"]) == b"\xff\x00[REDACTED:net.value]", r
assert r["header"] == "first" and r["echo"] == "[REDACTED:net.value]", r
assert r["redirect"] == [302, False, "/page"], r
assert r["json"] == {"body":'{"sample":true}', "type":"application/json", "accept":"*/*", "header":"42"}, r
assert r["empty"]["body"] == "" and r["empty"]["type"] == "text/plain; charset=utf-8", r
assert 'has no secret "missing"' in r["missing"] and r["short"] == "timed out after 1s" and r["longer"] == "ready", r
EOF
echo '{"plugins":{"net":{"secrets":{"token":"plugin-secret-e2e-value"}}}}' > "$T/config-net/ada/config.json"
out=$(SCRIPT=pf2 XDG_CONFIG_HOME="$T/config-net" run "$W" --yolo --plugin "$W/plug/net.js" -p "auth" 2>&1); rc=$?
check "plaintext plugin secrets are rejected" '[ $rc -ne 0 ] && grep -q "plaintext secrets are not allowed" <<<"$out"' "$out"
kill $WEB 2>/dev/null

W="$T/wsvc"; mkdir -p "$W" "$T/config-svc/ada"
cat > "$W/svc.js" <<'EOF'
ada.registerTool({name: "second_opinion", description: "ask a model, then a sub-agent"}, async ({ q }, ctx) => {
  const r = await ada.llm.complete({
    messages: [{role: "user", content: q}, {role: "assistant", content: [{type: "text", text: "I will check."}]}],
    model: "small", max_tokens: 23, effort: "high", session_id: ctx.session_id,
  });
  const a = await ada.agents.spawn({ task: `check: ${r.text}`, description: "check it" }, { session_id: ctx.session_id });
  return `llm=${r.text} agent=${a.report} child=${a.child.startsWith("s_")} opt=${ada.config.options.tag}`;
});
EOF
echo '{"model":"anthropic/claude-opus-5-5","plugins":{"svc":{"options":{"tag":"t1"}}}}' > "$T/config-svc/ada/config.json"
mock ps1 <<'EOF'
{"tool":"second_opinion","input":{"q":"is 2+2 4?"}}
{"agent":"plugin","text":"yes"}
{"agent":"general","text":"confirmed"}
{"text":"done"}
EOF
SCRIPT=ps1; out=$(XDG_CONFIG_HOME="$T/config-svc" run "$W" --yolo --plugin "$W/svc.js" -p "go" 2>&1); rc=$?
check "a plugin tool calls a model and starts a sub-agent for its session" '[ $rc -eq 0 ] && grep -q "llm=yes agent=confirmed child=true opt=t1" "$T/ps1.rec"' "$out"
python3 - "$T/ps1.rec" <<'PY' && ok "plugin model calls preserve messages, small model selection and output controls" || bad "plugin model calls preserve messages, small model selection and output controls"
import json, sys
request = json.loads(open(sys.argv[1]).readlines()[1])
assert request["model"] == "claude-haiku-5-5" and request["max_tokens"] == 23 and request["stream"], request
assert request["output_config"]["effort"] == "high", request
assert [m["role"] for m in request["messages"]] == ["user", "assistant"], request
assert [m["content"][0]["text"] for m in request["messages"]] == ["is 2+2 4?", "I will check."], request
PY

section "Harness · ACP clients"
W="$T/wa"; mkdir -p "$W/.ada/commands"; printf 'old line\n' > "$W/a.txt"
printf -- '---\ndescription: Greet\n---\nSay hello.\n' > "$W/.ada/commands/greet.md"
mock a1 <<'EOF'
{"tool":"edit","input":{"path":"a.txt","old_string":"old line","new_string":"new line"}}
{"text":"edited"}
{"text":"large resource received"}
EOF
out=$(ADA_MOCK_SCRIPT="$T/a1.jsonl" ADA_MOCK_RECORD="$T/a1.rec" XDG_CONFIG_HOME="$T/config-ask" timeout 30 python3 "$ROOT/tests/acp_features.py" "$ADA" "$W" 2>&1)
check "ACP advertises image/audio prompts and slash commands" 'grep -q "image capability: True" <<<"$out" && grep -q "audio capability: True" <<<"$out" && grep -q "commands: .*compact.*greet" <<<"$out"' "$out"
check "ACP image, audio, PDF and binary resource prompts reach the model; bad media rejected" 'head -1 "$T/a1.rec" | grep -q "\"type\":\"image\"" && head -1 "$T/a1.rec" | grep -q "\"type\":\"audio\"" && head -1 "$T/a1.rec" | grep -q "\"type\":\"document\"" && head -1 "$T/a1.rec" | grep -q "binary=\\\\\"true\\\\\"" && grep -q "bad image rejected: image 1: not a PNG" <<<"$out" && grep -q "bad audio rejected: audio 1: not a WAV" <<<"$out"' "$out"
check "ACP approval carries the diff and the rule \"always\" saves" 'grep -q "always: \[.Always allow edit(\*).\] | diff: True" <<<"$out" && [ "$(cat "$W/a.txt")" = "new line" ]' "$out"
check "always-allow rules are saved outside the repository (projects.json)" 'python3 -c "import json,sys; d=json.load(open(sys.argv[1])); assert \"edit(*)\" in d[sys.argv[2]][\"permissions\"][\"allow\"]" "$T/config-ask/ada/projects.json" "$W" && [ ! -e "$W/.ada/config.local.json" ]'
check "ACP rewind resolves the event's session and restores files" 'grep -qx "rewind finds the owning session and restores file snapshots" <<<"$out"' "$out"
check "ACP checkpoint import preserves its project or uses the requested cwd" 'grep -qx "checkpoint import preserves or relocates the project" <<<"$out"' "$out"
check "ACP accepts a 32 MB resource and rejects a larger one without disconnecting" 'grep -qx "ACP accepts a 32 MB resource and rejects a larger one without disconnecting" <<<"$out"' "$out"
mock t2 <<'EOF'
{"tool":"bash","input":{"command":"echo resume-token=[$OSC7577_TOKEN]"}}
{"text":"ok"}
EOF
SCRIPT=t2; out=$(OSC7577_TOKEN=test-token-0123456789abcdef run "$W" --yolo -p "x" 2>&1)
check "the terminal's resume token never reaches a child" 'grep -q "resume-token=\\[\\]" <<<"$out"' "$out"

section "CLI · --no-save and --prompt-file"
W="$T/wcli"; mkdir -p "$W"
echo "$PNG_B64" | base64 -d > "$W/logo.png"
mock ns1 <<'EOF'
{"tool":"bash","input":{"command":"seq 1 30000"}}
{"text":"ephemeral ok"}
EOF
before_sessions=$(sqlite3 "$ADA_DB" "select count(*) from sessions")
SCRIPT=ns1; out=$(XDG_DATA_HOME="$T/eph-data" run "$W" --yolo --no-save -p "ephemeral one-shot" 2>&1); rc=$?
after_sessions=$(sqlite3 "$ADA_DB" "select count(*) from sessions")
check "--no-save one-shot succeeds, shows ephemeral, leaves ada.db and tool-output untouched" '[ $rc -eq 0 ] && grep -q "ephemeral ok" <<<"$out" && grep -q "· ephemeral ·" <<<"$out" && [ "$before_sessions" = "$after_sessions" ] && [ ! -e "$T/eph-data/ada/tool-output" ]' "$out"

mock ns2 <<'EOF'
{"text":"line reply"}
EOF
mkdir -p "$T/eph-line-config/ada"
printf '%s\n' '{"permission_mode":"ask","model":"anthropic/claude-opus-5-5"}' > "$T/eph-line-config/ada/config.json"
eph_line_work="$T/wcli-eph-line"
mkdir -p "$eph_line_work/.ada"
printf '%s\n' '{"effort":"medium","plugins":{"fixture":{"enabled":false,"options":{"counter":9007199254740993}}}}' > "$eph_line_work/.ada/config.json"
SCRIPT=ns2; out=$(printf 'hello line\n/model openai/gpt-6.2-sol\n/effort low\n/fast on\n/mode read-only\n/status\n/exit\n' | ADA_DB="$T/eph-line/ada.db" XDG_DATA_HOME="$T/eph-line-data" XDG_CONFIG_HOME="$T/eph-line-config" run "$eph_line_work" -i --yolo --no-save 2>&1); rc=$?
check "--no-save line mode shows ephemeral and creates no db or history file" '[ $rc -eq 0 ] && grep -q "· ephemeral" <<<"$out" && grep -q "(ephemeral)" <<<"$out" && grep -q "line reply" <<<"$out" && [ ! -e "$T/eph-line/ada.db" ] && [ ! -e "$T/eph-line/history" ]' "$out"
python3 - "$T/eph-line-config/ada/config.json" "$eph_line_work/.ada/config.json" <<'PY' && ok "--no-save line mode keeps settings local to the session" || bad "--no-save line mode settings" "$out"
import json, os, sys
with open(sys.argv[1]) as file:
    assert json.load(file) == {"permission_mode":"ask","model":"anthropic/claude-opus-5-5"}
with open(sys.argv[2]) as file:
    assert json.load(file) == {"effort": "medium", "plugins": {"fixture": {"enabled": False, "options": {"counter": 9007199254740993}}}}
PY

out=$(cd "$W" && "$ADA" --no-save -c 2>&1); rc=$?
check "--no-save rejects -c/--continue" '[ $rc -eq 2 ] && grep -q "cannot be used with --continue" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" --no-save -s s_1 2>&1); rc=$?
check "--no-save rejects -s/--session" '[ $rc -eq 2 ] && grep -q "cannot be used with --session" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" --no-save --db "$T/nope.db" 2>&1); rc=$?
check "--no-save rejects --db" '[ $rc -eq 2 ] && grep -q "cannot be used with --db" <<<"$out"' "$out"

mock cli_positional <<'EOF'
{"text":"Positional reply."}
EOF
SCRIPT=cli_positional
out=$(run "$W" --no-save --mode ask describe the fixture --json 2>&1); rc=$?
check "a positional task accepts --mode and --json" '[ $rc -eq 0 ] && grep -Fq "\"type\":\"result\"" <<<"$out" && grep -Fq "\"text\":\"describe the fixture\"" "$T/cli_positional.rec"' "$out"
rm -f "$T/cli_positional.rec"
for word in help version; do
  out=$(run "$W" --no-save "$word" 2>&1); rc=$?
  check "$word works offline without starting a turn" '[ $rc -eq 0 ] && [ -n "$out" ] && [ ! -e "$T/cli_positional.rec" ]' "$out"
done
for invalid in 'modles' '--unknown-option' '--read-onyl -p task' '--read-only -y -p task' '--yolo --mode ask -p task' 'describe -p task' 'sessions --deep'; do
  out=$(run "$W" --no-save $invalid </dev/null 2>&1); rc=$?
  check "invalid arguments fail before inference ($invalid)" '[ $rc -eq 2 ] && [ -n "$out" ] && [ ! -e "$T/cli_positional.rec" ]' "$out"
done
out=$(run "$W" --no-save --mode ask --json -p help 2>&1); rc=$?
check "explicit text matching a command is a prompt" '[ $rc -eq 0 ] && grep -Fq "\"type\":\"result\"" <<<"$out" && grep -Fq "\"text\":\"help\"" "$T/cli_positional.rec"' "$out"
rm -f "$T/cli_positional.rec"
out=$(run "$W" --no-save --json -- help --no-fast 2>&1); rc=$?
check "-- protects a literal prompt from command and flag parsing" '[ $rc -eq 0 ] && grep -Fq "\"text\":\"help --no-fast\"" "$T/cli_positional.rec"' "$out"
rm -f "$T/cli_positional.rec"
out=$(python3 -c 'print("x" * 65535)' | run "$W" -i --no-save 2>&1); rc=$?
check "line mode accepts a 65535-byte prompt" '[ $rc -eq 0 ] && grep -Fq "Positional reply." <<<"$out" && [ -s "$T/cli_positional.rec" ]' "$out"
rm -f "$T/cli_positional.rec"
out=$(python3 -c 'print("x" * 65536); print("next line")' | run "$W" -i --no-save 2>&1); rc=$?
check "line mode explains how to submit a longer prompt without sending partial input" '[ $rc -eq 1 ] && grep -q -- "--prompt-file -" <<<"$out" && [ ! -e "$T/cli_positional.rec" ]' "$out"

printf '  first line\nsecond line\nthird line\n' > "$W/prompt.txt"
printf '   \t\n\n' > "$W/blank.txt"
mock pf_file <<'EOF'
{"text":"prompt file ok"}
EOF
SCRIPT=pf_file; out=$(run "$W" --yolo --no-save --prompt-file "$W/prompt.txt" --output-format json --image "$W/logo.png" 2>&1); rc=$?
python3 - "$out" "$T/pf_file.rec" <<'PY' && ok "--prompt-file runs multi-line prompt with --no-save, --output-format json, --image" || bad "--prompt-file multi-line" "$out"
import json, sys
res = json.loads(sys.argv[1])
assert res["is_error"] is False and res["result"] == "prompt file ok", res
req = json.loads(open(sys.argv[2]).readline())
content = req["messages"][0]["content"]
assert any(b["type"] == "image" for b in content), content
texts = [b["text"] for b in content if b["type"] == "text"]
assert any("  first line\nsecond line\nthird line" in t for t in texts), texts
PY
check "--prompt-file --no-save leaves ada.db untouched" '[ "$(sqlite3 "$ADA_DB" "select count(*) from sessions")" = "$after_sessions" ]'

mock pf_stdin <<'EOF'
{"text":"stdin prompt ok"}
EOF
SCRIPT=pf_stdin; out=$(printf 'stdin line 1\nstdin line 2\n' | run "$W" --yolo --no-save --prompt-file - 2>&1); rc=$?
python3 - "$out" "$T/pf_stdin.rec" "$rc" <<'PY' && ok "--prompt-file - reads multi-line prompt from stdin" || bad "--prompt-file -" "$out"
import json, sys
assert int(sys.argv[3]) == 0 and "stdin prompt ok" in sys.argv[1], sys.argv[1]
req = json.loads(open(sys.argv[2]).readline())
msg = json.dumps(req["messages"][0])
assert "stdin line 1\\nstdin line 2" in msg, msg
PY

python3 - "$ADA" "$T" <<'PY' && ok "unavailable stdout preserves completed turns and the command's exit behavior" || bad "CLI unavailable stdout"
import os
from pathlib import Path
import subprocess
import sys

ada, root = sys.argv[1:]
workspace = Path(root, "closed-pipe")
workspace.mkdir()
script = workspace / "mock.jsonl"
script.write_text('{"text":"Reply through closed stdout."}\n')
env = dict(os.environ, ADA_DB=str(workspace / "store.db"), ADA_MOCK_SCRIPT=str(script),
           ADA_KEYCHAIN_FILE=str(workspace / "keys.json"))

def with_stdout(args, out):
    return subprocess.run([ada, *args], cwd=workspace, env=env, stdin=subprocess.DEVNULL,
                          stdout=out, stderr=subprocess.PIPE, timeout=10)

def closed_stdout(args):
    reader, writer = os.pipe()
    os.close(reader)
    with os.fdopen(writer, "wb", buffering=0) as out:
        return with_stdout(args, out)

plain = closed_stdout(["-p", "Text prompt on a closed pipe."])
assert plain.returncode == 0 and b"end_turn" in plain.stderr, (plain.returncode, plain.stderr)

for args in (["--help"], ["login", "help"], ["--version"], ["sessions"], ["log"],
             ["-p", "JSON prompt on a closed pipe.", "--output-format", "json"],
             ["-p", "Stream prompt on a closed pipe.", "--output-format", "stream-json"]):
    result = closed_stdout(args)
    assert result.returncode == 1 and result.stderr == b"error: WriteFailed\n", (args, result.returncode, result.stderr)

for args in (["mcp", "resources"], ["mcp", "prompts"]):
    result = closed_stdout(args)
    assert result.returncode == 0 and not result.stderr, (args, result.returncode, result.stderr)

with open(os.devnull, "rb") as out:
    result = with_stdout(["mcp", "resources"], out)
    assert result.returncode == 0 and not result.stderr, (result.returncode, result.stderr)

tree = subprocess.check_output([ada, "log"], cwd=workspace, env=env, timeout=10)
assert b"Stream prompt on a closed pipe." in tree and b"Reply through closed stdout." in tree, tree

# A script must stop before doing more work if it can no longer deliver replies.
reader, writer = os.pipe()
os.close(reader)
with os.fdopen(writer, "wb", buffering=0) as out:
    result = subprocess.run([ada, "-i"], cwd=workspace, env=env, input=b"First request.\nDo not run.\n",
                            stdout=out, stderr=subprocess.PIPE, timeout=10)
assert result.returncode == 1 and result.stderr.endswith(b"error: WriteFailed\n"), result
assert result.stderr.count(b"1 step") == 1, result.stderr

# A file refusing a write is distinct from a pipe whose reader exited early.
for args in (["-p", "Text output"], ["-i"], ["waits", "--json"]):
    with open(os.devnull, "rb") as out:
        result = subprocess.run([ada, *args], cwd=workspace, env=env, input=b"test\n" if args == ["-i"] else b"",
                                stdout=out, stderr=subprocess.PIPE, timeout=10)
    assert result.returncode == 1 and result.stderr.endswith(b"error: WriteFailed\n"), (args, result.stderr)
    assert b"\x1b" not in result.stderr, result.stderr

result = subprocess.run([ada, "-i"], cwd=workspace, env=env, input=b"/help\n/exit\n", capture_output=True, timeout=10)
assert result.returncode == 0 and b"/status" in result.stderr and b"\x1b" not in result.stderr, result.stderr

# Piped prompts are resolved after selecting the saved workspace.
session = subprocess.check_output([ada, "sessions", "--all"], cwd=workspace, env=env, timeout=10).split()[0].decode()
result = subprocess.run([ada, "-s", session], cwd=root, env=env, input=b"Resume from this pipe.\n",
                        capture_output=True, timeout=10)
assert result.returncode == 0 and b"Reply through closed stdout." in result.stdout, result
assert f"ada: resuming in {workspace.resolve()}\n".encode() in result.stderr and b"\x1b" not in result.stderr, result.stderr

# Help is available before storage is initialized, including on a broken installation.
for arg in ("help", "--help"):
    result = with_stdout(["login", arg, "--db", str(script / "impossible.db")], subprocess.PIPE)
    assert result.returncode == 0 and b"ada login" in result.stdout and not result.stderr, result
PY

python3 - "$ADA" "$T" "$W" <<'PY' && ok "SIGINT interrupts piped prompts and secret input before EOF" || bad "SIGINT while reading stdin"
import array, fcntl, os, pathlib, signal, subprocess, sys, termios, time

ada, root, workspace = sys.argv[1:]
root = pathlib.Path(root)
db, keychain, record = (root / name for name in ("interrupt-stdin.db", "interrupt-stdin-keys.json", "interrupt-stdin.rec"))
env = dict(os.environ, ADA_DB=str(db), ADA_KEYCHAIN_FILE=str(keychain),
           ADA_MOCK_SCRIPT=str(root / "pf_stdin.jsonl"), ADA_MOCK_RECORD=str(record))
for args in (["--prompt-file", "-", "--output-format", "json"], ["secret", "set", "interrupt-fixture"]):
    read_fd, write_fd = os.pipe()
    with os.fdopen(read_fd, "rb") as reader, os.fdopen(write_fd, "wb", buffering=0) as writer:
        writer.write(b"Partial input without EOF.")
        proc = subprocess.Popen([ada, *args], cwd=workspace, env=env, stdin=reader,
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            pending = array.array("i", [0])
            deadline = time.monotonic() + 3
            while True:
                fcntl.ioctl(reader, termios.FIONREAD, pending, True)
                if pending[0] == 0:
                    break
                assert time.monotonic() < deadline, f"{args}: did not read the pipe"
                time.sleep(.01)
            proc.send_signal(signal.SIGINT)
            status = proc.wait(timeout=3)
        finally:
            if proc.poll() is None:
                proc.kill()
            out, err = proc.communicate(timeout=3)
    assert status in (-signal.SIGINT, 128 + signal.SIGINT) and not out and not err, (args, status, out, err)
    assert not any(path.exists() for path in (db, keychain, record)), args
PY

out=$(cd "$W" && "$ADA" --prompt-file "$W/missing.txt" 2>&1); rc=$?
check "--prompt-file rejects missing file" '[ $rc -eq 2 ] && grep -q "cannot read prompt file" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" --prompt-file "" 2>&1); rc=$?
check "--prompt-file requires a nonempty path" '[ $rc -eq 2 ] && grep -q -- "--prompt-file needs a path" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" --prompt-file "$W/blank.txt" 2>&1); rc=$?
check "--prompt-file rejects empty/whitespace file" '[ $rc -eq 2 ] && grep -q "is empty" <<<"$out"' "$out"
out=$(printf '  \n' | (cd "$W" && "$ADA" --prompt-file - 2>&1)); rc=$?
check "--prompt-file - rejects empty stdin" '[ $rc -eq 2 ] && grep -q "prompt from stdin is empty" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" -p "hi" --prompt-file "$W/prompt.txt" 2>&1); rc=$?
check "--prompt-file rejects combination with -p" '[ $rc -eq 2 ] && grep -q "cannot use both -p and --prompt-file" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" --prompt-file "$W/prompt.txt" extra 2>&1); rc=$?
check "--prompt-file rejects extra positional arguments" '[ $rc -eq 2 ] && grep -q "cannot combine --prompt-file with positional arguments" <<<"$out"' "$out"

python3 - "$W/limit.txt" <<'PY'
import sys
with open(sys.argv[1], 'wb') as f:
    f.truncate(16 << 20)
PY
out=$(cd "$W" && "$ADA" --prompt-file limit.txt 2>&1); rc=$?
check "--prompt-file rejects a file at the 16 MiB limit" '[ $rc -eq 2 ] && grep -Fxq "ada: prompt file limit.txt exceeds 16 MiB limit" <<<"$out"' "$out"
out=$(cd "$W" && { cat limit.txt; printf x; } | "$ADA" --prompt-file - 2>&1); rc=$?
check "--prompt-file - reports stdin over the 16 MiB limit" '[ $rc -eq 2 ] && grep -Fxq "ada: prompt from stdin exceeds 16 MiB limit" <<<"$out"' "$out"
out=$(cd "$W" && "$ADA" -p hi --output-format json --file missing.txt 2>"$T/pf-error"); rc=$?
check "missing attachments fail before emitting a JSON result" '[ $rc -eq 2 ] && [ -z "$out" ] && grep -Fxq "ada: cannot attach missing.txt: FileNotFound" "$T/pf-error"' "$(cat "$T/pf-error")"
out=$(cd "$W" && "$ADA" -p hi --output-format json --file prompt.txt/missing.txt 2>"$T/pf-error"); rc=$?
check "an attachment path through a regular file reports NotDir" '[ $rc -eq 2 ] && [ -z "$out" ] && grep -Fxq "ada: cannot attach prompt.txt/missing.txt: NotDir" "$T/pf-error"' "$(cat "$T/pf-error")"
out=$(cd "$W" && "$ADA" -p hi --output-format json --image missing.png 2>"$T/pf-error"); rc=$?
check "missing images report the input path on stderr" '[ $rc -eq 2 ] && [ -z "$out" ] && grep -Fxq "ada: cannot read image missing.png" "$T/pf-error"' "$(cat "$T/pf-error")"
out=$(cd "$W" && "$ADA" -m missing-provider/missing-model -p hi --output-format json 2>"$T/pf-error"); rc=$?
check "an unknown provider fails before emitting a JSON result" '[ $rc -eq 1 ] && [ -z "$out" ] && grep -Fq "unknown model \"missing-provider/missing-model\"" "$T/pf-error"' "$(cat "$T/pf-error")"

WM="$T/model-defaults"; mkdir -p "$WM/.ada"
cat > "$WM/.ada/config.json" <<'EOF'
{"titles":false,"providers":{"fixture":{"api":"anthropic-messages","base_url":"http://127.0.0.1:9/v1","models":{"listed":{},"explicit-zero":{"context":0,"max_output":0}}}}}
EOF
mock model_defaults <<'EOF'
{"text":"ok"}
EOF
for model in fixture/preview fixture/listed fixture/explicit-zero; do
  SCRIPT=model_defaults; run "$WM" --no-save -m "$model" -p hello --output-format json >/dev/null
done
python3 - "$T/model_defaults.rec" <<'PY' && ok "model limits fall back only when the catalog omits them" || bad "default model limits"
import json, sys
with open(sys.argv[1]) as f:
    requests = [json.loads(line) for line in f]
assert [(r['model'], r['max_tokens']) for r in requests] == [('preview', 16384), ('listed', 16384), ('explicit-zero', 64000)]
PY

out=$(timeout 45 python3 -B "$ROOT/tests/runtime.py" "$ADA" 2>&1) && ok "HTTP streaming, input, branches, plugin state and provider extensions" || bad "runtime extensions" "$out"
out=$(timeout 30 python3 "$ROOT/tests/tasks.py" "$ADA" 2>&1) && ok "task routing, structured results, exports and crash recovery" || bad "task lifecycle" "$out"
printf '\n%d passed, %d failed\n' "$pass" "$fail"
[ $fail -eq 0 ]
