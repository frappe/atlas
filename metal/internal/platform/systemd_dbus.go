package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"syscall"
	"time"

	systemd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"
)

const (
	unitPrefix = "metal-vm@"
	unitSuffix = ".service"

	// errorNoSuchUnit is the D-Bus error name systemd returns for an absent unit.
	errorNoSuchUnit = "org.freedesktop.systemd1.NoSuchUnit"

	// systemdRestartTimeout bounds how long Status retries while systemd re-executes.
	systemdRestartTimeout = 10 * time.Second

	// microsecondsPerCPUMillicore converts a millicore to the microseconds of CPU
	// time per second that systemd expects in CPUQuotaPerSecUSec.
	microsecondsPerCPUMillicore = 1000

	// waitPollInterval is how often Wait re-reads the unit state.
	waitPollInterval = 500 * time.Millisecond
)

// DBus is a UnitManager backed by systemd's D-Bus API.
type DBus struct {
	connection *systemd.Conn
}

var _ UnitManager = (*DBus)(nil)

// Connect opens a connection to the system systemd service.
func Connect(ctx context.Context) (*DBus, error) {
	connection, err := systemd.NewSystemConnectionContext(ctx)
	if err != nil {
		return nil, err
	}

	return &DBus{connection: connection}, nil
}

// Close releases the system bus connection.
func (d *DBus) Close() { d.connection.Close() }

// Start activates the unit for id and waits for the systemd job to finish.
func (d *DBus) Start(ctx context.Context, id string) error {
	return d.runSystemdJob(ctx, "start", func(results chan<- string) error {
		_, err := d.connection.StartUnitContext(ctx, unitName(id), "replace", results)
		return err
	})
}

// Stop deactivates the unit for id. An absent unit is already stopped.
func (d *DBus) Stop(ctx context.Context, id string) error {
	return d.stopUnit(ctx, unitName(id))
}

// Kill sends signal to every process in the unit for id.
func (d *DBus) Kill(ctx context.Context, id string, signal syscall.Signal) error {
	return d.connection.KillUnitWithTarget(ctx, unitName(id), systemd.All, int32(signal))
}

// ResetFailed clears a unit's failed state. It succeeds when the unit is absent.
func (d *DBus) ResetFailed(ctx context.Context, id string) error {
	err := d.connection.ResetFailedUnitContext(ctx, unitName(id))
	if isUnitNotLoaded(err) {
		return nil
	}

	return err
}

// Status reports the activation state of the unit for id. An absent unit reads
// as inactive, because a virtual machine that never started is a stopped one.
func (d *DBus) Status(ctx context.Context, id string) (Status, error) {
	ticker := time.NewTicker(waitPollInterval)
	defer ticker.Stop()

	deadline := time.Now().Add(systemdRestartTimeout)
	for {
		status, err := d.readStatus(ctx, unitName(id))
		if !isSystemdRestarting(err) || time.Now().After(deadline) {
			return status, err
		}

		select {
		case <-ctx.Done():
			return Status{}, err
		case <-ticker.C:
		}
	}
}

func (d *DBus) readStatus(ctx context.Context, unit string) (Status, error) {
	properties, err := d.connection.GetUnitPropertiesContext(ctx, unit)
	if isUnitNotLoaded(err) {
		return Status{ActiveState: "inactive", SubState: "dead"}, nil
	}
	if err != nil {
		return Status{}, err
	}

	serviceProperties, err := d.connection.GetUnitTypePropertiesContext(ctx, unit, "Service")
	if err != nil {
		return Status{}, err
	}

	return Status{
		PID:         int(asUint32(serviceProperties["MainPID"])),
		ActiveState: asString(properties["ActiveState"]),
		SubState:    asString(properties["SubState"]),
	}, nil
}

// Wait polls the unit for id until it stops and reports how it stopped.
func (d *DBus) Wait(ctx context.Context, id string) (Result, error) {
	if err := d.waitUntilStopped(ctx, unitName(id)); err != nil {
		return Result{}, err
	}

	return d.stopResult(ctx, unitName(id))
}

// List returns the virtual machine IDs that have a unit on this host.
func (d *DBus) List(ctx context.Context) ([]string, error) {
	return d.listUnitIDs(ctx, unitPrefix, "")
}

// stopUnit deactivates one unit. An absent unit is already stopped.
func (d *DBus) stopUnit(ctx context.Context, unit string) error {
	err := d.runSystemdJob(ctx, "stop", func(results chan<- string) error {
		_, err := d.connection.StopUnitContext(ctx, unit, "replace", results)
		return err
	})
	if isUnitNotLoaded(err) {
		return nil
	}

	return err
}

// waitUntilStopped polls one unit until it is inactive or failed.
func (d *DBus) waitUntilStopped(ctx context.Context, unit string) error {
	ticker := time.NewTicker(waitPollInterval)
	defer ticker.Stop()

	for {
		properties, err := d.connection.GetUnitPropertiesContext(ctx, unit)
		if err != nil {
			return err
		}
		switch asString(properties["ActiveState"]) {
		case "inactive", "failed":
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// listUnitIDs returns the IDs of the loaded units named prefix, then an ID that
// starts with idPrefix, then the service suffix.
func (d *DBus) listUnitIDs(ctx context.Context, prefix, idPrefix string) ([]string, error) {
	units, err := d.connection.ListUnitsByPatternsContext(ctx, nil, []string{prefix + idPrefix + "*" + unitSuffix})
	if err != nil {
		return nil, err
	}

	ids := make([]string, 0, len(units))
	for _, unit := range units {
		ids = append(ids, strings.TrimSuffix(strings.TrimPrefix(unit.Name, prefix), unitSuffix))
	}

	return ids, nil
}

// SetLimits applies limits to the running unit for id. Zero values are skipped,
// so a caller can raise one limit without clearing the other.
func (d *DBus) SetLimits(ctx context.Context, id string, limits Limits) error {
	var properties []systemd.Property
	if limits.MemoryMaxBytes > 0 {
		value := dbus.MakeVariant(uint64(limits.MemoryMaxBytes))
		properties = append(properties, systemd.Property{Name: "MemoryMax", Value: value})
		// The host must not swap guest memory: a guest stalls on disk when it touches a swapped page.
		properties = append(properties, systemd.Property{Name: "MemorySwapMax", Value: dbus.MakeVariant(uint64(0))})
	}
	if limits.CPUMillicores > 0 {
		quota := cpuQuotaMicrosecondsPerSecond(limits.CPUMillicores)
		value := dbus.MakeVariant(quota)
		properties = append(properties, systemd.Property{Name: "CPUQuotaPerSecUSec", Value: value})
	}
	if len(properties) == 0 {
		return nil
	}

	return d.connection.SetUnitPropertiesContext(ctx, unitName(id), true, properties...)
}

// CPUQuota reads the unit's CPUQuotaPerSecUSec. systemd reports no quota as the largest uint64.
func (d *DBus) CPUQuota(ctx context.Context, id string) (int, error) {
	property, err := d.connection.GetUnitTypePropertyContext(ctx, unitName(id), "Service", "CPUQuotaPerSecUSec")
	if err != nil {
		return 0, err
	}
	quota, isQuota := property.Value.Value().(uint64)
	if !isQuota {
		return 0, fmt.Errorf("unit %s CPUQuotaPerSecUSec is %T, want uint64", unitName(id), property.Value.Value())
	}
	if quota == math.MaxUint64 {
		return math.MaxInt, nil
	}
	return int(quota / microsecondsPerCPUMillicore), nil
}

// SetAllowedCPUs writes the unit's AllowedCPUs as a runtime property. systemd keeps it in a drop-in
// under /run, so it survives unit and metald restarts but not a reboot, and it applies to a stopped
// unit at its next start.
func (d *DBus) SetAllowedCPUs(ctx context.Context, id string, cpus []int) error {
	property := systemd.Property{Name: "AllowedCPUs", Value: dbus.MakeVariant(cpuMask(cpus))}

	return d.connection.SetUnitPropertiesContext(ctx, unitName(id), true, property)
}

// AllowedCPUs reads the unit's AllowedCPUs. It reads AllowedCPUs, not EffectiveCPUs, because
// systemd reports EffectiveCPUs only while the unit runs and its cpuset controller is on.
func (d *DBus) AllowedCPUs(ctx context.Context, id string) ([]int, error) {
	property, err := d.connection.GetUnitTypePropertyContext(ctx, unitName(id), "Service", "AllowedCPUs")
	if err != nil {
		return nil, err
	}

	mask, isMask := property.Value.Value().([]byte)
	if !isMask {
		return nil, fmt.Errorf("unit %s AllowedCPUs is %T, want []byte", unitName(id), property.Value.Value())
	}

	return cpusOfMask(mask), nil
}

// cpuMask encodes CPUs as systemd's bitmask: bit N%8 of byte N/8 is CPU N. No CPUs gives an empty
// mask, which removes the pin.
func cpuMask(cpus []int) []byte {
	var mask []byte
	for _, cpu := range cpus {
		for len(mask) <= cpu/8 {
			mask = append(mask, 0)
		}
		mask[cpu/8] |= 1 << (cpu % 8)
	}

	return mask
}

// cpusOfMask decodes a systemd CPU bitmask into sorted CPUs. An empty mask is no pin.
func cpusOfMask(mask []byte) []int {
	var cpus []int
	for index, bits := range mask {
		for bit := range 8 {
			if bits&(1<<bit) != 0 {
				cpus = append(cpus, index*8+bit)
			}
		}
	}

	return cpus
}

// GetUsage reads the unit's current cgroup CPU, memory, and root disk use. An absent
// unit reads as a zero SystemdUnitUsage.
func (d *DBus) GetUsage(ctx context.Context, id, diskDevice string) (SystemdUnitUsage, error) {
	unit := unitName(id)

	// ControlGroup is a Service-type property, like MainPID, not a generic Unit
	// property.
	controlGroupProperty, err := d.connection.GetUnitTypePropertyContext(ctx, unit, "Service", "ControlGroup")
	if isUnitNotLoaded(err) {
		return SystemdUnitUsage{}, nil
	}
	if err != nil {
		return SystemdUnitUsage{}, err
	}

	controlGroup := asString(controlGroupProperty.Value.Value())
	if controlGroup == "" {
		return SystemdUnitUsage{}, nil
	}
	usage, err := readUsage(controlGroup)
	if err != nil {
		return SystemdUnitUsage{}, err
	}
	disk, err := readDiskUsage(controlGroup, diskDevice)
	if err != nil {
		return SystemdUnitUsage{}, err
	}
	usage.DiskReadBytes = disk.DiskReadBytes
	usage.DiskWriteBytes = disk.DiskWriteBytes
	usage.DiskReadOperations = disk.DiskReadOperations
	usage.DiskWriteOperations = disk.DiskWriteOperations
	return usage, nil
}

func cpuQuotaMicrosecondsPerSecond(cpuMillicores int) uint64 {
	return uint64(cpuMillicores) * microsecondsPerCPUMillicore
}

// runSystemdJob submits a job and waits for its result.
func (d *DBus) runSystemdJob(ctx context.Context, operation string, submit func(chan<- string) error) error {
	results := make(chan string, 1)
	if err := submit(results); err != nil {
		return err
	}

	select {
	case result := <-results:
		if result != "done" {
			return fmt.Errorf("systemd: %s: %s", operation, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// stopResult reads the exit code or terminating signal of a stopped unit.
func (d *DBus) stopResult(ctx context.Context, unit string) (Result, error) {
	serviceProperties, err := d.connection.GetUnitTypePropertiesContext(ctx, unit, "Service")
	if err != nil {
		return Result{}, err
	}

	status := asInt32(serviceProperties["ExecMainStatus"])
	if asInt32(serviceProperties["ExecMainCode"]) == 1 { // CLD_EXITED
		return Result{Code: int(status)}, nil
	}

	return Result{Signal: syscall.Signal(status).String()}, nil
}

// isUnitNotLoaded reports whether systemd says the unit is absent. Some replies
// carry the message text without the typed D-Bus error name, so both are checked.
func isUnitNotLoaded(err error) bool {
	if err == nil {
		return false
	}

	var dbusError dbus.Error
	if errors.As(err, &dbusError) && dbusError.Name == errorNoSuchUnit {
		return true
	}

	return strings.Contains(err.Error(), "not loaded")
}

// isSystemdRestarting reports whether PID 1 is off the bus while it re-executes,
// for about a second after a glibc or systemd upgrade.
func isSystemdRestarting(err error) bool {
	var dbusError dbus.Error
	return errors.As(err, &dbusError) &&
		(dbusError.Name == "org.freedesktop.DBus.Error.NoReply" || dbusError.Name == "org.freedesktop.DBus.Error.ServiceUnknown")
}

// unitName builds the template instance name for a virtual machine ID.
func unitName(id string) string { return unitPrefix + id + unitSuffix }

// asString reads a D-Bus property as a string and returns "" for other types.
func asString(value any) string { text, _ := value.(string); return text }

// asUint32 reads a D-Bus property as a uint32 and returns 0 for other types.
func asUint32(value any) uint32 { number, _ := value.(uint32); return number }

// asInt32 reads a D-Bus property as an int32 and returns 0 for other types.
func asInt32(value any) int32 { number, _ := value.(int32); return number }
