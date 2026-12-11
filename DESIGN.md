# thane — design spec

`thane` is a terminal coding agent written from scratch in Go. The user picks
the model backend: **OpenAI** (and any OpenAI-compatible server),
**Anthropic Claude API**, **Google Gemini**, **Ollama** (local), or
**Claude Code** (the `claude` CLI the user is already logged into).
It replaces a third-party harness the user does not trust, so trust is the
first requirement.

## Non-negotiable rules

1. **Go standard library only.** `go.mod` has no `require` lines. Never run
   `go get`, never add a module, never vendor code. Not even `golang.org/x/*`.
2. **No telemetry, no phoning home.** The only network traffic is to the
   endpoint of the provider the user selected (and `thane doctor`, which the
   user runs on purpose).
3. **Secrets never leak.** API keys are never printed, logged, written to
   session files or put in error messages (use `llm.Redact`). Session and
   history files are created `0600` in `0700` directories.
4. **Every side effect goes through the permission gate** (`core.Mode` +
   `core.Approver`). File tools are confined to the workspace
   (`tools.Workspace.Resolve`). Files that look like secrets
   (`tools.IsSensitive`) always need approval because their content would be
   sent to the provider. The secret check is caseless the way the default
   macOS file system is (`tools.FoldName`: simple case folding, plus the
   runes that fold to several letters, so `id_rſa`, `.SSH` and `.ßh` all
   match), and thane's own config, data and history directories are
   registered with `tools.AddSensitiveDir` at startup.
5. Code is small, readable and commented where non-obvious: the user will
   audit it. Prefer clarity over cleverness. `gofmt`-clean, `go vet`-clean.
6. Every package has unit tests that run offline (`go test ./...` needs no
   network and no API keys). Provider tests use `net/http/httptest` with
   recorded-style streams.

## Layout and ownership

| Path | What | Written by |
|---|---|---|
| `go.mod` | `module github.com/TeeScape/thane-agent`, `go 1.23` | contract (do not edit) |
| `internal/llm/` | `types.go` conversation model + `Provider`; `httpx.go` HTTP client, retry `Do`, `APIError`, `Redact`; `sse.go` `ReadSSE`, `ReadNDJSON`; `NoRedirect` | contract (do not edit) |
| `internal/tools/tool.go`, `workspace.go` | `Tool`, `Preview`, `Risk`, `Registry`, `Decode`, `Truncate`, `Schema`, `Workspace`, `IsSensitive`, `FoldName`, `AddSensitiveDir` | contract (do not edit) |
| `internal/core/` | `Mode`, `Approver`, `Observer`, `Engine`, `LineReader`, `Sessions` | contract (do not edit) |
| `internal/provider/openai/` | OpenAI Chat Completions adapter | agent |
| `internal/provider/anthropic/` | Anthropic Messages adapter | agent |
| `internal/provider/gemini/` | Gemini generateContent adapter | agent |
| `internal/provider/ollama/` | Ollama native `/api/chat` adapter | agent |
| `internal/provider/claudecli/` | `claude -p` adapter | agent |
| `internal/tools/fstools/` | file tools + diff (package `fstools`) | agent |
| `internal/tools/shell/` | `bash` tool | agent |
| `internal/ui/lineedit/` | raw-mode line editor | agent |
| `internal/agent/` | the agent loop, system prompt, compaction | agent |
| `internal/config/`, `internal/session/` | config file, key resolution, session store | agent |
| `internal/ui/` (not lineedit) | REPL, printer, approver, slash commands, one-shot mode | agent |
| `cmd/thane/` | `main.go` wiring, subcommands | integrator |

Read the contract files before writing code; they are the source of truth
for every type named below. If a contract seems wrong, do **not** edit it:
work around it and say so in your final report.

## Providers (`internal/provider/<name>`)

Every adapter package exports

```go
const DefaultModel = "..."            // used when cfg.Model == "" ("" allowed for ollama/claude-cli, see below)
func New(cfg llm.ProviderConfig) (llm.Provider, error)
```

and the returned value implements `llm.Provider` and, where the API allows,
`llm.ModelLister`. `Name()` returns `cfg.Name`, `Type()` returns the type
string (`openai`, `anthropic`, `gemini`, `ollama`, `claude-cli`).
`SetModel`/`Model` must be safe to call between `Stream` calls.

Common requirements:

- Use `llm.Do` for the HTTP request (retries 408/409/429/5xx with backoff,
  turns errors into `*llm.APIError`, redacts the key). Report retries via
  `onEvent(llm.Event{Type: llm.EventInfo, Text: "retrying in 4s (HTTP 529)"})`.
- Redirects are never followed: `llm.NewHTTPClient` refuses them and
  `llm.Do` applies `llm.NoRedirect` to every client, so a 3xx becomes a
  non-retryable `*llm.APIError` and no key header ever reaches the
  `Location` target. Any request that does not go through `llm.Do` must use
  `llm.NoRedirect(client)`. `ReadSSE` stops with `ErrLineTooLong` when one
  event's data exceeds 16 MiB; the openai and anthropic adapters also stop
  (non-retryable `*llm.APIError`) once a response passes 64 MiB, counting
  256 bytes for every new block.
- The anthropic and gemini adapters refuse to send an API key over plain
  `http://` to a host that is not localhost or a loopback IP (`New` returns
  an error); openai allows it for LAN proxies, and config.Load warns.
- Stream: emit `EventTextDelta` as text arrives, `EventThinkingDelta` for
  reasoning text, `EventToolCallStart` once per tool call when its name is
  known. Assemble the full `llm.Response`.
- Errors that arrive *inside* the stream (an `error` event/object) become an
  `*llm.APIError`. A stream that ends without the provider's normal
  terminator is an error ("stream ended unexpectedly"), unless ctx was
  cancelled (then return ctx.Err()).
- Cancellation: closing the body on ctx cancel must unblock the reader
  promptly; return `ctx.Err()` (wrapped is fine).
- History portability: the history may have been produced by *another*
  provider (the user can switch mid-session). Drop thinking blocks you cannot
  send back, ignore `Meta` keys outside your namespace, merge consecutive
  messages of the same role when your API requires alternation, never send
  empty text parts, and make sure tool results are matched to calls by
  `ToolCallID` (the agent guarantees the pairing).
- Tool call ids: if the API gives none, generate a random
  `call_<24 hex digits>` (`crypto/rand`), never a per-response counter, so
  ids stay unique across responses and resumed sessions; if your API
  restricts the id alphabet, sanitize ids from foreign history consistently
  (same input → same output) so calls and results still pair up.
- If the response contains tool calls, `StopReason` = `StopToolUse`.
- Unparsable tool-call arguments: store `{}` in `ToolInput` and the raw
  string in `Meta["raw_arguments"]`; the agent reports it to the model.
- Map usage into `llm.Usage` (input, output, cache read/write).
- Tests: table tests for message conversion (including foreign-history
  cases), httptest servers that stream realistic chunks (split at awkward
  points), error bodies, mid-stream errors, cancellation, retry on 429.

### openai (type `openai`)
- Chat Completions: `POST {base}/chat/completions`, default base
  `https://api.openai.com/v1`. `Authorization: Bearer <key>` only when a key
  is set (local OpenAI-compatible servers often need none).
- `stream: true`, `stream_options: {"include_usage": true}`.
- System prompt → first message `{"role":"system"}` (`Extra["system_role"]`
  may be `developer`). Tool results → `{"role":"tool","tool_call_id",...}`
  messages placed before any user text of the same message. Assistant tool
  calls → `tool_calls` with `arguments` as a JSON *string*; `content: null`
  when there is no text.
- `cfg.MaxTokens > 0` → `max_completion_tokens` (or `max_tokens` when
  `Extra["max_tokens_field"] == "max_tokens"`). `Extra["reasoning_effort"]`
  → `reasoning_effort`.
- Deltas: `choices[0].delta.content`; `delta.tool_calls[i]` accumulated by
  `index` (id/name arrive first, arguments in pieces); `finish_reason`;
  final usage chunk with empty `choices` (`prompt_tokens`,
  `completion_tokens`, `prompt_tokens_details.cached_tokens`); `data: [DONE]`.
  Also accept `delta.reasoning_content` / `delta.reasoning` (OpenRouter,
  vLLM, DeepSeek-style servers) as thinking. Thinking built only from
  `reasoning_content` is marked `Meta["openai.reasoning_origin"]` = a short
  sha256 of base URL + model (no URL is stored) and is sent back as
  `reasoning_content` on that assistant message only to the same base URL
  and model; OpenRouter `reasoning` and other providers' thinking are never
  sent.
- `finish_reason` `content_filter` (or `refusal`): tool calls of that
  response are dropped with a note and the stop reason is `StopOther`, so
  nothing from a filtered turn runs.
- `ListModels`: `GET {base}/models`.
- Verify the current wire format and current flagship model id against
  OpenAI's official docs (web) and set `DefaultModel` to it.

### anthropic (type `anthropic`)
- `POST {base}/v1/messages`, default base `https://api.anthropic.com`,
  headers `x-api-key`, `anthropic-version: 2023-06-01`.
- `max_tokens` is required: `cfg.MaxTokens` or a sensible default for the
  model. `DefaultModel = "claude-opus-5-5"`.
- Prompt caching: `cache_control: {"type":"ephemeral"}` on the system block,
  the last tool, and the last content block of the last user message.
- Content: text, `tool_use {id,name,input}`, `tool_result {tool_use_id,
  content, is_error}` (results first in the user message), thinking blocks
  only when they carry `Meta["anthropic.signature"]` (redacted thinking:
  `Meta["anthropic.redacted"]` holds `data`). Messages must alternate.
- Streaming events: `message_start`, `content_block_start`
  (text/tool_use/thinking/redacted_thinking), `content_block_delta`
  (`text_delta`, `input_json_delta`, `thinking_delta`, `signature_delta`),
  `content_block_stop`, `message_delta` (stop_reason, usage), `message_stop`,
  `ping`, `error`.
- Optional extended thinking via `Extra` (check the current docs for the
  right parameters for the Claude 5 family; if the `claude-api` skill is
  available to you, load it first for current API details).
- `ListModels`: `GET /v1/models`.
- `stop_reason: "refusal"`: every streamed block is discarded and the
  message becomes one text note ("the model declined to continue …") with
  `StopOther`, so no tool call from a refused turn runs.
- Repeated `tool_use` ids in a stored history are remapped per request,
  deterministically (`toolu_d` + hash), with each result paired to its own
  call; first uses are unchanged so the cache prefix stays stable.

### gemini (type `gemini`)
- `POST {base}/models/{model}:streamGenerateContent?alt=sse`, default base
  `https://generativelanguage.googleapis.com/v1beta`, header
  `x-goog-api-key`. `DefaultModel = "gemini-flash-latest"` (free-tier keys have no Pro quota).
- `systemInstruction`, `contents` (roles `user`/`model`), parts `text`,
  `functionCall {name,args,id?}`, `functionResponse {name,response,id?}`.
  Tool results → `functionResponse` with `response: {"output": ...}` (or
  `{"error": ...}`).
- **Thought signatures**: parts may carry `thoughtSignature`; store it in
  `Meta["gemini.thought_signature"]` on the block made from that part and
  send it back on the same part. Gemini 3 rejects function-calling history
  without them. Thought parts (`thought: true`) → thinking blocks (kept with
  their signature).
- Tool schemas: Gemini accepts an OpenAPI subset; strip unsupported keywords
  recursively (or use `parametersJsonSchema` if the current API supports it
  — check the docs).
- Usage: `usageMetadata.promptTokenCount`, `candidatesTokenCount` (+
  `thoughtsTokenCount` into output), `cachedContentTokenCount`.
- `finishReason`: `STOP` → end_turn, `MAX_TOKENS`, safety/other → other.
- `ListModels`: `GET {base}/models` (only those supporting generateContent).
- A real key is in `$GEMINI_API_KEY` on this machine: you may make a few
  small live calls with `gemini-flash-latest` to confirm the format
  (function calling round trip with thought signatures). Never print the
  key. Live tests must be skipped unless `THANE_LIVE=1`.

### ollama (type `ollama`)
- Native API `POST {base}/api/chat` (NDJSON stream), default base
  `http://127.0.0.1:11434`. Optional `Authorization: Bearer` when a key is
  set.
- `options.num_ctx` = `cfg.ContextWindow` (default
  `ollama.DefaultContextWindow` = 16384 — Ollama's own default silently
  drops old messages), `options.num_predict` = `cfg.MaxTokens` if set,
  `Extra["think"]` → `think`. `cmd/thane` gives the agent the same window
  when the entry has no `context_window`, so auto-compaction matches.
- The default HTTP client has no response-header timeout (a slow CPU model
  can take minutes before the first byte; only ctx cancels it). The
  "is Ollama running? … `ollama serve`" hint is added only for dial
  failures.
- Messages: `system`/`user`/`assistant`/`tool`; assistant `tool_calls:
  [{"function":{"name","arguments":{...object}}}]`; tool results →
  `{"role":"tool","content":...,"tool_name":...}`.
- Chunks: `message.content`, `message.thinking`, `message.tool_calls`,
  `done`, `done_reason`, `prompt_eval_count`, `eval_count`, `error`.
- `DefaultModel = ""`: when no model is configured, pick a model from
  `GET /api/tags`, preferring local tools-capable models, then local chat
  models, then cloud models (`remote_host`/`remote_model` set, or a
  `-cloud`/`:cloud` name); a cloud pick is announced in the info line. If
  there is none, error with a hint to `ollama pull <model>`.
- Small local models sometimes write a tool call as text. When the reply
  has no `tool_calls` but its whole text is a JSON object
  `{"name": <known tool>, "arguments"|"parameters": {...}}`, convert it.
  Tagged `<tool_call>{...}</tool_call>` calls are converted only for the
  last run of calls separated by nothing but whitespace, and only when
  nothing but whitespace follows it (one exception: a closing ```` ``` ````
  for a fence opened right before the first call). A call followed by prose
  is an example and stays text, and a call on a `> ` quote line never
  runs.
- 400 "does not support tools" → clear error naming the model.
- Ollama runs locally here (`qwen2.5:3b`): live tests behind `THANE_LIVE=1`.

### claudecli (type `claude-cli`)
Uses the user's logged-in Claude Code subscription by running the `claude`
binary as a **plain model** — thane keeps its own tools and permission gate,
so every action still goes through thane.
- Binary: `Extra["claude_bin"]` or `claude` on `PATH` (`exec.LookPath`).
- Per call run: `claude -p --output-format stream-json --verbose
  --include-partial-messages --tools "" --no-session-persistence
  --strict-mcp-config --system-prompt <S> [--model M]` with the prompt on
  stdin. `DefaultModel = ""` → omit `--model` (Claude Code's default).
  Find (by experiment, with tiny prompts) the flags that keep the user's own
  hooks, plugins, MCP servers and CLAUDE.md files out of the call (e.g.
  `--setting-sources`, running in an empty temp dir) while login still
  works; check the `system/init` event (its tools/mcp_servers/plugins lists).
- Tool protocol (text based, since built-in tools are off): `<S>` =
  `req.System` + a section listing each tool (name, description, JSON
  schema) and the exact call format:
  `<tool_call>{"name": "...", "arguments": {...}}</tool_call>` (several
  allowed; then stop and wait). The history is serialised into the prompt
  (user turns, assistant turns with their tool calls, tool results as
  `<tool_result id=".." name=".." status="ok|error">…</tool_result>`);
  escape the tags inside content: closing tags and the opening tags
  `<tool_call` / `<tool_result` (written `<\tool_call`, `<\/tool_call>`).
  The format note tells the model to reproduce escapes exactly when it
  quotes content, and to write the original text only inside a call's JSON
  (edit/write arguments).
- NUL in the system prompt or model id becomes U+FFFD in argv (the prompt,
  with AGENTS.md, stays on argv: visible to `ps`).
- Parse the model text: decode the JSON after `<tool_call>` with a
  `json.Decoder` (so `</tool_call>` inside a string does not cut it), then
  expect `</tool_call>`. Text outside calls → text blocks. While streaming,
  hide tool-call markup from `EventTextDelta` (emit `EventToolCallStart`
  instead). A `<tool_call>` inside Markdown code (```` ``` ```` / `~~~`
  fences, inline backtick spans) is text, not a call. The reply is cut only
  at an invented result (`<tool_result>` or `<tool_result id="`) written
  after a complete call, at the start of a line, outside code; other
  mentions of the tag are text and later calls still run.
- Events: `stream_event` (raw Anthropic deltas → text), `assistant`,
  `result` (usage, `is_error`, `total_cost_usd` → EventInfo). Non-zero exit
  or `is_error` → error with the stderr tail (redacted). A `system/init`
  event whose `tools`, `mcp_servers` or `plugins` list is missing or null
  fails closed. Not logged in (`authentication_failed`, or an error result
  starting "Not logged in" / mentioning `/login`) → a non-retryable thane
  message: run `claude` in a terminal and type `/login` (or
  `claude auth login`), or switch with `/provider`.
- Cancellation kills the whole process group.
- `ListModels` returns the aliases `opus`, `sonnet`, `haiku`.
- Tests use a fake `claude` script (shell script written to a temp dir that
  prints recorded stream-json). One live test behind `THANE_LIVE=1` with a
  one-word prompt (it spends the user's quota: keep it tiny).

## File tools (`internal/tools/fstools`, package `fstools`)

The `tools` package itself is contract-only (do not add files to it).
Export `func New(ws *tools.Workspace) []tools.Tool` returning, in this order:
`read_file`, `write_file`, `edit_file`, `list_dir`, `glob`, `grep`. Tools
share a read tracker (path → size+mtime when last read or written by thane).

- `read_file {path, offset?, limit?}` — 1-based line offset, default limit
  2000 lines; output numbered like `cat -n` (`%6d\t`). Lines over 2000 chars
  are cut. Refuse binary files (NUL in first 8 KiB) and directories. Risk
  read; `Sensitive` when `IsSensitive`.
- `write_file {path, content}` — create or overwrite; creates parent dirs.
  Overwriting an existing file requires that thane read it in this session and
  that it has not changed since (else error telling the model to read it
  first). Keep the existing file mode; new files 0644. Preview Detail is a
  unified diff (new file: the first lines). Risk write.
- `edit_file {path, old_string, new_string, replace_all?}` — exact string
  replace; `old_string` must occur exactly once unless `replace_all`; same
  read-first rule; error messages tell the model what to fix (not found /
  N matches). Preview Detail is a unified diff. Risk write.
- `list_dir {path?}` — entries sorted, dirs with `/`, file sizes, cap 500.
- `glob {pattern, path?}` — `**` supported; results relative to the
  workspace root, sorted, cap 500.
- `grep {pattern, path?, include?, ignore_case?, max_results?}` — Go RE2
  regex; output `path:line: text`; cap 200 matches (default) and 300 chars
  per line; skip binary files.
- Walkers (glob/grep/list) skip `.git`, `node_modules`, `.venv`, `venv`,
  `__pycache__`, `.mypy_cache`, `.pytest_cache`, `.next`, `.cache`,
  `.idea`, `.DS_Store`, plus simple root `.gitignore` patterns (name, `dir/`,
  `*.ext`, leading `/`). They skip sensitive files unless the path argument
  names that file directly (then the call is `Sensitive`). They never follow
  symlinked directories.
- Walkers and `list_dir` hide an entry when its walk-relative path *or* its
  absolute path looks secret (so `list_dir .config` hides `gcloud/`, a walk
  of `.git` hides `config`, and everything under a `tools.AddSensitiveDir`
  directory is hidden). The absolute check is skipped only below a base the
  user approved as sensitive, so an approved `.ssh` still lists `config`.
- Root `.gitignore` limits: 1 MiB, 1000 rules, 100 `!` lines, 256 bytes per
  line, 16 KiB of patterns, and a cap on rules × `!` lines. Over any limit
  the file is not applied at all (fails open: nothing git keeps is hidden)
  and the output says `[the root .gitignore was not applied because …]`.
  Matching has a per-call time budget (1 s + 500 µs per entry); past it the
  rules are dropped for the rest of the call, with a note. Parsed rules are
  cached per `.gitignore` version.
- `tools.IsSensitive` (contract) flags `.env`/`.env.*` (not `.example` and
  similar), `.envrc`, `.netrc`, `.npmrc`, `.pypirc`, `.pgpass`,
  `.git-credentials`, `.vault-token`, `credentials` (+ `.json`, `.yaml`,
  `.yml`, `.toml`), `secrets.json`/`.yaml`/`.yml`, `service-account.json`,
  `id_rsa`/`id_dsa`/`id_ecdsa`/`id_ed25519` (not `.pub`), `*.pem`, `*.key`,
  `*.p12`, `*.pfx`, `*.jks`, `*.keystore`, `*.kdbx`, `*.ovpn`, `*.tfvars`,
  `*.tfstate(.backup)`, `htpasswd`, shell and REPL histories, git configs
  (`.git/config`, `config.worktree`, submodule, worktree and bare-repo
  configs), and everything under `.ssh`, `.aws`, `.gnupg`, `.kube`,
  `.docker`, `.azure`, `.dsh`, `.config/gcloud`, `.config/gh`,
  `.config/thane`, `.password-store`, `Library/Keychains` and the
  `AddSensitiveDir` directories (absolute paths only).
- Every path goes through `ws.Resolve` (and `tools.IsSensitive`, on both
  the given and the resolved absolute path). A file is also `Sensitive`
  when its directory holds a secret-looking entry that is the same file
  (`os.SameFile`: a hard link, or a loosely matched name on disk). Writes
  under `.git` are always labelled `DANGEROUS: `; reading `.git/config` is
  `SECRETS: `. Error results tell the model what went wrong; tools never
  panic.
- Every open uses `O_NONBLOCK` on unix (`open_unix.go` / `open_other.go`)
  and checks the opened file again (`SameFile`, regular file), so a FIFO
  swapped in after the type check cannot block a tool.
- `diff.go` (package `fstools`): `UnifiedDiff(name, old, new string) string` (3 lines of
  context, line-based, LCS/Myers; for very large inputs fall back to a short
  summary) and `DiffStat(old, new string) (added, removed int)`.

## Shell tool (`internal/tools/shell`)

`func New(ws *tools.Workspace, defaultTimeout time.Duration) tools.Tool`,
tool name `bash`, input `{command, timeout_sec?}` (max 600).
- Runs `/bin/bash -c` (fallback `/bin/sh -c`) in `ws.Root`, stdin from
  `/dev/null`, own process group (`Setpgid`); on timeout or ctx cancel kill
  the whole group (SIGTERM, then SIGKILL after 2 s). Env: inherited plus
  `GIT_TERMINAL_PROMPT=0`, `PAGER=cat`, `GIT_PAGER=cat`, `THANE=1`.
- stdout+stderr combined in order; keep at most 1 MiB, return head+tail
  within `tools.MaxOutput`; append `[exit code N]` (IsError when non-zero),
  `[timed out after Ns]`.
- Preview: Risk exec, Summary `run: <first line, ≤100 chars>`, Detail full
  command. `SessionKey`: for a simple command (no `; & | ` $( ) < > newline
  backtick`) it is `bash:` + program (+ subcommand for git, go, npm, pnpm,
  yarn, cargo, make, docker, kubectl, pip, uv, python -m X; + the script
  for `python3 script.py`), but only when every later word is a plain word
  or an option on the per-(tool, subcommand) allowlist in `sessionflags.go`.
  Otherwise the key is `bash:` + the exact command (so "always allow
  `go test`" never covers `go test; rm -rf ~`, `go test -exec x`,
  `git grep -Ocmd` or `npm install evil`). Always exact: quoted or escaped
  options, words with `$`, a leading glob or brace, `=`; subcommands that
  run programs or change config (`git config`, `rebase`, `submodule`,
  `bisect`, `clone`, `worktree`, `go tool`, `docker exec`, `kubectl exec`,
  …); installs that name a package; runners (`xcrun`, `arch`, `open`,
  `brew`, `java`, `python -m cProfile`, …). Program names are folded
  (`tools.FoldName`), so `GIT`, `Sudo` and ligature spellings hit the same
  rules.
- `Sensitive` (always ask, even in yolo) when the command looks dangerous or
  touches secrets: `sudo`, `rm -rf` on `/`, `~`, `$HOME` or `..`, `mkfs`,
  `dd of=/dev`, fork bombs, `chmod -R` on `/`, `git push --force`/`-f`,
  `curl|wget … | sh/bash`, sensitive paths (`.env`, `.ssh`, `id_rsa`,
  `.aws`, `~/.gitconfig`, …), dumping the environment (`env`, `env -u`,
  `printenv`, `set` alone), `declare`/`export`/`readonly`/… naming a
  secret-looking variable, credential printers (`git credential fill`,
  credential helpers' `get`, `gh auth status -t`, `kubectl get secret`,
  `kubectl config view --raw`), and git or go options that run commands
  (`--upload-pack`, `-u`, `--receive-pack`, `--exec`, `rebase -x`,
  `grep -O`, `--output`, `submodule foreach`, `bisect run`, `difftool -x`,
  `filter-branch`, `config --global`/`--system`/`--file`, `-c` with
  command-capable keys, `--template`, `--exec-path=`, `go env -w`).
  Summary then starts with `DANGEROUS: ` or `SECRETS: `. These checks are
  heuristics, not a sandbox.

## Line editor (`internal/ui/lineedit`)

`func New(in, out *os.File, historyPath string) (*Editor, error)` implements
`core.LineReader` (+ `Close()`); `func IsTerminal(f *os.File) bool`.
Raw mode via `syscall` ioctl (darwin `TIOCGETA/TIOCSETA`, linux
`TCGETS/TCSETS`; build-tagged files), restored on return, on Close and on
panic. Features: UTF-8 aware editing incl. wide (Thai/CJK) characters and
Thai combining marks; ← → Home End (Ctrl-A/E), Backspace/Delete, Ctrl-U/K/W,
↑ ↓ history (persisted, 0600, max 1000 lines, dedup consecutive), Ctrl-C →
`core.ErrInterrupt`, Ctrl-D on empty → `io.EOF`, Ctrl-L clear screen,
bracketed paste (pasted newlines are inserted, not submitted), a line ending
in `\` continues on the next line. Multi-line buffers redraw correctly.
When `in` is not a terminal, fall back to plain buffered reading.
`ReadLineNoHistory` edits with a throwaway history (approval answers never
enter the input history). `Close` while a read is in raw mode turns
bracketed paste off before restoring the terminal.

## Agent loop (`internal/agent`) and sessions (`internal/session`)

```go
type Config struct {
	Provider      llm.Provider
	ContextWindow int            // 0 = no auto-compaction
	Tools         *tools.Registry
	Workspace     *tools.Workspace
	Approver      core.Approver
	Mode          core.Mode
	MaxSteps      int            // model calls per Run; default 60
	Persist       func([]llm.Message) // called after every step; may be nil
	Now           func() time.Time    // nil = time.Now
}
func New(cfg Config) *Agent // *Agent implements core.Engine
func SystemPrompt(ws *tools.Workspace, toolNames []string, now time.Time) string
```

Run loop: append the user message; then per step: auto-compact if the last
call's input tokens exceed 85% of ContextWindow; call `Provider.Stream`
with the system prompt, history and tool specs; append the assistant
message (drop empty text blocks; if nothing is left use text `(no
content)`); if it has no tool calls, stop. Otherwise, for each call in
order: unknown tool / bad arguments (`Meta["raw_arguments"]`) / Preview
error → error result; apply `Mode.Requirement` (and session allowances by
`SessionKey`, never for Sensitive); ask the Approver when needed (Deny →
result "The user denied this action." + feedback; feedback on an allowed
call is appended to the result as `User note: …`); run; truncate to
`tools.MaxOutput`; notify the Observer. Append one user message holding all
results in call order. Ctrl-C (ctx cancelled): finish with "cancelled"
results for every unanswered call, and if the model call itself was
interrupted append an assistant text `(interrupted)` so roles still
alternate; return ctx.Err(). A provider error likewise appends an
assistant text `(error: …)` and is returned. Call Persist after each step.
Step limit → return an error wrapping `agent.ErrStepLimit` ("step limit
reached: stopped after N model calls"), with no OnInfo; the history ends
with the persisted tool results and the next Run's input joins that
message. When the provider reports no input tokens, the whole history is
estimated so auto-compaction still triggers.

System prompt: who thane is; environment (OS/arch, workspace root, extra
dirs, date, whether it is a git repo); how to work (read before editing,
prefer `edit_file` for small changes, keep changes minimal, verify with
tests/builds, never read or print secrets, ask before destructive actions,
answer in the user's language, be concise); the tool names; then project
instructions from the workspace root: `AGENTS.md`, else `THANE.md`, else
`CLAUDE.md` (cap 20 000 chars), plus a global `~/.config/thane/AGENTS.md`.
Instruction files must be regular UTF-8 text files: a FIFO, device,
directory or a file containing NUL is skipped (the lookup falls through)
and the user gets one note per Agent; opens never block.

Compact: one provider call without tools asking for a structured summary
(goal, decisions, files touched, current state, next steps); history
becomes `[user: "Summary of the earlier conversation: …", assistant:
"Understood. Let's continue."]`. Session approvals survive compaction;
Reset clears history, stats and approvals. A mid-run auto-compaction also
gives the summarizer the current request (a `<current_request>` section
that the transcript budget never cuts) and appends it, clipped to 8000
bytes, to the turn after the summary, so a long task keeps its goal.

`internal/session`:
```go
func NewRecorder(dir, workspace string, current func() (provider, model string)) (*Recorder, error)
func (r *Recorder) Save(h []llm.Message) error // use as agent Config.Persist
// *Recorder implements core.Sessions (CurrentID, List, Resume, New)
func (r *Recorder) Latest() (string, bool)     // newest session of this workspace
```
One JSON file per session `<dir>/<id>.json` (`{meta, messages}`), written
atomically (temp + rename), `0600`, dir `0700`. Id: time-sortable
(`20261210-153045-ab12`, random suffix from `crypto/rand`). Do not create a
file until the first Save with at least one message. Resume accepts a unique
id prefix. Workspace match is by absolute root path.

Session lock: the process that owns a session holds `<dir>/<id>.lock`
(`O_EXCL`, `0600`, the owner's pid), taken at the first Save or at Resume
and given back by `New`, by Resume of another id and by `Close()`. A lock
whose pid is not alive (or a pid-less lock older than 10 s) is stale and is
taken over, so a crash never blocks a session. Resume of a session that
another live thane process holds forks it: the history is returned, but
`CurrentID` becomes a new id (written at the next Save, same title) and
`ForkedFrom() (id string, pid int, ok bool)` reports it; Save does the same
if it ever finds its id locked by another live process. `cmd/thane` warns
on `-c`/`-resume` and `/resume` says so. Liveness is checked by pid on this
machine only (a data dir shared between machines is not supported).

## Config (`internal/config`)

Path: `$THANE_CONFIG`, else `$XDG_CONFIG_HOME/thane/config.json`, else
`~/.config/thane/config.json`. Data dir (sessions, input history):
`$XDG_DATA_HOME/thane` or `~/.local/share/thane`.

```json
{
  "default_provider": "",
  "mode": "ask",
  "max_steps": 60,
  "bash_timeout_sec": 120,
  "show_thinking": false,
  "providers": {
    "anthropic":   {"type": "anthropic",  "model": "claude-opus-5-5",   "api_key_env": "ANTHROPIC_API_KEY", "context_window": 200000},
    "openai":      {"type": "openai",     "model": "",                  "api_key_env": "OPENAI_API_KEY",    "context_window": 272000},
    "gemini":      {"type": "gemini",     "model": "gemini-flash-latest", "api_key_env": "GEMINI_API_KEY",    "context_window": 1000000},
    "ollama":      {"type": "ollama",     "model": "",  "base_url": "http://127.0.0.1:11434", "context_window": 16384},
    "claude-code": {"type": "claude-cli", "model": "",                  "context_window": 200000}
  }
}
```

Provider entry fields: `type`, `model`, `base_url`, `api_key_env`,
`api_key_cmd` (argv array, run without a shell, 10 s timeout — e.g. macOS
Keychain `["security","find-generic-password","-s","thane-openai","-w"]`),
`api_key` (discouraged: warn when the file is readable by group/others),
`max_tokens`, `context_window`, `extra` (string map). Key resolution order:
env → cmd → literal; gemini also tries `GOOGLE_API_KEY`. A key is required
for anthropic, gemini, and openai at the default base URL.

```go
func DefaultPath() string
func DataDir() string
func Default() *Config
func Load(path string) (*Config, []string /*warnings*/, error) // missing file → Default()
func WriteDefault(path string) error // refuses to overwrite; 0600, dir 0700
func (c *Config) ProviderNames() []string // sorted
func (c *Config) Resolve(name string) (llm.ProviderConfig, error)
func (c *Config) PickDefault() (string, error)
```
User file entries are merged over the defaults per provider name (an entry
replaces the default entry of the same name). Unknown JSON fields are an
error naming the field. `PickDefault`: `default_provider` if set; else the
first usable of anthropic, openai, gemini (key resolvable), claude-code
(`claude` on PATH), ollama.

## UI (`internal/ui`)

```go
type Options struct {
	Engine        core.Engine
	Reader        core.LineReader // nil = plain buffered reader on In
	In            io.Reader
	Out, Err      io.Writer
	Color         bool
	ShowThinking  bool
	Workspace     string
	Version       string
	ProviderNames []string
	// SwitchProvider builds a provider by config name.
	SwitchProvider func(name string) (llm.Provider, int /*context window*/, error)
	Sessions      core.Sessions // may be nil
	Tools         *tools.Registry // for /tools; may be nil
	StepLimit     error // agent.ErrStepLimit: shown as a note, not an error
}
func RunREPL(ctx context.Context, o Options) error
func RunOnce(ctx context.Context, o Options, prompt string) error // -p mode
func NewPrinter(o Options) core.Observer
func NewTermApprover(o Options) core.Approver
func NonInteractiveApprover(w io.Writer) core.Approver // denies, explaining why
```
- One-line banner: `thane <ver> · <provider>/<model> · mode <m> · <workspace>`.
- Streamed text printed as it arrives; thinking dim (or a single dim
  `thinking…` line when ShowThinking is false); simple Markdown touches
  (code fences dim/colored, headings bold) without breaking streaming.
- Tool lines: `● <tool> <summary>`; results: first 4 lines dim + `… (+N
  lines)`; errors red. No emoji anywhere.
- Approval: summary, colored diff/command detail, then
  `Allow? [y]es  [a]lways for <SessionKey>  [n]o  [v]iew  (or type instructions)`;
  sensitive calls get no "always". Ctrl-C at the prompt = deny + cancel.
  `[v]iew` is offered for writes and for diffs cut at 400 lines, and `v` /
  `view` is accepted on every call: it prints the whole diff and every
  argument in full (numbered lines; a key repeated in another letter case
  is marked the way `encoding/json` resolves it), then asks again. The
  always-key is clipped to 100 runes. In a command, runs of more than 40
  blank characters and 3+ blank lines are shown as a dim count
  (`⟨6000 spaces⟩`); a tall detail (more than 10 rows) gets the summary
  repeated above `Allow?`, and a tall command a "long command: scroll up"
  note. Answers are read with `ReadLineNoHistory` when the reader has it.
- Ctrl-C while the agent runs cancels the run (not the program); at the
  prompt it clears the line; Ctrl-D (or `/exit`) quits.
- Slash commands: `/help`, `/provider [name]`, `/model [name]` (no arg: list
  via `llm.ModelLister`), `/mode [mode]`, `/clear`, `/compact`, `/usage`,
  `/sessions`, `/resume <id>`, `/tools`, `/exit`.
- After each run a dim status line: tokens in/out and context use %.
- A Run error wrapping `Options.StepLimit` is a dim note ("stopped after
  the step limit; send a message to continue"); `RunOnce` returns it.
- `NO_COLOR` env disables color. Honour `Color` everywhere.

## Command (`cmd/thane`)

`thane [flags] [prompt]` starts the REPL (or answers once with `-p`).
Flags: `-p` print mode, `-provider`, `-model`, `-mode`, `-c` continue the
latest session, `-resume <id>`, `-add-dir <dir>` (repeatable), `-config`,
`-no-color`, `-max-steps`. Subcommands: `thane init`, `thane doctor` (per
provider: key found? endpoint reachable via ListModels? — never prints
keys), `thane version`.

- Exit codes: `0` ok, `1` error, `3` `-p` stopped at the step limit (hint
  on stderr: raise `-max-steps`, or `thane -c -p "continue"`), `130` Ctrl-C,
  `128+N` for SIGTERM, SIGHUP and SIGQUIT (all cancel the run, kill a
  running command's process group and restore the terminal).
- At startup `protectThaneDirs` registers the directory of the config file
  in use, the data dir and the history dir (given and symlink-resolved)
  with `tools.AddSensitiveDir`, and warns when the workspace is `$HOME` or
  contains them. A thane directory that contains a workspace root is not
  registered (that would hide the whole workspace); a warning is printed
  instead.
- The session recorder is closed at exit (lock released). After `-c` /
  `-resume`, a forked session (see the session lock) is reported on
  stderr.
