#!/usr/bin/env bash
# Smoke-test a thane release binary on this machine (made for Raspberry Pi 5).
#
#   bash pi-test.sh            # tests v0.3.0
#   VERSION=0.1.0 bash pi-test.sh
#
# Everything happens in a temporary directory with its own HOME, so your real
# ~/.config/thane and ~/.local/share/thane are not touched. Nothing is installed.
#
# The live tests need a model: a local Ollama with a tool-capable model pulled
# (picked automatically; override with THANE_MODEL=name), or an API key already
# in the environment (GEMINI_API_KEY, ANTHROPIC_API_KEY or OPENAI_API_KEY).
# Without one they are skipped. THANE_PROVIDER=name forces a provider, and
# TARGETS="linux_arm64 linux_armv7" picks which builds to test. The shell test
# runs in -mode yolo, inside the temporary directory. This script never prints
# keys. The claude-code provider cannot be tested here: its login lives in your
# real HOME.

set -u
VERSION="${VERSION:-0.3.0}"
REPO="TeeScape/thane-agent"
BASE="https://github.com/$REPO/releases/download/v$VERSION"

pass=0; fail=0; skip=0
ok()   { printf 'PASS  %s\n' "$1"; pass=$((pass+1)); }
bad()  { printf 'FAIL  %s\n' "$1"; fail=$((fail+1)); }
skp()  { printf 'SKIP  %s\n' "$1"; skip=$((skip+1)); }
info() { printf '      %s\n' "$1"; }

# now_ms prints a clock in milliseconds: exact on bash 5 (EPOCHREALTIME),
# whole seconds on older shells such as macOS bash 3.2.
now_ms() {
  if [ -n "${EPOCHREALTIME:-}" ]; then
    local t="${EPOCHREALTIME/[.,]/}"; echo $((10#$t / 1000))
  else
    echo $(( $(date +%s) * 1000 ))
  fi
}
# secs MS prints a duration such as 12.3s (or 12s when the clock is coarse).
secs() {
  if [ -n "${EPOCHREALTIME:-}" ]; then printf '%d.%ds' $(($1 / 1000)) $(($1 % 1000 / 100)); else printf '%ds' $(($1 / 1000)); fi
}
START=$(now_ms)

sha256() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

T="$(mktemp -d)"
[ -n "${KEEP:-}" ] && echo "temp dir kept: $T" || trap 'rm -rf "${T:?}"' EXIT
mkdir -p "$T/home" "$T/work"

echo "== machine"
info "kernel:   $(uname -srm)"
[ -r /proc/device-tree/model ] && info "board:    $(tr -d '\0' </proc/device-tree/model)"
[ -r /etc/os-release ] && info "os:       $(. /etc/os-release; echo "$PRETTY_NAME")"
info "userland: $(getconf LONG_BIT)-bit$(command -v dpkg >/dev/null && echo " ($(dpkg --print-architecture))")"
info "page:     $(getconf PAGESIZE) bytes"

# Which archives to test: the one matching this userland first, then the
# other ARM build if the kernel can run it (a Pi 5 runs both).
if [ -n "${TARGETS:-}" ]; then
  targets="$TARGETS"
else
  case "$(uname -m)" in
    aarch64|arm64)
      if [ "$(getconf LONG_BIT)" = 64 ]; then targets="linux_arm64 linux_armv7"; else targets="linux_armv7 linux_arm64"; fi ;;
    armv7l|armv6l) targets="linux_armv7" ;;
    x86_64) targets="linux_amd64" ;;
    *) echo "unknown machine $(uname -m)"; exit 1 ;;
  esac
fi
main="${targets%% *}"

echo
echo "== download v$VERSION"
if curl -fsSL -o "$T/SHA256SUMS" "$BASE/SHA256SUMS"; then ok "SHA256SUMS"; else bad "SHA256SUMS download"; exit 1; fi

for t in $targets; do
  f="thane_${VERSION}_${t}.tar.gz"
  t0=$(now_ms)
  if ! curl -fsSL -o "$T/$f" "$BASE/$f"; then bad "$f download"; continue; fi
  dl=$(( $(now_ms) - t0 ))
  if (cd "$T" && grep " $f\$" SHA256SUMS | sha256 -c - >/dev/null 2>&1); then ok "$f checksum  [download $(secs $dl)]"; else bad "$f checksum"; continue; fi
  mkdir -p "$T/$t" && tar -xzf "$T/$f" -C "$T/$t" --strip-components=1
  for want in thane LICENSE NOTICE README.md; do
    [ -e "$T/$t/$want" ] || bad "$f is missing $want"
  done
  out="$("$T/$t/thane" version 2>&1)"
  if [ "$out" = "thane $VERSION" ]; then ok "$t runs: $out"; else bad "$t version: $out"; fi
done

B="$T/$main/thane"
[ -x "$B" ] || { echo; echo "no runnable binary for $main"; exit 1; }
th() { (cd "$T/work" && HOME="$T/home" XDG_CONFIG_HOME= XDG_DATA_HOME= THANE_CONFIG= "$B" "$@"); }

echo
echo "== offline checks ($main)"
th help >/dev/null 2>&1 && ok "help" || bad "help"
if th init >/dev/null 2>&1 && [ -s "$T/home/.config/thane/config.json" ]; then ok "init writes config"; else bad "init"; fi
th -mode nonsense >/dev/null 2>&1; [ $? -ne 0 ] && ok "bad -mode is refused" || bad "bad -mode accepted"
t0=$(now_ms)
th doctor >"$T/doctor.txt" 2>&1
rc=$?
info "doctor exit $rc in $(secs $(( $(now_ms) - t0 ))):"; sed 's/^/        /' "$T/doctor.txt"

# thane jobs came with v0.2.0; an older thane would take "jobs" as a prompt.
case "$VERSION" in 0.0.*|0.1.*) has_jobs= ;; *) has_jobs=1 ;; esac

# write_jobs PROVIDER MODEL KIND: a jobs file with one job, "notes".
write_jobs() {
  cat > "$T/jobs.json" <<JOBS
{"report_dir": "$T/reports", "provider": "$1", "model": "$2", "jobs": [
  {"name": "notes", "kind": "$3", "dir": "$T/jobs-in", "files": ["*.txt"],
   "prompt": "List every appointment and payment with its date and amount."}]}
JOBS
}
# job_status prints the status line of the newest "notes" report.
job_status() { sed -n 's/^- status: //p' "$T"/reports/*/notes.md 2>/dev/null | head -1; }

if [ -n "$has_jobs" ]; then
  mkdir -p "$T/jobs-in"
  printf 'dentist 15 Jan 2027 10:00\nrent 8,500 baht due 5 Jan 2027\n' > "$T/jobs-in/notes.txt"
  if th jobs init >/dev/null 2>&1 && th jobs list >/dev/null 2>&1; then ok "jobs init and list"; else bad "jobs init and list"; fi
  # A private job must refuse a hosted provider before sending anything.
  write_jobs gemini "" private
  out="$(th jobs run -jobs "$T/jobs.json" 2>&1)"; rc=$?
  if [ "$rc" -ne 0 ] && printf '%s' "$out" | grep -q 'refused:'; then
    ok "private job refuses a hosted provider"
  else
    bad "private job refuses a hosted provider"; printf '%s\n' "$out" | tail -5 | sed 's/^/        /'
  fi
else
  skp "thane jobs: not in v$VERSION"
fi


# ollama_tool_model prints the first local Ollama model that can call tools.
ollama_tool_model() {
  local tags name
  tags="$(curl -fsS -m 3 http://127.0.0.1:11434/api/tags 2>/dev/null)" || return 1
  for name in $(printf '%s' "$tags" | grep -o '"name":"[^"]*"' | cut -d'"' -f4); do
    if curl -fsS -m 10 http://127.0.0.1:11434/api/show -d "{\"model\":\"$name\"}" 2>/dev/null \
         | grep -o '"capabilities":\[[^]]*\]' | grep -q '"tools"'; then
      printf '%s' "$name"; return 0
    fi
  done
  return 1
}

echo
echo "== live checks ($main)"
args=()
if [ -n "${THANE_PROVIDER:-}" ]; then
  args=(-provider "$THANE_PROVIDER"); [ -n "${THANE_MODEL:-}" ] && args+=(-model "$THANE_MODEL")
elif m="${THANE_MODEL:-$(ollama_tool_model)}" && [ -n "$m" ]; then
  args=(-provider ollama -model "$m")
elif [ -n "${GEMINI_API_KEY:-}${ANTHROPIC_API_KEY:-}${OPENAI_API_KEY:-}" ]; then
  args=()   # let thane pick the first provider with a key
else
  skp "live tests: no Ollama model and no API key in the environment"
fi

if [ "${#args[@]}" -gt 0 ] || [ -n "${GEMINI_API_KEY:-}${ANTHROPIC_API_KEY:-}${OPENAI_API_KEY:-}${THANE_PROVIDER:-}" ]; then
  info "using: ${args[*]:-thane default provider}"
  word="pi-$RANDOM-$RANDOM"
  echo "$word" > "$T/work/note.txt"

  # live NAME MODE PROMPT CHECK: run one prompt, retry once (small local
  # models sometimes answer with nothing), then call the CHECK function.
  # Each line ends with the time of every try, and with how many times thane
  # waited and retried a request (HTTP 429/5xx), which is where slow runs on
  # free API tiers usually go.
  live() {
    local name="$1" mode="$2" prompt="$3" check="$4" try out t0 ms times="" waits=0 n
    for try in 1 2; do
      t0=$(now_ms)
      out="$(th -p -mode "$mode" ${args[@]+"${args[@]}"} -max-steps 6 "$prompt" 2>&1)"
      ms=$(( $(now_ms) - t0 )); live_ms=$((live_ms + ms))
      times="${times:+$times, }$(secs $ms)"
      n=$(printf '%s\n' "$out" | grep -c 'retrying in'); waits=$((waits + n))
      if "$check" "$out"; then
        ok "$name$([ "$try" = 2 ] && echo ' (2nd try)')  [$times$([ "$waits" -gt 0 ] && echo "; $waits request retries")]"
        return
      fi
    done
    bad "$name  [$times$([ "$waits" -gt 0 ] && echo "; $waits request retries")]"
    info "last output:"; printf '%s\n' "$out" | tail -15 | sed 's/^/        /'
  }
  live_ms=0
  saw_word()  { printf '%s' "$1" | grep -q "$word"; }
  saw_arch()  { printf '%s' "$1" | grep -q "$(uname -m)"; }
  file_made() { [ "$(cat "$T/work/made.txt" 2>/dev/null)" = "$word" ]; }

  live "read tool (readonly mode)" readonly \
    "Read the file note.txt in the current directory and reply with only its contents." saw_word
  live "shell tool (yolo, temp dir)" yolo \
    "Run the shell command 'uname -m' with your shell tool and reply with only its output." saw_arch
  live "write tool (auto-edit mode)" auto-edit \
    "Create a file named made.txt in the current directory containing exactly the text $word and nothing else." file_made

  if ls "$T/home/.local/share/thane" >/dev/null 2>&1 && [ -n "$(ls -A "$T/home/.local/share/thane")" ]; then ok "session saved"; else bad "no session data written"; fi

  # A real job. Its answer may be imperfect ("check"): what is tested is that
  # the job runs, and how long it takes here.
  if [ -n "$has_jobs" ] && [ "${args[0]:-}" = -provider ]; then
    kind=summarize; [ "${args[1]}" = ollama ] && kind=private
    rm -rf "${T:?}/reports"
    write_jobs "${args[1]}" "${args[3]:-}" "$kind"
    t0=$(now_ms)
    out="$(th jobs run -jobs "$T/jobs.json" 2>&1)"
    ms=$(( $(now_ms) - t0 )); live_ms=$((live_ms + ms))
    st="$(job_status)"
    case "$st" in
      ok|check) ok "$kind job, status $st  [$(secs $ms)]"
        info "report:"; sed '1,/^---$/d' "$T"/reports/*/notes.md | head -12 | sed 's/^/        /' ;;
      *) bad "$kind job, status ${st:-none}  [$(secs $ms)]"
        printf '%s\n' "$out" | tail -8 | sed 's/^/        /' ;;
    esac
  elif [ -n "$has_jobs" ]; then
    skp "live job: set THANE_PROVIDER to run it without Ollama"
  fi
  info "model time: $(secs $live_ms)"
fi

echo
echo "== result: $pass passed, $fail failed, $skip skipped in $(secs $(( $(now_ms) - START )))"
[ "$fail" -eq 0 ]
