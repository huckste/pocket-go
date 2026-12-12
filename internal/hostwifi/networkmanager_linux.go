//go:build linux

// Package hostwifi joins the host Wi-Fi to the Pocket device's hidden access
// point through NetworkManager's D-Bus API on a private system-bus connection.
//
// Join activates exactly one volatile WPA-PSK connection and waits until the
// host holds an address in the device hotspot subnet. Close deactivates that
// connection and restores whatever was active on the interface beforehand,
// when that was an activated saved profile. Callers must Close; if the process
// exits first, bind-activation=dbus-client makes NetworkManager drop the
// activation with the bus client.
package hostwifi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	dbus "github.com/godbus/dbus/v5"
)

const (
	nmDest    = "org.freedesktop.NetworkManager"
	nmMgrPath = dbus.ObjectPath("/org/freedesktop/NetworkManager")

	ifaceManager = "org.freedesktop.NetworkManager"
	ifaceDevice  = "org.freedesktop.NetworkManager.Device"
	// ifaceDeviceWireless is implemented by Wi-Fi devices: RequestScan runs a
	// directed scan and GetAllAccessPoints lists the discovered access points.
	ifaceDeviceWireless = "org.freedesktop.NetworkManager.Device.Wireless"
	// ifaceActiveConnection is implemented by NetworkManager's
	// active-connection objects; name and members cross-checked against the
	// upstream introspection XML (lead, 2026-12-12).
	ifaceActiveConnection = "org.freedesktop.NetworkManager.Connection.Active"
	// ifaceAccessPoint is implemented by NetworkManager's access-point objects;
	// the Ssid property (ay) identifies the network an AP serves.
	ifaceAccessPoint = "org.freedesktop.NetworkManager.AccessPoint"

	methodGetDeviceByIpIface        = ifaceManager + ".GetDeviceByIpIface"
	methodAddAndActivateConnection2 = ifaceManager + ".AddAndActivateConnection2"
	methodActivateConnection        = ifaceManager + ".ActivateConnection"
	methodDeactivateConnection      = ifaceManager + ".DeactivateConnection"
	methodRequestScan               = ifaceDeviceWireless + ".RequestScan"
	methodGetAllAccessPoints        = ifaceDeviceWireless + ".GetAllAccessPoints"
	methodPropertiesGet             = "org.freedesktop.DBus.Properties.Get"

	propDeviceActiveConnection = "ActiveConnection" // on ifaceDevice: o
	propActiveState            = "State"            // on ifaceActiveConnection: u
	propActiveConnection       = "Connection"       // on ifaceActiveConnection: o, saved-profile path
	propAccessPointSsid        = "Ssid"             // on ifaceAccessPoint: ay
)

const (
	activeStateActivated   = uint32(2)
	activeStateDeactivated = uint32(4)
)

const (
	// defaultJoinWait bounds setup and DHCP on one activation attempt.
	defaultJoinWait = 30 * time.Second
	// pollInterval is the wait loop's tick.
	pollInterval = 250 * time.Millisecond
	// cleanupStepTimeout bounds each independent cleanup step in teardown.
	cleanupStepTimeout = 10 * time.Second
	// rescanInterval bounds how often the directed scan is re-issued while
	// waitForAccessPoint waits for the hidden AP to appear.
	rescanInterval = 3 * time.Second
)

// errActivation is returned when AddAndActivateConnection2 fails. The D-Bus
// error details are deliberately not wrapped into it: they may echo connection
// settings. Nothing secret-bearing is printed anywhere in this package.
var errActivation = errors.New("hostwifi: NetworkManager activation failed")

// errNoAccessPoint is returned when the hidden access point never appears in
// NetworkManager's scan results within the join budget. It is distinct from
// errActivation: the AP was never found, so no activation was attempted.
var errNoAccessPoint = errors.New("hostwifi: access point not found")

// hotspotSubnet is the device access point's fixed subnet (192.168.200.0/24
// on WiFi V12). The join wait and LocalIPv4 both key off it.
var hotspotSubnet = parseCIDRMust("192.168.200.0/24")

func parseCIDRMust(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic("hostwifi: " + err.Error()) // package constant; cannot fail
	}
	return n
}

// previousState records the network that was active on the interface before
// Join, so teardown can restore it. The zero value means "nothing to restore":
// the interface was disconnected, or its active connection was not an activated
// saved profile.
type previousState struct {
	// savedPath is the object path of the saved (on-disk) profile backing the
	// previous active connection, or "/" when there was none.
	savedPath dbus.ObjectPath
}

func (p previousState) restorable() bool {
	return p.savedPath != "/" && p.savedPath != ""
}

// Connection is a joined hotspot session. It owns a private system-bus
// connection to NetworkManager; call Close to deactivate the volatile profile
// and restore the interface's previous network. Close is idempotent.
type Connection struct {
	iface string

	mu     sync.Mutex
	closed bool
	conn   *dbus.Conn

	device dbus.ObjectPath // /org/freedesktop/NetworkManager/Devices/N
	active dbus.ObjectPath // active-connection path of the volatile profile
	prev   previousState
}

// Join connects iface to the hidden WPA-PSK network ssid and returns the
// session once the host holds an IPv4 address in the device hotspot subnet.
//
// Before activating, Join runs a directed scan for ssid and waits until
// NetworkManager lists the hidden access point, so activation targets that
// specific AP object path instead of "/". With "/", NM's first attempt races
// its own scan for the hidden SSID and often fails (measured on hardware,
// 2026-12-12). If no matching access point appears before the join budget
// expires, Join returns errNoAccessPoint.
//
// Join performs exactly one activation: the wait loop observes NetworkManager
// and the kernel interface table but never re-issues a connect, because a
// second activation while one is in progress makes NM drop and rejoin, and the
// device closes its transfer socket when its client leaves. Callers that want
// retry discipline (only retry while the interface is disconnected) own that
// loop outside this function.
func Join(ctx context.Context, iface, ssid, password string) (*Connection, error) {
	if iface == "" {
		return nil, errors.New("hostwifi: interface name is required")
	}
	if ssid == "" {
		return nil, errors.New("hostwifi: ssid is required")
	}
	ctx, cancel := context.WithTimeout(ctx, defaultJoinWait)
	defer cancel()

	bus, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, fmt.Errorf("hostwifi: connect to system bus: %w", err)
	}
	c := &Connection{iface: iface, conn: bus}

	device, err := c.deviceByIface(ctx, iface)
	if err != nil {
		_ = bus.Close()
		return nil, err
	}
	c.device = device

	prev, err := c.capturePrevious(ctx, device)
	if err != nil {
		_ = bus.Close()
		return nil, err
	}
	c.prev = prev

	ap, err := c.waitForAccessPoint(ctx, device, ssid)
	if err != nil {
		// No activation was attempted, so closing the bus connection is the
		// entire cleanup.
		_ = bus.Close()
		return nil, err
	}

	active, err := c.activate(ctx, device, ap, ssid, password)
	if err != nil {
		// Closing the bus connection deactivates the volatile profile via
		// bind-activation=dbus-client if NM did create one.
		_ = bus.Close()
		return nil, errActivation
	}
	c.active = active

	if err := c.waitHotspotAddress(ctx); err != nil {
		_ = c.teardown(context.Background())
		return nil, err
	}
	return c, nil
}

// Close deactivates the volatile hotspot profile, restores the network that was
// active on the interface before Join (when that was an activated saved
// profile), and closes the private system-bus connection. Close is idempotent.
// The cleanup steps are independent and each is bounded: a failing step does not
// skip the others, and the first step error is returned.
func (c *Connection) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	c.mu.Unlock()
	return c.teardown(context.Background())
}

// LocalIPv4 returns the host's IPv4 source address on the joined interface
// inside the device hotspot subnet — the local address the kernel would use to
// reach the device. It reads the kernel interface table, not the D-Bus
// connection, so it works before and after Close.
func (c *Connection) LocalIPv4() (net.IP, error) {
	ip, ok := c.localHotspotIPv4()
	if !ok {
		return nil, fmt.Errorf("hostwifi: no IPv4 address in %s on %q", hotspotSubnet, c.iface)
	}
	return ip, nil
}

// deviceByIface resolves the kernel interface name to its NetworkManager device
// object path.
func (c *Connection) deviceByIface(ctx context.Context, iface string) (dbus.ObjectPath, error) {
	obj := c.conn.Object(nmDest, nmMgrPath)
	var device dbus.ObjectPath
	if err := obj.CallWithContext(ctx, methodGetDeviceByIpIface, 0, iface).Store(&device); err != nil {
		return "", fmt.Errorf("hostwifi: find device for %q: %w", iface, err)
	}
	if device == "" || device == "/" {
		return "", fmt.Errorf("hostwifi: NetworkManager returned no device for %q", iface)
	}
	deviceType, err := c.uint32Prop(ctx, device, ifaceDevice, "DeviceType")
	if err != nil || deviceType != 2 { // NM_DEVICE_TYPE_WIFI
		return "", fmt.Errorf("hostwifi: %q is not a NetworkManager Wi-Fi device", iface)
	}
	return device, nil
}

// capturePrevious records the network active on device so teardown can restore
// it. Reads are fail-fast: silently losing the restore would be worse than a
// failed join.
func (c *Connection) capturePrevious(ctx context.Context, device dbus.ObjectPath) (previousState, error) {
	active, err := c.objectPathProp(ctx, device, ifaceDevice, propDeviceActiveConnection)
	if err != nil {
		return previousState{}, err
	}
	if active == "" || active == "/" {
		return previousState{}, nil // interface was not connected
	}
	state, err := c.uint32Prop(ctx, active, ifaceActiveConnection, propActiveState)
	if err != nil {
		return previousState{}, err
	}
	if state != activeStateActivated {
		return previousState{}, nil // not fully up; nothing worth restoring
	}
	saved, err := c.objectPathProp(ctx, active, ifaceActiveConnection, propActiveConnection)
	if err != nil {
		return previousState{}, err
	}
	return previousState{savedPath: saved}, nil
}

// activate issues the single AddAndActivateConnection2 call for the volatile
// hotspot profile and returns its active-connection path. specific is the object
// path of the access point to connect to, found by waitForAccessPoint.
func (c *Connection) activate(ctx context.Context, device dbus.ObjectPath, specific dbus.ObjectPath, ssid, password string) (dbus.ObjectPath, error) {
	// Hidden WPA-PSK profile: autoconnect off so nothing rejoins after Close;
	// ipv4.never-default keeps the AP from stealing the default route;
	// ignore-auto-dns keeps the host resolver on the previous network;
	// ipv6 "disabled" matches the verified reference profile.
	settings := map[string]map[string]dbus.Variant{
		"connection": {
			"id":          dbus.MakeVariant(ssid),
			"type":        dbus.MakeVariant("802-11-wireless"),
			"autoconnect": dbus.MakeVariant(false),
		},
		"802-11-wireless": {
			"ssid":   dbus.MakeVariant([]byte(ssid)),
			"hidden": dbus.MakeVariant(true),
		},
		"802-11-wireless-security": {
			"key-mgmt": dbus.MakeVariant("wpa-psk"),
			"psk":      dbus.MakeVariant(password),
		},
		"ipv4": {
			"method":          dbus.MakeVariant("auto"),
			"never-default":   dbus.MakeVariant(true),
			"ignore-auto-dns": dbus.MakeVariant(true),
		},
		"ipv6": {
			"method": dbus.MakeVariant("disabled"),
		},
	}
	options := map[string]dbus.Variant{
		// volatile: never written to disk, destroyed when disconnected;
		// bind-activation: NM drops the activation when this bus client goes away.
		"persist":         dbus.MakeVariant("volatile"),
		"bind-activation": dbus.MakeVariant("dbus-client"),
	}

	obj := c.conn.Object(nmDest, nmMgrPath)
	var settingsPath, active dbus.ObjectPath
	var result map[string]dbus.Variant
	// specific_object is the AP object path the directed scan found, so NM
	// associates with the hidden AP directly instead of racing its own scan.
	if err := obj.CallWithContext(ctx, methodAddAndActivateConnection2, 0, settings, device, specific, options).
		Store(&settingsPath, &active, &result); err != nil {
		return "", err
	}
	return active, nil
}

// waitForAccessPoint runs a directed scan for ssid on device and waits until an
// AccessPoint object whose Ssid property equals ssid appears in
// Device.Wireless.GetAllAccessPoints, returning its object path. RequestScan is
// re-issued at most every rescanInterval while waiting. Call and property-read
// errors are absorbed: the wait is bounded by ctx and reports errNoAccessPoint
// when the hidden AP never shows up.
func (c *Connection) waitForAccessPoint(ctx context.Context, device dbus.ObjectPath, ssid string) (dbus.ObjectPath, error) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	var lastScan time.Time // zero value: the first iteration scans immediately
	for {
		if err := ctx.Err(); err != nil {
			return "", errNoAccessPoint
		}
		if path, ok := c.lookupAccessPoint(ctx, device, ssid); ok {
			return path, nil
		}
		if time.Since(lastScan) >= rescanInterval {
			c.requestScan(ctx, device, ssid)
			lastScan = time.Now()
		}
		select {
		case <-ctx.Done():
			return "", errNoAccessPoint
		case <-ticker.C:
			// poll again
		}
	}
}

// requestScan asks NetworkManager for a directed scan of ssid. Errors are
// ignored: org.freedesktop.NetworkManager.Device.NotAllowed is the expected
// error while a scan is already running, and any other error only costs this
// attempt — waitForAccessPoint re-issues the scan and its wait is bounded by
// the join context.
func (c *Connection) requestScan(ctx context.Context, device dbus.ObjectPath, ssid string) {
	// RequestScan takes a{sv} options; the "ssids" key holds an aay of the
	// SSIDs to scan for, which is what makes the scan directed.
	options := map[string]dbus.Variant{
		"ssids": dbus.MakeVariant([][]byte{[]byte(ssid)}),
	}
	_ = c.conn.Object(nmDest, device).CallWithContext(ctx, methodRequestScan, 0, options).Store()
}

// lookupAccessPoint polls Device.Wireless.GetAllAccessPoints and returns the
// object path of the access point whose Ssid property (ay) equals ssid. Call
// and property-read errors are absorbed: the wait is bounded by the caller.
func (c *Connection) lookupAccessPoint(ctx context.Context, device dbus.ObjectPath, ssid string) (dbus.ObjectPath, bool) {
	var paths []dbus.ObjectPath
	if err := c.conn.Object(nmDest, device).CallWithContext(ctx, methodGetAllAccessPoints, 0).Store(&paths); err != nil {
		return "", false
	}
	for _, path := range paths {
		v, err := c.prop(ctx, path, ifaceAccessPoint, propAccessPointSsid)
		if err != nil {
			continue // the AP vanished or its Ssid is unreadable; keep looking
		}
		if b, ok := v.Value().([]byte); ok && bytes.Equal(b, []byte(ssid)) {
			return path, true
		}
	}
	return "", false
}

// waitHotspotAddress blocks until iface holds an IPv4 address in the device
// hotspot subnet, ctx is done, or the wait budget expires. It only observes:
// the single activation already happened in Join.
func (c *Connection) waitHotspotAddress(ctx context.Context) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := c.localHotspotIPv4(); ok {
			return nil
		}
		if c.activationFailed(ctx) {
			return errors.New("hostwifi: NetworkManager reports the activation failed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			// poll again
		}
	}
}

// activationFailed reports whether NM has marked the volatile activation failed.
// Property-read errors are ignored: the wait degrades to the plain address
// check rather than failing on a state read.
func (c *Connection) activationFailed(ctx context.Context) bool {
	if c.active == "" || c.active == "/" {
		return false
	}
	state, err := c.uint32Prop(ctx, c.active, ifaceActiveConnection, propActiveState)
	if err != nil {
		return false
	}
	return state == activeStateDeactivated
}

// localHotspotIPv4 returns the first IPv4 address of c.iface inside the device
// hotspot subnet, reading the kernel interface table.
func (c *Connection) localHotspotIPv4() (net.IP, bool) {
	ifa, err := net.InterfaceByName(c.iface)
	if err != nil {
		return nil, false
	}
	addrs, err := ifa.Addrs()
	if err != nil {
		return nil, false
	}
	for _, addr := range addrs {
		netaddr, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		if ip4 := netaddr.IP.To4(); ip4 != nil && hotspotSubnet.Contains(ip4) {
			return ip4, true
		}
	}
	return nil, false
}

// teardown runs the cleanup steps independently; each step is bounded by
// cleanupStepTimeout and a failing step does not skip the others.
func (c *Connection) teardown(parent context.Context) error {
	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}

	// Deactivate the volatile profile. bind-activation=dbus-client guarantees
	// NM drops it when the bus connection closes below, so a failure here is
	// not fatal on its own.
	note(boundedCleanup(parent, func(ctx context.Context) error { return c.deactivate(ctx) }))

	// Restore the previous network, when there was one. The restored activation
	// is not waited on: it is independent of this bus client, so NM completes
	// it even after the connection closes.
	if c.prev.restorable() {
		note(boundedCleanup(parent, func(ctx context.Context) error { return c.reactivate(ctx) }))
	}

	if err := c.conn.Close(); err != nil {
		note(fmt.Errorf("hostwifi: close system bus: %w", err))
	}
	return first
}

// boundedCleanup runs fn with a cleanupStepTimeout deadline. godbus method calls
// take the context, so cancellation resolves the pending call and fn returns.
func boundedCleanup(parent context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(parent, cleanupStepTimeout)
	defer cancel()
	return fn(ctx)
}

// deactivate removes the volatile hotspot activation.
func (c *Connection) deactivate(ctx context.Context) error {
	if c.active == "" || c.active == "/" {
		return nil
	}
	obj := c.conn.Object(nmDest, nmMgrPath)
	if err := obj.CallWithContext(ctx, methodDeactivateConnection, 0, c.active).Store(); err != nil {
		return fmt.Errorf("hostwifi: deactivate hotspot connection: %w", err)
	}
	return nil
}

// reactivate rejoins the previously active saved profile on the same interface.
func (c *Connection) reactivate(ctx context.Context) error {
	obj := c.conn.Object(nmDest, nmMgrPath)
	var active dbus.ObjectPath
	// specific_object "/" lets NM pick an AP automatically.
	if err := obj.CallWithContext(ctx, methodActivateConnection, 0, c.prev.savedPath, c.device, dbus.ObjectPath("/")).
		Store(&active); err != nil {
		return fmt.Errorf("hostwifi: restore previous network: %w", err)
	}
	return nil
}

// objectPathProp reads an object-path property.
func (c *Connection) objectPathProp(ctx context.Context, path dbus.ObjectPath, iface, name string) (dbus.ObjectPath, error) {
	v, err := c.prop(ctx, path, iface, name)
	if err != nil {
		return "", err
	}
	p, ok := v.Value().(dbus.ObjectPath)
	if !ok {
		return "", fmt.Errorf("hostwifi: property %s.%s: unexpected type %T", iface, name, v.Value())
	}
	return p, nil
}

// uint32Prop reads a uint32 property.
func (c *Connection) uint32Prop(ctx context.Context, path dbus.ObjectPath, iface, name string) (uint32, error) {
	v, err := c.prop(ctx, path, iface, name)
	if err != nil {
		return 0, err
	}
	u, ok := v.Value().(uint32)
	if !ok {
		return 0, fmt.Errorf("hostwifi: property %s.%s: unexpected type %T", iface, name, v.Value())
	}
	return u, nil
}

// prop reads one D-Bus property via org.freedesktop.DBus.Properties.Get.
func (c *Connection) prop(ctx context.Context, path dbus.ObjectPath, iface, name string) (dbus.Variant, error) {
	obj := c.conn.Object(nmDest, path)
	var v dbus.Variant
	if err := obj.CallWithContext(ctx, methodPropertiesGet, 0, iface, name).Store(&v); err != nil {
		return dbus.Variant{}, fmt.Errorf("hostwifi: read %s.%s: %w", iface, name, err)
	}
	return v, nil
}
