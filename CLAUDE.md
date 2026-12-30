# ai-service — project notes

One Go binary on `127.0.0.1:8770` (JSON and SSE, and binary frames on
`/api/live`). It serves three clients: the
comart Chrome extension (`~/comart/chrome`: explanations and
pronunciations), comart's desktop app (`~/comart`: transcription through
`POST /api/transcribe/stream`, live captions through `POST /api/live`,
explanations, pronunciations, the writing check, the paraphrase, Ask and
screenshots) and
Cairn (`~/cairn`: its Memoir tab, and its EPUB reader's explanations and
pronunciations).
`README.md` is the full guide: install, service
management, configuration, security model and models.

In short, `/api/transcribe/stream` runs on AssemblyAI Universal-3.6 Pro or
Deepgram Nova-3 (both live APIs); at least one of `ASSEMBLYAI_API_KEY` and
`DEEPGRAM_API_KEY` is required, and the service refuses to start with neither.
`/api/explain` may
use Claude Platform or OpenRouter (GPT-6.2 Sol on OpenAI's fast tier; Kimi
K3.1 Pro was removed on 2026-11-18 after an accuracy benchmark), and
`/api/ask` may use Claude Platform or
OpenRouter (GPT-6.2 Sol on OpenAI's standard tier), each at once with its own tray picker.
A Claude or OpenRouter Ask key creates one web-enabled
(search + fetch) choice. Both Ask providers accept images, which `/api/ask`
sends after the prompt in capture order; the image bytes live in
`/api/screenshot`'s in-memory store, and the client sends ids. Both choices
carry OpenRouter's `openrouter:web_search` and `openrouter:web_fetch` server
tools or Claude's basic web search and fetch tools (direct calls, at most two of
each per request). OpenRouter Ask runs on OpenRouter's Responses API
(`/api/v1/responses`, `internal/llm/responses.go`), not chat completions: only
its stream marks when a server-side search or fetch starts and ends, which
`/api/ask` forwards as `search` SSE events for the card's "Searching the web…".
Explain, Memoir and the paraphrase stay on chat completions. When `BRAVE_SEARCH_API_KEY` is set, **every** Ask choice also
carries the native client tools `search_images` and `show_images`: the main
model decides whether to call them, Brave returns ten filtered candidates
(Claude sees the top five as image blocks; OpenRouter sees ten metadata rows),
and `show_images` sends the model's chosen IDs to the card as an `images` SSE
event. Four `search_images` calls per Ask round. `/api/memoir/check` runs on
Claude Platform or OpenRouter (GPT-6.1 Terra on OpenAI's flex tier, standard
tier as fallback), with its own tray picker when both keys are set. Every
Memoir variable starts with `MEMOIR_` (`MEMOIR_CLAUDE_API_KEY`,
`MEMOIR_OPENROUTER_API_KEY`; plain `CLAUDE_API_KEY` and `OPENROUTER_API_KEY`
are `/api/explain`'s). `/api/paraphrase` (comart's transcript card) runs on
Claude Platform or OpenRouter (GPT-6.2 Sol, explain's endpoints), with its own
tray picker; its keys `PARAPHRASE_CLAUDE_API_KEY` and
`PARAPHRASE_OPENROUTER_API_KEY` are optional, and an empty one falls back to
the matching `MEMOIR_` key. The ask
keys are `ASK_CLAUDE_API_KEY` and `ASK_OPENROUTER_API_KEY`;
`BRAVE_SEARCH_API_KEY` is optional and adds the Ask image tools; the
transcription
keys are `ASSEMBLYAI_API_KEY` and `DEEPGRAM_API_KEY` (plain
`OPENROUTER_API_KEY` is `/api/explain`'s). Both streaming providers need `ffmpeg` on `PATH`:
`/api/transcribe/stream` decodes MediaRecorder WebM/Opus to 16 kHz PCM, then
sends it to AssemblyAI's `/v1/transcribe/live` (asking for word timestamps and
returning `first_word_ms` / `last_word_ms`, which comart trims the microphone
clip's lead-in and lead-out to)
or Deepgram's
`wss://api.deepgram.com/v1/listen` (`model=nova-3`, `language=en`, which is
Deepgram's cheaper Nova-3 Monolingual tier). With `?words=1` (comart
sends it on every take), either provider also returns every word as
`{text, start_ms, end_ms}`. comart's desktop app streams
straight to that route as one chunked HTTP/1.1 `POST` per take; its recorder
window hands its MediaRecorder chunks to its Electron main process over IPC,
because Chromium refuses a streaming `fetch` upload over HTTP/1.1 from a page.
There is no WebSocket transport: `GET /api/transcribe/ws` was removed on
2026-11-22. The tray (`internal/tray`) has
**Transcribe with**, **Live captions with**, **Explain with**, **Ask with**, **Memoir with** and **Paraphrase with**
sections, each shown only when that route has more than one configured
provider. Every LLM entry's label ends with its thinking effort, read from
`internal/config` ("thinking medium", "thinking low"). Linux's tray is a small
in-repo D-Bus backend that intentionally omits `Activate`, because GNOME then
opens the menu on the first click instead of waiting out the double-click
interval; macOS links Cocoa, so its build needs cgo.

To add a transcribe provider later, extend `resolveTranscribe` with its key,
add its `providerLabel` in `internal/tray`, and add a live case to
`handleTranscribeStream` in `internal/server/transcribe_stream.go`. There is no
batch fallback: a provider must implement streaming. A live captions provider is
a `liveSTT` function that says final and interim words, chosen by name in `runLiveSTT`, plus its `LiveProviders`
entry, `liveProviderName` and `providerLabel`. To add an explain provider,
extend `resolveExplain` and `newExplainLLMs` and add its `providerLabel`; the
ask, Memoir and paraphrase routes follow the same pattern in
`resolveAsk`/`newAskLLMs`, `resolveMemoir`/`newMemoirLLMs` and
`resolveParaphrase`/`newParaphraseLLMs`.

Every `/api/explain` request logs provider, model, status, outcome, item count,
pronunciation lookups and duration; `/api/ask` logs provider, model, status,
outcome, item, context, earlier-round and screenshot counts, and duration;
`/api/live` logs one line when a session ends; `/api/memoir/check` logs
provider, model, status, outcome, issue count, conversation turns (when sent) and duration;
`/api/paraphrase` logs provider, model, status, outcome and duration. Tray switches log
`transcribe provider: … (tray)` / `live provider: … (tray)` / `explain provider: … (tray)` /
`ask provider: … (tray)` / `memoir provider: … (tray)` /
`paraphrase provider: … (tray)`.

## This is a BACKEND. The front ends live elsewhere.

- **There is no web UI to fix here.** A complaint about how something looks,
  where a button sits or what a panel says belongs to a client: the comart
  Chrome extension (read `~/comart/chrome/CLAUDE.md` and
  `~/comart/chrome/NOTES.md` first), comart's desktop app (`~/comart`;
  its card's code is in `app/comart/`, its notes in `app/comart/NOTES.md`) or
  Cairn (`~/cairn`: the Memoir tab in `src/memoir.ts`, the EPUB reader's
  explanations in `src/explain-thread.ts`). The one native UI is the provider
  pickers, one per route, shown only when that route has more than one provider
  configured (`internal/tray`).
- **`GET /` is one line of `text/plain`**, on purpose. `install.sh`'s health
  check and comart's README use `http://127.0.0.1:8770/`, and a 404 at the
  root of a host that is plainly answering reads as a broken deploy. Keep it one
  line. Do not grow it into a status page.
- **Do not add a served template, a static directory or an `embed` for one.** A
  served copy of a client would have to be kept in step with the real one by
  hand. The tray's icons are embedded in the binary and never served over
  HTTP, which is not an exception to this rule.
- **Keep the comart client API stable.** comart uses its routes with no CORS
  and no auth. Its `/api/ask` answers a spoken question over passages the
  reader picked, its optional `history` (earlier question/answer pairs in the
  same Ask card) keeps a follow-up's conversation, its optional `screenshots`
  names images from `/api/screenshot` in capture order, and its optional
  `timeline` interleaves selected text and those screenshots in the order the
  reader added them. `BuildAsk` renders that order under `# CONTEXT TIMELINE`.
  With `BRAVE_SEARCH_API_KEY` set, the same stream carries `images` events from
  the native image tools (`{"round":n,"status":"searching"|"found"|"empty"|"error"|"ready",…}`);
  `search_images` reports the first four without displaying (`found` carries
  the candidate `count`, and comart's card reads it as "Choosing images"),
  `show_images` reports `ready`. The stream carries URLs, not image bytes; comart preloads
  the Brave thumbnail and the original image.
- **`/api/screenshot` is Linux/GNOME and macOS.** On Linux it opens
  `org.freedesktop.portal.Screenshot` with `interactive: true`, reads the PNG
  the portal saves under `~/Pictures/Screenshots`, keeps it in memory under an
  unguessable id, and deletes the file immediately. On macOS it runs
  `/usr/sbin/screencapture -i -s -x -t png` into a private 0700 temp directory
  (`-s` blocks Space's window mode, so it is one drag, captured on mouse
  release). That directory is removed on every path, the process is
  SIGTERMed then killed when the request ends, only one capture runs at a time
  (429 otherwise; comart reads 409 as a cancel), and stale directories from a killed service are swept. The
  service binary needs Screen Recording permission in System Settings. `POST /api/screenshot/release`, not the TTL,
  is the normal cleanup: a non-Ask Stop releases that take's ids, and the Ask
  card's dismissal releases every round. The TTL is the backstop. One Ask
  card is capped at 10 screenshots and 8 MiB of base64 on the server, matching
  the client's camera cap; images are scaled to a 1200px long edge. The systemd
  unit must keep the Screenshots directory in `ReadWritePaths=` or the PNG is
  left on disk. Memoir's
  `/api/memoir/check`, the transcript card's paraphrase
  (`POST /api/paraphrase`, 2026-12-30: `paraphrase.go`) and comart's streaming transcription route
  (`POST /api/transcribe/stream`; live on both providers) and its
  live captions (`POST /api/live`, 2026-12-22: `live.go`, `live_radio.go`,
  `live_stt.go`, `live_assemblyai.go`; the PC's sound, 2026-12-23: `live_pc.go`) are
  the deliberate additions. Change a route only together with the client that
  calls it.

## Hosting and security

- It runs on macOS (launchd LaunchAgent `com.ai-service.backend`) or Linux
  (systemd user unit `ai-service.service`). Git shares this file with every
  copy, so check `uname -s` before you run service commands. `./install.sh`
  writes either definition and restarts the service (`--dry-run` only writes
  to a temp dir). Re-run it after moving this folder, because the definition
  holds absolute paths.
- The owner's current host is Debian Linux (systemd user unit, lingering on).
- The old comart backend units (`comart.service` and `comart-serve.service` on
  Linux, `com.comart.backend` on macOS) use the same port 8770. Keep them
  disabled; on the Debian host they are masked.
- Nothing fronts the server: **loopback is the trust boundary**, and there is
  no auth by design. The Host/Origin guard (`loopbackOnly` in
  `internal/server/server.go`) and the Content-Type rule on the billed routes
  keep web pages out. Do not weaken them.
- Models and thinking depth are fixed in `internal/config`, not environment
  settings (except `MEMOIR_MODEL`, the model of Memoir's Claude choice): Claude effort `medium`, OpenRouter explain `reasoning.effort: low`
  (GPT-6.2 Sol), OpenRouter ask
  `reasoning.effort: medium` (GPT-6.2 Sol), OpenRouter Memoir
  `reasoning.effort: low` (GPT-6.1 Terra), OpenRouter paraphrase
  `reasoning.effort: low` (GPT-6.2 Sol), and Claude
  ask always with the basic direct web search and fetch tools (max 2 of
  each).
- `internal/prompt/part1.txt`, `part2.txt`, `task.txt`,
  `internal/memoir/check.txt` and `internal/paraphrase/prompt.txt` are product
  prompts. `TestPromptParity` pins
  `check.txt` by hash. Do not edit it in passing.
- The explain prompt is laid out for prompt caching: every fixed byte first
  (`part1.txt` + `part2.txt`, ~9,000 tokens of rules), then the request (chosen
  items, passage, earlier replies, pronunciations), then `task.txt`. Never put
  request data into the fixed part: one changed byte there makes every request
  pay for all the rules again (`TestBuildPartsKeepsTheRulesAsASharedPrefix`).

## Version control and secrets

- **Git.** GitHub repo `okoyfoeciov/ai-service`. Git is the undo for code.
- **Secrets never go into git, and never into the chat.** Do not read or print
  `ai-service.env` (it holds the API keys), `*.har` captures, `data/` or
  `backups/`. `.gitignore` keeps them out; never force-add an ignored file.
  Old `backups/` zips may hold secrets.
