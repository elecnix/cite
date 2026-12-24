# Troubleshooting

When a review looks wrong, work down this chain. Each step narrows the question
from "the review was bad" to the specific mechanism that produced it.

## The diagnostic flow

```
bad review
  → open the run artifact (linked from the review body)
    → read the drop log inside it
      → cite doctor   (instruction-file questions)
        → cite soak    (does it reproduce on the benchmark?)
```

**1. The run artifact.** Every review body links the run artifact for its run.
Per finding it records the model that produced it, the files that the
reviewer saw, which instruction sections were used, token counts, the
evidence-match level, and the verdict of the verification pass. This answers
"why did you say that".

**2. The drop log.** The same artifact answers "why didn't you say that". Every
finding killed by the evidence gate, the anchor check, an unverified external
claim, the comment budget, or a suppression is recorded there with its reason.
"The model found your bug and the evidence gate killed it" and "the model missed
it" are different failures with different fixes, and the drop log distinguishes
them.

**2b. The forensics archive.** When a review FAILS, the GitHub Action uploads a
`cite-forensics-<run id>-…` artifact (download it from the run's summary page):
the full step log plus `cite-run-record.json`, which carries the per-attempt
call log. It records when each model call started, how long it ran, how it ended
(`ok`, `deadline_exceeded`, `truncated`, …) and what it cost in tokens. This
answers "why did the run take so long / what did it burn" without the raw log,
which is truncated and unavailable for in-progress runs. When the failure was a
token-cap truncation, the archive also includes
`cite-truncated-response.json`: the raw response body the model was emitting
when it hit the cap. The review of that file is recorded as errored rather
than parsed, so this capture is the only place that content is kept. Set
`archive_on_failure: false` to disable. Note that a run killed mid-flight
still archives its partial record.

**2c. The wire capture (opt-in).** The forensics archive answers what a run
concluded and what it spent. It cannot answer what the provider actually sent
back, because a response the review schema rejected is never written down. The
run log states the error, the run record lists the call, and the bytes
themselves survive nowhere. A run that ends in `response violated the review
schema (schema: version 0, want 1)`, which a consumer repository has seen, is
undiagnosable from the artifact, which writes none of those bytes down. An
operator cannot tell whether the provider ignored `response_format` or whether
it answered with a schema of its own invention, and a provider that stopped
mid-document looks identical from here.

Set the action's `capture_wire: true` input and the action uploads a
`cite-wire-<run id>-…` artifact, kept 7 days, on every run rather than only on
failure. The artifact has one document per model call plus a `manifest.json`:

| Field | What it is |
| -- | -- |
| `request.body` | The exact JSON body sent, so the system prompt, the user payload with the diff, the `response_format` or `tools` payload, and the `temperature` and `max_tokens` values. |
| `request_headers` | Every request header by name. Values are kept for an allowlist of five (`content-type`, `content-length`, `accept`, `user-agent`, `x-session-id`) and replaced everywhere else. |
| `response_headers` | Every response header, with credential-bearing names replaced and every value scrubbed. |
| `response.body` | The exact raw bytes that came back, before any decoding or parsing. |
| `response_status`, `response_status_text` | The HTTP status line. |
| `outcome` | `ok`, `parse-failure`, or `http-error`. A rejected response also states the parse error in `rejected_reason`. |
| `model`, `provider_host`, `request_path` | Which model, which host, which path. The query string and the userinfo are both dropped. |
| `request.sha256`, `response.sha256` | Hashes of the exact bytes, so two runs of the same input can be compared without reading the prompt. |
| `usage` | The provider's token counters. |
| `redaction` | Which header names are masked, and how many values were masked in this document. |

`manifest.json` gives one row per call with the call index, model, provider
host, input hash, token counts and outcome, so an operator can triage the
directory without opening any document. When the review schema refuses a
response, that document records outcome `parse-failure`, a parse error, and the
rejected bytes verbatim. That case is why the feature exists. On a token-cap
truncation the same raw bytes appear with outcome `http-error` and a note that
says which setting cut it, so this artifact supersedes `cite-truncated-response.json` for
diagnosis. Cite still writes that file, because a run which never opted in
depends on it.

**A capture contains the prompt, and the prompt contains the diff.** The
capture is the reviewer's whole input, so a capture of a private repository is
private review material. Masking covers credentials, which makes the directory
safe to share inside the repository, and it covers nothing else. Download what
you need, delete the artifact once the diagnosis is done, and treat what you
downloaded as you would treat the pull request itself. The input is off by
default for that reason, not because the feature is unfinished.

Masking is the one guarantee a capture makes about content, and it is
allowlist-first: a list of credential header names is a guess about what a
provider will send, and providers invent headers.

- **request headers, by allowlist.** Cite chooses every header it sends, so
  the safe set is knowable: `content-type`, `content-length`, `accept`,
  `user-agent` and `x-session-id` keep their values, and every other header
  keeps its name and loses its value. A header name this repository has never
  seen is masked by the rule rather than by luck. Each document records the
  allowlist it was built with in `redaction.request_header_allowlist`;
- **response headers, by name and then by value.** The provider writes these,
  and they are the diagnosis (request ids, rate-limit counters, the upstream
  model), so they are not dropped by an allowlist. A name that reads like a
  credential is replaced (`Authorization`, `Proxy-Authorization`, `Cookie`,
  `Set-Cookie`, `api-key`, `x-api-key`, and anything containing `token`,
  `secret`, `password`, `credential` or `authenticate`), and every remaining
  value is scrubbed for the key and for inline credentials;
- **the value of your provider key is replaced everywhere**, in a body, a
  header or a URL. The key is a header and never enters a body
  ([security.md](security.md), I4), so the only way one could end up in a
  capture is a gateway that reflects a request header into its own error page.
  This closes that path;
- **an inline `Bearer`, `Basic` or `token` credential inside a body is
  replaced** too, for the same reason;
- **the URL is recorded as host and path.** The query string is dropped whole,
  because a parameter name is not a reliable place to look for a credential;
- **a value shorter than 8 bytes is not searched for in bodies**, because
  masking a three-character key would corrupt the reviewed source around it.
  Each document records how many such values this run held in
  `redaction.secret_values_too_short_to_mask`.

Read a capture from the files inside the artifact. Cite never echoes one
into a job log, and the manifest lists sizes, hashes and counters only.

The capture is a passive observer. It never changes the verdict, the findings,
the coverage, the bounded per-file retry budget, or the fail-closed
`tool_failure_blocks` behaviour; a run with the capture on and a run with it off
reach the same conclusion.

`--capture-dir` (or `CITE_CAPTURE_DIR`) sets where the documents go, and the
action points it at `$RUNNER_TEMP/cite-wire`. `--capture-max-bytes` (or
`CITE_CAPTURE_MAX_BYTES`) sets the per-body ceiling, 256 KiB by default. A body
over the ceiling arrives cut, with `truncated`, `original_bytes` and a note
naming the setting that cut it, and the manifest
row carries `request_omitted_bytes` and `response_omitted_bytes`, so a cut is
never silent. Set either in the workflow's own `env:`. Neither needs an
input.

Outside CI, `cite review --diff patch.diff --capture-wire` (`CITE_CAPTURE_WIRE=1`
works too) writes the same directory under the system temp directory, which is the quickest way to
see what your provider actually answered.

A successful run uploads `cite-run-record-<run id>-…` instead, kept for 14
days: the run record JSON alone. Set `archive_run_record: false` to skip it.
Both names end in the attempt, the job id and a random part, so two jobs of
one run never collide. Each entry in its `calls` array has the call's
`cache_read_tokens`, `cache_write_tokens`, the upstream `provider` that served
it, and the `prefix_bytes` and `prompt_bytes` that `cache_ceiling` comes from.
When the printed cache-hit rate is below 80% of the ceiling, look there first.
Several providers in one run mean the calls read several caches.

**3. `cite doctor`.** For anything about instruction files (what was read, what
was ignored, what was classified as authoring rather than reviewable), run:

```
cite doctor
```

It prints, for any path, which instruction files matched, in what order,
which sections survived triage, and which were classified as authoring. It also
warns when [CONFORMANCE.md](../CONFORMANCE.md) is over 90 days old.

**4. `cite soak`.** If a behaviour looks like a pipeline regression (schema
violations, anchors landing outside the diff, fingerprint churn, carry-forward
losses), reproduce it on the benchmark corpus:

```
cite soak bench/cases
```

`soak` is a regression harness. It reports schema validity, anchor placement,
fingerprint stability across a reformat, incremental carry-forward,
latency and cost budgets, and a stability number across repeats. A case that
reproduces your bad review is a benchmark case. See
[CONTRIBUTING.md](../CONTRIBUTING.md).

## Common cases

### Why was my finding dropped?

Open the run artifact and find the finding in the drop log. The usual reasons,
in frequency order:

- **The quote did not match the file** at any evidence level. The quote is the
  grounding check; a paraphrase fails it. This is by design: see
  [noise.md](noise.md).
- **The quote matched but did not intersect an added or modified line.** The
  reviewer comments on the change, not the file.
- **An external claim did not verify.** A path or symbol that does not exist,
  or a claim about version behaviour, is rejected outright because it cannot be
  checked without network access.
- **The budget.** `N = clamp(3, 3 + floor(changed_lines / 250), 10)`, at most 2
  per file. The assembly call's cut reason is in the drop log.
- **The category is off.** `convention` and `error-swallow` are off unless
  `nits: true`.

### Why did nothing get posted?

- **Silence is a valid review.** Nothing to say means nothing posted. There is
  no comment and no "LGTM". The check run still concludes, with a one-line
  summary. Check the check run before assuming the workflow did not run.
- **Everything was skipped.** Generated files, lockfiles, vendored trees,
  minified output, and binaries are skipped with a named reason; `paths_ignore`
  adds to the list. Every skip appears on the check summary.
- **The pull request was already reviewed and nothing changed.** Incremental
  re-review re-reviews only files whose content changed, comparing content
  hashes rather than commits. Findings on untouched files carry forward; they do
  not re-post.

### The check run failed with a coverage error

Coverage failure means `COULD_NOT_EVALUATE`, which is fail-closed on purpose: a
review that did not read everything must not look like a clean pass. The check
summary names the cause:

- **A file errored or the provider was unavailable.** Retry the run. If it
  recurs, move the call to an endpoint that answers: the action's
  `model_base_url` and `model_id` inputs are what the review call reads, so
  changing them in the workflow's `with:` block and re-running switches
  provider for every run after that. Through a router such as OpenRouter, also
  set the action's `require_parameters` input to `'true'`: routing then refuses
  an endpoint that drops the schema instead of answering in prose; see
  [require parameters](configuration.md#require-parameters).
- **`parse_failure`.** The model's answer could not be decoded, or it broke the
  review schema. A blank body, a strict JSON decode failure (truncated output,
  single-quoted keys) and a schema violation are all re-asked, twice per file
  and from that file's own budget, so a file the model cannot answer spends two
  re-asks of its own and none of the run's retry budget. The rest of the diff
  is reviewed regardless, and the run record reports how many re-asks each
  file spent. A wrong-path echo is not re-asked: cite relabels it in place, and
  every finding in the relabelled answer still faces the full validation
  pipeline. When every file fails, the endpoint is not enforcing the schema, so
  set the action's `structured_output` input to `tools`, the fix for a provider
  that ignores `response_format`; see
  [the section below](#the-provider-ignores-response_format). The rejected body
  is not in the forensics archive, which captures a token-cap truncation only;
  `CITE_DEBUG=1` on the review job is what dumps it.
- **`output truncated at token cap (finish_reason=length)`.** The review of that
  file did not fit in the output budget. The model wrote an answer and Cite cut
  it off. Cite re-asks after a cut at the smaller first budget, so this error
  means that the full cap was too small as well. The same request would fail the
  same way there, and Cite does not repeat it. Raise
  `roles.review.max_output_tokens`, or declare the model's real `max_tokens`
  under its provider entry; see
  [the output cap](configuration.md#the-output-cap). A truncated review is
  always reported as an error, never accepted as a short clean one. The partial
  output is always captured to a file: cite writes the raw response body to
  `/tmp/cite-truncated-response.json` by default, overridable with
  `CITE_TRUNCATED_OUT`, and stderr always names the path and prints the
  partial content itself (the GitHub Action points the capture at
  `$RUNNER_TEMP` so the forensics archive uploads it). With the
  [`capture_wire` input](#2c-the-wire-capture-opt-in) on, the same bytes are in
  the wire capture next to the request that provoked them. With `CITE_DEBUG=1`
  the full raw response body is also dumped to
  `/tmp/cite-last-response.json`.
- **Zero in-scope files.** A pull request that changed files but resolved to an
  empty in-scope set is treated as a possible path-filter bypass, never as a
  pass.
- **An unexpected skip.** A file skipped without a listed reason fails
  the gate. "Skipped" must never collapse into "clean".

A red coverage failure is recoverable by design, while an absent check is not:
the gate job creates the check run first thing and always concludes it, even
when the review job fails.

### The provider ignores response_format

Some providers accept `response_format: {type: json_schema}` and then answer in
prose anyway. Ollama Cloud does exactly that, and it fails silently. The API
returns a successful response. The schema does not reach the model. The symptom
is `parse_failure` on every file, from a provider whose models otherwise look
capable. Set the action's `structured_output` input to `tools`:

```yaml
      - uses: elecnix/cite@<full-sha>
        with:
          structured_output: tools
          model_api_key: ${{ secrets.OLLAMA_API_KEY }}
          model_base_url: https://ollama.com/v1
          model_id: deepseek-v4.1-flash
```

In `tools` mode, Cite hands the model one function whose parameters are the
finding schema itself, and the model must call it. Cite reads the answer from
the call's argument. A rejection gets one follow-up turn. That turn contains the
rejected call and the validation error, and the next user message asks for a
proper call. When the model still refuses, the file ends as `parse_failure`,
like any other unusable answer. `response_format` stays the default. Both modes
share one schema and one validation pipeline, so findings do not change with
the mode.

Ollama also counts reasoning tokens against `max_tokens`, so a heavy reasoner
can spend the whole output budget thinking and never call the tool. The
`reasoning_effort` input defaults to `none` for that reason. An empty value
omits the field, and `low`, `medium` or `high` pass through to a provider that
accepts them.

### The model never stops and I get COULD_NOT_EVALUATE

**`the model never stops`** appears in a file's reason, alongside a
`runaway generation` error that reports how the output tokens went. The provider
turned the whole `roles.review.max_output_tokens` budget into reasoning tokens
and gave back no answer. The captured response has an empty `content`, and every
output token is accounted for. What Cite writes to the capture file is a
**reasoning trace**, so the file's size measures how long the model thought
rather than how much it said. Not every provider itemises a token split, and
where one does not, Cite reports how many characters of reasoning came back, a
figure that has covered the entire response in every measurement so far.

**Raising the cap makes this worse.** One budget covers thinking and answering,
so reasoning tokens come out of the same `max_tokens` an answer would have used.
On one measured request, doubling the cap from 12288 to 24576 grew the trace
from 96 KB to 186 KB. Both runs ended with an empty answer.

Cite handles this differently from a real overflow, because the failure does not
always repeat. Unless you configured a cap, the first attempt gets 32768 output
tokens. The file's review then gets up to two recoveries, both with reasoning
held to a fixed allowance:

1. The first has at most 8192 output tokens, because a runaway's reasoning length
   tracks the budget it is handed rather than the size of the task.
2. The second runs at temperature 0.5, so that it is not the same request a third
   time. It gets the role's full cap if no attempt has had it yet, and at most
   32768 tokens otherwise.

A file that answers on the first recovery costs at most 40960 output tokens. A
file that runs away on every attempt costs 172032 at the built-in cap, on one
endpoint. If the first attempt's budget cuts an answer in half, or the provider
rejects a recovery, Cite re-asks once at the full cap with nothing else
changed, if no attempt has had that cap yet. An answer cut in half and then followed by runaways costs 204800 tokens.
Re-asks for an unparseable answer or a missed deadline come on top. Cite never asks for more than the budget that role resolved
to, so a role pinned below 8192 keeps the operator's own number. A cap you set
yourself applies from the first attempt, and so does the full cap when a
`fallback` chain or a pinned `reasoning_effort` is in force.

Setting `reasoning_effort` yourself keeps your value, since Cite never overrides
it. If the last recovery also runs long, Cite records the file as errored (`runaway_generation`) and the gate concludes
`COULD_NOT_EVALUATE`, so a run never passes on a review that never happened.
For a model that runs long every time, pin a `reasoning_effort` in your
`.github/cite.yml` or in the Action's `reasoning_effort` input. That bound
then applies to every call, and Cite then skips the recoveries.

**When the budget is the problem, not the model.** A run whose calls stop just
short of an answer, every time on the same kind of file, is a run whose model
needs more room rather than a bound. The built-in review budget is 131072
tokens; the Action's `max_output_tokens` input raises it, and an unset input
keeps `roles.review.max_output_tokens` from `.github/cite.yml`. Measure before
you double it twice: a model that spends every budget it is given is the case
above, and no input fixes it.

### My tool failures block the merge and I want them not to

By default a `COULD_NOT_EVALUATE` check run concludes `failure`, so a
repository that requires the check blocks the merge until the tool failure is
resolved. Some repositories prefer to block only on real findings: a
transient provider outage should not block every pull request. Set the
action input `tool_failure_blocks: false` in the workflow's `with:` block:

```yaml
with:
  model_api_key: ${{ secrets.MODEL_API_KEY }}
  tool_failure_blocks: false
```

With that set, a tool failure still publishes `COULD_NOT_EVALUATE` on the
check run (the title and summary say exactly what failed), but the check-run
conclusion is `neutral`, which GitHub counts as a satisfied required check,
so the pull request is not blocked. A real finding (`FOUND`) always concludes
`failure` and blocks, whether or not the repository opted out: the opt-out
covers "the tool could not read its own output", never "the tool found
something". The default remains `true` (red), so repositories that do
nothing keep fail-closed behaviour.

### Rate limits

- **Model provider 429s.** Default concurrency is 6 to 8, capped at 16; lower
  the per-role `concurrency` in `.github/cite.yml`. A run-global retry token
  bucket absorbs transient acceleration limits. Deterministic failures are not
  retried.
- **GitHub API limits.** Findings are posted as one review with a comments
  array (one content-generating request regardless of finding count), so the
  per-hour budget is rarely the constraint. If you share the token with other
  workflows on the same repository, the shared 1,000 requests/hour ceiling is;
  stagger them.

### Cache misses

Cost per review far above the expected range usually means the prompt cache is
missing. Causes, in order of likelihood:

- **Concurrency above the cache ceiling.** Above roughly 15 requests per minute
  per cache key, one provider's cache silently stops hitting; a naive high
  concurrency defeats its own caching.
- **Below the minimum prefix length.** A cached prefix below the provider's
  minimum (512 to 6,144 tokens depending on model) is skipped with no error.
- **Volatile content in the cached prefix.** Nothing run-specific (timestamps,
  run ids, nonces) belongs in the shared prefix; if it appears there, every run
  cold-misses.

The run artifact includes cache counters; compare them between a cheap run and
an expensive one. Caching failures are silent by nature, so the counters,
not the bill, are the diagnostic.

### The bypass label

Anyone can apply the break-glass label to unblock a merge when the gate is wrong
or the provider is down. It is self-service, loud, and enumerable:

- The check concludes `success` with `BYPASSED — <state> — @author — <run url>`
  appended to a bypass log.
- The bypass unblocks the current merge, and a scheduled job re-reviews bypassed
  merge commits on the default branch afterwards and files an issue per finding.
- "Every pull request merged unreviewed on this date" is a one-line query over
  the log.

If bypasses cluster, that is signal: a category that is usually wrong, or a
provider that is usually down. Both are cheaper to fix than to bypass weekly.

## Still stuck

Open an issue with the run artifact attached (secrets never appear in it), plus
`cite doctor` output if instruction files are involved, and the `cite soak`
result if you can reproduce it.
