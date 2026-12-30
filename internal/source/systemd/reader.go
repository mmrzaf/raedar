package systemd

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
)

// The systemd D-Bus names.
const (
	busName             = "org.freedesktop.systemd1"
	managerPath         = dbus.ObjectPath("/org/freedesktop/systemd1")
	managerInterface    = "org.freedesktop.systemd1.Manager"
	unitInterface       = "org.freedesktop.systemd1.Unit"
	serviceInterface    = "org.freedesktop.systemd1.Service"
	propertiesInterface = "org.freedesktop.DBus.Properties"
)

// unitStatus is one unit as ListUnits reports it.
type unitStatus struct {
	Name        string
	Description string
	LoadState   string
	ActiveState string
	SubState    string
	Followed    string
	Path        dbus.ObjectPath
	JobID       uint32
	JobType     string
	JobPath     dbus.ObjectPath
}

// readTimeout bounds one read of every unit, including connecting.
const readTimeout = 30 * time.Second

// connectTimeout bounds connecting and authenticating to the system bus.
const connectTimeout = 5 * time.Second

// Bus reads unit state from the system bus. It connects when it is first used
// and again after the connection was lost, for example because the host's
// D-Bus restarted. It is not safe for concurrent use.
type Bus struct {
	socketPath string
	conn       *dbus.Conn
}

// NewBus returns a reader of the system D-Bus socket at a path.
func NewBus(socketPath string) *Bus {
	return &Bus{socketPath: socketPath}
}

// Connect opens the connection unless it is open, bounded by the optional
// context and connectTimeout. The connection itself outlives the handshake
// context.
func (r *Bus) Connect(contexts ...context.Context) error {
	if r.conn != nil && r.conn.Connected() {
		return nil
	}
	r.Close()
	ctx := context.Background()
	if len(contexts) > 0 && contexts[0] != nil {
		ctx = contexts[0]
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, "unix", r.socketPath)
	if err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		if err := raw.SetDeadline(deadline); err != nil {
			raw.Close()
			return err
		}
	}
	conn, err := dbus.NewConn(raw)
	if err != nil {
		raw.Close()
		return err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	if err := conn.Auth(nil); err != nil {
		stop()
		conn.Close()
		return err
	}
	if err := conn.Hello(); err != nil {
		stop()
		conn.Close()
		return err
	}
	if !stop() {
		conn.Close()
		return ctx.Err()
	}
	if err := raw.SetDeadline(time.Time{}); err != nil {
		conn.Close()
		return err
	}
	r.conn = conn
	return nil
}

// Close closes the connection.
func (r *Bus) Close() {
	if r.conn != nil {
		r.conn.Close()
		r.conn = nil
	}
}

// ListUnits returns the state of every unit, with the result and exit status
// of failed services.
func (r *Bus) ListUnits(ctx context.Context) ([]Unit, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	if err := r.Connect(ctx); err != nil {
		return nil, err
	}
	var listed []unitStatus
	manager := r.conn.Object(busName, managerPath)
	if err := manager.CallWithContext(ctx, managerInterface+".ListUnits", 0).Store(&listed); err != nil {
		return nil, err
	}
	units := make([]Unit, 0, len(listed))
	for _, status := range listed {
		unit := Unit{
			Name:        status.Name,
			ActiveState: status.ActiveState,
			SubState:    status.SubState,
		}
		if status.ActiveState == "failed" {
			// systemd may unload a unit between the two calls. It stays
			// listed as it was, without the details.
			if err := r.addResult(ctx, status.Path, &unit); err != nil && !isUnknownObject(err) {
				return nil, err
			}
		}
		units = append(units, unit)
	}
	return units, nil
}

// isUnknownObject reports whether a call failed because its unit is gone.
func isUnknownObject(err error) bool {
	var failure dbus.Error
	if !errors.As(err, &failure) {
		return false
	}
	switch failure.Name {
	case "org.freedesktop.DBus.Error.UnknownObject",
		"org.freedesktop.DBus.Error.UnknownInterface",
		"org.freedesktop.DBus.Error.UnknownMethod",
		"org.freedesktop.systemd1.NoSuchUnit":
		return true
	}
	return false
}

// addResult reads the result, exit status and state change time of a unit.
func (r *Bus) addResult(ctx context.Context, path dbus.ObjectPath, unit *Unit) error {
	if path == "" {
		return nil
	}
	object := r.conn.Object(busName, path)
	properties, err := r.properties(ctx, object, unitInterface)
	if err != nil {
		return err
	}
	if value, ok := properties["StateChangeTimestamp"]; ok {
		if usec, ok := value.Value().(uint64); ok && usec > 0 {
			at := time.Unix(0, int64(usec)*1000).UTC()
			unit.Since = &at
		}
	}
	if !isService(unit.Name) {
		return nil
	}
	properties, err = r.properties(ctx, object, serviceInterface)
	if err != nil {
		return err
	}
	if value, ok := properties["Result"]; ok {
		if result, ok := value.Value().(string); ok {
			unit.Result = result
		}
	}
	if value, ok := properties["ExecMainStatus"]; ok {
		if status, ok := value.Value().(int32); ok {
			exit := int(status)
			unit.ExitStatus = &exit
		}
	}
	return nil
}

// properties reads every property of one interface.
func (r *Bus) properties(ctx context.Context, object dbus.BusObject, iface string) (map[string]dbus.Variant, error) {
	var properties map[string]dbus.Variant
	if err := object.CallWithContext(ctx, propertiesInterface+".GetAll", 0, iface).Store(&properties); err != nil {
		return nil, err
	}
	return properties, nil
}

// isService reports whether a unit name is a service.
func isService(name string) bool {
	return strings.HasSuffix(name, ".service")
}
