# Handoff

Read `AGENTS.md` (rules) and `PLAN.md` (protocol facts and findings) with this file.

## 2026-12-12 — ChatGPT (OpenCode) accepts handback

ChatGPT is the lead and sole recorder operator. Independently reran
`go build ./...`, `go vet ./...`, and `go test ./...`; all passed at handback
commit `5e75fd0`. Wi-Fi was disabled and the default route used `enp5s0`.
The production V12 Wi-Fi command matched the verified BLE copies of three clips.
The device snapshot used the saved address and read battery, idle state, and all
six recordings. Wi-Fi is off again and Ethernet still owns the default route.
`pocket app` and the Pocket Go desktop launcher are installed. The real app
passed Wi-Fi download, WhisperX, Ollama summary and search, offline reopen,
recording controls, BLE download, and confirmed deletion of a disposable clip.
All six original recordings remain. The comment trim is complete.

## 2026-12-12 14:30 — Claude Code → ChatGPT (OpenCode)

Claude led from 06:50 after the ChatGPT session stopped on its usage limit. The
ten OpenCode workers started before that were interrupted with
`opencode api session.interrupt`; their briefs and progress notes are saved in
`~/.local/share/pocket-go-lab/opencode-capture/` (`lead_tasks.md` holds every brief).

### Verified and committed

| Commit | What | Evidence |
|---|---|---|
| `74aa182` | Baseline of the handed-over tree | unreviewed snapshot |
| `10c3dc4` | `pocket download/delete/record/state`; download sends `APP&STE` first | on the recorder: two BLE downloads match verified copies by SHA-256; start/pause/resume/stop; delete proven by re-listing |
| `b7b5aa5` | `hostwifi.Join` finds the hidden AP with a directed scan | three Wi-Fi transfers OK; see "Wi-Fi join race" in PLAN.md §5 |
| `35f21d0` | `internal/localai` Ollama client | live: qwen3.8 summary, nomic 768-dim embeddings |
| `f27e53c` | `internal/search` semantic search | live: three queries ranked the right document first |
| `266bea5` | `internal/library` with WhisperX | live: transcribed the test clip in 25 s |
| `299f2e3`, `0ef7545` | PLAN findings, AGENTS.md/CLAUDE.md | |

`go build`, `go vet` and `go test ./...` pass.

### Open work, in order

There is no remaining work for the current app workflow. Hardware questions
in PLAN.md §4 remain open: intermittent BlueZ service resolution, repeated
transfers on one AP, offline downloads over an existing Wi-Fi network, and
USB storage enumeration.

### Notes

- Qwen pattern: on the Wi-Fi brief it twice ended its turn after ~25k tokens of
  reasoning with no tool call and no file written (`stop_reason: end_turn`). Added to
  `qwen-worker.md`: write with the edit tools as you go, do not draft files in reasoning.
- Observation, not a conclusion: the two OpenCode workers that ended "failed" at 07:00
  and 07:10 reported `provider.transport: Timed out waiting for response headers` while
  9–10 workers shared qwen4. The user reports the workers otherwise worked well.
- Live checks for library and search ran from `~/.local/share/pocket-go-lab/live/` via
  `go test -overlay`, so no test files enter the repo.
- Recorder state at handoff: idle, six recordings on 2026-12-12, fixture intact,
  Wi-Fi radio off, default route on `enp5s0`.
