// Package doctor implements the read-only readiness report behind
// `intuneme doctor` (ADR-0006). Every check reads real state: an absent path,
// one the user may not read and a present one are three results, a loader
// default is never taken for state, and a failed query is never a pass. The
// package runs no sudo, writes no file and records no problem. This step holds
// the report and the first 5 host checks; P1-S1a2 adds the other 6 and P1-S1b
// the command.
package doctor

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/frostyard/intuneme/internal/config"
	"github.com/frostyard/intuneme/internal/nspawn"
	"github.com/frostyard/intuneme/internal/prereq"
	"github.com/frostyard/intuneme/internal/puller"
	"github.com/frostyard/intuneme/internal/runner"
)

// Status is a check's outcome.
type Status string

const (
	Pass Status = "pass"
	Warn Status = "warn"
	Fail Status = "fail"
	Skip Status = "skip"
)

// Check is one check. The fix is empty on a pass, so its key appears only then.
type Check struct {
	ID      string `json:"id"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

// Summary counts the checks by status.
type Summary struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

// Report is the whole result. Checks keeps the plan's fixed order.
type Report struct {
	Checks  []Check `json:"checks"`
	Summary Summary `json:"summary"`
}

// TextLines is the text form: status, ID and message per check, then under
// every check that did not pass a line of two spaces, `fix: ` and the fix.
func (r Report) TextLines() []string {
	lines := make([]string, 0, len(r.Checks)*2)
	for _, c := range r.Checks {
		lines = append(lines, fmt.Sprintf("%s %s: %s", c.Status, c.ID, c.Message))
		if c.Status != Pass && c.Fix != "" {
			lines = append(lines, "  fix: "+c.Fix)
		}
	}
	return lines
}

// The proxy names, matching the config keys and the `intuneme config` verbs.
const (
	ProxyBroker     = "broker"
	ProxyNotify     = "notify"
	ProxyScreencast = "screencast"
)

// ProxyState is a proxy's state. Unknown is not stopped: the adapter could not ask.
type ProxyState string

const (
	ProxyRunning ProxyState = "running"
	ProxyStopped ProxyState = "not running"
	ProxyUnknown ProxyState = "unknown"
)

// ProxyStatus answers for one proxy only, and only for an enabled one.
type ProxyStatus func(name string) (state ProxyState, detail string)

// File is the open config.toml. A test can hand back a handle whose read fails.
type File interface {
	io.Reader
	io.Closer
	Stat() (os.FileInfo, error)
}

// Options are the evaluator's inputs, each replaceable by a test.
type Options struct {
	Root   string // the intuneme data root holding config.toml
	Runner runner.Runner
	Stat   func(path string) (os.FileInfo, error) // a test gives EACCES here
	// Open opens <root>/config.toml once, and the state comes from that
	// descriptor: the path is never loaded again.
	Open        func(path string) (File, error)
	ProxyStatus ProxyStatus // reports one proxy, only while the container runs
}

// The path and function seams a test replaces. Only tests write them.
var (
	x11SocketDir      = "/tmp/.X11-unix"
	hostWaylandSocket = nspawn.HostWaylandSocket
)

type evaluator struct {
	opts           Options
	checks         []Check
	cfg            *config.Config
	resolvedRootfs string
	configOK       bool
	configStatus   Status
	configMessage  string
	configFix      string
}

// Run evaluates the host checks and returns them in the plan's order.
func Run(opts Options) Report {
	if opts.Runner == nil {
		opts.Runner = &runner.SystemRunner{}
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.Open == nil {
		// O_NONBLOCK so a FIFO with no writer cannot block the open; the
		// descriptor is statted before it is read.
		opts.Open = func(path string) (File, error) {
			return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		}
	}
	e := &evaluator{opts: opts}
	// The config is evaluated first because host.image-tool needs to know
	// whether the host is initialized; the report still keeps the plan's order.
	e.loadConfig()
	e.checkNspawn()
	e.checkImageTool()
	e.checkDisplay()
	e.checkAudio()
	e.add("host.config", e.configStatus, e.configMessage, e.configFix)
	return Report{Checks: e.checks, Summary: summarize(e.checks)}
}

func summarize(checks []Check) Summary {
	var s Summary
	for _, c := range checks {
		switch c.Status {
		case Pass:
			s.Pass++
		case Warn:
			s.Warn++
		case Fail:
			s.Fail++
		case Skip:
			s.Skip++
		}
	}
	return s
}

func (e *evaluator) add(id string, status Status, message, fix string) {
	e.checks = append(e.checks, Check{ID: id, Status: status, Message: message, Fix: fix})
}

// loadConfig reads <root>/config.toml once, from the descriptor it opened, and
// decodes those bytes. It never calls config.Load, whose second stat ignores
// errors and falls back to defaults. Not-exist on open is absent; any other
// error is that error, never absent and never a default.
func (e *evaluator) loadConfig() {
	path := filepath.Join(e.opts.Root, "config.toml")
	f, err := e.opts.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			message := fmt.Sprintf("not initialized: %s does not exist", path)
			if leftover := e.leftoverRootfs(); leftover != "" {
				message += fmt.Sprintf("; a leftover rootfs exists at %s", leftover)
			}
			e.configStatus = Warn
			e.configMessage = message
			e.configFix = "intuneme init"
			return
		}
		e.configFail(fmt.Sprintf("cannot open %s: %v", path, err),
			"fix the permissions on the data root, then run `intuneme doctor` again")
		return
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		e.configFail(fmt.Sprintf("cannot stat %s: %v", path, err),
			"fix the permissions on the data root, then run `intuneme doctor` again")
		return
	}
	if !info.Mode().IsRegular() {
		e.configFail(fmt.Sprintf("%s is not a regular file", path),
			fmt.Sprintf("replace %s with a regular file or remove it, then run `intuneme doctor` again", path))
		return
	}
	data, err := io.ReadAll(f)
	if err != nil {
		e.configFail(fmt.Sprintf("cannot read %s: %v", path, err),
			fmt.Sprintf("fix %s, then run `intuneme doctor` again", path))
		return
	}
	cfg, err := config.Decode(e.opts.Root, data)
	if err != nil {
		e.configFail(fmt.Sprintf("%s is invalid: %v", path, err),
			fmt.Sprintf("fix %s, then run `intuneme doctor` again", path))
		return
	}
	resolved, err := filepath.EvalSymlinks(cfg.RootfsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.configNotReady(fmt.Sprintf("config is valid but rootfs %s is missing", cfg.RootfsPath))
			return
		}
		e.configFail(fmt.Sprintf("cannot resolve rootfs %s: %v", cfg.RootfsPath, err),
			"fix the rootfs path permissions, then run `intuneme doctor` again")
		return
	}
	if _, err := e.opts.Stat(resolved); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.configNotReady(fmt.Sprintf("config is valid but rootfs %s is missing", resolved))
			return
		}
		e.configFail(fmt.Sprintf("cannot stat rootfs %s: %v", resolved, err),
			"fix the rootfs path permissions, then run `intuneme doctor` again")
		return
	}
	e.cfg = cfg
	e.resolvedRootfs = resolved
	e.configOK = true
	e.configStatus = Pass
	e.configMessage = fmt.Sprintf("config %s is valid and rootfs %s exists", path, resolved)
}

func (e *evaluator) configFail(message, fix string) {
	e.configStatus = Fail
	e.configMessage = message
	e.configFix = fix
}

// configNotReady is a valid config without a rootfs: nothing is initialized.
func (e *evaluator) configNotReady(message string) {
	e.configStatus = Warn
	e.configMessage = message
	e.configFix = "intuneme init"
}

// leftoverRootfs names a default rootfs directory left behind without a config.
func (e *evaluator) leftoverRootfs() string {
	rootfs, err := filepath.Abs(filepath.Join(e.opts.Root, "rootfs"))
	if err != nil {
		return ""
	}
	info, err := e.opts.Stat(rootfs)
	if err != nil || !info.IsDir() {
		return ""
	}
	return rootfs
}

func (e *evaluator) checkNspawn() {
	const id = "host.nspawn"
	if errs := prereq.Check(e.opts.Runner); len(errs) > 0 {
		parts := make([]string, 0, len(errs))
		for _, err := range errs {
			parts = append(parts, err.Error())
		}
		e.add(id, Fail, strings.Join(parts, "; "), "install the `systemd-container` package")
		return
	}
	e.add(id, Pass, "systemd-nspawn and machinectl are installed", "")
}

// checkImageTool fails before init and warns after: recreate needs a tool.
func (e *evaluator) checkImageTool() {
	const id = "host.image-tool"
	const fix = "install podman, skopeo+umoci, or docker"
	p, err := puller.Detect(e.opts.Runner)
	if err == nil {
		e.add(id, Pass, fmt.Sprintf("image tool %s is available", p.Name()), "")
		return
	}
	if e.configOK {
		e.add(id, Warn, "no image tool found; `intuneme recreate` needs podman, skopeo+umoci, or docker", fix)
		return
	}
	e.add(id, Fail, "no image tool found; `intuneme init` cannot pull the image", fix)
}

// checkDisplay requires a real local session and never takes
// nspawn.HostDisplay's `:0` fallback: the variable must name a socket, and a
// remote display is not local even when a local X socket exists.
func (e *evaluator) checkDisplay() {
	const id = "host.display"
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	var reasons []string
	if display := os.Getenv("WAYLAND_DISPLAY"); display != "" {
		socket := hostWaylandSocket(runtimeDir)
		if e.isSocket(socket) {
			e.add(id, Pass, fmt.Sprintf("Wayland session socket %s exists", socket), "")
			return
		}
		reasons = append(reasons, fmt.Sprintf("WAYLAND_DISPLAY=%s but %s is not a socket", display, socket))
	} else {
		reasons = append(reasons, "WAYLAND_DISPLAY is not set")
	}
	if display := os.Getenv("DISPLAY"); display != "" {
		number, local := localDisplayNumber(display)
		if local {
			socket := filepath.Join(x11SocketDir, "X"+number)
			if e.isSocket(socket) {
				e.add(id, Pass, fmt.Sprintf("X11 display %s socket %s exists", display, socket), "")
				return
			}
			reasons = append(reasons, fmt.Sprintf("DISPLAY=%s but %s is not a socket", display, socket))
		} else {
			reasons = append(reasons, fmt.Sprintf("DISPLAY=%s is not a local display", display))
		}
	} else {
		reasons = append(reasons, "DISPLAY is not set")
	}
	e.add(id, Fail, "no real graphical session: "+strings.Join(reasons, "; "),
		"log in to a graphical session and run `intuneme doctor` there")
}

var localDisplayRe = regexp.MustCompile(`^:([0-9]+)(?:\.[0-9]+)?$`)

// localDisplayNumber returns the number of a local DISPLAY value: only a bare
// `:N` names the host's own /tmp/.X11-unix socket.
func localDisplayNumber(display string) (string, bool) {
	m := localDisplayRe.FindStringSubmatch(display)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// checkAudio looks for a PipeWire or PulseAudio socket in $XDG_RUNTIME_DIR.
func (e *evaluator) checkAudio() {
	const id = "host.audio"
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		e.add(id, Warn, "XDG_RUNTIME_DIR is not set; cannot check for a PipeWire or PulseAudio socket",
			"log in to a graphical session with XDG_RUNTIME_DIR set")
		return
	}
	var problems []string
	for _, path := range []string{filepath.Join(runtimeDir, "pipewire-0"), filepath.Join(runtimeDir, "pulse", "native")} {
		info, err := e.opts.Stat(path)
		switch {
		case err == nil && info.Mode()&os.ModeSocket != 0:
			e.add(id, Pass, fmt.Sprintf("audio socket %s exists", path), "")
			return
		case err == nil:
			problems = append(problems, fmt.Sprintf("%s is not a socket", path))
		case errors.Is(err, fs.ErrNotExist):
			problems = append(problems, fmt.Sprintf("%s does not exist", path))
		default:
			problems = append(problems, fmt.Sprintf("%s could not be read: %v", path, err))
		}
	}
	e.add(id, Warn, "no PipeWire or PulseAudio socket: "+strings.Join(problems, "; "),
		"start PipeWire or PulseAudio in the graphical session")
}

func (e *evaluator) isSocket(path string) bool {
	info, err := e.opts.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}
