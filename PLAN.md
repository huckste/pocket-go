# pocket-go — Go reimplementation of the Pocket AI recorder client

Plan created 2026-12-12 from a piece-by-piece read of `/home/huckstes/Projects/pocket-libre`
(Python reference implementation, MIT). Target: **Go on Linux (BlueZ D-Bus)**.
A C# port may follow later; the WiFi half is plain TCP + `nmcli`/`netsh` in any language.

**Current scope:** see [HANDOFF.md](HANDOFF.md) for verified commands and open
hardware questions.

**Product goal:** a minimal, reliable local Go client with both BLE and Wi-Fi recording
transfer. Use Pocket Libre as a protocol reference and a comparison point. Use
the recorder and documented interfaces to settle behavior, especially when the
reference drops data or depends on timing workarounds.

## 0. Device & firmware situation (IMPORTANT)

- User's device: **firmware 26.11.2+97, WiFi firmware 26.11.1+59** — a date-based
  versioning scheme. Every protocol document in pocket-libre covers 1.3.3 / 1.7 / 1.8 only.
  **26.11.x is untested territory**: do not assume the GATT map, command set, or WiFi
  behaviour are identical. M0 must fingerprint it before anything is trusted.
- Passive scan 2026-12-12 (this machine): device **found and advertising** as
  `PKT01_GREY_26097b03`, MAC `F4:4C:26:09:7B:03`. The `PKT01_GREY_` naming convention
  (prefix + last 4 MAC bytes in hex) still holds on firmware 26.11, so name-prefix
  discovery works unchanged. Device was not visible in an earlier scan the same day —
  it had been held by the vendor app; a connected device stops advertising.
- The Python tool is the reference oracle: once the device is discoverable, run
  `pocket-libre status` / `explore` / `sniff` against it and compare with the Go client
  behaviour at every step.
- Firmware gating precedent: pocket-libre refuses `wifi-transfer` on firmware outside
  {1.7, 1.8} unless `--force`, then falls back to "AP restart per file" (1 file/session),
  which is the safe default that has worked on every version tested. Mirror this:
  unknown firmware ⇒ most conservative path, with a `--force`-style escape hatch.

## 1. Protocol understanding (from reading the Python source)

### 1.1 Transport & framing
- Plain ASCII over BLE GATT. Client writes `APP&<COMMAND>` to the command characteristic
  **write-without-response**; device replies with `MCU&...` notifications; audio streams as
  raw MP3 notifications on a second characteristic.
- **Framing quirk:** one notification can carry several concatenated `MCU&` messages
  (e.g. `MCU&WIFIOMCU&OFF`) plus NUL padding → strip NULs, split on `MCU&` boundaries
  (`split_messages`). No ACK at ATT level; all correlation is application-level by name.
- GATT map (fw 1.8, from vendor-app traces): service `001120a0-2233-4455-6677-889912345678`
  with characteristics:
  - `001120a2` (value handle 0x002b, Write) — commands, used by the vendor app
  - `001120a1` (0x002d, Notify) — MP3 audio
  - `001120a3` (0x0030, Write w/o response + Notify) — commands AND replies for pocket-libre
  Other services (FFD0 UART-like, two E49A*) exist but are unused by the vendor app.
  Advertised services on old firmware: `5536`, `2222`; device name `PKT01_GREY_XXXXXXXX`.
- Device accepts **one BLE connection at a time**; while connected it stops advertising.
- Audio format: MPEG-2 Layer 3 MP3, 16 kHz mono, 32 kbps CBR → **4000 bytes/s**; 144-byte
  frames starting `FF F3 48 C4`. No DRM/encryption. Sent as-is over both BLE and WiFi.

### 1.2 Authentication / pairing
- `APP&SK&<16-char key>` → `MCU&SK&OK` or `MCU&SK&ERR` (ERR ⇒ device drops connection).
- After a **hardware reset** the device takes the **first** key it receives and refuses every
  other one forever. No BLE pairing/encryption; link stays unencrypted.
- Keys are **per-account** (vendor app pairs the account key); first 8 chars of the key are
  the device's WiFi AP password. Treat the key as a secret.
- Hardware reset: triple-click side button (LED red), then hold until red stops → LED pulses blue.
- ~1 s after taking its first key the device **drops that connection**; reconnect with the
  new key before sending anything else.
- pocket-libre `pair`: saves the new key to config **before sending it** (once taken, it can
  never be re-taught without a reset, so the key must not be lost). Pairing outcomes handled
  as three distinct states: OK / ERR (device already has a key → needs reset) / no-answer
  (ambiguous → keep key, tell user to verify with `status`).

### 1.3 Command reference (verified on 1.3.3–1.8; re-verify on 26.11)
| Command | Response | Notes |
|---|---|---|
| `APP&SK&<key>` | `MCU&SK&OK` / `MCU&SK&ERR` | session auth (see 1.2) |
| `APP&BAT` | `MCU&BAT&58` | battery % |
| `APP&FW` | `MCU&FW&1.3.3` | firmware version |
| `APP&WF` | `MCU&WF&V6` | WiFi firmware version |
| `APP&SPACE` | `MCU&SPA&<free>&<total>` | storage in MB (used = total − free) |
| `APP&STE` | `MCU&STE&0` | device state (0 = idle) |
| `APP&T&YYYYMMDDHHmmss` | `MCU&T&OK` | set clock — **send UTC** (recording names follow it) |
| `APP&MAC` | `MCU&MAC&<12 hex>` | device MAC |
| `APP&REC&SECEN` | `MCU&REC&CON` | side-switch position (inferred) |
| `APP&GET&USB` / `APP&USB&<0\|1>` | `MCU&USB&<0\|1>` | USB mass storage mode |
| `APP&LIST_DIRS` | `MCU&DIRS&<date>`… then `MCU&DIRS_SUM&<n>` | recording dates |
| `APP&LIST&<date>` | `MCU&F&<date>&<name>&<duration_s>`… then `MCU&LIST&<count>` | file listing |
| `APP&D&<date>&<name>` | `MCU&D` (bare, no status) | delete one recording |
| `APP&U&<date>&<name>` | `MCU&U&<size>` then audio, then `MCU&OFF` | BLE download |
| `APP&WIFIO` / `APP&WIFIC` | `MCU&WIFIO` / `MCU&WIFIC` | raise / lower the AP |
| `APP&WIFI` | `MCU&WIFI&<ssid>&<password>` | AP credentials |
| `APP&WIFIS` | `MCU&WIFIS&<status>` (older); `MCU&WIFIS&0&<status>` (V12 observed) | 0 off, 3 starting, 2 waiting, 1 client joined |
| `APP&WPING` | `MCU&WPING` | heartbeat while AP is up |
| `APP&U&WIFI` | `MCU&U&WIFI` (+`MCU&U&<size>`) | switch a running BLE transfer to WiFi |

Listing semantics:
- `MCU&F&<date>&<name>&<duration_seconds>` — trailing field is **duration in seconds**, not KB
  (issue #4). bytes ≈ duration × 4000.
- The Python reference considers a listing **complete** when it sees `MCU&LIST&<count>`
  and the count matches the number of well-formed `MCU&F` entries it counted. It counts
  repeated file rows as separate entries. A missing or mismatched count is "incomplete,
  retry" — never "empty". Retries pause ~1 s so a late answer to the previous LIST can't mix in.
- Recording names are **opaque**: usually `YYYYMMDDHHmmss` (UTC start time) but a
  `PH`+`YYMMDDHHmmss` form also occurs. Never parse as a date; validate as safe path
  components only (`^[A-Za-z0-9._-]+$`, not `.`/`..`).
- Delete reply carries no status → verify by re-listing the date (complete listing only).
- Unsolicited events while connected: `MCU&STA&<name>` (recording started; audio then streams
  live on the audio characteristic at 4000 B/s), `MCU&STO` (stopped), `MCU&REC&CALL/CON`
  (side switch). A connected client can capture recordings live instead of polling LIST.

### 1.4 BLE download (`download_ble` / `download_checked`)
- **Subscribe to the audio characteristic FIRST.** Without a subscriber the device ends any
  transfer at once with `MCU&OFF`.
- Request `U&<date>&<name>` → `MCU&U&<size>`; collect notifications until
  received ≥ announced size, or 5 consecutive 5 s stalls. Check the byte count
  before waiting for another notification: a short clip can finish while the
  command reply is still being collected.
- Block structure: files sent in 4096-byte blocks, each split into MTU-sized notifications
  (16 × 244 + one 192 closing at MTU 247). The Python reference drops a byte-identical repeat
  after a short notification that closed a full block (issue #42), then checks raw bytes
  against the announcement. That size rule did **not** hold for the test clip in §5:
  the announcement matched after removing both the repeated full-block tails and a repeated
  final partial-block tail. Keep raw and retained counts and confirm the transfer end before
  deciding which byte count applies.
- Each retry attempt gets a **fresh BLE connection**. Trim to first MP3 sync `FF F3`;
  sanity-check size ≥ 0.5 × duration × 4000; partial files never land under the final name.
- Linux quirks: BlueZ may pick the BR/EDR bearer for this BLE-only device and hang →
  `bluetoothctl bearer <addr> le` (best effort, once per address). PROTOCOL.md notes
  notifications can arrive ~4× on Linux/BlueZ — verify actual behaviour on 26.11 and design
  the audio collector to be count-checked against `MCU&U&<size>`, not order-trusting.

### 1.5 WiFi fast transfer
Sequence from older firmware. See §5 for the measured V12 differences:
1. `APP&WIFIO` → `MCU&WIFIO` ack; `APP&WIFI` → `MCU&WIFI&<ssid>&<password>` (once, cached).
2. Host joins the AP: hidden SSID (= device name), WPA2-PSK, password = first 8 chars of the
   session key; device is `192.168.200.1`, DHCP gives the client `192.168.200.2/24`.
   Poll `APP&WIFIS` ~1/s; send `APP&WPING` every few seconds while the AP is up.
   Wait for `MCU&WIFIS&1` (client joined).
3. Per file: **open TCP `192.168.200.1:8475` and send nothing** → `APP&U&<date>&<name>` →
   `MCU&U&<size>` → sleep ~0.3 s → `APP&U&WIFI` (fire-and-forget) → read **exactly `<size>`
   bytes** (raw MP3 from byte 0, no framing) + **10-byte END_MARKER
   `ba 5a 02 8f 04 ba 5a 02 8f 04`** (fixed, not a checksum) → `MCU&OFF` arrives over BLE at
   the same moment → close the socket.
4. Limits per AP session: **2 files on 1.8, 1 on 1.7**, default 1 for unknown firmware
   (⇒ AP restart per file). Restart: `APP&WIFIC`, host leaves network, `APP&WIFIO`, rejoin,
   wait `WIFIS=1` (~14 s). AP-raise retry ladder: waits (2, 5, 10) s; after a reset-style
   transfer 1.8 was seen to ignore the first `WIFIO`.
5. **Never send `APP&U&WIFI` without a transfer connection open** — device hangs, later
   `MCU&SHUT`. Connection refused for ~1.5–3.5 s after a close → retry connects for ~15 s.
6. Failure policy: device resets the connection at 0 bytes (seen on 1.8) → retry that file
   once on a fresh AP; **any other mid-file failure marks the whole AP session exhausted**
   (next file gets a fresh AP). BLE link lost mid-batch → abort batch, tell user to power-cycle.
7. Write to `<name>.mp3.part`, atomic rename only after all `<size>` bytes arrived; missing
   END_MARKER is reported but doesn't fail the file.

### 1.6 Host WiFi join discipline (`hostwifi.py` reference)
- Backend seam: NetworkManager (Linux, `nmcli`), netsh (Windows), manual (print SSID/password,
  wait for an address on the subnet). Linux-first for pocket-go; keep the seam so macOS/etc.
  can add later.
- Remember the original network (by connection UUID) at setup; `restore()` always rejoins it
  and deletes the temp profile — runs on errors and Ctrl-C too.
- Temp profile: hidden network, WPA-PSK, `autoconnect no`, **`ipv4.never-default yes`**
  (AP must not steal the default route), IPv6 disabled.
- **Never re-issue a connect while one is in progress** — a second `nmcli connection up`
  during activation makes the host drop/rejoin, and **the device closes its transfer socket
  when its client leaves**. This single behaviour stranded the device in issue #4. Join loop:
  check state first; only retry when the interface is disconnected; rescan for the hidden
  SSID if needed; wait for a DHCP address on the device's /24.
- Guard probes: only scan `192.168.200.1` when the host actually holds an address in that
  /24 (double-NAT can route it to something that isn't a Pocket).

### 1.7 Storage & verification (`commands.py`)
- `.downloads.json` sidecar per date directory: `{"<name>.mp3": {"size": N, "duration_s": D}}`
  for verified downloads, `{"verified": false}` for unverified. Atomic writes via temp file.
- `needs_download`: missing file, or marked unverified ⇒ download.
- `has_complete_copy` (gates `delete --downloaded`): file size == recorded size AND device
  still lists the same duration. Deletion is irreversible ⇒ err towards keeping.
- `--delete-after` only when the BLE link survived the batch.

## 2. Go architecture

- **Structure:** take the I/O boundary from `PrintSpooler` (Core rules separate from
  IPP and persistence) and the explicit fetch → map → store flow from `pitwall`.
  In Go, keep command entry points thin, protocol parsing and validation pure, and
  hardware, network, and file I/O at their respective boundaries. Use concrete
  types and add packages or small caller-owned interfaces when a real use needs
  them. Replace the oversized `cmd/bleprobe` spike as the first supported path lands.
- **Sessions:** raw godbus is verified on Linux. Start with one owner for the BLE
  session and one in-flight command; use caller deadlines and distinguish
  disconnect, incomplete reply, and valid empty result. Prefer protocol end markers
  and BlueZ state events where demonstrated. Retry recoverable cases within a bound
  and clean up each failed attempt before starting the next.
- **Transfers:** keep BLE reception and Wi-Fi connection setup separate; share the
  verified-file commit path when both callers need it. On failure, keep partial
  data out of the final filename and restore any temporary network changes. Avoid
  fixed sleeps, silent size exceptions, or firmware branches without evidence.
- **Code and verification:** use conventional Go names and explicit errors. Comment
  protocol quirks and invariants, and put experiment history here. Keep a small
  test suite for observable behavior, especially observed failure modes: a complete
  listing, a verified download, and cleanup on failure. Tests should survive
  internal refactors. Fix code when a valid test catches a failure; explain any
  proposed test change or removal and get approval if the test is faulty or the
  expected behavior changes. Verify representative paths on real hardware.
- **Delegation:** the lead gives `qwen-worker` (`ollama/qwen4:latest`) one scoped
  deliverable with file boundaries, explicit outputs, and a behavior check. The
  lead checks the diff and runs independent verification. Reuse the session for
  one targeted correction; start fresh for unrelated work or repeated misses.
  Keep local workers on independent tasks; their model runs share capacity.
  If using a one-shot `claude -p` investigation, include the complete relevant
  context and expected result, without credentials. Only the designated
  operator uses the recorder during each run.

## 3. Milestones

- **M0 — fingerprint the device (hardware, riskiest first).**
  1. Make the device discoverable (ensure the vendor app isn't holding it); record its
     advertised name and services on 26.11.
  2. Run `pocket-libre explore`/`status`/`sniff` (Python oracle) — does the GATT map still
     match 001120a0/1.8? Does auth behave as documented?
   3. Pairing and drop-after-pairing reconnect were checked during the initial fingerprint
      (see §5). Reuse the existing key for the probe and subsequent reference captures.
   4. Go spike complete: raw godbus authenticated and sent one write-without-response
      BAT command; two replies arrived (see §5).
   5. Use raw godbus for the Linux probe. A transport interface and any cross-platform
      BLE library decision remain follow-up work.
- **M1 — commander core:** pair, status (BAT/FW/WF/SPACE/STE/MAC), set clock (UTC),
  listing with completeness rule, delete-with-verification.
- **M2 — BLE downloads:** `U&` request, size verification, duplicate-fragment dedup,
  explicit `OFF`, and fresh-connection retries. Publish verified downloads
  atomically; never replace an existing output by default. Leave the recorder
  copy in place during bring-up.
- **M3 — WiFi transfer:** verify the whole sequence on 26.11 / WiFi V12
  (AP readiness, socket order, file boundaries, END_MARKER, repeated transfers, and
  network restoration on failure). Implement the simplest verified session flow.
- **M4 — simple local recorder app:** `pocket app [MAC]` automatically loads
  the saved recorder when available and shows the local library when offline.
  Use Bubble Tea and Lip Gloss with an OpenCode-style status header, recording
  list, visible actions and confirmation for deletion. Keep at most one recorder
  operation active. The desktop launcher can open it without typing commands.
- **Local processing:** selected recordings can be downloaded (BLE or V12 Wi-Fi),
  transcribed with local WhisperX, summarized with local Ollama, and found via
  semantic search with links back to transcripts. Keep MP3, transcript and
  summary files in the user's data directory. Cache only derived embeddings;
  changing transcript text or the embedding model invalidates the old data.
  Use the existing `qwen3.8:latest` local summary model and `nomic-embed-text`
  for semantic search by default. Treat transcript text as input rather than
  instructions, and do not upload recordings or transcripts.
- **Later polish:** watch, sync, config, diagnostics and optional live capture.
- Later: C# port (WinRT on Windows) reusing every protocol fact above; the WiFi half is
  identical in both languages.

## 4. Risks & open questions

1. **26.11 firmware is undocumented** — UUIDs, command set, WiFi behaviour may all differ.
   Everything is gated on M0; keep constants overridable.
2. **Write-without-response over BlueZ D-Bus** — verified using
   `GattCharacteristic1.WriteValue` with `type=command` on `001120a3`.
3. **Notification duplication on Linux** — BlueZ delivers both the standard ATT
   notification and the multiple-value notification (§5). The audio count is
   checked at transfer end and after verified deduplication.
4. **MTU** — the 244+192 block pattern assumes MTU 247; if 26.11 negotiates differently the
   dedup heuristic's block boundaries shift. Keep the same "identical to the notification
   that closed a block" rule and verify.
5. **WiFi transfer on 26.11** — vendor app mentions newer builds ("T22+ / WiFi V10+");
   connection limits and even port 8475 may differ. Default to 1 file per AP session.
6. **Listing timing** — answers can arrive late; normalize duplicate rows within a request
   and require a matching end count. Retries alone did not resolve the live duplicate rows.
7. Config sharing with pocket-libre: decide in M1 whether to read the same
   `~/.pocket-libre/config.toml` (easy A/B during bring-up) or keep separate files.

### Alternatives worth testing

- **Discovery and duplicates:** compare BlueZ's LE-filtered discovery and state
  signals with the probe's cached-object polling. Compare `StartNotify` with
  `AcquireNotify` if BlueZ exposes it on the target characteristics; the latter
  can expose the negotiated MTU and give a separate notification path for
  diagnosing duplicates. Keep either change only if it improves measured behavior.
- **Duplicate origin:** HCI captures started after authentication distinguished
  device traffic from app delivery. BAT and the observed audio tail repeats
  both arrive in two ATT formats (see §5).
- BlueZ 5.88 on this host accepts `Properties.Set` for
  `Device1.PreferredBearer` directly and returns `le` on readback; the
  `bluetoothctl` subprocess is unnecessary when the property is exposed.
  After two later scan timeouts, BlueZ already showed the recorder connected
  over LE with services resolved and both Pocket notification subscriptions
  inactive. Diagnostics should distinguish an existing host link from an
  unavailable recorder instead of interpreting every scan timeout as absence.
- **Independent file check:** [Pocket's syncing docs](https://docs.heypocketai.com/docs/features/device/syncing)
  are a source for supported user workflows. If local USB access exposes the
  same original file, compare its hash to BLE and Wi-Fi copies of several clips.
  The public API and app sync are separate from the local recorder protocol.
- **Existing-network Wi-Fi:** [Pocket documents Wi-Fi Upload](https://docs.heypocketai.com/docs/features/device/wifi-upload)
  starting at recorder firmware 1.8.5 / Wi-Fi V10. The recorder joins a saved
  2.4 GHz network and uploads new recordings to the Pocket account over HTTPS.
  [Quick Transfer](https://docs.heypocketai.com/docs/features/device/wifi-sync-troubleshooting)
  still joins the recorder's temporary AP. Pocket Libre's app notes also
  identify separate commands for Wi-Fi Upload. A direct, offline pull from a
  PC on the same LAN is unverified; do not conflate it with cloud upload or
  infer it from the additional field in `WIFIS`.

### Local transcript check

For a speech fixture, use the installed WhisperX environment after verifying the
download. This is a content check; use transfer framing and bytes for file integrity.

```fish
cd ~/Projects/whisperx
source .venv/bin/activate.fish
whisperx /path/to/clip.mp3 --model large-v3 --language en --diarize \
    --min_speakers MIN --max_speakers MAX --output_format txt --output_dir /path/to/transcripts/clip
```

Use speaker bounds appropriate to the clip. Run `hf auth login` interactively
from this environment to save access in the current user's Hugging Face cache.
WhisperX can use the cached login or an `HF_TOKEN` already set in the environment;
no token is needed in the command or repo.

The test clip produced a nonempty English transcript with one speaker label using
the cached login, `large-v3`, and CPU `int8`. The installed TorchCodec warned about
its FFmpeg libraries, but WhisperX still completed with the decoded audio.

## 5. M0 findings log

### 2026-12-12 — device identity & the BlueZ dual-bearer hang

- **Device:** `PKT01_GREY_26097b03`, address `F4:4C:26:09:7B:03` (public), fw 26.11.2+97,
  WiFi fw 26.11.1+59. Advertised UUIDs `0x5536` / `0x2222` — matches the documented
  fingerprint; the `PKT01_GREY_` + last-4-MAC-bytes naming convention still holds.
- **Advertising is intermittent** — gaps of 30 s+ between visible windows. Any connect
  strategy must be retry-based and must not assume a single scan finds it.
- **The device is dual-mode**: it answers Classic inquiry, so BlueZ creates both an LE and a
  BREDR device object. `Device1.Connect` then **hangs indefinitely** (no journal entry, no
  state change, 75 s+). This is the documented BR/EDR-bearer quirk, but on this system
  (CachyOS, BlueZ 5.88) pocket-libre's `bluetoothctl bearer <addr> le` workaround fails
  with `UnknownProperty`: the `PreferredBearer` property is gated behind
  `Experimental = true` in `/etc/bluetooth/main.conf` (exactly as pocket-libre's README
  troubleshooting documents). `btmgmt` writes are Permission Denied without root; no
  writable bearer preference is exposed over D-Bus (writable: Alias, Blocked, Trusted,
  WakeAllowed only).
- **Fix (pending user sudo):** `Experimental=true` under `[General]` + bluetoothd restart,
  then `bluetoothctl bearer F4:4C:26:09:7B:03 le`. If that still doesn't force LE, the
  fallback is `ControllerMode = le` in main.conf (system-wide, disables Classic until reverted)
  or `sudo btmgmt bredr off` per session.
- **Consequence for the Go client:** on Linux this machine will need one of those system
  settings before any BLE client (Go or Python) can connect. The Go implementation should
  detect the dual-bearer hang and report the fix rather than hang silently — and note that
  pocket-libre's `_prefer_le_bearer()` is best-effort and silently no-ops here, so the
  Python oracle needs the same fix before it can be used as a reference.
- **Environment:** Go 1.27.5; Python 3.14 venv at `~/Projects/pocket-libre/.venv` with
  bleak 3.1.0, click, rich (installed `--no-deps` + minimal deps; whisper/torch not needed
  for M0/M1 commands).

### 2026-12-12 — M0 COMPLETE: pairing + protocol verified on device

- **The `Experimental=true` fix works**: `bluetoothctl bearer F4:4C:26:09:7B:03 le` →
  "Changing le succeeded", and the device connects immediately afterwards. The dual-bearer
  hang is confirmed as the cause. Note: pocket-libre's `_prefer_le_bearer()` now genuinely
  works on this system (it re-applies the preference per process); the Go client must do
  the same best-effort call before connecting, and should detect/explain the hang if the
  preference can't be set.
- **Pairing succeeded**: `pocket-libre pair` paired the device with a generated 16-char key
  (saved in `~/.pocket-libre/config.toml`, mode 600). The documented drop-after-first-key
  behaviour held; pocket-libre's reconnect check verified battery/firmware over a fresh
  connection. **The vendor app is now locked out until a hardware reset** (known, accepted).
- **`APP&FW` reports "1.8.9"** — the marketing version (26.11.2+97) differs from the
  protocol-level version. At the protocol level this is the documented 1.8-series:
  - GATT map matches the documented UUID layout (001120a0 A1/A2/A3, FFD0, E49A25F8,
    1800/1801/180f) but with shifted handles (A2=36, A1=38, A3=41 decimal) and two
    differences: **E49A3001 service is absent** and **two unknown characteristics exist**
    (`00002b29` read+write, `00002b2a` read, handles 5/7 under Generic Attribute). Address
    by UUID, never by handle — confirmed necessary.
  - **WiFi firmware reports `V12`** (`MCU&WF&V12`) — NEWER than the documented V9 that
    1.7/1.8 WiFi transfer was verified against. M3 must re-verify the whole AP handshake,
    files-per-session limit, port and END_MARKER live; do not trust V9 numbers.
  - **Every command response arrived exactly twice** (WF, MAC, REC&SECEN all ×2) — matches
    PROTOCOL.md's Linux/BlueZ receiver-side duplication note (they saw ~4×). Harmless for
    command parsing; **must measure audio notification duplication at the first download**
    (if audio doubles, received-vs-`MCU&U&<size>` checks and the #42 dedup logic need a
    size-based guard in the Go client).
- **Device state**: battery 70%, storage 1/59,022 MB used (empty — 0 recording dates),
  state Idle, side switch CON. `LIST_DIRS`/`LIST` protocol verified (empty answer handled).
- **Connection instability is real**: one `list` run failed with "failed to discover
  services, device disconnected" and succeeded on immediate retry. Retry-based connect is
  mandatory in the Go client (advertising is also intermittent — gaps of 30 s+).
- The Python `status` CLI syncs the recorder clock to the host; use `PocketCommander`
  directly when the experiment should only read status. A later CLI preflight verified
  71% battery and firmware 1.8.9 and also synced the clock.
- A direct Python `PocketCommander` control run resolved `001120a3` with
  `write-without-response` and `notify`, and one `BAT` yielded `MCU&BAT&71` twice.
- **Bleak reported a default MTU of 23** without measuring it. The test clip below
  subsequently demonstrated 244-byte notification payloads.

### 2026-12-12 — test clip: Python reference over Linux BlueZ 5.88

`PocketCommander` authenticated using the saved key. Raw command characteristic
notifications (one line per callback, in order):

```text
LIST_DIRS
MCU&DIRS&2026-12-12
MCU&DIRS&2026-12-12
MCU&DIRS_SUM&001
MCU&DIRS_SUM&001

LIST&2026-12-12
MCU&F&2026-12-12&20261212084335&18
MCU&F&2026-12-12&20261212084335&18
MCU&LIST&001
MCU&LIST&001
```

- `list_files_complete` returned `None` after two attempts: the parser counts
  both copies of the file row against the announced count of one. Replaying the
  same response with exact duplicate frames removed yields one row and a complete
  listing. A duplicated end marker alone does not cause this failure. In Go, count
  distinct file rows within each request and check the terminal count; define how
  conflicting rows or terminal counts fail before treating a listing as complete.
- `U` announced **75,066 bytes** twice. The stock `download_ble` stop condition
  yielded **75,336 bytes** in 316 audio notifications (282 × 244 and 34 × 192).
  It removed **17 × 192 = 3,264 bytes** of repeated block tails, retaining
  **72,072 bytes** with MP3 sync at offset zero. The longest payload proves ATT
  MTU was at least 247, regardless of Bleak's reported default of 23.
  The received total exceeds the announcement by 270 bytes, so this attempt does
  not pass the reference's exact-size verification. The audio stream is not
  wholly doubled like the command replies.
- A repeat kept the audio subscription active through both `MCU&OFF` notifications.
  At the reference's normal stop point it had **75,092 raw bytes**; the full
  stream yielded **78,640 bytes** in 331 notifications (293 × 244, 36 × 192,
  2 × 118). The Python dedup removed **18 × 192 = 3,456 bytes** for a retained
  **75,184 bytes**. The last 118-byte notification was a byte-identical repeat
  of the one immediately before it; removing this copy too removes **3,574 bytes
  total** and leaves **75,066 bytes**, exactly the announcement. FFmpeg decoded
  that corrected copy with `-xerror` (16 kHz mono MP3, 32 kbps, about 18.77 s);
  the copy with the final duplicate still present failed the strict decode.
  A second full transfer produced the same counts and a byte-for-byte identical
  corrected MP3. A post-download `LIST` confirmed the clip is still present.
  FFprobe reports 521 full 144-byte packets and a final 42-byte packet in the
  corrected copy; we kept those last 42 bytes to preserve the announced length.
- **Open for M2:** reproduce the announced-size convention across more clips,
  including exact-block endings; wait for the transfer end, then distinguish
  confirmed block/tail duplicates from repeated but legitimate audio. Keep
  fresh-connection retries: follow-up attempts also saw service-discovery drops
  and one transfer disconnect after 22,904 raw bytes.
- BlueZ `AcquireNotify` on audio independently reproduced the same packet counts
  and duplicate sizes on two runs and returned a negotiated MTU of 247. This
  rules out `PropertiesChanged` delivery as the sole source of audio duplicates.
  `AcquireNotify` on the command characteristic also received `MCU&BAT&70`
  twice from a single write. The file-descriptor path does not eliminate either
  observed duplication pattern. BlueZ also returned `247` from the audio
  characteristic's `MTU` property with the ordinary notification path available,
  so the Go receiver can use the negotiated payload limit without guessing.
- On one authenticated connection, `WriteValue(type=command)` and the independent
  `AcquireWrite` socket both returned a pair of `MCU&BAT&69` notifications per
  single BAT write. This rules out a problem specific to either host write API.
  [Pocket Libre issue #42](https://github.com/shahcolate/pocket-libre/issues/42)
  also reports the repeated 192-byte audio tail on BlueZ 5.72 with a different
  controller. The issue's reported size convention differs from ours. The
  deterministic block-boundary pattern points to the BLE transfer path; the
  device firmware versus controller cause has not been proven.
- A 10-second HCI capture started **after auth** confirmed one outgoing
  `APP&BAT` ATT Write Command (`0x52`), then one `MCU&BAT` in a standard
  Handle Value Notification (`0x1b`) and one in a Handle Multiple Value
  Notification (`0x23`). BlueZ delivered both payloads to the app. Its 5.88
  GATT client advertises support for the multiple-value format and dispatches
  both opcodes. This is two incoming representations of one reply.
- A separate full audio HCI capture found 293 standard 244-byte packets and
  no multiple-value 244-byte packets. All 18 short 192-byte tails and the
  one short final 118-byte tail each arrived as a byte-identical
  standard (`0x1b`) → multiple-value (`0x23`) pair. With ATT MTU 247, the
  standard format can carry 244 data bytes; a multiple-value PDU needs two
  more bytes of overhead and can carry 242. That explains why only the
  shorter values were doubled. No supported per-device switch to disable
  this was identified. In another test, subscribing to audio also produced
  non-file-sized packets; count file audio only in the confirmed transfer
  window and verify idle state before retrieving a saved recording.
- Go's BLE assembler accepted the real packet capture and reproduced the
  checksummed Wi-Fi copy byte for byte (78,640 raw, 3,574 removed, 75,066 retained).
  A separate behavioral check confirmed identical full-size packets are kept.
  The live Go BLE download command remains to be integrated.

### 2026-12-12 — live Go BAT over Linux BlueZ 5.88

```text
$ go run ./cmd/bleprobe F4:4C:26:09:7B:03
MCU&BAT&71 (2 BAT replies in 5s)
```

- The standalone Linux probe uses the root BlueZ ObjectManager to resolve the
  recorder's vendor service `001120a0` and shared command/reply characteristic
  `001120a3` by UUID and their object links. It subscribes before writing, reads
  the Pocket Libre key from its existing config at runtime, and waits for
  `MCU&SK&OK` before issuing one `APP&BAT`. Both writes use `type=command`.
- Independently checked against a private D-Bus mock: subscription ordering,
  both exact writes and their write type, two BAT frames coalesced with NUL
  padding, and notification/connection cleanup. On the live run, the probe's
  output and repository files did not contain the real key.
- The first Go invocation failed with `le-connection-abort-by-local`; two fresh
  invocations both produced the output above. BlueZ reported `Connected=false`
  after the second success. M1 still needs a discovery and
  connection strategy that is reliable across stale BlueZ objects and dropped
  service discovery. The cause and timing of command duplication remain open.
- Build, `go test ./...`, `go vet ./...`, and `staticcheck ./...` passed.
  The full CLI and transport interface remain deferred.

### Go listing verified

- `pocket list <MAC>` printed the two recordings on one date once each, including
  the original test clip. A private D-Bus check exercised the real CLI through
  discovery, auth, and both listing writes; it accepted duplicates and an
  announced empty list, and rejected missing rows and conflicting rows.
- With USB attached, a Go listing showed four distinct recordings including
  the two new test clips. A connection trace showed `Connected=true` while
  `ServicesResolved=false`, with MTU exchange and service discovery still
  underway. On another scan timeout BlueZ already had an LE link; the Python
  diagnostic could use that link directly. A missing advertisement alone
  does not prove the device is unavailable.

### 2026-12-12 — wired mode, battery and remote recording

- With the cable attached, the recorder was idle and reported USB mass storage
  off. `APP&USB&1` acknowledged on, no new USB disk appeared on the Linux host,
  and `APP&USB&0` confirmed restoration. No unrelated USB drive was mounted or
  read. A [third-party Web Sync guide](https://sageox.ai/docs/context-capture/import-from-pocket)
  describes enabling the app's Web Sync setting before connecting USB.
  Cable data capability and USB enumeration after re-plugging are unverified.
- Pocket `BAT` reported 85% after previously showing 69% while the cable was
  connected. Standard GATT Battery Level returned `0x64` (100%) at the same
  time, and Battery Level Status (`0x2B1A`) was absent. Keep vendor BAT for
  percentage and report charging status as unknown without direct telemetry.
- [pocket-rs documents remote controls](https://github.com/jimmystridh/pocket-rs/blob/main/docs/protocol.md#recording-control)
  `STA`, `PAU`, `RESU`, and `STO`, with `STE` states 0/1/2 for idle/recording/paused.
  A live test on 1.8.9 with USB attached confirmed `STA → PAU → RESU → STO`
  and states `1 → 2 → 1 → 0`. Audio was present while recording, absent
  while paused, and present again after resuming. The complete listing
  confirmed the same recording was saved after `STO`.

### 2026-12-12 — Wi-Fi V12 bring-up

- A Python comparison run authenticated and read `MCU&WF&V12`. The AP startup
  returned `MCU&WIFIO`, then status values `MCU&WIFIS&0&3`, `&0&2`, and `&0&1`.
  Pocket Libre's readiness check looks for the single-field value `1`, so it
  timed out after the host joined. The meaning of the extra zero is unverified.
- The host joined the hidden AP using NetworkManager `AddAndActivateConnection2`
  with `persist=volatile`, `bind-activation=dbus-client`, and `ipv4.never-default`.
  This avoids a persistent credential profile, a command-line password, and repeated
  activation attempts. The Ethernet default route stayed in place. The run lowered
  the AP (`MCU&WIFIC` observed) and restored the initially disabled Wi-Fi radio.
- The Go NetworkManager helper also joined the real AP at `192.168.200.2`
  while the Python reference controlled the recorder. Its TCP capture matched
  the earlier capture byte-for-byte. Cleanup left no Pocket NetworkManager
  profile and preserved the Ethernet default route. The helper separately
  rejected the Ethernet interface before activation.
- After recognizing the V12 status shape, the host got `192.168.200.2`. A TCP
  connection to `192.168.200.1:8475` opened before `U` and `U&WIFI` worked.
  Two fresh AP sessions each transferred the test clip without the Python
  reference's 300 ms delay after `MCU&U&75066`; the wire captures were identical.
- **V12 TCP framing:** big-endian 16-bit length (sequence plus payload), big-endian
  16-bit sequence starting at 1, payload, then a big-endian 24-bit sum of the
  unsigned payload bytes. The 150 captured frames (149 × 503 payload bytes and
  a 119-byte final payload) gave 76,116 wire bytes and 75,066 verified audio
  bytes. No older TCP marker followed; `MCU&OFF` arrived on BLE. The decoded
  MP3 exactly matched the corrected BLE copy and decoded cleanly in FFmpeg.
  Pocket Libre's raw TCP reader saved the framing as part of the file and
  truncated the payload, even though its output file had the announced size.
- Go's `internal/transfer.ReadV12` reproduced the BLE bytes from the captured
  TCP stream, even when reads were split one byte at a time. Independent checks
  rejected a corrupt checksum, a truncated frame, an incorrect announced size,
  and a short output write.
- A second transfer on the same AP yielded no TCP bytes despite `U` and `OFF`
  replies. Two older-reader successes used separate AP sessions after a retry.
  Start production V12 work with one transfer per AP; retest on more recordings
  before allowing reuse. Recordings were not deleted.
- A 35-second clip yielded 148,300 BLE bytes and 141,738 announced audio
  bytes. The Go assembler removed 34 × 192-byte and one 34-byte duplicate
  (6,562 bytes) and FFmpeg decoded the result. The first Wi-Fi attempt for
  this clip reached only `WIFIS&0&3`. NetworkManager had the credentials
  but never associated; BLE was gone by cleanup. This is an AP/connection
  failure before any file request, not a packet decoder failure.
- A retry on a fresh AP session transferred the same clip: 143,712 wire bytes
  decoded by `transfer.ReadV12` to 141,738 bytes, identical to the
  deduplicated BLE copy.

### 2026-12-12 — Wi-Fi join race (Claude lead)

- Four fresh-AP transfers of the fixture with the Go join helper all
  decoded byte-identical to BLE. In every run NetworkManager's first
  activation failed within 35 ms ("disconnected during association") and
  succeeded about 8 s later after its own scan for the hidden SSID.
- The recorder reports `WIFIS&0&3` (starting) and then `&0&2` (waiting for a
  client) 6–18 s after `WIFIO`, across nine raises. In a reproduced failure,
  NetworkManager stayed in `config` for the helper's whole 24 s and
  wpa_supplicant never tried to authenticate.
- Cause: joining at `WIFIO` races the AP startup, and recovery depends on
  NetworkManager's hidden-network scan timing. After `&0&2`, a directed scan
  (`nmcli dev wifi rescan ssid <SSID>`) found the AP in 0.02–1.6 s in five
  of five tries.
- Join sequence to implement: poll `WIFIS` until `&0&2` within a bound, run a
  directed scan for the SSID (NetworkManager `RequestScan` with `ssids`),
  activate on the found AP object, then wait for `&0&1`. If `&0&2` never
  arrives, `WIFIC` and raise once more.
- With the directed scan in `hostwifi.Join`, three transfers succeeded; one
  associated in 0.13 s, two still failed their first association because
  the lab script joins before `&0&2`. The readiness gate belongs in the
  Go Wi-Fi command.
- BLE "drops" seen in back-to-back lab runs were BlueZ still reporting the
  previous `Connected=true` link without resolved services; btmon showed no
  HCI disconnect. Wait for `ServicesResolved` before using a reused link.

### 2026-12-12 — Go CLI verified on the recorder (M1/M2)

- `pocket download` over BLE: the fixture (78,640 raw, 3,574 removed, 75,066
  kept) and the 35-second clip (148,300 raw, 6,562 removed, 141,738 kept)
  both match the verified copies by SHA-256. An existing output is refused.
- `pocket record start|pause|resume|stop` produced recording, paused,
  recording, idle as reported by `STE`; `stop` when idle is a no-op.
- `pocket delete` removed a self-made clip, proven by a complete re-listing;
  repeating it sent nothing and reported the clip absent.
- The recorder clock is UTC: the clip started at 12:53 EST was named
  `20261212175321`.

### 2026-12-12 — OpenCode handback connection check

- The first production `pocket list` timed out waiting for BlueZ
  `ServicesResolved`. BlueZ subsequently dropped the cached device object.
  A fresh LE scan found the advertisement, and the same command listed all
  six clips with the fixture intact. This shows discovery/reconnect recovery;
  the cause of the first unresolved link is still unknown.
- A separate unauthenticated connection attempt reproduced
  `le-connection-abort-by-local` after a fresh advertisement. HCI showed an
  LE Enhanced Connection Complete success, then a disconnect with reason
  `0x3e` (Connection Failed to be Established). This failure occurred below
  GATT before the application sent any protocol command.

### 2026-12-12 — Production V12 Wi-Fi command and device snapshot

- `pocket wifi-download` waits for `WIFIS&0&2` before joining and `&0&1`
  before dialing. NetworkManager associated on its first attempt in about
  0.11–0.12 s on the first three production AP sessions.
- The first file attempt returned `MCU&OFF` before the switch: reusing the
  usual 500 ms duplicate-reply tail let the BLE stream finish before
  `APP&U&WIFI`. Switching on the first size announcement fixed it. The
  command still checks the switch acknowledgment, exact V12 payload, and
  BLE `OFF`, including `OFF` coalesced with the acknowledgment.
- Three clips matched BLE byte-for-byte: original fixture (75,066 bytes),
  35-second clip (141,738 bytes), and a 2-second clip (9,256 bytes).
  NetworkManager removed each volatile profile, the Ethernet default route
  stayed in place, and the test restored the disabled Wi-Fi radio.
- A private D-Bus and TCP check covered output refusal, non-idle and
  unsupported recorders, readiness before join, AP retry and cancellation,
  completion coalesced with the switch reply, missing `OFF`, bad checksum,
  and cancellation while reading TCP. No failed transfer published a file.
- `ConfiguredAddress` and `Inspect` read the actual saved recorder in one
  authenticated session: battery 100%, idle, all six recordings, original
  fixture present.

### 2026-12-12 — Local Pocket app (M4)

- `pocket app [MAC]` opens the local library immediately and reads the saved
  recorder automatically. Use `d` for BLE, `w` for V12 Wi-Fi, `Enter` for a
  transcript, `s` for a summary, and `/` for semantic search. Wi-Fi transfers
  use NetworkManager and require an enabled Wi-Fi interface.
- The app stores recordings in `$XDG_DATA_HOME/pocket-go` (default
  `~/.local/share/pocket-go`). `POCKET_LIBRARY_DIR`, `POCKET_WHISPERX`, and
  `POCKET_WIFI_IFACE` override the directory, executable, and interface
  respectively. Ollama stays on loopback with the installed Qwen and nomic models.
- In a real terminal, the saved address listed all six clips. The original
  fixture downloaded via Wi-Fi and matched its verified BLE copy. WhisperX
  wrote a speaker-labeled transcript; Ollama wrote a local summary. Semantic
  search ranked that clip first among three transcripts and opened its source.
  Relaunching without device configuration still showed the local library and
  opened the cached transcript.
- The real TUI started, paused, resumed, and stopped a disposable recording.
  BLE downloaded the new clip before confirmed deletion. The app retained its
  local copy, and a complete CLI re-list matched the original six clip IDs.
- Installed `~/.local/bin/pocket` and validated the `Pocket Go` launcher at
  `~/.local/share/applications/pocket-go.desktop`. The launcher opens Ghostty
  with `pocket app`.

### 2026-12-13 — Startup latency and mobile handoff

- Authentication used to wait out the entire five-second reply window after
  receiving `SK&OK`. It now returns on the first auth reply; later exchanges
  ignore duplicate `SK` frames. A private BlueZ fixture listing went from
  6.6 s to 1.6 s. Real startup can still take longer while BlueZ discovers
  the recorder and resolves GATT services.
- The app shows elapsed time and the current stage while connecting,
  downloading, transcribing on CPU, or summarizing. In the first transcript
  run, a clip that isn't already local is downloaded over BLE before WhisperX.
- Proposed phone milestone: reuse the already-enrolled recorder key through
  a one-time, user-approved local import, stored in the phone's secure
  storage. Discover the recorder through the phone's BLE APIs and release
  the link after each operation. Verify desktop → phone → desktop with no
  reset by listing and downloading the same fixture; compare audio bytes.
  One credential across both clients is distinct from simultaneous BLE links
  or sharing the downloaded library. No mobile behavior has been verified.

## 6. Source map (Python → Go)

| Python | Go package | Piece covered |
|---|---|---|
| `protocol.py` | `internal/protocol` | constants, UUIDs, framing prefixes, WiFi codes, END_MARKER |
| `commands.py` (`PocketCommander`, `Recording`, storage helpers) | `internal/ble` + `internal/store` | framing/split, message log, auth, info, listing, delete, BLE download, dedup |
| `wifi.py` (`WifiSession`, `receive_file`) | `internal/wifi` | AP sequencing, TCP receive, AP cycling, firmware limits |
| `hostwifi.py` | `internal/hostwifi` | nmcli join discipline |
| `watch.py` | `cmd/pocket` (watch/sync) | backoff loop |
| `cli.py` (`pair`, `wifi_transfer`, `status`, `list`, `delete`) | `cmd/pocket` | orchestration & error policy |
| `scanner.py`, `explorer.py`, `sniffer.py`, `probe.py` | `internal/transport` + diagnostics commands | discovery, GATT dump, raw sniffing |
| `PROTOCOL.md` | `docs/` (copy + amend with 26.11 findings) | the protocol reference itself |
