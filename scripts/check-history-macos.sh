#!/bin/bash
# Checks `hep history` and its background process on this computer.
#
# It works in a temporary home folder with invented messages, never reads your
# own conversations or an existing hep history, and deletes the folder at the end.
# hep downloads its search model (134 MB) into that folder, once.
#
# Run it: bash hep-mac-check.sh
# It takes up to 5 minutes. Send back everything it prints.

set -u

HEP=${1:-$(command -v hep || true)}
[ -n "$HEP" ] && [ -x "$HEP" ] || { echo "hep was not found. Install it first: brew install hepdevorg/hep/hep"; exit 2; }

REAL_HOME=$HOME
BOX=$(mktemp -d "${TMPDIR:-/tmp}/hep-check.XXXXXX") || exit 2
BOX=$(cd "$BOX" && pwd -P)
FAILED=0
PID=""

# hep in the temporary home, with nothing of the real one's settings.
box() {
  (
    cd "$BOX" &&
      env -i HOME="$BOX" USER="$USER" LOGNAME="${LOGNAME:-$USER}" PATH="$PATH" TMPDIR="${TMPDIR:-/tmp}" \
        LANG="${LANG:-en_US.UTF-8}" "$HEP" history "$@" </dev/null 2>&1
  )
}

pid() { box status --json | grep -o '"pid": *[0-9]*' | head -1 | grep -o '[0-9]*$'; }

pass() { echo "PASS  $1"; }
fail() {
  echo "FAIL  $1"
  FAILED=$((FAILED + 1))
  [ -z "${2:-}" ] || printf '%s\n' "$2" | sed "s#$BOX#(temporary home)#g; s#$REAL_HOME#~#g; s#^#      #" | head -25
}

# gone PID: waits up to 10 seconds until the process is no more.
gone() {
  for _ in $(seq 1 40); do
    kill -0 "$1" 2>/dev/null || return 0
    sleep 0.25
  done
  return 1
}

cleanup() {
  box shutdown >/dev/null
  box off --yes >/dev/null
  rm -rf "$BOX"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

echo "hep check, $(date '+%Y-%m-%d %H:%M')"
if command -v sw_vers >/dev/null; then echo "macOS $(sw_vers -productVersion), $(uname -m)"; else uname -sm; fi
"$HEP" version 2>/dev/null | head -1
echo

# The keychain is found through the home folder. Only a link: nothing is copied.
if [ -d "$REAL_HOME/Library/Keychains" ]; then
  mkdir -p "$BOX/Library/Preferences"
  ln -s "$REAL_HOME/Library/Keychains" "$BOX/Library/Keychains"
fi

SESSIONS="$BOX/.omp/agent/sessions/-shop"
mkdir -p "$SESSIONS" "$BOX/shop"
message() {
  printf '{"type":"message","id":"a%s","parentId":null,"timestamp":"2026-01-02T03:00:0%s.000Z","message":{"role":"user","content":[{"type":"text","text":"%s"}],"richText":["%s"],"attribution":"user","timestamp":1}}\n' "$1" "$1" "$2" "$2"
}
{
  printf '{"type":"title","v":1,"title":"check"}\n'
  printf '{"type":"session","version":3,"id":"s1","timestamp":"2026-01-02T03:00:00.000Z","cwd":"%s"}\n' "$BOX/shop"
  message 1 "We keep the kumquat queue in PostgreSQL because backups are simple."
  message 2 "The delivery van is painted yellow."
} >"$SESSIONS/2026-01-02T03-00-00-000Z_s1.jsonl"

P="--profile omp/default"

# 1. A first search answers and finds a word.
OUT=$(box search $P "kumquat")
for _ in 1 2 3 4 5; do
  case $OUT in *"kumquat queue"*) break ;; esac
  sleep 2
  OUT=$(box search $P "kumquat")
done
case $OUT in *"kumquat queue"*) pass "a first search finds a message" ;; *) fail "a first search finds a message" "$OUT" ;; esac

# 2. The background process runs.
PID=$(pid)
if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then pass "the background process runs"; else fail "the background process runs" "$(box status)"; fi

# 3. The search by meaning works once the model is there.
MEANING=""
for _ in $(seq 1 36); do
  OUT=$(box search $P --json "what colour is our car")
  if printf '%s' "$OUT" | grep -q '"by_meaning": *true'; then MEANING=yes; break; fi
  sleep 5
done
case "$MEANING$OUT" in yes*yellow*) pass "the search by meaning works" ;; *) fail "the search by meaning works (waited 3 minutes)" "$OUT" ;; esac

# 4. shutdown ends it.
PID=$(pid)
OUT=$(box shutdown)
if [ -z "$PID" ]; then fail "shutdown ends the process: there was none to end" "$OUT"
elif gone "$PID"; then pass "shutdown ends the process"
else fail "shutdown ends the process: it still runs" "$OUT"; fi

# 5. The next search starts it again.
box search $P "kumquat" >/dev/null
PID=$(pid)
if [ -n "$PID" ] && kill -0 "$PID" 2>/dev/null; then pass "the next search starts it again"; else fail "the next search starts it again" "$(box status)"; fi

# 6. It comes back after a crash.
if [ -n "$PID" ]; then
  kill -9 "$PID" 2>/dev/null
  gone "$PID"
  OUT=$(box search $P "kumquat")
  NEW=$(pid)
  if [ -n "$NEW" ] && [ "$NEW" != "$PID" ] && printf '%s' "$OUT" | grep -q "kumquat queue"; then pass "it comes back after a crash"; else fail "it comes back after a crash" "$OUT"; fi
fi

# 7. off ends it, deletes everything and stays off.
PID=$(pid)
OUT=$(box off --yes)
if { [ -z "$PID" ] || gone "$PID"; } && [ -z "$(find "$BOX/.local/share/hep/history" -type f 2>/dev/null)" ]; then
  pass "off ends the process and deletes the history"
else
  fail "off ends the process and deletes the history" "$OUT
left: $(find "$BOX/.local/share/hep/history" -type f 2>/dev/null)"
fi
OUT=$(box search $P "kumquat")
case $OUT in *"kumquat queue"*) fail "after off, a search answers nothing" "$OUT" ;; *) pass "after off, a search answers nothing" ;; esac

echo
if [ "$FAILED" = 0 ]; then echo "RESULT: everything passed."; else echo "RESULT: $FAILED failed. Please send everything above."; fi
