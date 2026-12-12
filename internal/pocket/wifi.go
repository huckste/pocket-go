//go:build linux

package pocket

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
	"github.com/huckstes/pocket-go/internal/hostwifi"
	"github.com/huckstes/pocket-go/internal/transfer"
)

const (
	wifiFWVersion = "V12"
	wifiTCPAddr   = "192.168.200.1:8475"

	wifiGateBudget   = 30 * time.Second
	wifiClientBudget = 20 * time.Second
	wifiDialBudget   = 15 * time.Second
	wifiDialTimeout  = 5 * time.Second
	wifiDialPause    = 250 * time.Millisecond
	wifiOffWindow    = 10 * time.Second
	wifiPollWindow   = time.Second
	wifiConfirmWait  = 3 * time.Second

	wifiStatusWaiting = 2
	wifiStatusClient  = 1
)

// DownloadWiFi fetches and verifies one recording per V12 access-point session.
func DownloadWiFi(ctx context.Context, mac, date, name, output, iface string) (int64, error) {
	if !isSafeID(date) {
		return 0, fmt.Errorf("unsafe recording date %q", date)
	}
	if !isSafeID(name) {
		return 0, fmt.Errorf("unsafe recording name %q", name)
	}
	if _, err := os.Lstat(output); err == nil {
		return 0, fmt.Errorf("output %s already exists; refusing to clobber", output)
	}
	key, err := LoadSessionKey()
	if err != nil {
		return 0, err
	}
	s, err := bluez.Open(ctx, mac)
	if err != nil {
		return 0, err
	}
	defer s.Close()

	if err := authenticate(ctx, s, key); err != nil {
		return 0, err
	}
	state, err := queryState(ctx, s)
	if err != nil {
		return 0, err
	}
	if state != 0 {
		return 0, fmt.Errorf("the recorder is %s (MCU&STE&%d); stop the recording before downloading", StateName(state), state)
	}
	version, err := wifiReadFW(ctx, s)
	if err != nil {
		return 0, err
	}
	if version != wifiFWVersion {
		return 0, fmt.Errorf("Wi-Fi transfer needs WiFi firmware %s; the device reports MCU&WF&%s", wifiFWVersion, version)
	}
	// Even Wi-Fi downloads end immediately without an audio subscriber.
	if _, err := s.SubscribeAudio(ctx); err != nil {
		return 0, err
	}
	// Lower only an AP this operation attempted to raise, before closing BLE.
	var tcp net.Conn
	var hw *hostwifi.Connection
	defer func() {
		if tcp != nil {
			_ = tcp.Close()
		}
		_ = s.Write(AppPrefix + "WIFIC")
		if hw != nil {
			_ = hw.Close()
		}
	}()
	ssid, password, err := wifiRaiseAP(ctx, s)
	if err != nil {
		return 0, err
	}
	hw, err = hostwifi.Join(ctx, iface, ssid, password)
	if err != nil {
		return 0, err
	}
	if err := wifiWaitStatus(ctx, s, wifiStatusClient, wifiClientBudget); err != nil {
		return 0, err
	}
	localIP, err := hw.LocalIPv4()
	if err != nil {
		return 0, err
	}
	// The recorder hangs if switched to Wi-Fi without an open TCP socket.
	tcp, err = wifiDial(ctx, localIP)
	if err != nil {
		return 0, err
	}
	var size int64
	err = saveDownload(output, func(w io.Writer) error {
		n, off, err := wifiRequestTransfer(ctx, s, date, name)
		if err != nil {
			return err
		}
		size = n
		// Set the deadline before registering cancellation so it can't overwrite it.
		if err := tcp.SetReadDeadline(time.Now().Add(streamBudget(size))); err != nil {
			return err
		}
		stop := context.AfterFunc(ctx, func() { _ = tcp.SetReadDeadline(time.Now()) })
		defer stop()
		if err := transfer.ReadV12(w, tcp, size); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		if !off && !wifiWaitOff(ctx, s) {
			if err := ctx.Err(); err != nil {
				return err
			}
			return fmt.Errorf("no MCU&OFF within %s of the last audio byte", wifiOffWindow)
		}
		return ctx.Err()
	})
	if err != nil {
		return 0, err
	}
	return size, nil
}

func wifiReadFW(ctx context.Context, s *bluez.Session) (string, error) {
	if err := s.Write(AppPrefix + "WF"); err != nil {
		return "", fmt.Errorf("write APP&WF: %w", err)
	}
	var (
		version  string
		seen     bool
		conflict bool
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			v, ok := strings.CutPrefix(f, RspPrefix+"WF&")
			if !ok || v == "" {
				return false
			}
			if !seen {
				version, seen = v, true
			} else if v != version {
				conflict = true
			}
			return false
		},
		func() bool { return seen })
	if !seen {
		return "", fmt.Errorf("no MCU&WF&<version> reply within %s", ReplyWindow)
	}
	if conflict {
		return "", errors.New("conflicting MCU&WF versions within one reply window")
	}
	return version, nil
}

func wifiRaiseAP(ctx context.Context, s *bluez.Session) (string, string, error) {
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		ssid, password, err := wifiRaiseOnce(ctx, s)
		if err == nil {
			return ssid, password, nil
		}
		if ctx.Err() != nil {
			return "", "", ctx.Err()
		}
		lastErr = err
		if attempt == 1 {
			if err := s.Write(AppPrefix + "WIFIC"); err != nil {
				return "", "", errors.Join(lastErr, fmt.Errorf("write APP&WIFIC: %w", err))
			}
			if err := wifiWaitFrame(ctx, s, RspPrefix+"WIFIC", wifiConfirmWait); err != nil {
				return "", "", errors.Join(lastErr, err)
			}
		}
	}
	return "", "", lastErr
}

func wifiRaiseOnce(ctx context.Context, s *bluez.Session) (string, string, error) {
	if err := s.Write(AppPrefix + "WIFIO"); err != nil {
		return "", "", fmt.Errorf("write APP&WIFIO: %w", err)
	}
	if err := wifiWaitFrame(ctx, s, RspPrefix+"WIFIO", ReplyWindow); err != nil {
		return "", "", err
	}
	if err := s.Write(AppPrefix + "WIFI"); err != nil {
		return "", "", fmt.Errorf("write APP&WIFI: %w", err)
	}
	var (
		ssid, password string
		have           bool
		conflict       bool
	)
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			gotSSID, gotPass, ok := wifiParseCreds(f)
			if !ok {
				return false
			}
			switch {
			case !have:
				ssid, password, have = gotSSID, gotPass, true
			case gotSSID != ssid || gotPass != password:
				conflict = true
			}
			return false
		},
		func() bool { return have || conflict })
	if conflict {
		return "", "", errors.New("conflicting MCU&WIFI credentials within one reply window")
	}
	if !have {
		return "", "", fmt.Errorf("no well-formed MCU&WIFI&<ssid>&<password> reply within %s", ReplyWindow)
	}
	// A WIFIO acknowledgment precedes the readiness of the hidden AP.
	if err := wifiWaitStatus(ctx, s, wifiStatusWaiting, wifiGateBudget); err != nil {
		return "", "", err
	}
	return ssid, password, nil
}

func wifiParseCreds(frame string) (string, string, bool) {
	v, ok := strings.CutPrefix(frame, RspPrefix+"WIFI&")
	if !ok {
		return "", "", false
	}
	ssid, password, ok := strings.Cut(v, "&")
	return ssid, password, ok && ssid != "" && password != ""
}

func wifiWaitStatus(ctx context.Context, s *bluez.Session, want int, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	last := -1
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if time.Now().After(deadline) {
			if last < 0 {
				return fmt.Errorf("no WIFIS status reply within %s", budget)
			}
			return fmt.Errorf("WIFIS never reached status %d within %s (last status %d)", want, budget, last)
		}
		if err := s.Write(AppPrefix + "WIFIS"); err != nil {
			return fmt.Errorf("write APP&WIFIS: %w", err)
		}
		var hit bool
		collect(ctx, s.Signals(), time.Now().Add(wifiPollWindow),
			func(f string) bool {
				n, ok := wifiWIFISStatus(f)
				if !ok {
					return false
				}
				last = n
				if n == want {
					hit = true
				}
				return false
			},
			func() bool { return hit })
		if hit {
			return nil
		}
	}
}

func wifiWIFISStatus(f string) (int, bool) {
	v, ok := strings.CutPrefix(f, RspPrefix+"WIFIS&")
	if !ok {
		return 0, false
	}
	// V12 adds a field before the status.
	if i := strings.LastIndexByte(v, '&'); i >= 0 {
		v = v[i+1:]
	}
	if !allDigits(v) {
		return 0, false
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, false
	}
	return n, true
}

func wifiWaitFrame(ctx context.Context, s *bluez.Session, want string, window time.Duration) error {
	var hit bool
	collect(ctx, s.Signals(), time.Now().Add(window),
		func(f string) bool {
			if f == want {
				hit = true
			}
			return false
		},
		func() bool { return hit })
	if !hit {
		return fmt.Errorf("no %s within %s", want, window)
	}
	return nil
}

func wifiWaitOff(ctx context.Context, s *bluez.Session) bool {
	timer := time.NewTimer(wifiOffWindow)
	defer timer.Stop()
	for {
		select {
		case sig, ok := <-s.Signals():
			if !ok {
				return false
			}
			if s.IsAudio(sig) {
				continue
			}
			for _, f := range splitMessages(bluez.NotificationText(sig)) {
				if f == offFrame {
					return true
				}
			}
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

func wifiRequestTransfer(ctx context.Context, s *bluez.Session, date, name string) (int64, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	var ex uExchange
	var ack bool
	pred := func(f string) bool {
		if f == RspPrefix+"U&WIFI" {
			ack = true
			return false
		}
		ex.frame(f)
		return false
	}
	if err := s.Write(AppPrefix + "U&" + date + "&" + name); err != nil {
		return 0, false, fmt.Errorf("write of the U& transfer command failed: %w", err)
	}
	// Waiting for duplicate replies to settle can let a short BLE transfer
	// finish before it is switched to TCP.
	if err := wifiWaitSize(ctx, s, &ex); err != nil {
		return 0, false, err
	}
	if ex.reject != "" {
		return 0, false, errors.New(ex.reject)
	}
	if ex.off {
		return 0, false, errors.New("MCU&OFF arrived before the Wi-Fi switch")
	}
	if ex.size <= 0 {
		return 0, false, fmt.Errorf("the device announced a non-positive transfer size %d", ex.size)
	}
	if err := s.Write(AppPrefix + "U&WIFI"); err != nil {
		return 0, false, fmt.Errorf("write of APP&U&WIFI failed: %w", err)
	}
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow), pred, func() bool { return ack || ex.reject != "" })
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if ex.reject != "" {
		return 0, false, errors.New(ex.reject)
	}
	if !ack {
		return 0, false, fmt.Errorf("no MCU&U&WIFI ack within %s", ReplyWindow)
	}
	return ex.size, ex.off, nil
}

func wifiWaitSize(ctx context.Context, s *bluez.Session, ex *uExchange) error {
	timer := time.NewTimer(ReplyWindow)
	defer timer.Stop()
	for !ex.sizeSet && !ex.off && ex.reject == "" {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return fmt.Errorf("no MCU&U&<size> announcement within %s", ReplyWindow)
		case sig, ok := <-s.Signals():
			if !ok {
				return errors.New("BlueZ closed the notification channel before the Wi-Fi switch")
			}
			if !s.IsAudio(sig) {
				for _, f := range splitMessages(bluez.NotificationText(sig)) {
					ex.frame(f)
				}
			}
		}
	}
	return ctx.Err()
}

func wifiDial(ctx context.Context, localIP net.IP) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, wifiDialBudget)
	defer cancel()
	dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: localIP}, Timeout: wifiDialTimeout}
	retry := time.NewTicker(wifiDialPause)
	defer retry.Stop()
	for {
		conn, err := dialer.DialContext(ctx, "tcp", wifiTCPAddr)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("dial %s from %s: %w", wifiTCPAddr, localIP, errors.Join(ctx.Err(), err))
		case <-retry.C:
		}
	}
}
