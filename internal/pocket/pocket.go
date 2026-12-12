// Package pocket holds the Pocket recorder protocol semantics on top of the
// shared BlueZ session (internal/bluez): framing, session-key loading, the
// one-command-at-a-time exchange windows, and the listing completeness rules.
package pocket

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/godbus/dbus/v5"

	"github.com/huckstes/pocket-go/internal/bluez"
)

const (
	AppPrefix = "APP&"
	RspPrefix = "MCU&"

	// ReplyWindow is the fixed deadline for one command exchange. Advertising
	// and the BlueZ duplicate-reply quirk (PLAN.md §5) make every reply
	// potentially late or doubled; windows bound each exchange, end markers
	// complete them early.
	ReplyWindow = 5 * time.Second

	// quietTail absorbs the BlueZ duplicate copies of a completed exchange
	// before the next command is written (one command at a time).
	quietTail = 500 * time.Millisecond

	// listAttempts bounds retries of an incomplete/rejected listing, with
	// exchangePause between attempts so a late answer to the previous attempt
	// cannot mix in (mirrors pocket-libre's list_files_complete).
	listAttempts  = 2
	exchangePause = 1500 * time.Millisecond
)

// deviceConfig is the subset of pocket-libre's config.toml this client reads.
type deviceConfig struct {
	Device struct {
		SessionKey string `toml:"session_key"`
		Address    any    `toml:"address"`
	} `toml:"device"`
}

// readDeviceConfig reads and decodes pocket-libre's config file, returning it
// with the path it read. TOML parse errors are deliberately not surfaced
// (parser output can quote file contents, which would leak the session key).
func readDeviceConfig() (deviceConfig, string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return deviceConfig{}, "", fmt.Errorf("locate home directory: %w", err)
	}
	path := filepath.Join(home, ".pocket-libre", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		return deviceConfig{}, "", fmt.Errorf("read %s: %w (run pocket-libre pair first)", path, err)
	}
	var cfg deviceConfig
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return deviceConfig{}, "", fmt.Errorf("parse %s: invalid TOML (parser output withheld to protect the session key)", path)
	}
	return cfg, path, nil
}

// LoadSessionKey reads the session key from pocket-libre's config at runtime.
// The key is used in memory only: never printed, logged, or written out.
func LoadSessionKey() (string, error) {
	cfg, path, err := readDeviceConfig()
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(cfg.Device.SessionKey)
	if key == "" {
		return "", fmt.Errorf("no device.session_key in %s — run pocket-libre pair first", path)
	}
	return key, nil
}

// splitMessages strips NUL padding and splits coalesced notifications on MCU&
// boundaries, mirroring pocket-libre's commands.py split_messages.
func splitMessages(text string) []string {
	text = strings.ReplaceAll(text, "\x00", "")
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if !strings.Contains(text, RspPrefix) {
		return []string{text}
	}
	var frames []string
	rest := text
	for {
		i := strings.Index(rest, RspPrefix)
		if i < 0 {
			if s := strings.TrimSpace(rest); s != "" {
				frames = append(frames, s)
			}
			break
		}
		if i > 0 {
			// Text before this MCU& is its own segment (as re.split keeps it).
			if s := strings.TrimSpace(rest[:i]); s != "" {
				frames = append(frames, s)
			}
		}
		end := i + len(RspPrefix)
		if j := strings.Index(rest[end:], RspPrefix); j >= 0 {
			end += j
		} else {
			end = len(rest)
		}
		frames = append(frames, strings.TrimSpace(rest[i:end]))
		rest = rest[end:]
	}
	return frames
}

// collect drains recorder notifications, keeping frames that satisfy pred,
// until the deadline or caller cancellation. When done is non-nil and reports
// true, collect stops after quietTail of channel silence: the protocol's end
// marker/count is the completion condition; the quiet tail only absorbs
// duplicate copies.
func collect(ctx context.Context, sigCh <-chan *dbus.Signal, deadline time.Time, pred func(string) bool, done func() bool) []string {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	var quiet *time.Timer
	var quietC <-chan time.Time
	var out []string
	for {
		select {
		case sig, ok := <-sigCh:
			if !ok {
				return out // channel closed (connection closed)
			}
			text := bluez.NotificationText(sig)
			if text == "" {
				continue
			}
			for _, f := range splitMessages(text) {
				if pred(f) {
					out = append(out, f)
				}
			}
			if done != nil && done() {
				if quiet == nil {
					quiet = time.NewTimer(quietTail)
					quietC = quiet.C
				} else {
					quiet.Reset(quietTail)
				}
			}
		case <-timer.C:
			return out
		case <-quietC:
			return out
		case <-ctx.Done():
			return out
		}
	}
}

// authenticate sends APP&SK&<key> and waits for the device's answer. The
// underlying write error is deliberately suppressed (it travels with the
// key); only the device's answer decides.
func authenticate(ctx context.Context, s *bluez.Session, key string) error {
	if err := s.Write(AppPrefix + "SK&" + key); err != nil {
		return errors.New("auth write failed (underlying D-Bus error suppressed)")
	}
	frames := collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), isAuthFrame, nil)
	if len(frames) == 0 {
		return fmt.Errorf("no auth reply within %s — the device may have dropped the link (drop-after-first-key) or is not accepting this key", ReplyWindow)
	}
	if isAuthERR(frames[0]) {
		return errors.New("device refused the session key (MCU&SK&ERR): it already holds a different key; a hardware reset is required before re-pairing")
	}
	return nil
}

func isAuthFrame(f string) bool {
	return f == RspPrefix+"SK&OK" || f == RspPrefix+"SK&ERR"
}

func isAuthERR(f string) bool { return f == RspPrefix+"SK&ERR" }

func isBATFrame(f string) bool {
	return f == RspPrefix+"BAT" || strings.HasPrefix(f, RspPrefix+"BAT&")
}

// oneBattery parses one well-formed MCU&BAT&<n> frame, reporting the battery
// percentage (0–100).
func oneBattery(f string) (int, bool) {
	v, ok := strings.CutPrefix(f, RspPrefix+"BAT&")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 || n > 100 {
		return 0, false
	}
	return n, true
}

// validatedBattery returns the battery percentage from the first well-formed
// MCU&BAT&<n> reply (0–100), or false if none is.
func validatedBattery(frames []string) (int, bool) {
	for _, f := range frames {
		if n, ok := oneBattery(f); ok {
			return n, true
		}
	}
	return 0, false
}

// Battery authenticates with the saved session key and reads the battery
// percentage, returning it with the number of BAT frames received within
// ReplyWindow. Backs cmd/bleprobe.
func Battery(ctx context.Context, mac string) (pct, replies int, err error) {
	key, err := LoadSessionKey()
	if err != nil {
		return 0, 0, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return 0, 0, err
	}
	defer s.Close()
	if err := authenticate(ctx, s, key); err != nil {
		return 0, 0, err
	}
	if err := s.Write(AppPrefix + "BAT"); err != nil {
		return 0, 0, fmt.Errorf("battery write failed: %w", err)
	}
	frames := collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), isBATFrame, nil)
	pct, ok := validatedBattery(frames)
	if !ok {
		return 0, 0, fmt.Errorf("no valid MCU&BAT reply within %s", ReplyWindow)
	}
	return pct, len(frames), nil
}

// List connects, authenticates, and returns every recording date with its
// complete file listing. A date whose listing is missing, conflicting, or
// short of its announced end count is an error — never an empty result.
func List(ctx context.Context, mac string) ([]DateFiles, error) {
	key, err := LoadSessionKey()
	if err != nil {
		return nil, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	if err := authenticate(ctx, s, key); err != nil {
		return nil, err
	}
	return listDevice(ctx, s)
}

// listDevice performs the complete-listing exchange on an already-authenticated
// session: every announced date, each with its complete file listing. The
// completeness rules live in the parsers (listing.go); a short or conflicting
// answer is an error, never a partial result.
func listDevice(ctx context.Context, s *bluez.Session) ([]DateFiles, error) {
	dates, err := exchangeDirs(ctx, s)
	if err != nil {
		return nil, err
	}
	out := make([]DateFiles, 0, len(dates))
	for _, d := range dates {
		files, err := exchangeFiles(ctx, s, d)
		if err != nil {
			return nil, err
		}
		out = append(out, DateFiles{Date: d, Files: files})
	}
	return out, nil
}

// exchangeDirs sends APP&LIST_DIRS and keeps the first complete answer.
func exchangeDirs(ctx context.Context, s *bluez.Session) ([]string, error) {
	var lastErr error
	for attempt := 1; attempt <= listAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt > 1 {
			time.Sleep(exchangePause) // let a late answer to the previous attempt drain
		}
		p := newDirParser()
		if err := s.Write(AppPrefix + "LIST_DIRS"); err != nil {
			return nil, fmt.Errorf("write LIST_DIRS: %w", err)
		}
		collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), p.keep, p.done)
		dates, err := p.result()
		if err == nil {
			return dates, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("LIST_DIRS incomplete after %d attempts: %w", listAttempts, lastErr)
}

// exchangeFiles sends APP&LIST&<date> and keeps the first complete answer.
func exchangeFiles(ctx context.Context, s *bluez.Session, date string) ([]Recording, error) {
	var lastErr error
	for attempt := 1; attempt <= listAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt > 1 {
			time.Sleep(exchangePause) // let a late answer to the previous attempt drain
		}
		p := newFileListParser()
		if err := s.Write(AppPrefix + "LIST&" + date); err != nil {
			return nil, fmt.Errorf("write LIST: %w", err)
		}
		collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), p.keep, p.done)
		files, err := p.result()
		if err == nil {
			return files, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("LIST&%s incomplete after %d attempts: %w", date, listAttempts, lastErr)
}
