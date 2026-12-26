#!/usr/bin/env bash
# Checks the `env:` of every documented step that uses this action.
#
# Usage: bash scripts/action-env_test.sh
#
# action.yml sets some variables of its own steps from its inputs, such as
# MODEL_API_KEY from `model_api_key`. A snippet that sets one of them in the
# `env:` of its `uses: elecnix/cite@...` step gives the variable two sources,
# and the action's own value may replace the snippet's. The snippets therefore
# pass such a value through the input.
#
# The list of variables comes from action.yml, so a new input is covered
# without a change here. A step that runs the CLI has no inputs, and its `env:`
# is the right place for these variables.
#
# The check reads YAML files and the fenced blocks of Markdown files. It also
# searches each line for such a step, outside backticks, and fails when it could
# not read a step or its `env:`, because one it misses would pass without a word.

set -uo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
fails=0

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  fails=$((fails + 1))
}

cat > "$work/check.py" <<'PY'
"""check.py <action.yml> <file>...: report variables a step sets twice."""
import re
import sys

KEY = re.compile(r"""(["']?)([A-Za-z_][\w-]*)\1\s*:(?=\s|$)\s*(.*)""")
# Prose quotes the step in backticks, and is not one.
USES = re.compile(r"""(?<![`\w])["']?uses["']?\s*:\s*["']?elecnix/cite@""")
INPUT = re.compile(r"\binputs\.([\w-]+)")


def indent_of(line):
    return len(line) - len(line.lstrip(" "))


def steps(path):
    """Each sequence item, as a list of (line number, column, text)."""
    markdown = path.endswith(".md")
    fenced = not markdown
    item, at = None, 0
    for number, line in enumerate(open(path, encoding="utf-8"), 1):
        line = line.rstrip().expandtabs()
        if markdown and re.match(r"\s*(```|~~~)", line):
            if item:
                yield item
            item, fenced = None, not fenced
            continue
        if not fenced or not line.strip() or line.lstrip().startswith("#"):
            continue
        column = indent_of(line)
        if item and column <= at:
            yield item
            item = None
        dash = re.match(r"\s*-\s+", line)
        if item is None and dash:
            item, at = [], column
            column, line = dash.end(), line[dash.end():]
        if item is not None:
            item.append((number, column, line.strip()))
    if item:
        yield item


def env_of(item):
    """The variables in the `env:` of a step, as {name: (line, value)}, and the
    lines of that `env:` which this check cannot read, such as an alias."""
    found, unread, inside = {}, [], None
    for number, column, text in item:
        key = KEY.match(text)
        if column == item[0][1]:
            inside = None
            if key and key[2] == "env":
                value = re.sub(r"(^|\s)#.*", "", key[3])
                if re.fullmatch(r"\{.*\}", value):
                    for name, value in re.findall(r"""["']?(\w+)["']?\s*:\s*([^,}]*)""", value):
                        found[name] = (number, value)
                elif re.fullmatch(r"(&\S+)?", value):
                    inside = -1
                else:
                    unread.append(number)
        elif inside is not None:
            if inside < 0:
                inside = column
            if column == inside and key:
                found[key[2]] = (number, key[3])
            elif column == inside:
                unread.append(number)
    return found, unread


action, files = sys.argv[1], sys.argv[2:]
owned = {}
for step in steps(action):
    for name, (_, value) in env_of(step)[0].items():
        source = INPUT.search(value)
        if source:
            owned[name] = source[1]
if not owned:
    sys.exit(f"{action}: found no variable set from an input; its layout changed")

bad = read = 0
for path in files:
    lines = [n for n, line in enumerate(open(path, encoding="utf-8"), 1) if USES.search(line)]
    for step in steps(path):
        # `uses` counts only as a key of the step itself.
        uses = [n for n, column, text in step if column == step[0][1] and USES.match(text)]
        if not uses:
            continue
        read += 1
        lines.remove(uses[0])
        found, unread = env_of(step)
        for number in unread:
            bad += 1
            print(f"{path}:{number}: this check could not read the `env:` of the step")
        for name, (number, _) in found.items():
            if name in owned:
                bad += 1
                print(f"{path}:{number}: sets {name} in the step's `env:`, but action.yml sets it "
                      f"from its `{owned[name]}` input, so this value may not reach Cite; "
                      f"pass `{owned[name]}` in `with:`")
    for number in lines:
        bad += 1
        print(f"{path}:{number}: this check could not read the step that uses the action")
print(f"read {read} step(s), {len(owned)} variable(s)")
sys.exit(1 if bad else 0)
PY

# expect <name> <want-status> <text the output must have> <extension> <snippet>
cases=0
expect() {
  cases=$((cases + 1))
  local f="$work/case$cases.$4" out status
  printf '%s\n' "$5" > "$f"
  out="$(python3 "$work/check.py" "$root/action.yml" "$f" 2>&1)"
  status=$?
  [ "$status" -eq "$2" ] || fail "$1: exit $status, want $2: $out"
  case "$out" in
    *"$3"*) ;;
    *) fail "$1: no '$3' in the output: $out" ;;
  esac
}

expect "the key in env" 1 '.yml:4: sets MODEL_API_KEY' yml 'steps:
  - uses: elecnix/cite@<full-sha>
    env:
      MODEL_API_KEY: x'

expect "env before uses, in a named step" 1 'sets MODEL_API_KEY' yml 'steps:
  - name: Review
    env:
      OTHER: y
      MODEL_API_KEY: x
    uses: "elecnix/cite@v1"'

expect "quoted keys" 1 'sets MODEL_API_KEY' yml 'steps:
  - "uses": elecnix/cite@v1
    "env":
      "MODEL_API_KEY": x'

expect "env on one line" 1 'sets MODEL_ID' yml 'steps:
- uses: elecnix/cite@v1
  env: { OTHER: y, MODEL_ID: x }'

expect "another input, beside with" 1 'pass `max_output_tokens`' yml 'steps:
  - uses: elecnix/cite@v1
    with:
      model_api_key: x
    env:
      CITE_MAX_OUTPUT_TOKENS: 1'

expect "a fenced block in Markdown" 1 '.md:6: sets MODEL_API_KEY' md '- A list before the block.

```yaml
      - uses: elecnix/cite@v1
        env:
          MODEL_API_KEY: x
```'

expect "a step the check cannot read" 1 'could not read the step' yml 'uses: elecnix/cite@v1
env:
  MODEL_API_KEY: x'

expect "a Markdown block indented with a tab" 1 'sets MODEL_API_KEY' md '1. Add the step:

	```yaml
	- uses: elecnix/cite@v1
	  env:
	    MODEL_API_KEY: x
	```'

expect "a step on one line" 1 'could not read the step' yml 'steps:
  - { uses: elecnix/cite@v1, env: { MODEL_API_KEY: x } }'

expect "a commented-out step" 1 'could not read the step' yml '#  - uses: elecnix/cite@v1
#    env:
#      MODEL_API_KEY: x'

expect "a block inside a quote" 1 'could not read the step' md '> ```yaml
> - uses: elecnix/cite@v1
>   env:
>     MODEL_API_KEY: x
> ```'

expect "env from an alias" 1 'could not read the `env:`' yml 'steps:
  - uses: elecnix/cite@v1
    env: *shared'

expect "env that merges an alias" 1 'could not read the `env:`' yml 'steps:
  - uses: elecnix/cite@v1
    env:
      <<: *shared'

expect "env in braces over several lines" 1 'could not read the `env:`' yml 'steps:
  - uses: elecnix/cite@v1
    env: {
      OTHER: y, MODEL_API_KEY: x
    }'

expect "a sentence that quotes a step" 0 'read 0 step(s)' md 'Pin `uses: elecnix/cite@<full-sha>` in the workflow.'

expect "env with an anchor and a comment" 1 '.yml:4: sets MODEL_API_KEY' yml 'steps:
  - uses: elecnix/cite@v1
    env: &shared # used again below
      MODEL_API_KEY: x'

expect "the key as an input" 0 'read 1 step(s)' yml 'steps:
  - uses: elecnix/cite@v1
    with:
      model_api_key: x'

expect "a variable the action does not set from an input" 0 'read 1 step(s)' yml 'steps:
  - uses: elecnix/cite@v1
    env:
      PR_NUMBER: 1'

# The control: the CLI reads its settings from the environment.
expect "a step that runs the CLI" 0 'read 1 step(s)' yml 'steps:
  - uses: elecnix/cite@v1
    with:
      model_api_key: x
  - run: cite review
    env:
      MODEL_API_KEY: x'

cd "$root" || exit 1
files=()
while IFS= read -r f; do
  files+=("$f")
done < <(git grep -lE "uses[\"']?:[[:space:]]*[\"']?elecnix/cite@" -- '*.md' '*.yml' '*.yaml')
if [ "${#files[@]}" -eq 0 ]; then
  fail "no step that uses elecnix/cite found: the search or the layout changed"
else
  if report="$(python3 "$work/check.py" action.yml "${files[@]}" 2>&1)"; then
    summary="$report"
  else
    while IFS= read -r line; do
      case "$line" in
        "read "*" step(s), "*) ;;
        *) fail "$line" ;;
      esac
    done <<< "$report"
  fi
fi

if [ "$fails" -gt 0 ]; then
  printf '\n%d problem(s) with the variables of documented steps.\n' "$fails" >&2
  exit 1
fi
echo "ok — no documented step sets a variable that action.yml sets from an input ($summary)"
