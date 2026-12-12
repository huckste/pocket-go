// Package bluez is the shared Linux BlueZ session for the Pocket recorder:
// discovery (LE-filtered scan), LE bearer preference, bounded connect with
// retry, GATT characteristic resolution by UUID, and notification delivery.
// Protocol semantics (framing, auth, listing rules) live in internal/pocket.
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
	// GATT map (documented 1.3.3–1.8, re-verified on fw 26.11; PLAN.md §5).
	// 001120a3 carries commands AND their replies (write without response);
	// 001120a1 (A1) carries the raw MP3 audio of a U& download as plain
	// notifications. Without an audio subscriber the device ends any transfer
	// at once (PLAN.md §1.4).
	VendorServiceUUID = "001120a0-2233-4455-6677-889912345678"
	CmdCharUUID       = "001120a3-2233-4455-6677-889912345678"
	AudioCharUUID     = "001120a1-2233-4455-6677-889912345678"

	bluezDest = "org.bluez"

	// Bounds. Advertising is intermittent (gaps of 30 s+ are documented), so
	// discovery is a best-effort window, not a guarantee.
	callTimeout     = 5 * time.Second  // every non-connect D-Bus call, incl. cleanup
	connectTimeout  = 20 * time.Second // Device1.Connect; guards the dual-bearer hang
	openAttempts    = 2                // whole bring-up retried; each attempt is cleaned up
	retryPause      = 1500 * time.Millisecond
	discoveryWindow = 12 * time.Second
	resolvedTimeout = 15 * time.Second
	pollInterval    = 300 * time.Millisecond
	signalQueueSize = 256
)

// ObjectMap is the typed GetManagedObjects reply: object path -> interface ->
// property name -> value. Characteristics are matched by UUID, never handle.
type ObjectMap map[dbus.ObjectPath]map[string]map[string]dbus.Variant

// Session is one BlueZ connection to the recorder, holding the notification
// subscription and the device link. Close is idempotent and always bounded.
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

// Open brings up a session for the recorder at mac, retrying the whole
// bring-up (discovery → LE bearer preference → connect → service resolution →
// notify subscription). Every failed attempt is torn down before the next one
// starts, so no pending Connect, notification subscription, or discovery scan
// leaks between attempts or into the caller.
func Open(ctx context.Context, mac string) (*Session, error) {
	mac, err := NormalizeMAC(mac)
	if err != nil {
		return nil, err
	}
	// The default godbus signal handler reorders signals under backpressure
	// (one goroutine per signal once the channel buffer fills). The download
	// exchange needs ordered command/audio delivery on the single signal
	// channel, so use the sequential handler, which guarantees bus order.
	// Each Open gets a private connection; Session.Close closes it.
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

	// Best effort, mirrors pocket-libre's _prefer_le_bearer(): applied after
	// discovery and before Connect. Only the MAC/device object is involved —
	// never the session key.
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

// Signals returns the channel carrying BlueZ notification signals for the
// command characteristic. The consumer must drain it promptly; the buffer is
// bounded to avoid stalling the D-Bus read loop.
func (s *Session) Signals() <-chan *dbus.Signal { return s.sigCh }

// NotificationText returns the raw notification payload carried by a BlueZ
// PropertiesChanged signal on a GATT characteristic (changed["Value"] as
// string), or "" when the signal carries no Value. MCU& framing is applied
// by the caller (internal/pocket). Audio characteristics carry binary MP3:
// use NotificationBytes for those.
func NotificationText(sig *dbus.Signal) string {
	return string(NotificationBytes(sig))
}

// NotificationBytes returns the raw notification payload carried by a BlueZ
// PropertiesChanged signal (changed["Value"] as []byte), or nil when the
// signal carries no Value.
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

// Write sends one payload to the command characteristic as a write
// without response ({"type": "command"} — exactly what bleak 3.1.0's BlueZ
// backend sends for response=False). One command at a time: the caller owns
// the ordering.
func (s *Session) Write(payload string) error {
	ctx, cancel := bounded()
	defer cancel()
	return s.conn.Object(bluezDest, s.char).
		CallWithContext(ctx, "org.bluez.GattCharacteristic1.WriteValue", 0,
			[]byte(payload), map[string]dbus.Variant{"type": dbus.MakeVariant("command")}).Err
}

// Close releases the notification subscriptions, match rules, device link, and
// bus connection. All steps are bounded best effort, run even if the caller's
// context is cancelled, and Close may be called more than once.
func (s *Session) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	s.teardown()
	s.conn.Close()
}

// teardown cleans up whatever the session (or an in-flight bring-up attempt)
// established: both notification subscriptions, every match rule, the signal
// channel, and the device link.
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
		// Cancels any pending server-side Connect too (PLAN.md §5).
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

// ── ObjectManager discovery (one parser for adapter/device/service/char) ──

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

// findInterface returns the first object path owning the given interface,
// found through the ObjectManager map (no Introspect XML needed).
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

// findByUUID returns objects with the given UUID and parent link.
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

// findVendorChar locates a characteristic of the vendor GATT service through
// the documented BlueZ typed link: the vendor GattService1's Device property
// points at our device object, and the characteristic's Service property
// points at that service. Addressed by UUID, never by handle (handles shifted
// on fw 26.11; PLAN.md §5).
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

// ensureDiscovered returns the Device1 object path for the MAC, running a
// bounded LE-only discovery window only when BlueZ does not know the device yet
// (advertising is intermittent; a connected device stops advertising).
func (s *Session) ensureDiscovered(mac string) (dbus.ObjectPath, error) {
	objs, err := s.getManagedObjects()
	if err != nil {
		return "", fmt.Errorf("GetManagedObjects: %w", err)
	}
	if path, ok := findDevice(objs, mac); ok {
		return path, nil
	}
	// LE discovery filter before the scan: restricts this caller's discovery to
	// the LE bearer (the device is BLE-only but dual-mode; without the filter
	// BlueZ may create/attach a BREDR device object). Per-caller and dies with
	// our connection. Best effort — an InProgress error means another client is
	// already scanning, which also populates the object map we poll below.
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
	// One bounded Connect per bring-up attempt: Open owns the retry loop, and
	// teardown cancels a pending server-side Connect after each failed
	// attempt (a timed-out Connect otherwise survives the caller's timeout;
	// PLAN.md §5). Derived from the caller's ctx so cancellation (Ctrl-C)
	// aborts the dual-bearer hang immediately.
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

// waitServicesResolved polls org.bluez.Device1.ServicesResolved through an
// explicit Properties.Get call (the interface prefix is required).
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

// subscribe installs the scoped PropertiesChanged match rule and starts
// notification delivery BEFORE the first write, so the auth reply cannot be
// missed. Signals are read straight off the channel by the caller (no
// collector goroutine).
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

// SubscribeAudio resolves the audio notification characteristic (A1) through
// the vendor service's typed link, extends the match rules, and starts its
// notifications, returning the characteristic's negotiated ATT MTU (the BlueZ
// GattCharacteristic1.MTU property; the notification payload limit is MTU-3).
// Call it before any download command: without an audio subscriber the device
// ends any transfer at once (PLAN.md §1.4). Audio notifications then arrive on
// the session's single ordered signal channel; classify them with IsAudio.
// The subscription is registered for clean Close.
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
	// Registered before the calls below so Close always stops the notification.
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

// IsAudio reports whether a signal carries a notification from the audio
// characteristic (A1) rather than the command characteristic. Both arrive on
// the session's single ordered channel (bus delivery order); receivers must
// classify by characteristic path, never by payload content.
func (s *Session) IsAudio(sig *dbus.Signal) bool {
	return s != nil && sig != nil && s.audio != "" && sig.Path == s.audio
}

// charMTU reads the negotiated ATT MTU from a characteristic's
// GattCharacteristic1.MTU property (uint16 in the BlueZ API; PLAN.md §5
// measured 247 on the audio characteristic).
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

// preferLEBearer tells BlueZ to use the LE bearer for this BLE-only device
// instead of trying BR/EDR first (the dual-bearer hang, PLAN.md §5). On
// BlueZ 5.88 this is a direct Properties.Set on the discovered device; it is
// optional/experimental on older BlueZ, so the call is deliberately best
// effort — the bounded connect timeout plus its diagnostic is the safety net
// if the preference cannot be set.
func (s *Session) preferLEBearer() {
	ctx, cancel := bounded()
	defer cancel()
	_ = s.conn.Object(bluezDest, s.device).
		CallWithContext(ctx, "org.freedesktop.DBus.Properties.Set", 0,
			"org.bluez.Device1", "PreferredBearer", dbus.MakeVariant("le")).Err
}

// bestEffortFilter sets the caller's discovery filter (a{sv}); an InProgress
// error just means another client's scan is already running.
func bestEffortFilter(conn *dbus.Conn, path dbus.ObjectPath, filter map[string]dbus.Variant) {
	ctx, cancel := bounded()
	defer cancel()
	_ = conn.Object(bluezDest, path).CallWithContext(ctx, "org.bluez.Adapter1.SetDiscoveryFilter", 0, filter).Err
}

// bestEffort runs a cleanup D-Bus method (StopNotify, Disconnect,
// Start/StopDiscovery) with a bounded timeout and ignores the result.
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
