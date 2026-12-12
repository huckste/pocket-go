# pocket-go — working rules for the lead and its workers

Go client for the Pocket AI recorder on Linux (BlueZ over D-Bus, NetworkManager
for Wi-Fi). `~/Projects/pocket-libre` (Python) is a protocol reference only; the
goal is a smaller, more reliable client that beats it. Read these first:

- `HANDOFF.md`: current state, what is verified, what is open. Update it whenever control changes.
- `PLAN.md`: protocol facts (§1), architecture (§2), milestones (§3), risks (§4) and
  the dated findings log (§5). Record new hardware evidence there.

## Roles

- **Lead** (ChatGPT in OpenCode, or Claude Code when control passes to it) sets scope,
  briefs workers, reviews every diff, runs independent checks, does the hardware
  tests and hard debugging, and commits. Only one lead at a time; control passes
  with a `HANDOFF.md` update.
- **Workers**: the OpenCode `qwen-worker` agent (`ollama/qwen4:latest`), defined in
  `~/.config/opencode/agents/qwen-worker.md`. They do the grunt implementation work.
  Escalation skill: `~/.config/opencode/skills/one-shot-review/` (`claude -p`, Opus 5.5).

## Briefing workers

- One scoped deliverable per worker: exact files it may touch, the API, the
  behaviours as a checklist, and the checks to run. Say what it must not touch.
- Workers never talk to the recorder, read the session key, or change the network.
- Qwen handoffs overclaim (drafts that "send BAT" without sending it, waits for
  replies never requested). Require the line of each device write and its reply
  read, then verify the diff yourself.
- Reuse a worker session for one targeted correction; start a fresh one for new
  work or repeated misses. Tell the right worker when a finding changes its task.
- Workers share one local model; many at once makes each slower.

## Operating the recorder

- The lead is the designated operator. Only one process talks to the recorder at a time.
- Recorder `F4:4C:26:09:7B:03`, firmware 1.8.9, Wi-Fi V12. Key in
  `~/.pocket-libre/config.toml`; load it at runtime, never print, log or copy it.
- Keep the original fixture `2026-12-12/20261212084335` (75,066 bytes). Other
  test clips are throwaways; prefer deleting clips you recorded yourself.
- Wi-Fi tests toggle the Wi-Fi radio; Ethernet keeps the host online. Turn the
  radio off afterwards and check the default route stays on `enp5s0`.
- Narrow sudo rule `/etc/sudoers.d/pocket-go-btmon`: a 10 s `btmon` capture on
  hci0. Start captures after authentication so the key stays out of traces.
- WhisperX: `~/Projects/whisperx/.venv`, using the cached `hf auth login`. Never
  put a token on a command line or in a file.
- Lab material outside the repo: `~/.local/share/pocket-go-lab/` (real BLE/Wi-Fi
  captures, verified MP3 copies, Python reference probes, trial logs, worker briefs).

## Code rules

- Idiomatic, minimal Go. Thin `cmd/` entry points; protocol parsing pure; hardware,
  network and file I/O at the boundaries. No speculative layers or interfaces.
- Few comments: only for protocol quirks and invariants the code cannot show.
  Experiment history belongs in `PLAN.md`, not in code.
- No band-aids: no fixed sleeps, silent size exceptions or firmware branches without
  evidence. Find the root cause of anomalies and record it.
- Explicit errors that distinguish disconnect, incomplete reply and valid empty result.
  Partial data never lands under a final filename; existing files are never replaced.
- Every recorder reply can arrive twice (BlueZ delivers both ATT notification types).

## Test rules

- Test observable behaviour (complete listing, verified bytes, cleanup on failure),
  not internals, so tests survive refactors. Keep the suite small.
- A failing valid test means fixing the code. Never change or delete a test just to
  pass; if a test is wrong or the requirement changed, explain why and get approval.
- Hardware results are the final check: compare downloads to the verified copies by SHA-256.

## Repo hygiene

- `gofmt`, `go vet`, `go test ./...` and `go build ./...` before each commit.
- Commit only reviewed, verified work, with the evidence in the message.
- `rm` is denied for agents in the user's Claude Code settings; list leftover files
  for the user instead of working around it.
