#!/usr/bin/env bash
# Download the Cite release binary the composite action should run.
#
# This lives in a script rather than inline in action.yml because which
# version a consumer gets is a contract, and a contract belongs somewhere it
# can be tested: scripts/download-cite_test.sh exercises every branch below
# with a stubbed curl, while a YAML step is only reachable from a runner.
#
# Version resolution (issue #94):
#   version: (unset)   the release this action belongs to. VERSION sits next to
#                      action.yml and is checked out with it, so
#                      `uses: elecnix/cite@<full-sha>` pins the binary as well
#                      as the action. That is the pair docs/release.md already
#                      asks consumers to pin, and before this the binary
#                      floated to whatever shipped last.
#   version: latest    the newest published release, deliberately floating.
#                      An upgrade policy a consumer opts into, not a default.
#   version: vX.Y.Z    that release, exactly.
#
# The URL for an explicit version is the explicit-tag form, which needs no
# server-side "which release is newest" resolution and no redirect hop; the
# floating form is the only one that uses the releases/latest redirect.
#
# Inputs (environment):
#   CITE_VERSION        the `version` input: a release tag, `latest`, or empty
#   GITHUB_ACTION_PATH  where the action was checked out (holds VERSION)
#   RUNNER_ARCH         X64 or ARM64
#   RUNNER_TEMP         writable directory for the binary
#   GITHUB_PATH         file the install directory is appended to
#   GITHUB_STEP_SUMMARY file a download failure is also written to, if set
#   CURL                curl command to use (default: curl; overridable for
#                       tests, which stub it rather than reach the network)
#   CITE_DOWNLOAD_ATTEMPTS, CITE_DOWNLOAD_BACKOFF, CITE_DOWNLOAD_MAX_TIME,
#                       CITE_DOWNLOAD_CONNECT_TIMEOUT: the retry window below

set -euo pipefail

ACTION_PATH="${GITHUB_ACTION_PATH:?GITHUB_ACTION_PATH must be set}"
CITE_VERSION="${CITE_VERSION:-}"
RUNNER_ARCH="${RUNNER_ARCH:?RUNNER_ARCH must be set}"
RUNNER_TEMP="${RUNNER_TEMP:?RUNNER_TEMP must be set}"
GITHUB_PATH="${GITHUB_PATH:?GITHUB_PATH must be set}"
CURL="${CURL:-curl}"

# The version file holds the bare version, the way cmd/cite/main.go does:
# tags carry the `v`, the version itself does not. One format, and
# scripts/version-check.sh enforces it at release time so a consumer never
# downloads a tag that was assembled from two different conventions.
# The version pattern is the tag pattern without its `^v`, so the two cannot
# drift apart.
tag_re='^v[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.-]+)?$'
version_re="^${tag_re#^v}"

case "$CITE_VERSION" in
  '')
    if [ ! -r "$ACTION_PATH/VERSION" ]; then
      echo "cite: $ACTION_PATH/VERSION is missing; cannot tell which release this action is. Pass version: vX.Y.Z or version: latest." >&2
      exit 1
    fi
    own_version="$(tr -d '[:space:]' < "$ACTION_PATH/VERSION")"
    if ! printf '%s' "$own_version" | grep -qE "$version_re"; then
      echo "cite: $ACTION_PATH/VERSION holds '$own_version', which is not X.Y.Z. Pass version: vX.Y.Z or version: latest." >&2
      exit 1
    fi
    resolved="v$own_version"
    ;;
  latest)
    resolved="latest"
    ;;
  *)
    if ! printf '%s' "$CITE_VERSION" | grep -qE "$tag_re"; then
      echo "cite: version input '$CITE_VERSION' is not a release tag. Use vX.Y.Z, or latest to track the newest release." >&2
      exit 1
    fi
    resolved="$CITE_VERSION"
    ;;
esac

case "$RUNNER_ARCH" in
  X64) arch=amd64 ;;
  ARM64) arch=arm64 ;;
  *) echo "unsupported runner arch: $RUNNER_ARCH" >&2; exit 1 ;;
esac

if [ "$resolved" = "latest" ]; then
  url="https://github.com/elecnix/cite/releases/latest/download/cite-linux-${arch}"
else
  url="https://github.com/elecnix/cite/releases/download/${resolved}/cite-linux-${arch}"
fi

# Install into a per-run writable directory instead of a system path:
# /usr/local/bin is root-owned on self-hosted runners (e.g. ARC images run the
# runner as non-root), and installing a CLI must never require root.
# Exporting the directory onto GITHUB_PATH makes `cite` resolvable in every
# later step, exactly as installing into /usr/local/bin did.
cite_bin="$RUNNER_TEMP/cite-bin"
mkdir -p "$cite_bin"

# The download is retried for minutes, not seconds. Measured on 2026-09-21: the
# release-asset endpoint answered four fast 504s inside about seven seconds,
# then served the same URL normally, so the job died over a blip a longer
# window would have ridden out (elecnix/gridkeeper run 35618280194). Defaults:
# six retries fifteen seconds apart, at most three minutes in all, requests
# included (0 lifts that bound), ten seconds to connect. Each knob is
# overridable, because this is wall-clock time every consumer's job pays.
#
# The loop is here rather than in `curl --retry` because curl retries only 408,
# 429, 500, 502, 503 and 504, and the release CDN also refuses with HTTP 618
# (elecnix/your-attention#389). Every failure is retried unless another request
# cannot change the answer, so a mistyped `version:` input (a 404) still fails
# at once. 403 is retried because a CDN can answer it when it throttles.
knob() { # knob <name> <default>: a whole number from the environment
  local value="${!1:-$2}"
  if ! [[ "$value" =~ ^[0-9]+$ ]]; then
    echo "cite: $1 is '$value', which is not a whole number." >&2
    return 1
  fi
  echo "$((10#$value))"
}
retries="$(knob CITE_DOWNLOAD_ATTEMPTS 6)"
backoff="$(knob CITE_DOWNLOAD_BACKOFF 15)"
max_time="$(knob CITE_DOWNLOAD_MAX_TIME 180)"
connect_timeout="${CITE_DOWNLOAD_CONNECT_TIMEOUT:-10}"
if ! [[ "$connect_timeout" =~ ^[0-9]+(\.[0-9]+)?$ ]]; then
  echo "cite: CITE_DOWNLOAD_CONNECT_TIMEOUT is '$connect_timeout', which is not a number." >&2
  exit 1
fi

# The version and URL are printed before the download so a failed fetch is
# diagnosable from the log alone: which version, which platform, which URL.
echo "cite: downloading $resolved ($url)"

curl_log="$RUNNER_TEMP/cite-download.err"
headers="$RUNNER_TEMP/cite-download.headers"
started=$SECONDS
tries=0
while :; do
  tries=$((tries + 1))
  # A request that stalls is cut off, so it leaves time for another one.
  limits=(--connect-timeout "$connect_timeout" --speed-limit 1 --speed-time 30)
  if [ "$max_time" -gt 0 ]; then
    left=$((max_time - (SECONDS - started)))
    # curl reads --max-time 0 as no limit.
    limits+=(--max-time "$((left > 0 ? left : 1))")
  fi

  rc=0
  : > "$headers"
  status="$("$CURL" -fsSL "${limits[@]}" -D "$headers" -w '%{http_code}' \
    -o "$cite_bin/cite" "$url" 2>"$curl_log")" || rc=$?
  cat "$curl_log" >&2
  [ "$rc" -eq 0 ] && break

  # curl -o leaves whatever it wrote before it gave up. Remove it rather than
  # leave a truncated binary where a later step would run it.
  rm -f "$cite_bin/cite"

  # The status decides, not curl's exit code: some releases report an HTTP/2
  # error status as a receive error (56) rather than 22.
  [[ "$status" =~ ^[0-9]+$ ]] || status=000
  if [ "$((10#$status))" -ge 400 ]; then
    reason="HTTP $status"
  else
    reason="$(tail -n 1 "$curl_log")"
    reason="${reason:-curl exit $rc}"
  fi

  # Definitive: the server's answer about this request, or a runner that
  # cannot run curl or write the file.
  case "$status" in
    400 | 401 | 404 | 405 | 410 | 451) break ;;
  esac
  case "$rc" in
    2 | 3 | 23 | 126 | 127) break ;;
  esac
  [ "$tries" -gt "$retries" ] && break
  # Wait longer when the server asks for it. Redirects leave several header
  # blocks, and only the last one answers for this failure.
  wait_for="$backoff"
  # It is only a hint, so failing to read it never ends the loop.
  asked="$(awk '/^HTTP\// { v = "" }
    tolower($0) ~ /^retry-after:/ { v = $0; sub(/^[^:]*:[ \t]*/, "", v) }
    END { print v }' "$headers" | tr -d '\r')" || asked=""
  if [[ "$asked" =~ ^[0-9]+$ ]] && [ "$((10#$asked))" -gt "$wait_for" ]; then
    wait_for="$((10#$asked))"
  fi
  # A retry that could not start inside the budget is not worth waiting for.
  [ "$max_time" -gt 0 ] && [ $((SECONDS - started + wait_for)) -ge "$max_time" ] && break

  echo "cite: attempt $tries failed ($reason); retrying in ${wait_for}s" >&2
  sleep "$wait_for"
done

if [ "$rc" -ne 0 ]; then
  noun=attempts
  [ "$tries" -eq 1 ] && noun=attempt
  case "$status" in
    404 | 410)
      advice="Release $resolved has no such asset. Check the \`version\` input."
      ;;
    *)
      advice="The check could not run, and this says nothing about the pull request. Re-run the job later."
      ;;
  esac
  summary="download failed for $resolved after $tries $noun in $((SECONDS - started))s: $reason"
  echo "cite: $summary: $url" >&2
  echo "cite: $advice" >&2
  if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
    printf '### Cite: %s\n\n%s\n\nURL: %s\n' "$summary" "$advice" "$url" >> "$GITHUB_STEP_SUMMARY"
  fi
  exit 1
fi
chmod +x "$cite_bin/cite"
echo "$cite_bin" >> "$GITHUB_PATH"
