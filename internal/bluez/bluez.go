// Package bluez opens and manages Pocket GATT sessions on Linux.
package bluez

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	// A3 carries commands and replies; A1 carries raw audio.
	VendorServiceUUID = "001120a0-2233-4455-6677-889912345678"
	CmdCharUUID       = "001120a3-2233-4455-6677-889912345678"
	AudioCharUUID     = "001120a1-2233-4455-6677-889912345678"

	bluezDest = "org.bluez"

	callTimeout     = 5 * time.Second
	connectTimeout  = 20 * time.Second
	openAttempts    = 2
	retryPause      = 1500 * time.Millisecond
	discoveryWindow = 12 * time.Second
	resolvedTimeout = 15 * time.Second
	pollInterval    = 300 * time.Millisecond
	signalQueueSize = 256
)

// ObjectMap is the GetManagedObjects reply, indexed by path and interface.
type ObjectMap map[dbus.ObjectPath]map[string]map[string]dbus.Variant

// Session owns one recorder link and its notification subscriptions.
type Session struct {
	ctx       context.Context
	conn      *dbus.Conn
	sigCh     chan *dbus.Signal
	matchOpts [][]dbus.MatchOption // one rule per subscribed characteristic
	char      dbus.ObjectPath
	audio     dbus.ObjectPath
	audioMTU  uint16
	device    dbus.ObjectPath
	adapter   dbus.ObjectPath
	closed    bool
}

// Open connects, resolves GATT services, and subscribes to recorder replies.
func Open(ctx context.Context, mac string) (*Session, error) {
	mac, err := NormalizeMAC(mac)
	if err != nil {
		return nil, err
	}
	// The default handler can reorder signals under backpressure. Downloads
	// depend on receiving command and audio notifications in bus order.
	conn, err := dbus.ConnectSystemBus(dbus.WithSignalHandler(dbus.NewSequentialSignalHandler()))
	if err != nil {
		return nil, fmt.Errorf("connect to the system D-Bus: %w", err)
	}
	var lastErr error
	for attempt := 1; attempt <= openAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			conn.Close()
			return nil, err
		}
		s, err := openOnce(ctx, conn, mac)
		if err == nil {
			return s, nil
		}
		lastErr = err
		if attempt < openAttempts {
			time.Sleep(retryPause)
		}
	}
	conn.Close()
	return nil, lastErr
}

func openOnce(ctx context.Context, conn *dbus.Conn, mac string) (*Session, error) {
	s := &Session{ctx: ctx, conn: conn}
	fail := func(err error) (*Session, error) {
		s.teardown()
		return nil, err
	}

	adapter, err := s.findInterface("org.bluez.Adapter1")
	if err != nil {
		return fail(fmt.Errorf("no org.bluez.Adapter1 (is bluetoothd running?): %w", err))
	}
	s.adapter = adapter
	device, err := s.ensureDiscovered(mac)
	if err != nil {
		return fail(err)
	}
	s.device = device

	s.preferLEBearer()

	if err := s.connect(); err != nil {
		return fail(err)
	}
	if err := s.waitServicesResolved(); err != nil {
		return fail(err)
	}
	char, err := s.findVendorChar(CmdCharUUID)
	if err != nil {
		return fail(err)
	}
	s.char = char
	if err := s.subscribe(); err != nil {
		return fail(err)
	}
	return s, nil
}

// Signals returns ordered notifications for all subscribed characteristics.
func (s *Session) Signals() <-chan *dbus.Signal { return s.sigCh }

// NotificationText returns the raw notification value as text.
func NotificationText(sig *dbus.Signal) string {
	return string(NotificationBytes(sig))
}

// NotificationBytes extracts the raw value from a characteristic signal.
func NotificationBytes(sig *dbus.Signal) []byte {
	if len(sig.Body) < 2 {
		return nil
	}
	changed, ok := sig.Body[1].(map[string]dbus.Variant)
	if !ok {
		return nil
	}
	v, ok := changed["Value"]
	if !ok {
		return nil
	}
	raw, ok := v.Value().([]byte)
	if !ok {
		return nil
	}
	return raw
}

// Write sends a GATT write without response; callers serialize exchanges.
func (s *Session) Write(payload string) error {
	ctx, cancel := bounded()
	defer cancel()
	return s.conn.Object(bluezDest, s.char).
		CallWithContext(ctx, "org.bluez.GattCharacteristic1.WriteValue", 0,
			[]byte(payload), map[string]dbus.Variant{"type": dbus.MakeVariant("command")}).Err
}

// Close releases the session even after caller cancellation.
func (s *Session) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.teardown()
	s.conn.Close()
}

func (s *Session) teardown() {
	if s.audio != "" {
		bestEffort(s.conn, s.audio, "org.bluez.GattCharacteristic1.StopNotify")
	}
	if s.char != "" {
		bestEffort(s.conn, s.char, "org.bluez.GattCharacteristic1.StopNotify")
	}
	s.removeMatch()
	if s.sigCh != nil {
		s.conn.RemoveSignal(s.sigCh)
	}
	if s.device != "" {
		// Disconnect also cancels a pending server-side Connect.
		bestEffort(s.conn, s.device, "org.bluez.Device1.Disconnect")
	}
}

// NormalizeMAC validates and upper-cases a MAC in F4:4C:26:09:7B:03 form.
func NormalizeMAC(s string) (string, error) {
	s = strings.ToUpper(strings.TrimSpace(s))
	parts := strings.Split(s, ":")
	if len(parts) != 6 {
		return "", fmt.Errorf("invalid MAC address %q: want the form F4:4C:26:09:7B:03", s)
	}
	for _, p := range parts {
		if len(p) != 2 {
			return "", fmt.Errorf("invalid MAC address %q: want the form F4:4C:26:09:7B:03", s)
		}
		for _, c := range p {
			if !strings.ContainsRune("0123456789ABCDEF", c) {
				return "", fmt.Errorf("invalid MAC address %q: want the form F4:4C:26:09:7B:03", s)
			}
		}
	}
	return s, nil
}

func (s *Session) getManagedObjects() (ObjectMap, error) {
	objs := ObjectMap{}
	ctx, cancel := bounded()
	defer cancel()
	err := s.conn.Object(bluezDest, dbus.ObjectPath("/")).
		CallWithContext(ctx, "org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).
		Store(&objs)
	if err != nil {
		return nil, err
	}
	return objs, nil
}

func bounded() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), callTimeout)
}

func (s *Session) findInterface(iface string) (dbus.ObjectPath, error) {
	objs, err := s.getManagedObjects()
	if err != nil {
		return "", err
	}
	for path, interfaces := range objs {
		if _, ok := interfaces[iface]; ok {
			return path, nil
		}
	}
	return "", errors.New("not found")
}

func findDevice(objs ObjectMap, mac string) (dbus.ObjectPath, bool) {
	for path, interfaces := range objs {
		props, ok := interfaces["org.bluez.Device1"]
		if !ok {
			continue
		}
		if strings.EqualFold(variantString(props["Address"]), mac) {
			return path, true
		}
	}
	return "", false
}

func findByUUID(objs ObjectMap, iface, uuid, parentProperty string, parent dbus.ObjectPath) []dbus.ObjectPath {
	target := normalizeUUID(uuid)
	var out []dbus.ObjectPath
	for path, interfaces := range objs {
		props, ok := interfaces[iface]
		if !ok {
			continue
		}
		if props[parentProperty].Value() == parent && normalizeUUID(variantString(props["UUID"])) == target {
			out = append(out, path)
		}
	}
	return out
}

// Use UUIDs and parent links: firmware updates can move GATT handles.
func (s *Session) findVendorChar(uuid string) (dbus.ObjectPath, error) {
	objs, err := s.getManagedObjects()
	if err != nil {
		return "", fmt.Errorf("GetManagedObjects after connect: %w", err)
	}
	services := findByUUID(objs, "org.bluez.GattService1", VendorServiceUUID, "Device", s.device)
	if len(services) == 0 {
		return "", fmt.Errorf("vendor service %s not found under %s", VendorServiceUUID, s.device)
	}
	chars := findByUUID(objs, "org.bluez.GattCharacteristic1", uuid, "Service", services[0])
	if len(chars) == 0 {
		return "", fmt.Errorf("characteristic %s not found under %s", uuid, services[0])
	}
	return chars[0], nil
}

func (s *Session) ensureDiscovered(mac string) (dbus.ObjectPath, error) {
	objs, err := s.getManagedObjects()
	if err != nil {
		return "", fmt.Errorf("GetManagedObjects: %w", err)
	}
	if path, ok := findDevice(objs, mac); ok {
		return path, nil
	}
	// BlueZ can discover this device over Classic, but its recorder service uses LE.
	bestEffortFilter(s.conn, s.adapter, map[string]dbus.Variant{"Transport": dbus.MakeVariant("le")})
	bestEffort(s.conn, s.adapter, "org.bluez.Adapter1.StartDiscovery")
	deadline := time.Now().Add(discoveryWindow)
	for {
		fresh, err := s.getManagedObjects()
		if err == nil {
			if path, ok := findDevice(fresh, mac); ok {
				bestEffort(s.conn, s.adapter, "org.bluez.Adapter1.StopDiscovery")
				return path, nil
			}
		}
		if time.Now().After(deadline) {
			break
		}
		select {
		case <-time.After(pollInterval):
		case <-s.ctx.Done():
			bestEffort(s.conn, s.adapter, "org.bluez.Adapter1.StopDiscovery")
			return "", s.ctx.Err()
		}
	}
	bestEffort(s.conn, s.adapter, "org.bluez.Adapter1.StopDiscovery")
	return "", fmt.Errorf("%s was not discovered within %s; make sure the device is awake, nearby, and not held by the vendor app (advertising is intermittent — see PLAN.md)", mac, discoveryWindow)
}

func (s *Session) connect() error {
	ctx, cancel := context.WithTimeout(s.ctx, connectTimeout)
	err := s.conn.Object(bluezDest, s.device).
		CallWithContext(ctx, "org.bluez.Device1.Connect", 0).Err
	cancel()
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("Device1.Connect timed out after %s: BlueZ is probably trying the BR/EDR bearer for this BLE-only device — apply the Experimental=true + \"bearer <mac> le\" fix from PLAN.md §5 and retry", connectTimeout)
	}
	return fmt.Errorf("Device1.Connect failed (%v): is the device awake and not already connected elsewhere?", err)
}

// BlueZ can report Connected before GATT service discovery finishes.
func (s *Session) waitServicesResolved() error {
	deadline := time.Now().Add(resolvedTimeout)
	for {
		ctx, cancel := bounded()
		var resolved dbus.Variant
		err := s.conn.Object(bluezDest, s.device).
			CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
				"org.bluez.Device1", "ServicesResolved").Store(&resolved)
		cancel()
		if err == nil {
			if b, ok := resolved.Value().(bool); ok && b {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("ServicesResolved did not become true within %s", resolvedTimeout)
		}
		select {
		case <-time.After(pollInterval):
		case <-s.ctx.Done():
			return s.ctx.Err()
		}
	}
}

func (s *Session) subscribe() error {
	s.sigCh = make(chan *dbus.Signal, signalQueueSize)
	s.conn.Signal(s.sigCh)
	matchOpts := []dbus.MatchOption{
		dbus.WithMatchSender(bluezDest),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchObjectPath(s.char),
	}
	addCtx, addCancel := bounded()
	err := s.conn.AddMatchSignalContext(addCtx, matchOpts...)
	addCancel()
	if err != nil {
		s.conn.RemoveSignal(s.sigCh)
		s.sigCh = nil
		return fmt.Errorf("AddMatch: %w", err)
	}
	s.matchOpts = append(s.matchOpts, matchOpts)
	if err := s.startNotify(); err != nil {
		s.removeMatch()
		return fmt.Errorf("StartNotify: %w", err)
	}
	return nil
}

// SubscribeAudio enables audio notifications and returns the negotiated ATT MTU.
func (s *Session) SubscribeAudio(ctx context.Context) (uint16, error) {
	if s == nil || s.closed {
		return 0, errors.New("bluez: session closed")
	}
	if s.audio != "" {
		return s.audioMTU, nil // one subscription per session
	}
	path, err := s.findVendorChar(AudioCharUUID)
	if err != nil {
		return 0, err
	}
	// Register first so Close tears down a partial subscription.
	s.audio = path
	matchOpts := []dbus.MatchOption{
		dbus.WithMatchSender(bluezDest),
		dbus.WithMatchInterface("org.freedesktop.DBus.Properties"),
		dbus.WithMatchMember("PropertiesChanged"),
		dbus.WithMatchObjectPath(path),
	}
	addCtx, addCancel := context.WithTimeout(ctx, callTimeout)
	err = s.conn.AddMatchSignalContext(addCtx, matchOpts...)
	addCancel()
	if err != nil {
		return 0, fmt.Errorf("AddMatch for the audio characteristic: %w", err)
	}
	s.matchOpts = append(s.matchOpts, matchOpts)
	if err := s.startNotifyOn(path); err != nil {
		return 0, fmt.Errorf("StartNotify on the audio characteristic: %w", err)
	}
	mtu, err := s.charMTU(ctx, path)
	if err != nil {
		return 0, err
	}
	s.audioMTU = mtu
	return mtu, nil
}

// IsAudio identifies notifications from A1 by characteristic path.
func (s *Session) IsAudio(sig *dbus.Signal) bool {
	return s != nil && sig != nil && s.audio != "" && sig.Path == s.audio
}

func (s *Session) charMTU(ctx context.Context, path dbus.ObjectPath) (uint16, error) {
	callCtx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var v dbus.Variant
	err := s.conn.Object(bluezDest, path).CallWithContext(callCtx,
		"org.freedesktop.DBus.Properties.Get", 0,
		"org.bluez.GattCharacteristic1", "MTU").Store(&v)
	if err != nil {
		return 0, fmt.Errorf("read GattCharacteristic1.MTU for %s: %w", path, err)
	}
	switch n := v.Value().(type) {
	case uint16:
		return n, nil
	case uint32:
		return uint16(n), nil
	}
	return 0, fmt.Errorf("GattCharacteristic1.MTU for %s has unexpected type %T", path, v.Value())
}

func (s *Session) startNotify() error {
	return s.startNotifyOn(s.char)
}

func (s *Session) startNotifyOn(path dbus.ObjectPath) error {
	ctx, cancel := bounded()
	defer cancel()
	return s.conn.Object(bluezDest, path).
		CallWithContext(ctx, "org.bluez.GattCharacteristic1.StartNotify", 0).Err
}

func (s *Session) removeMatch() {
	if s.matchOpts == nil {
		return
	}
	ctx, cancel := bounded()
	defer cancel()
	for _, opts := range s.matchOpts {
		_ = s.conn.RemoveMatchSignalContext(ctx, opts...)
	}
	s.matchOpts = nil
}

// Prefer LE to avoid the Classic connect hang; older BlueZ may lack this property.
func (s *Session) preferLEBearer() {
	ctx, cancel := bounded()
	defer cancel()
	_ = s.conn.Object(bluezDest, s.device).
		CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0,
			"org.bluez.Device1", "PreferredBearer", dbus.MakeVariant("le")).Err
}

func bestEffortFilter(conn *dbus.Conn, path dbus.ObjectPath, filter map[string]dbus.Variant) {
	ctx, cancel := bounded()
	defer cancel()
	_ = conn.Object(bluezDest, path).CallWithContext(ctx, "org.bluez.Adapter1.SetDiscoveryFilter", 0, filter).Err
}

func bestEffort(conn *dbus.Conn, path dbus.ObjectPath, method string) {
	ctx, cancel := bounded()
	defer cancel()
	_ = conn.Object(bluezDest, path).CallWithContext(ctx, method, 0).Err
}

func variantString(v dbus.Variant) string {
	if s, ok := v.Value().(string); ok {
		return s
	}
	return ""
}

func normalizeUUID(u string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(u)), "-", "")
}
