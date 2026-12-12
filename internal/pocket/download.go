package pocket

// BLE download slice (PLAN.md §1.4, M2): one U& exchange per invocation.
// Frames are classified by characteristic path (never by payload content),
// audio is assembled by internal/transfer, and the result is committed
// atomically. A download writes exactly two protocol commands to the device:
// session auth and the U&<date>&<name> request — no delete, no other
// commands, no device state changes beyond that.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
	"github.com/huckstes/pocket-go/internal/transfer"
)

const (
	uPrefix  = RspPrefix + "U&"
	offFrame = RspPrefix + "OFF"

	// audioRateBPS is the recorder's audio rate: 32 kbps CBR mono MP3 is
	// 4000 bytes/s (PLAN.md §1.1). The stream budget scales with it.
	audioRateBPS = 4000

	// streamSlack is the fixed part of the stream budget (connect/setup
	// jitter, slow starts); the real-time part is 2× size/audioRateBPS.
	streamSlack = 30 * time.Second
)

// Download fetches one recording over BLE and publishes it atomically at
// output. The device receives exactly two writes: session auth and the
// U&<date>&<name> transfer request. The file commits only after the
// device's explicit MCU&OFF end marker and an exact retained-byte count;
// every failure path (including ctx cancellation) removes the .part file,
// so partial data never lands under the final name and an existing output
// is never replaced. Only the confirmed transfer window is counted: audio
// arriving before the MCU&U&<size> announcement (e.g. live-recording audio
// a busy device streams on A1) is discarded, not counted.
func Download(ctx context.Context, mac, date, name, output string) (transfer.Counts, error) {
	if !isSafeID(date) {
		return transfer.Counts{}, fmt.Errorf("unsafe recording date %q", date)
	}
	if !isSafeID(name) {
		return transfer.Counts{}, fmt.Errorf("unsafe recording name %q", name)
	}
	// Fail before touching the device: a verified download never replaces an
	// existing file (saveDownload enforces this again at commit time).
	if _, err := os.Lstat(output); err == nil {
		return transfer.Counts{}, fmt.Errorf("output %s already exists; refusing to clobber", output)
	}
	key, err := LoadSessionKey()
	if err != nil {
		return transfer.Counts{}, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return transfer.Counts{}, err
	}
	defer s.Close()
	if err := authenticate(ctx, s, key); err != nil {
		return transfer.Counts{}, err
	}
	if err := steGuard(ctx, s); err != nil {
		return transfer.Counts{}, err
	}
	// Audio must be subscribed before U&: without a subscriber the device
	// ends any transfer at once (PLAN.md §1.4).
	mtu, err := s.SubscribeAudio(ctx)
	if err != nil {
		return transfer.Counts{}, err
	}
	if mtu < 4 {
		return transfer.Counts{}, fmt.Errorf("audio MTU %d leaves no notification payload", mtu)
	}
	var counts transfer.Counts
	err = saveDownload(output, func(w io.Writer) error {
		c, err := exchangeDownload(ctx, s, date, name, int(mtu)-3, w)
		counts = c
		return err
	})
	if err != nil {
		return transfer.Counts{}, err
	}
	return counts, nil
}

// steGuard checks the device state before the audio subscription is opened:
// MCU&STE&0 means idle (PLAN.md §1.3). A recording device streams live audio
// on A1 outside any transfer window, so a confirmed non-zero state fails the
// download early. A missing answer within ReplyWindow is tolerated — firmware
// without STE must not block downloads, and stale audio before the
// announcement is discarded regardless.
func steGuard(ctx context.Context, s *bluez.Session) error {
	var state string
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			if v, ok := strings.CutPrefix(f, RspPrefix+"STE&"); ok && v != "" && allDigits(v) {
				if state == "" {
					state = v
				} else if state != v {
					state = "?" // conflicting states: treat as busy
				}
			}
			return false // STE frames feed the guard, not an output list
		},
		func() bool { return state != "" })
	if state == "" {
		return nil
	}
	if state != "0" {
		return fmt.Errorf("device is busy (MCU&STE&%s); stop the recording before downloading", state)
	}
	return nil
}

// exchangeDownload runs one U& exchange: request the recording, assemble the
// audio stream into w, and require the explicit MCU&OFF end marker plus an
// exact retained-byte count. Command frames are classified as text on the
// command characteristic; audio is raw bytes classified by characteristic
// path. Only the window from the MCU&U&<size> announcement to MCU&OFF is
// counted.
func exchangeDownload(ctx context.Context, s *bluez.Session, date, name string, maxPayload int, w io.Writer) (transfer.Counts, error) {
	var ex uExchange
	var ble *transfer.BLE
	// ReplyWindow bounds the size announcement; once the size is known the
	// timer is re-armed with the size-scaled stream budget.
	timer := time.NewTimer(ReplyWindow)
	defer timer.Stop()
	if err := s.Write(AppPrefix + "U&" + date + "&" + name); err != nil {
		return transfer.Counts{}, fmt.Errorf("write of the U& transfer command failed: %w", err)
	}
	for {
		select {
		case sig, ok := <-s.Signals():
			if !ok {
				return transfer.Counts{}, errors.New("the BlueZ connection closed the notification channel mid-download")
			}
			if s.IsAudio(sig) {
				// Raw MP3: never text-decode or split audio. An empty
				// notification carries no bytes; everything before the
				// announcement is outside the confirmed transfer window
				// and is not counted.
				raw := bluez.NotificationBytes(sig)
				if len(raw) == 0 || ble == nil {
					continue
				}
				if err := ble.WritePacket(raw); err != nil {
					return transfer.Counts{}, err
				}
			} else {
				text := bluez.NotificationText(sig)
				for _, f := range splitMessages(text) {
					ex.frame(f)
				}
				if ex.reject != "" {
					return transfer.Counts{}, errors.New(ex.reject)
				}
				if ble == nil && ex.sizeSet {
					b, err := transfer.NewBLE(w, ex.size, maxPayload)
					if err != nil {
						return transfer.Counts{}, err
					}
					ble = b
					// Re-arm for the size-scaled stream budget (drain first:
					// the only portable Reset pattern).
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(streamBudget(ex.size))
				}
			}
			// Completion: explicit end marker + exact retained count. OFF is
			// the device's last word on a transfer, so a short count with
			// OFF seen is final, not waitable.
			if ex.off && ble != nil {
				if got := ble.Counts().Retained; got != ex.size {
					return transfer.Counts{}, fmt.Errorf("device ended the transfer (MCU&OFF) after %d of %d bytes", got, ex.size)
				}
				if err := ble.Finish(); err != nil {
					return transfer.Counts{}, err
				}
				return ble.Counts(), nil
			}
		case <-timer.C:
			if !ex.sizeSet {
				return transfer.Counts{}, fmt.Errorf("no MCU&U&<size> announcement within %s", ReplyWindow)
			}
			return transfer.Counts{}, fmt.Errorf("download incomplete: %d of %d bytes retained, no MCU&OFF within the stream budget", ble.Counts().Retained, ex.size)
		case <-ctx.Done():
			return transfer.Counts{}, ctx.Err()
		}
	}
}

// uExchange classifies the command-characteristic frames of one U& exchange:
// the MCU&U&<size> announcement and the MCU&OFF end marker. Audio is
// classified by characteristic path (Session.IsAudio), never by content.
// Malformed or conflicting controls reject the exchange — an incomplete
// download is an error, never a silently short file.
type uExchange struct {
	size    int64
	sizeSet bool
	off     bool
	reject  string
}

func (x *uExchange) frame(f string) {
	switch {
	case f == offFrame:
		x.off = true
	case strings.HasPrefix(f, uPrefix):
		v := f[len(uPrefix):]
		if !allDigits(v) {
			x.rejectf("malformed MCU&U& control %q", f)
			return
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			x.rejectf("malformed MCU&U& size %q", v)
			return
		}
		if x.sizeSet && n != x.size {
			x.rejectf("conflicting MCU&U& sizes %d then %d", x.size, n)
			return
		}
		x.size = n
		x.sizeSet = true
	}
	// Any other frame (BAT, STA, DIRS, duplicate SK&OK, …) is foreign to
	// this exchange and ignored.
}

func (x *uExchange) rejectf(format string, args ...any) {
	if x.reject == "" {
		x.reject = fmt.Sprintf(format, args...)
	}
}

// streamBudget bounds one audio stream: the recorder emits audio at its CBR
// rate, so give the transfer twice real time plus fixed slack.
func streamBudget(size int64) time.Duration {
	return time.Duration(float64(size)/audioRateBPS*float64(time.Second))*2 + streamSlack
}

// saveDownload atomically publishes a fully verified download to path. It
// streams receive's output into a same-directory .part file and commits by
// hard link — which fails rather than clobbering an existing destination —
// only after receive returns nil. Every failure path (including ctx
// cancellation surfaced through receive) removes the .part file, so partial
// data never lands under the final name. The Wi-Fi transfer reuses this
// commit path; its verification lives in its own receive step.
func saveDownload(path string, receive func(io.Writer) error) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("%s already exists; refusing to clobber", path)
	}
	part := path + ".part"
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = f.Close()
			_ = os.Remove(part)
		}
	}()
	if err := receive(f); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync %s: %w", part, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", part, err)
	}
	if err := os.Link(part, path); err != nil {
		return fmt.Errorf("commit %s: %w", path, err)
	}
	committed = true
	_ = os.Remove(part) // committed; a leftover .part is cosmetic
	return nil
}
