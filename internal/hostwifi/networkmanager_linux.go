//go:build linux

// Package hostwifi joins Pocket's hidden AP via NetworkManager.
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

	ifaceManager          = "org.freedesktop.NetworkManager"
	ifaceDevice           = "org.freedesktop.NetworkManager.Device"
	ifaceDeviceWireless   = "org.freedesktop.NetworkManager.Device.Wireless"
	ifaceActiveConnection = "org.freedesktop.NetworkManager.Connection.Active"
	ifaceAccessPoint      = "org.freedesktop.NetworkManager.AccessPoint"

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
	defaultJoinWait    = 30 * time.Second
	pollInterval       = 250 * time.Millisecond
	cleanupStepTimeout = 10 * time.Second
	rescanInterval     = 3 * time.Second
)

// Activation errors may echo the Wi-Fi credentials.
var errActivation = errors.New("hostwifi: NetworkManager activation failed")

var errNoAccessPoint = errors.New("hostwifi: access point not found")

var hotspotSubnet = parseCIDRMust("192.168.200.0/24")

func parseCIDRMust(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic("hostwifi: " + err.Error()) // package constant; cannot fail
	}
	return n
}

type previousState struct {
	savedPath dbus.ObjectPath
}

func (p previousState) restorable() bool {
	return p.savedPath != "/" && p.savedPath != ""
}

// Connection owns a volatile NetworkManager activation. Call Close to restore
// the interface's previous saved network.
type Connection struct {
	iface string

	mu     sync.Mutex
	closed bool
	conn   *dbus.Conn

	device dbus.ObjectPath // /org/freedesktop/NetworkManager/Devices/N
	active dbus.ObjectPath // active-connection path of the volatile profile
	prev   previousState
}

// Join activates one connection and waits for a hotspot IPv4 address. A second
// activation during setup would disconnect the first and close Pocket's socket.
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
		_ = bus.Close()
		return nil, err
	}

	active, err := c.activate(ctx, device, ap, ssid, password)
	if err != nil {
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

// Close releases the hotspot and restores the previous saved connection.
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

// LocalIPv4 returns the joined interface's address on the hotspot subnet.
func (c *Connection) LocalIPv4() (net.IP, error) {
	ip, ok := c.localHotspotIPv4()
	if !ok {
		return nil, fmt.Errorf("hostwifi: no IPv4 address in %s on %q", hotspotSubnet, c.iface)
	}
	return ip, nil
}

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

func (c *Connection) activate(ctx context.Context, device dbus.ObjectPath, specific dbus.ObjectPath, ssid, password string) (dbus.ObjectPath, error) {
	// Keep the host's default route and DNS on its existing connection.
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
		// Don't persist AP credentials or leave it active after this client exits.
		"persist":         dbus.MakeVariant("volatile"),
		"bind-activation": dbus.MakeVariant("dbus-client"),
	}

	obj := c.conn.Object(nmDest, nmMgrPath)
	var settingsPath, active dbus.ObjectPath
	var result map[string]dbus.Variant
	// Target the discovered AP to avoid racing NetworkManager's own scan.
	if err := obj.CallWithContext(ctx, methodAddAndActivateConnection2, 0, settings, device, specific, options).
		Store(&settingsPath, &active, &result); err != nil {
		return "", err
	}
	return active, nil
}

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

func (c *Connection) requestScan(ctx context.Context, device dbus.ObjectPath, ssid string) {
	// An already-running scan can cause RequestScan to return NotAllowed.
	options := map[string]dbus.Variant{
		"ssids": dbus.MakeVariant([][]byte{[]byte(ssid)}),
	}
	_ = c.conn.Object(nmDest, device).CallWithContext(ctx, methodRequestScan, 0, options).Store()
}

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

func (c *Connection) teardown(parent context.Context) error {
	var first error
	note := func(err error) {
		if err != nil && first == nil {
			first = err
		}
	}

	note(boundedCleanup(parent, func(ctx context.Context) error { return c.deactivate(ctx) }))

	// Unlike the hotspot, this activation survives the closing D-Bus client.
	if c.prev.restorable() {
		note(boundedCleanup(parent, func(ctx context.Context) error { return c.reactivate(ctx) }))
	}

	if err := c.conn.Close(); err != nil {
		note(fmt.Errorf("hostwifi: close system bus: %w", err))
	}
	return first
}

func boundedCleanup(parent context.Context, fn func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(parent, cleanupStepTimeout)
	defer cancel()
	return fn(ctx)
}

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

func (c *Connection) prop(ctx context.Context, path dbus.ObjectPath, iface, name string) (dbus.Variant, error) {
	obj := c.conn.Object(nmDest, path)
	var v dbus.Variant
	if err := obj.CallWithContext(ctx, methodPropertiesGet, 0, iface, name).Store(&v); err != nil {
		return dbus.Variant{}, fmt.Errorf("hostwifi: read %s.%s: %w", iface, name, err)
	}
	return v, nil
}
