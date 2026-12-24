#!/usr/bin/env bash
# Tests the step of each example workflow that downloads the Cite binary.
#
# Usage: bash scripts/example-download_test.sh
#
# People copy the examples into repositories that do not have
# scripts/download-cite.sh, so each step carries its own retry loop. This test
# takes the step out of the YAML and runs it as GitHub does, against a server
# on 127.0.0.1. It changes only the host and the install directory, and it puts
# a `sleep` that returns at once first on the PATH.

set -uo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
server=
trap '[ -z "$server" ] || kill "$server" 2>/dev/null; rm -rf "$work"' EXIT
fails=0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  fails=$((fails + 1))
}

# The path of a request is /<case>/<answers>/<the path on github.com>. The
# server gives the answers in turn and repeats the last one. "cut" is a 200
# that closes the connection before the whole file is sent.
cat > "$work/server.py" <<'PY'
import collections, http.server, os, sys

work = sys.argv[1]
seen = collections.Counter()


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        _, case, answers, path = self.path.split("/", 3)
        answers = answers.split(",")
        answer = answers[min(seen[case], len(answers) - 1)]
        seen[case] += 1
        with open(f"{work}/{case}.requests", "a") as log:
            log.write(self.path + "\n")
        body = f"binary for {path}".encode()
        self.send_response(200 if answer == "cut" else int(answer), "Answer")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body[:6] if answer == "cut" else body)

    def log_message(self, *args):
        pass


httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(f"{work}/port.part", "w") as f:
    f.write(str(httpd.server_port))
os.rename(f"{work}/port.part", f"{work}/port")
httpd.serve_forever()
PY
python3 "$work/server.py" "$work" &
server=$!
for _ in $(seq 100); do
  [ -s "$work/port" ] && break
  sleep 0.1
done
[ -s "$work/port" ] || { echo "FAIL: the test server did not start" >&2; exit 1; }
port="$(cat "$work/port")"

mkdir "$work/bin"
cat > "$work/bin/sleep" <<'SH'
#!/bin/sh
echo "$1" >> "$SLEEPS"
SH
chmod +x "$work/bin/sleep"

# A curl that cannot write its file.
mkdir "$work/no-write"
cat > "$work/no-write/curl" <<'SH'
#!/bin/sh
echo "$*" >> "$REQUESTS"
printf 200
exit 23
SH
chmod +x "$work/no-write/curl"

# step <example>: the script of its download step, without the YAML indent.
step() {
  awk '
    /^      - / { on = tolower($0) ~ /name: download cite binary/; body = 0 }
    on && /^        run: \|/ { body = 1; next }
    body { sub(/^          /, ""); print }
  ' "$1"
}

# run <example> <answers> [first line] [bin directory]: runs the step. Sets status, out,
# requests, sleeps and file, the path it installs to.
cases=0
run() {
  cases=$((cases + 1))
  local id="case$cases" dir="$work/case$cases.d" version
  mkdir "$dir"
  version="$(sed -n 's/^ *CITE_VERSION: *//p' "$1")"
  want="binary for elecnix/cite/releases/download/$version/cite-linux-amd64"
  file="$dir/cite"
  {
    printf '%s\n' "${3:-}"
    step "$1" | sed -e "s|https://github.com/|http://127.0.0.1:$port/$id/$2/|" -e "s|/usr/local/bin/|$dir/|g"
  } > "$dir/step.sh"
  : > "$work/$id.requests"
  : > "$work/$id.sleeps"
  out="$(cd "$dir" && env PATH="${4:+$4:}$work/bin:$PATH" REQUESTS="$work/$id.requests" SLEEPS="$work/$id.sleeps" no_proxy=127.0.0.1 \
    CITE_VERSION="$version" RUNNER_ARCH=X64 bash --noprofile --norc -eo pipefail step.sh 2>&1)"
  status=$?
  requests="$(wc -l < "$work/$id.requests" | tr -d ' ')"
  sleeps="$(tr '\n' ' ' < "$work/$id.sleeps")"
}

# succeeds <name> <requests>
succeeds() {
  [ "$status" -eq 0 ] || fail "$1: exit $status after $requests request(s), want success: $out"
  [ "$requests" -eq "$2" ] || fail "$1: $requests request(s), want $2"
  [ -x "$file" ] && [ "$(cat "$file")" = "$want" ] || fail "$1: the installed file is not the binary"
}

# stops <name> <requests> <text of the message>
stops() {
  [ "$status" -ne 0 ] || fail "$1: the step succeeded"
  [ "$requests" -eq "$2" ] || fail "$1: $requests request(s), want $2"
  [ ! -e "$file" ] || fail "$1: a file is left at the install path"
  case "$out" in
    *"::error::"*"$3"*) ;;
    *) fail "$1: no error that says '$3': $out" ;;
  esac
}

examples="$(grep -l 'github.com/elecnix/cite/releases/download/' "$root"/examples/*.yml)"
[ "$(printf '%s\n' "$examples" | wc -l)" -ge 3 ] || fail "found fewer than three examples that download Cite"

first=
for example in $examples; do
  name="${example#"$root/"}"

  run "$example" 200
  succeeds "$name, 200" 1

  run "$example" 618,618,618,200
  succeeds "$name, 618 three times and then 200" 4
  [ "$sleeps" = "15 15 15 " ] || fail "$name, 618 three times: waited '$sleeps', want 15 seconds each time"

  run "$example" cut,200
  succeeds "$name, a partial download and then 200" 2

  run "$example" 618
  stops "$name, always 618" 7 "after 7 attempt(s) (HTTP 618"

  run "$example" cut
  stops "$name, always a partial download" 7 "after 7 attempt(s)"

  for answer in 400 401 404 405 410 451; do
    run "$example" "$answer,200"
    stops "$name, $answer" 1 "after 1 attempt(s) (HTTP $answer"
  done

  run "$example" 403,503,200
  succeeds "$name, 403 and 503 and then 200" 3

  run "$example" 200 "" "$work/no-write"
  stops "$name, curl cannot write" 1 "after 1 attempt(s) (HTTP 200, curl exit 23)"
  case "$(cat "$work/case$cases.requests")" in
    *"--speed-limit 1 --speed-time 30 --max-time 1"[78]*) ;;
    *) fail "$name: curl runs without its time limits" ;;
  esac

  # The step cannot delete what is at the install path, and still says why it
  # failed.
  run "$example" 618 "mkdir -p cite/kept"
  [ "$status" -ne 0 ] || fail "$name, a file it cannot delete: the step succeeded"
  case "$out" in
    *"::error::"*) ;;
    *) fail "$name, a file it cannot delete: no error: $out" ;;
  esac

  # A retry that would not fit in the three minutes is not made.
  run "$example" 618 "SECONDS=160"
  stops "$name, 618 late in the window" 1 "after 1 attempt(s) (HTTP 618"

  # Everything from the loop's comment to the end is the same in each example.
  loop="$(step "$example" | sed -n '/^# GitHub can refuse/,$p')"
  [ -n "$loop" ] || fail "$name: the retry loop is missing"
  if [ -z "$first" ]; then
    first="$name" first_loop="$loop"
  elif [ "$loop" != "$first_loop" ]; then
    fail "$name: the retry loop differs from the one in $first"
  fi
done

if [ "$fails" -gt 0 ]; then
  printf '\n%d problem(s) in the download steps of the examples.\n' "$fails" >&2
  exit 1
fi
echo "ok — the download step of each example"
