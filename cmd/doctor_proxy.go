package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/frostyard/intuneme/internal/broker"
	"github.com/frostyard/intuneme/internal/doctor"
	"github.com/godbus/dbus/v5"
)

// doctorBusTimeout bounds each step of the broker's bus lookup: doctor reports
// an unknown state instead of waiting on a socket that never answers.
var doctorBusTimeout = 2 * time.Second

// doctorProxyStatus is the read-only proxy status function of the doctor
// report. It starts nothing: a PID file only names a candidate, whose /proc
// command line and owner decide the answer, and the broker falls back to the
// owner of its bus name on a session bus that already exists.
func doctorProxyStatus(root string) doctor.ProxyStatus {
	return func(name string) (doctor.ProxyState, string) {
		if name == doctor.ProxyBroker {
			return doctorBrokerState(root)
		}
		return doctorPIDProxyState(root, name+"-proxy")
	}
}

// doctorPIDProxyState answers from a proxy's PID file.
func doctorPIDProxyState(root, subcommand string) (doctor.ProxyState, string) {
	pid, ok := readPIDFile(filepath.Join(root, subcommand+".pid"))
	if !ok {
		return doctor.ProxyStopped, "no PID file"
	}
	if problem := proxyForRootProblem(pid, subcommand, root); problem != "" {
		return doctor.ProxyStopped, problem
	}
	return doctor.ProxyRunning, fmt.Sprintf("PID %d", pid)
}

// doctorBrokerState answers from the broker proxy's PID file first, then from
// the owner of the broker's bus name on the one session bus socket doctor may
// use. Nothing here can start a bus or a proxy.
func doctorBrokerState(root string) (doctor.ProxyState, string) {
	const subcommand = "broker-proxy"
	if pid, ok := readPIDFile(filepath.Join(root, subcommand+".pid")); ok {
		if problem := proxyForRootProblem(pid, subcommand, root); problem == "" {
			return doctor.ProxyRunning, fmt.Sprintf("PID %d", pid)
		}
	}
	path, reason := sessionBusSocket()
	if reason != "" {
		return doctor.ProxyUnknown, reason
	}
	pid, owned, reason := busNameOwnerPID(path)
	if reason != "" {
		return doctor.ProxyUnknown, reason
	}
	if !owned {
		return doctor.ProxyStopped, fmt.Sprintf("no process owns %s on %s", broker.BusName, path)
	}
	if problem := proxyForRootProblem(pid, subcommand, root); problem != "" {
		return doctor.ProxyStopped, problem
	}
	return doctor.ProxyRunning, fmt.Sprintf("PID %d, D-Bus activated", pid)
}

// readPIDFile reads the PID a proxy wrote, if it is a positive number.
func readPIDFile(path string) (int, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// proxyForRootProblem reports why pid is not this user's intuneme subcommand
// serving root, or "" when it is. A PID file alone proves nothing: the command
// line, the selected root and the owning user all have to match.
func proxyForRootProblem(pid int, subcommand, root string) string {
	dir := filepath.Join("/proc", strconv.Itoa(pid))
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return fmt.Sprintf("PID %d is not running", pid)
	}
	if uid, ok := procRealUID(string(status)); !ok || uid != os.Getuid() {
		return fmt.Sprintf("PID %d does not belong to uid %d", pid, os.Getuid())
	}
	data, err := os.ReadFile(filepath.Join(dir, "cmdline"))
	if err != nil {
		return fmt.Sprintf("cannot read the command line of PID %d: %v", pid, err)
	}
	if problem := executableProblem(pid); problem != "" {
		return problem
	}
	fields := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	if len(fields) < 2 {
		return fmt.Sprintf("PID %d has no command line", pid)
	}
	command, rootArg := proxyCommand(fields[1:])
	if command != subcommand {
		return fmt.Sprintf("PID %d runs %q, not %s", pid, command, subcommand)
	}
	served, err := servedRoot(pid, rootArg)
	if err != nil {
		return err.Error()
	}
	if served != cleanRoot(root) {
		return fmt.Sprintf("PID %d serves root %s, not %s", pid, served, cleanRoot(root))
	}
	return ""
}

// executableProblem reports why pid does not run this intuneme executable.
// "intuneme start" launches a proxy with os.Executable, so the proxy's
// /proc/<pid>/exe is the same file as the doctor's executable; a process whose
// name only starts with "intuneme" is not that executable.
func executableProblem(pid int) string {
	exe, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if err != nil {
		return fmt.Sprintf("cannot read the executable of PID %d: %v", pid, err)
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Sprintf("cannot determine the intuneme executable: %v", err)
	}
	selfInfo, err := os.Stat(self)
	if err != nil {
		return fmt.Sprintf("cannot inspect the intuneme executable: %v", err)
	}
	info, err := os.Stat(exe)
	if err != nil || !os.SameFile(selfInfo, info) {
		return fmt.Sprintf("PID %d is not the intuneme executable", pid)
	}
	return ""
}

// proxyCommand finds the subcommand and the --root value of a proxy command
// line: the first argument that is not a flag is the subcommand.
func proxyCommand(args []string) (command, root string) {
	for i := 0; i < len(args); i++ {
		switch arg := args[i]; {
		case arg == "--root" && i+1 < len(args):
			i++
			root = args[i]
		case strings.HasPrefix(arg, "--root="):
			root = strings.TrimPrefix(arg, "--root=")
		case strings.HasPrefix(arg, "-"):
		case command == "":
			command = arg
		}
	}
	return command, root
}

// servedRoot is the data root a proxy serves: its --root made absolute against
// the proxy's own working directory, or that proxy's default root without
// --root. The default root comes from the proxy's HOME, never from doctor's,
// so a proxy running for another user's data root does not count.
func servedRoot(pid int, rootArg string) (string, error) {
	if rootArg == "" {
		home, err := procHome(pid)
		if err != nil {
			return "", err
		}
		return cleanRoot(filepath.Join(home, ".local", "share", "intuneme")), nil
	}
	if filepath.IsAbs(rootArg) {
		return filepath.Clean(rootArg), nil
	}
	cwd, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
	if err != nil {
		return "", fmt.Errorf("cannot resolve the relative --root %q of PID %d: %v", rootArg, pid, err)
	}
	return filepath.Join(cwd, rootArg), nil
}

// procHome is the HOME the process runs with, read from its environment.
func procHome(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return "", fmt.Errorf("cannot read the environment of PID %d: %v", pid, err)
	}
	home := ""
	for _, entry := range strings.Split(string(data), "\x00") {
		if value, ok := strings.CutPrefix(entry, "HOME="); ok {
			home = value
		}
	}
	if home == "" {
		return "", fmt.Errorf("PID %d has no HOME", pid)
	}
	return home, nil
}

// cleanRoot makes a root comparable: absolute and clean, without resolving
// symlinks.
func cleanRoot(root string) string {
	if abs, err := filepath.Abs(root); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(root)
}

// procRealUID reads the real UID from /proc/<pid>/status.
func procRealUID(status string) (int, bool) {
	for line := range strings.Lines(status) {
		rest, ok := strings.CutPrefix(line, "Uid:")
		if !ok {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			return 0, false
		}
		uid, err := strconv.Atoi(fields[0])
		return uid, err == nil
	}
	return 0, false
}

// sessionBusSocket returns the one local session bus socket doctor may use:
// the single unix:path= entry of DBUS_SESSION_BUS_ADDRESS, else the socket
// $XDG_RUNTIME_DIR/bus when it is one. An invalid address is rejected without
// echoing it, and the runtime socket is still tried. No other transport, entry
// or key is accepted, and nothing here starts a bus.
func sessionBusSocket() (string, string) {
	raw := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if raw != "" {
		if path, ok := oneUnixBusPath(raw); ok {
			return path, ""
		}
	}
	dir := os.Getenv("XDG_RUNTIME_DIR")
	path := filepath.Join(dir, "bus")
	if dir != "" {
		if info, err := os.Stat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
			return path, ""
		}
	}
	rejected := "DBUS_SESSION_BUS_ADDRESS is not a single unix:path= entry"
	switch {
	case raw == "" && dir == "":
		return "", "no DBUS_SESSION_BUS_ADDRESS and no XDG_RUNTIME_DIR"
	case raw == "":
		return "", path + " is not a session bus socket"
	case dir == "":
		return "", rejected + " and XDG_RUNTIME_DIR is unset"
	default:
		return "", rejected + " and " + path + " is not a session bus socket"
	}
}

// oneUnixBusPath parses the one address entry the dial uses, the way godbus
// does: entries split on ';', keys on ',', and the value unescaped by godbus's
// own decoder. It accepts only the unix transport and only a path key.
func oneUnixBusPath(raw string) (string, bool) {
	if strings.Contains(raw, ";") {
		return "", false
	}
	transport, keys, ok := strings.Cut(raw, ":")
	if !ok || transport != "unix" {
		return "", false
	}
	name, value, ok := strings.Cut(keys, "=")
	if !ok || name != "path" || value == "" || strings.Contains(value, ",") {
		return "", false
	}
	path, err := dbus.UnescapeBusAddressValue(value)
	if err != nil || !filepath.IsAbs(path) {
		return "", false
	}
	return path, true
}

// busNameOwnerPID asks the bus at path who owns the broker's name. It dials
// that one local socket itself, so godbus never reads the environment, never
// tries another entry and never starts a bus, and it bounds the handshake and
// the calls.
func busNameOwnerPID(path string) (int, bool, string) {
	conn, err := dialSessionBus(path)
	if err != nil {
		return 0, false, fmt.Sprintf("cannot use session bus %s: %v", path, err)
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), doctorBusTimeout)
	defer cancel()
	bus := conn.BusObject()
	var owner string
	if err := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, broker.BusName).Store(&owner); err != nil {
		var derr dbus.Error
		if errors.As(err, &derr) && derr.Name == "org.freedesktop.DBus.Error.NameHasNoOwner" {
			return 0, false, ""
		}
		return 0, false, fmt.Sprintf("cannot read the owner of %s: %v", broker.BusName, err)
	}
	var pid uint32
	if err := bus.CallWithContext(ctx, "org.freedesktop.DBus.GetConnectionUnixProcessID", 0, owner).Store(&pid); err != nil {
		return 0, false, fmt.Sprintf("cannot read the PID of %s: %v", owner, err)
	}
	return int(pid), true, ""
}

// dialSessionBus connects to the one socket path and authenticates with
// godbus, with a deadline so a socket that never answers cannot hang doctor.
func dialSessionBus(path string) (*dbus.Conn, error) {
	raw, err := net.DialTimeout("unix", path, doctorBusTimeout)
	if err != nil {
		return nil, err
	}
	_ = raw.SetDeadline(time.Now().Add(doctorBusTimeout))
	conn, err := dbus.NewConn(raw)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = raw.SetDeadline(time.Time{})
	return conn, nil
}
