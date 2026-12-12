package pocket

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

	audioRateBPS = 4000 // 32 kbps MP3
	streamSlack  = 30 * time.Second
)

// Download fetches one recording over BLE, requiring MCU&OFF and the announced byte count.
func Download(ctx context.Context, mac, date, name, output string) (transfer.Counts, error) {
	if !isSafeID(date) {
		return transfer.Counts{}, fmt.Errorf("unsafe recording date %q", date)
	}
	if !isSafeID(name) {
		return transfer.Counts{}, fmt.Errorf("unsafe recording name %q", name)
	}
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
	state, err := queryState(ctx, s)
	if err != nil {
		return transfer.Counts{}, err
	}
	if state != 0 {
		return transfer.Counts{}, fmt.Errorf("the recorder is %s (MCU&STE&%d); stop the recording before downloading", StateName(state), state)
	}
	// Without an audio subscriber the recorder ends the transfer immediately.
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

func exchangeDownload(ctx context.Context, s *bluez.Session, date, name string, maxPayload int, w io.Writer) (transfer.Counts, error) {
	var ex uExchange
	var ble *transfer.BLE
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
				// Audio before the size announcement can belong to a live recording.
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
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					timer.Reset(streamBudget(ex.size))
				}
			}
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
}

func (x *uExchange) rejectf(format string, args ...any) {
	if x.reject == "" {
		x.reject = fmt.Sprintf(format, args...)
	}
}

func streamBudget(size int64) time.Duration {
	return time.Duration(float64(size)/audioRateBPS*float64(time.Second))*2 + streamSlack
}

// Linking publishes the verified file atomically without replacing an existing output.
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
