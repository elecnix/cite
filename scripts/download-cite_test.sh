#!/usr/bin/env bash
# Tests for scripts/download-cite.sh and scripts/version-check.sh.
#
# Usage: bash scripts/download-cite_test.sh
#
# Both scripts exist because of issue #94: the action's `version` input
# defaulted to `latest`, so `uses: elecnix/cite@<full-sha>` — the pin
# docs/release.md asks consumers for — pinned the action and floated the
# binary. These are the assertions that keep the default where it belongs and
# keep the version pins agreeing, and they need no network: curl is stubbed on
# PATH (scripts/download-cite.sh takes CURL for exactly this) and version-check
# reads a fixture root.
#
# Exits nonzero on the first failure.

set -uo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$here/.." && pwd)"
download="$here/download-cite.sh"
version_check="$here/version-check.sh"
work="$(mktemp -d)"
trap 'rm -rf "${work:?}"' EXIT
fails=0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  fails=$((fails + 1))
}

assert_eq() { # assert_eq <what> <expected> <actual>
  if [ "$2" != "$3" ]; then
    fail "$1: expected '$2', got '$3'"
  fi
}

assert_contains() { # assert_contains <what> <needle> <haystack>
  case "$3" in
    *"$2"*) ;;
    *) fail "$1: '$2' not in: $3" ;;
  esac
}

# The stub stands in for curl: it records the URL it was handed (last
# argument) and its full command line, one line per request, then creates the
# file named after -o, so a run can be asserted without reaching the network.
# CURL_FAIL=1 makes it fail like `curl -f -w '%{http_code}'` does: a partial
# file, a message, the status on stdout and a non-zero exit.
#   CURL_STATUS  HTTP status of a failure (default 504; 000 for no response)
#   CURL_EXIT    exit code of a failure (default 22)
#   CURL_TIMES   how many requests fail before one succeeds (default: all)
stub="$work/bin/curl"
mkdir -p "$work/bin"
cat > "$stub" <<'EOF'
#!/usr/bin/env bash
set -uo pipefail
printf '%s\n' "${!#}" >> "$CURL_LOG"
printf '%s\n' "$*" >> "$CURL_ARGS_LOG"
outfile=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) outfile="${2:-}" ;;
  esac
  shift
done
requests="$(wc -l < "$CURL_LOG")"
if [ "${CURL_FAIL:-0}" = "1" ] && [ "$requests" -le "${CURL_TIMES:-1000}" ]; then
  [ -n "$outfile" ] && printf 'partial' > "$outfile"
  printf 'curl: (%s) The requested URL returned error: %s\n' "${CURL_EXIT:-22}" "${CURL_STATUS:-504}" >&2
  printf '%s' "${CURL_STATUS:-504}"
  exit "${CURL_EXIT:-22}"
fi
[ -n "$outfile" ] && printf 'stub binary\n' > "$outfile"
printf '200'
exit 0
EOF
chmod +x "$stub"

# No test may sleep for the real backoff; the defaults are asserted by their
# own cases, which unset this.
export CITE_DOWNLOAD_BACKOFF=0

urls="$work/urls.log"
args="$work/args.log"
pathdir="$work/github-path"
summary="$work/step-summary"

# action_path <version-file-content> — a fixture action checkout holding one
# VERSION file, which is all download-cite.sh reads from the action.
action_path() {
  local dir="$work/action-$RANDOM$RANDOM"
  mkdir -p "$dir"
  if [ "$1" != "-" ]; then
    printf '%s' "$1" > "$dir/VERSION"
  fi
  printf '%s' "$dir"
}

# run <version input, '-' for unset> [arch] [action path]
# Prints the script's combined output and exits with the script's status, so a
# caller captures both: out="$(run -)"; status=$?
run() {
  local v="$1" arch="${2:-X64}" ap="${3:-$own_action}"
  : > "$urls"
  : > "$args"
  : > "$pathdir"
  : > "$summary"
  rm -rf "$work/tmp"
  mkdir -p "$work/tmp"
  if [ "$v" = "-" ]; then
    unset CITE_VERSION
  else
    export CITE_VERSION="$v"
  fi
  CURL_LOG="$urls" CURL_ARGS_LOG="$args" GITHUB_ACTION_PATH="$ap" RUNNER_ARCH="$arch" \
    RUNNER_TEMP="$work/tmp" GITHUB_PATH="$pathdir" CURL="${RUN_CURL:-$stub}" \
    GITHUB_STEP_SUMMARY="$summary" \
    bash "$download" 2>&1
}

own_action="$(action_path "0.8.0")"
tagged="https://github.com/elecnix/cite/releases/download"

# --- the default: this action's own release, never `latest` -----------------
# The regression #94 reports: a full-SHA pin on the action used to download
# whatever release shipped last.
out="$(run -)"; status=$?
assert_eq "unset version exit status" 0 "$status"
assert_eq "unset version downloads the action's own release" \
  "$tagged/v0.8.0/cite-linux-amd64" "$(cat "$urls")"
case "$(cat "$urls")" in
  *releases/latest*)
    fail "unset version floated to releases/latest: $(cat "$urls")"
    ;;
esac
assert_contains "unset version is logged with the version it resolved" "downloading v0.8.0" "$out"
assert_eq "the install directory is exported on GITHUB_PATH" "$work/tmp/cite-bin" "$(cat "$pathdir")"
if [ ! -x "$work/tmp/cite-bin/cite" ]; then
  fail "the downloaded binary is not executable"
fi

# arm64 is a different asset name, not a different version.
out="$(run - ARM64)"; status=$?
assert_eq "arm64 asset" "$tagged/v0.8.0/cite-linux-arm64" "$(cat "$urls")"

# --- an explicit version wins ----------------------------------------------
out="$(run v0.1.3)"; status=$?
assert_eq "explicit version" "$tagged/v0.1.3/cite-linux-amd64" "$(cat "$urls")"

# --- `latest` stays available as the deliberate float -----------------------
out="$(run latest)"; status=$?
assert_eq "latest is the documented float" \
  "https://github.com/elecnix/cite/releases/latest/download/cite-linux-amd64" "$(cat "$urls")"

requests() { wc -l < "$urls" | tr -d '[:space:]'; }

assert_not_installed() { # assert_not_installed <what>
  if [ -e "$work/tmp/cite-bin/cite" ]; then
    fail "$1: a failed download left a truncated binary behind"
  fi
  if [ -s "$pathdir" ]; then
    fail "$1: a failed download still exported a directory on GITHUB_PATH"
  fi
}

# --- real curl against a local server ---------------------------------------
# GitHub's release CDN answers HTTP 618 when it refuses a request
# (elecnix/your-attention#389). curl's own --retry ignores that status, and a
# stubbed curl cannot show it, so these cases run the real one.
cat > "$work/server.py" <<'EOF'
import http.server, sys, time

# GET /<name>/<status>/<times>: answer <status> <times> times, then 200. A
# refusal for /asked-to-wait/ carries Retry-After: 40.
# GET /slow: send nothing for ten seconds.
seen = {}

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        with open(sys.argv[2], "a") as log:
            log.write(self.path + "\n")
        if self.path == "/slow":
            time.sleep(10)
            return
        _, _, status, times = self.path.split("/")
        seen[self.path] = seen.get(self.path, 0) + 1
        code = int(status) if seen[self.path] <= int(times) else 200
        body = b"real binary\n" if code == 200 else b"refused\n"
        self.send_response(code)
        if code != 200 and self.path.startswith("/asked-to-wait/"):
            self._headers_buffer.append(b"Retry-After:40\r\n")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass

server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
server.daemon_threads = True
with open(sys.argv[1], "w") as f:
    f.write(str(server.server_address[1]))
server.serve_forever()
EOF
hits="$work/hits.log"
: > "$hits"
python3 "$work/server.py" "$work/port" "$hits" &
server_pid=$!
trap 'kill "$server_pid" 2>/dev/null; rm -rf "${work:?}"' EXIT
for _ in $(seq 100); do
  [ -s "$work/port" ] && break
  sleep 0.1
done
base="http://127.0.0.1:$(cat "$work/port")"

# Real curl with the release URL (the last argument) swapped for LOCAL_URL.
# The stub is also named curl, so the real one is resolved before any case puts
# $work/bin on PATH.
REAL_CURL="$(command -v curl)"
export REAL_CURL
cat > "$work/bin/local-curl" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "${!#}" >> "$CURL_LOG"
exec "$REAL_CURL" -q --noproxy '*' "${@:1:$#-1}" "$LOCAL_URL"
EOF
chmod +x "$work/bin/local-curl"

run_local() { # run_local <path on the local server, or a full URL>
  : > "$hits"
  case "$1" in
    http*) export LOCAL_URL="$1" ;;
    *) export LOCAL_URL="$base$1" ;;
  esac
  RUN_CURL="$work/bin/local-curl" run -
}

hit_count() { wc -l < "$hits" | tr -d '[:space:]'; }

out="$(run_local /ride-out/618/3)"; status=$?
assert_eq "three 618s then a 200: exit status" 0 "$status"
assert_eq "three 618s then a 200: requests" 4 "$(hit_count)"
assert_eq "three 618s then a 200: the binary" "real binary" "$(cat "$work/tmp/cite-bin/cite" 2>/dev/null)"
assert_eq "three 618s then a 200: GITHUB_PATH" "$work/tmp/cite-bin" "$(cat "$pathdir")"

# A mistyped version: must not wait out the window.
out="$(run_local /typo/404/99)"; status=$?
assert_eq "a 404 fails" 1 "$status"
assert_eq "a 404 is asked once" 1 "$(hit_count)"
assert_contains "a 404 is counted as one attempt" "after 1 attempt " "$out"
assert_contains "a 404 names the status" "HTTP 404" "$out"
assert_contains "a 404 points at the version" "no such asset" "$out"
assert_not_installed "404"

out="$(run_local /down/618/99)"; status=$?
assert_eq "a lasting 618 fails" 1 "$status"
assert_eq "a lasting 618 uses every retry" 7 "$(hit_count)"
assert_contains "a lasting 618 reports its real attempts" "after 7 attempts " "$out"
assert_contains "a lasting 618 names the status" "HTTP 618" "$out"
assert_contains "a lasting 618 is not a verdict" "could not run" "$out"
assert_contains "a lasting 618 says so" "says nothing about the pull request" "$out"
assert_contains "the summary says the check could not run" "could not run" "$(cat "$summary")"
assert_contains "the summary names the URL" "$tagged/v0.8.0/cite-linux-amd64" "$(cat "$summary")"
assert_contains "the summary names the status" "HTTP 618" "$(cat "$summary")"
assert_not_installed "lasting 618"

# Nothing listens on port 1.
out="$(CITE_DOWNLOAD_ATTEMPTS=2 run_local http://127.0.0.1:1/)"; status=$?
assert_eq "a refused connection fails" 1 "$status"
assert_contains "a refused connection is retried" "after 3 attempts " "$out"
assert_contains "a refused connection passes curl's error on" "curl: (7)" "$out"

# The time budget covers the time spent inside a request.
before=$SECONDS
out="$(CITE_DOWNLOAD_MAX_TIME=2 run_local /slow)"; status=$?
assert_eq "a hanging request fails" 1 "$status"
if [ $((SECONDS - before)) -gt 5 ]; then
  fail "a hanging request overran a 2s budget: $((SECONDS - before))s"
fi
assert_contains "a hanging request reports curl's timeout" "curl: (28)" "$out"

# --- which failures are retried ---------------------------------------------
export CURL_FAIL=1
for code in 403 408 429 500 502 503 504 618; do
  out="$(CURL_STATUS=$code CURL_TIMES=2 run -)"; status=$?
  assert_eq "$code twice then success: exit status" 0 "$status"
  assert_eq "$code twice then success: requests" 3 "$(requests)"
done
for code in 400 401 404 405 410 451; do
  out="$(CURL_STATUS=$code run -)"; status=$?
  assert_eq "$code is definitive: exit status" 1 "$status"
  assert_eq "$code is definitive: requests" 1 "$(requests)"
done
# Timeouts, resets and truncated transfers, the last one after a 200.
for case in 6:000 28:000 56:000 18:200; do
  out="$(CURL_EXIT=${case%:*} CURL_STATUS=${case#*:} CURL_TIMES=1 run -)"; status=$?
  assert_eq "curl exit ${case%:*} is retried" 2 "$(requests)"
done
# Some curl releases report an HTTP/2 error status as a receive error (56), not
# as 22. The status decides, whatever curl's exit code.
out="$(CURL_EXIT=56 CURL_STATUS=404 run -)"; status=$?
assert_eq "a 404 reported as exit 56 is asked once" 1 "$(requests)"
assert_contains "a 404 reported as exit 56 names the status" "HTTP 404" "$out"
assert_contains "a 404 reported as exit 56 points at the version" "no such asset" "$out"
# A broken runner is not going to mend: a write error, a missing curl.
for code in 23 127; do
  out="$(CURL_EXIT=$code CURL_STATUS=000 run -)"; status=$?
  assert_eq "curl exit $code is definitive" 1 "$(requests)"
done

# --- the retry window --------------------------------------------------------
# Six retries fifteen seconds apart, at most three minutes, ten seconds to
# connect. The sleep is stubbed so the default spacing costs nothing.
cat > "$work/bin/sleep" <<'EOF'
#!/usr/bin/env bash
printf '%s\n' "$1" >> "$SLEEP_LOG"
EOF
chmod +x "$work/bin/sleep"
unset CITE_DOWNLOAD_BACKOFF
export SLEEP_LOG="$work/sleeps.log"
: > "$SLEEP_LOG"
out="$(PATH="$work/bin:$PATH" run -)"; status=$?
assert_eq "default window: requests" 7 "$(requests)"
assert_eq "default window: spacing" "15 15 15 15 15 15" "$(tr '\n' ' ' < "$SLEEP_LOG" | sed 's/ $//')"
assert_contains "default connect timeout" "--connect-timeout 10" "$(head -n 1 "$args")"
assert_contains "default time budget" "--max-time 180" "$(head -n 1 "$args")"

: > "$SLEEP_LOG"
out="$(PATH="$work/bin:$PATH" CITE_DOWNLOAD_ATTEMPTS=2 CITE_DOWNLOAD_BACKOFF=1 \
  CITE_DOWNLOAD_MAX_TIME=30 CITE_DOWNLOAD_CONNECT_TIMEOUT=3 run -)"; status=$?
assert_eq "overridden retry count" 3 "$(requests)"
assert_eq "overridden spacing" "1 1" "$(tr '\n' ' ' < "$SLEEP_LOG" | sed 's/ $//')"
assert_contains "overridden connect timeout" "--connect-timeout 3" "$(head -n 1 "$args")"
assert_contains "overridden time budget" "--max-time 30" "$(head -n 1 "$args")"

assert_contains "a stalled request is cut off so it can be retried" \
  "--speed-limit 1 --speed-time 30" "$(head -n 1 "$args")"

# A server that asks for a longer wait gets it.
: > "$SLEEP_LOG"
out="$(PATH="$work/bin:$PATH" CITE_DOWNLOAD_BACKOFF=15 run_local /asked-to-wait/429/1)"; status=$?
assert_eq "Retry-After: exit status" 0 "$status"
assert_eq "Retry-After is honored over a shorter backoff" "40" "$(cat "$SLEEP_LOG")"

# curl takes a fraction of a second to connect, and so does the knob.
out="$(CITE_DOWNLOAD_CONNECT_TIMEOUT=2.5 CURL_TIMES=0 run -)"; status=$?
assert_eq "a fractional connect timeout: exit status" 0 "$status"
assert_contains "a fractional connect timeout is passed on" "--connect-timeout 2.5" "$(cat "$args")"

out="$(CITE_DOWNLOAD_CONNECT_TIMEOUT=soon run -)"; status=$?
assert_eq "a non-numeric connect timeout is refused" 1 "$status"
assert_contains "a non-numeric connect timeout is named" "CITE_DOWNLOAD_CONNECT_TIMEOUT is 'soon'" "$out"
assert_eq "a non-numeric connect timeout makes no request" 0 "$(requests)"

# Retry-After is only a hint: an image without a working awk still retries.
mkdir -p "$work/no-awk"
printf '#!/bin/sh\nexit 127\n' > "$work/no-awk/awk"
chmod +x "$work/no-awk/awk"
out="$(PATH="$work/no-awk:$PATH" CITE_DOWNLOAD_BACKOFF=0 CURL_TIMES=2 run -)"; status=$?
assert_eq "no awk: exit status" 0 "$status"
assert_eq "no awk: requests" 3 "$(requests)"

# A retry that could not start inside the budget is not waited for.
: > "$SLEEP_LOG"
out="$(PATH="$work/bin:$PATH" CITE_DOWNLOAD_BACKOFF=60 CITE_DOWNLOAD_MAX_TIME=30 run -)"; status=$?
assert_eq "a backoff past the budget: requests" 1 "$(requests)"
assert_eq "a backoff past the budget: no sleep" "" "$(cat "$SLEEP_LOG")"

# 0 means no budget, as it does to curl.
out="$(CITE_DOWNLOAD_BACKOFF=0 CITE_DOWNLOAD_MAX_TIME=0 run -)"; status=$?
assert_eq "no budget: requests" 7 "$(requests)"
case "$(cat "$args")" in
  *--max-time*) fail "a zero budget still set --max-time" ;;
esac
export CITE_DOWNLOAD_BACKOFF=0

out="$(CITE_DOWNLOAD_BACKOFF=soon run -)"; status=$?
assert_eq "a non-numeric knob is refused" 1 "$status"
assert_contains "a non-numeric knob is named" "CITE_DOWNLOAD_BACKOFF" "$out"

# --- a failed download: named, cleaned up, and off GITHUB_PATH --------------
out="$(run -)"; status=$?
unset CURL_FAIL
assert_eq "a failing download fails" 1 "$status"
assert_contains "a failure names the release and the attempts" \
  "download failed for v0.8.0 after 7 attempts " "$out"
assert_contains "a failure names the URL" \
  "releases/download/v0.8.0/cite-linux-amd64" "$out"
assert_contains "a failure passes curl's message through" "error: 504" "$out"
assert_not_installed "stubbed 504"

# --- refusals: loud, before any request, naming the accepted shapes ---------
# Each of these used to build a URL that 404s (or, worse, silently downloaded a
# different release), which surfaces as an opaque curl exit 22.
out="$(run 0.8.0)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "version '0.8.0' without the v was accepted"
fi
assert_contains "a version without the v says what to pass" "not a release tag" "$out"
if [ -s "$urls" ]; then
  fail "a rejected version still made a request: $(cat "$urls")"
fi

out="$(run v0.8)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "version 'v0.8' was accepted"
fi

out="$(run - IA32)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "unsupported runner arch was accepted"
fi
assert_contains "unsupported arch is named" "unsupported runner arch: IA32" "$out"

# A missing or malformed VERSION must not fall back to `latest`: that would
# reintroduce the float in the one case where the action cannot tell which
# release it is.
out="$(run - X64 "$(action_path -)")"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a missing VERSION file was accepted"
fi
assert_contains "a missing VERSION file says so" "VERSION is missing" "$out"
if [ -s "$urls" ]; then
  fail "a missing VERSION still made a request: $(cat "$urls")"
fi

out="$(run - X64 "$(action_path "v0.8.0")")"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a v-prefixed VERSION file was accepted"
fi
assert_contains "a v-prefixed VERSION file says what it should hold" "not X.Y.Z" "$out"

out="$(run - X64 "$(action_path "0.8")")"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a malformed VERSION file was accepted"
fi

# --- version-check: the tag, VERSION and the binary's constant must agree ---
# fixture <version-file-content or '-'> <const version in main.go or '-'>
fixture() {
  local dir="$work/repo-$RANDOM$RANDOM"
  mkdir -p "$dir/cmd/cite"
  if [ "$1" != "-" ]; then
    printf '%s' "$1" > "$dir/VERSION"
  fi
  if [ "$2" != "-" ]; then
    printf 'package main\n\nconst version = "%s"\n' "$2" > "$dir/cmd/cite/main.go"
  fi
  printf '%s' "$dir"
}

# The repository's own pins name whatever release VERSION holds, so a
# version bump doesn't have to edit this test.
repo_version="$(tr -d '[:space:]' < "$root/VERSION")"

out="$(bash "$version_check" "v$repo_version" "$root" 2>&1)"; status=$?
assert_eq "this repository's pins agree" 0 "$status"
assert_contains "the agreement is reported" "all name $repo_version" "$out"

out="$(bash "$version_check" "" "$root" 2>&1)"; status=$?
assert_eq "no expected tag is not an error" 0 "$status"

out="$(bash "$version_check" v0.0.1 "$root" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a tag disagreeing with VERSION was accepted"
fi
assert_contains "a disagreeing tag names both values" "does not match VERSION v$repo_version" "$out"

out="$(bash "$version_check" v0.8.0 "$(fixture 0.9.0 0.9.0)" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a tree whose pins disagree with the tag was accepted"
fi
assert_contains "a disagreeing tag is compared against the tree" "does not match VERSION v0.9.0" "$out"

out="$(bash "$version_check" "" "$(fixture 0.8.0 0.7.0)" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a VERSION/main.go mismatch was accepted"
fi
assert_contains "a VERSION/main.go mismatch names both" "main.go says 0.7.0, VERSION says 0.8.0" "$out"

out="$(bash "$version_check" "" "$(fixture - 0.8.0)" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a missing VERSION file was accepted"
fi
assert_contains "a missing VERSION file is named" "VERSION is missing" "$out"

out="$(bash "$version_check" "" "$(fixture v0.8.0 0.8.0)" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a v-prefixed VERSION file was accepted"
fi
assert_contains "a v-prefixed VERSION file is named" "the tag carries the v" "$out"

out="$(bash "$version_check" "" "$(fixture abc 0.8.0)" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a non-version VERSION file was accepted"
fi

out="$(bash "$version_check" "" "$(fixture 0.8.0 -)" 2>&1)"; status=$?
if [ "$status" -eq 0 ]; then
  fail "a missing cmd/cite/main.go was accepted"
fi

if [ "$fails" -gt 0 ]; then
  printf '\n%s download/version problem(s).\n' "$fails" >&2
  exit 1
fi

printf 'ok — the version default, the refusals, the retries, and the three version pins\n'
