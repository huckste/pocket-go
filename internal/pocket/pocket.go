// Package pocket implements the Pocket recorder protocol.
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

	// ReplyWindow bounds one command exchange.
	ReplyWindow = 5 * time.Second

	// Allow the second ATT notification for a reply to arrive before the next command.
	quietTail = 500 * time.Millisecond

	listAttempts  = 2
	exchangePause = 1500 * time.Millisecond
)

type deviceConfig struct {
	Device struct {
		SessionKey string `toml:"session_key"`
		Address    any    `toml:"address"`
	} `toml:"device"`
}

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
		// Parse errors can quote the session key.
		return deviceConfig{}, "", fmt.Errorf("parse %s: invalid TOML (parser output withheld to protect the session key)", path)
	}
	return cfg, path, nil
}

// LoadSessionKey reads the saved Pocket Libre key.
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

func openAuthenticated(ctx context.Context, mac string) (*bluez.Session, error) {
	key, err := LoadSessionKey()
	if err != nil {
		return nil, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return nil, err
	}
	if err := authenticate(ctx, s, key); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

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

// After done reports completion, keep collecting briefly to catch duplicate replies.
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

func authenticate(ctx context.Context, s *bluez.Session, key string) error {
	if err := s.Write(AppPrefix + "SK&" + key); err != nil {
		return errors.New("auth write failed (underlying D-Bus error suppressed)")
	}
	timer := time.NewTimer(ReplyWindow)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("no auth reply within %s — the device may have dropped the link (drop-after-first-key) or is not accepting this key", ReplyWindow)
		case sig, ok := <-s.Signals():
			if !ok {
				return errors.New("BlueZ closed the notification channel during authentication")
			}
			for _, frame := range splitMessages(bluez.NotificationText(sig)) {
				// Later commands ignore duplicate SK replies.
				switch frame {
				case RspPrefix + "SK&OK":
					return ctx.Err()
				case RspPrefix + "SK&ERR":
					return errors.New("device refused the session key (MCU&SK&ERR): it already holds a different key; a hardware reset is required before re-pairing")
				}
			}
		}
	}
}

func isBATFrame(f string) bool {
	return f == RspPrefix+"BAT" || strings.HasPrefix(f, RspPrefix+"BAT&")
}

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

func validatedBattery(frames []string) (int, bool) {
	for _, f := range frames {
		if n, ok := oneBattery(f); ok {
			return n, true
		}
	}
	return 0, false
}

// Battery returns the percentage and the number of BAT replies.
func Battery(ctx context.Context, mac string) (pct, replies int, err error) {
	s, err := openAuthenticated(ctx, mac)
	if err != nil {
		return 0, 0, err
	}
	defer s.Close()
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

// List returns only a complete, count-checked recording inventory.
func List(ctx context.Context, mac string) ([]DateFiles, error) {
	s, err := openAuthenticated(ctx, mac)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return listDevice(ctx, s)
}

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

func exchangeFiles(ctx context.Context, s *bluez.Session, date string) ([]Recording, error) {
	var lastErr error
	for attempt := 1; attempt <= listAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if attempt > 1 {
			time.Sleep(exchangePause) // let a late answer to the previous attempt drain
		}
		p := newFileListParser(date)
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
