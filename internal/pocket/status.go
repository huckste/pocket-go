package pocket

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/huckstes/pocket-go/internal/bluez"
)

// DeviceSnapshot is one read-only view of the recorder. Battery and State are
// -1 when the device's answer was missing, malformed, or conflicting; Dates
// is complete or Inspect returned an error.
type DeviceSnapshot struct {
	Battery int
	State   int
	Dates   []DateFiles
}

// ConfiguredAddress returns the normalized recorder MAC from Pocket Libre.
func ConfiguredAddress() (string, error) {
	cfg, path, err := readDeviceConfig()
	if err != nil {
		return "", err
	}
	address, ok := cfg.Device.Address.(string)
	if cfg.Device.Address == nil || ok && strings.TrimSpace(address) == "" {
		return "", fmt.Errorf("no device.address in %s — run pocket-libre pair first", path)
	}
	mac, err := bluez.NormalizeMAC(address)
	if err != nil {
		// NormalizeMAC echoes the offending value; the value stays out.
		return "", fmt.Errorf("invalid device.address in %s: want the form F4:4C:26:09:7B:03", path)
	}
	return mac, nil
}

// Inspect reads recorder status and a complete listing in one BLE session.
func Inspect(ctx context.Context, mac string) (DeviceSnapshot, error) {
	s, err := openAuthenticated(ctx, mac)
	if err != nil {
		return DeviceSnapshot{}, err
	}
	defer s.Close()

	snap := DeviceSnapshot{Battery: -1, State: -1}
	snap.Battery = readBattery(ctx, s)
	if err := ctx.Err(); err != nil {
		return DeviceSnapshot{}, err
	}
	snap.State = readState(ctx, s)
	dates, err := listDevice(ctx, s)
	if err != nil {
		return DeviceSnapshot{}, err
	}
	snap.Dates = dates
	if err := ctx.Err(); err != nil {
		return DeviceSnapshot{}, err
	}
	return snap, nil
}

func readBattery(ctx context.Context, s *bluez.Session) int {
	if err := s.Write(AppPrefix + "BAT"); err != nil {
		return -1
	}
	pct := -1
	conflict := false
	collect(ctx, s.Signals(), time.Now().Add(ReplyWindow),
		func(f string) bool {
			if n, ok := oneBattery(f); ok {
				conflict = conflict || (pct >= 0 && pct != n)
				pct = n
			}
			return false
		},
		func() bool { return pct >= 0 })
	if conflict {
		return -1
	}
	return pct
}

func readState(ctx context.Context, s *bluez.Session) int {
	state, err := queryState(ctx, s)
	if err != nil {
		return -1
	}
	return state
}
