// Package doctor implements the read-only readiness report behind
// `intuneme doctor` (ADR-0006).
//
// Every check reads real state. An absent path, a path the user may not read
// and a present path are three different results; a loader default or a
// fallback value is never taken for state, and a failed query is never a
// pass. The package runs no sudo, runs only read commands, writes no file and
// records no problem. It registers no command: P1-S1b adds that.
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
	"github.com/frostyard/intuneme/internal/nshelper"
	"github.com/frostyard/intuneme/internal/nspawn"
	"github.com/frostyard/intuneme/internal/prereq"
	"github.com/frostyard/intuneme/internal/puller"
	"github.com/frostyard/intuneme/internal/runner"
	"github.com/frostyard/intuneme/internal/udev"
)

// Status is a check's outcome.
type Status string

const (
	Pass Status = "pass"
	Warn Status = "warn"
	Fail Status = "fail"
	Skip Status = "skip"
)

// Check is one reported check. The fix is empty on a pass and non-empty on
// every other status, so the JSON form has the fix key only when there is one.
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

// Report is the whole result. Checks keeps the fixed order of the plan.
type Report struct {
	Checks  []Check `json:"checks"`
	Summary Summary `json:"summary"`
}

// HasFailure reports whether any check failed, which sets the exit status.
func (r Report) HasFailure() bool {
	for _, c := range r.Checks {
		if c.Status == Fail {
			return true
		}
	}
	return false
}

// TextLines is the text form: one line per check (status, ID, message) and,
// under every check that did not pass, one line of two spaces, `fix: ` and the
// fix.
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

// ProxyState is a proxy's observed state. Unknown is not a stopped proxy: the
// adapter could not ask, such as when there is no session bus to look at.
type ProxyState string

const (
	ProxyRunning ProxyState = "running"
	ProxyStopped ProxyState = "not running"
	ProxyUnknown ProxyState = "unknown"
)

// ProxyStatus answers for one proxy only. The evaluator asks about enabled
// proxies and nothing else.
type ProxyStatus func(name string) (state ProxyState, detail string)

// File is the open config.toml the evaluator reads. *os.File implements it; a
// test can hand back a handle whose read fails, so a failed read is exercised
// without a race on the path.
type File interface {
	io.Reader
	io.Closer
	Stat() (os.FileInfo, error)
}

// Options are the evaluator's inputs, each replaceable by a test.
type Options struct {
	// Root is the intuneme data root holding config.toml.
	Root string
	// Runner runs the read-only machine query and answers LookPath.
	Runner runner.Runner
	// Stat stats a host path. A test gives EACCES or another error here.
	Stat func(path string) (os.FileInfo, error)
	// Open opens <root>/config.toml once. The evaluator reads the state file
	// from the returned descriptor and never loads the path again.
	Open func(path string) (File, error)
	// ProxyStatus reports one proxy. It is called only for an enabled proxy
	// while the container runs.
	ProxyStatus ProxyStatus
}

// The host check IDs, in the order the report prints them.
var hostCheckIDs = []string{
	"host.nspawn",
	"host.image-tool",
	"host.display",
	"host.audio",
	"host.config",
	"host.rootfs",
	"host.helpers",
	"host.polkit",
	"host.container",
	"host.proxies",
	"host.udev",
}

// The path and function seams a test replaces. Only tests write them.
var (
	helperPath         = nshelper.Path
	machineHelperPath  = nshelper.MachineHelperPath
	helperConfigPath   = nshelper.ConfigPath
	sudoersRulePath    = "/etc/sudoers.d/intuneme-exec"
	polkitRulePath     = "/etc/polkit-1/rules.d/50-intuneme.rules"
	x11SocketDir       = "/tmp/.X11-unix"
	udevRulesPath      = udev.RulesPath
	udevVideoRulesPath = udev.VideoRulesPath
	hostWaylandSocket  = nspawn.HostWaylandSocket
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
	containerUp    bool
	containerDown  string
}

// Run evaluates every host check and returns the report.
func Run(opts Options) Report {
	if opts.Runner == nil {
		opts.Runner = &runner.SystemRunner{}
	}
	if opts.Stat == nil {
		opts.Stat = os.Stat
	}
	if opts.Open == nil {
		opts.Open = openConfig
	}
	e := &evaluator{opts: opts}
	// The config is evaluated first because `host.image-tool` needs to know
	// whether this host is initialized; the report still prints the checks in
	// the plan's order, which is the add order below.
	e.loadConfig()
	e.checkNspawn()
	e.checkImageTool()
	e.checkDisplay()
	e.checkAudio()
	e.add("host.config", e.configStatus, e.configMessage, e.configFix)
	if e.configOK {
		e.checkRootfs()
		e.checkHelpers()
		e.checkPolkit()
		e.checkContainer()
		e.checkProxies()
		e.checkUdev()
	} else {
		e.skipAfterConfig()
	}
	return Report{Checks: e.checks, Summary: summarize(e.checks)}
}

// openConfig opens the state file without blocking on a wrong file type: a
// FIFO with no writer would block a plain open. The descriptor is statted
// before it is read, so a non-regular file is a reported failure.
func openConfig(path string) (File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	return f, nil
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
// errors and falls back to defaults: a state check must not report a default
// as the state on disk. Not-exist on open is absent; any other open, stat or
// read error is that error, never absent and never defaults.
func (e *evaluator) loadConfig() {
	path := filepath.Join(e.opts.Root, "config.toml")
	f, err := e.opts.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.configStatus = Warn
			e.configMessage = fmt.Sprintf("not initialized: %s does not exist", path)
			if leftover := e.leftoverRootfs(); leftover != "" {
				e.configMessage += fmt.Sprintf("; a leftover rootfs exists at %s", leftover)
			}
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

// configNotReady reports a readable, valid config whose rootfs is not there:
// the host is not initialized, so the checks that need the rootfs skip.
func (e *evaluator) configNotReady(message string) {
	e.configStatus = Warn
	e.configMessage = message
	e.configFix = "intuneme init"
}

// leftoverRootfs names the default rootfs path when a directory sits there
// without a config, which `intuneme init` left behind before it wrote one.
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

func (e *evaluator) skipAfterConfig() {
	const reason = "skipped: host.config did not pass"
	const fix = "fix the `host.config` check, then run `intuneme doctor` again"
	for _, id := range hostCheckIDs[5:] {
		e.add(id, Skip, reason, fix)
	}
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

// checkImageTool fails before init, when the image cannot be pulled, and only
// warns once the host is initialized: `recreate` needs a tool, `start` does
// not.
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

// checkDisplay requires a real local session. It never takes
// nspawn.HostDisplay's `:0` fallback for state: the display variable must name
// a socket that exists, and a remote display is never a local session even
// when a local X socket happens to exist.
func (e *evaluator) checkDisplay() {
	const id = "host.display"
	runtimeDir := hostRuntimeDir()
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

// hostRuntimeDir is the directory the session's sockets live in. It falls back
// to the login user's runtime directory when the variable is unset, which is
// the same directory a login session sets.
func hostRuntimeDir() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir
	}
	return fmt.Sprintf("/run/user/%d", os.Getuid())
}

var localDisplayRe = regexp.MustCompile(`^:([0-9]+)(?:\.[0-9]+)?$`)

// localDisplayNumber returns the X display number of a local DISPLAY value.
// `otherhost:0` and `localhost:10.0` are not local: only a bare `:N` names the
// host's own /tmp/.X11-unix socket.
func localDisplayNumber(display string) (string, bool) {
	m := localDisplayRe.FindStringSubmatch(display)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// checkAudio looks for a PipeWire or PulseAudio socket in the host's
// $XDG_RUNTIME_DIR, which the container binds. A missing socket is a warn: the
// container runs without audio.
func (e *evaluator) checkAudio() {
	const id = "host.audio"
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		e.add(id, Warn, "XDG_RUNTIME_DIR is not set; cannot check for a PipeWire or PulseAudio socket",
			"log in to a graphical session with XDG_RUNTIME_DIR set")
		return
	}
	candidates := []string{
		filepath.Join(runtimeDir, "pipewire-0"),
		filepath.Join(runtimeDir, "pulse", "native"),
	}
	var problems []string
	for _, path := range candidates {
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

// checkRootfs wants the resolved rootfs to be a directory owned by 0:0 with
// permission bits 0755 and no setuid, setgid or sticky bit. `start` reconciles
// exactly that, so a warn with that fix is enough.
func (e *evaluator) checkRootfs() {
	const id = "host.rootfs"
	info, err := e.opts.Stat(e.resolvedRootfs)
	if err != nil {
		e.add(id, Warn, fmt.Sprintf("cannot stat rootfs %s: %v", e.resolvedRootfs, err), "intuneme start")
		return
	}
	if !info.IsDir() {
		e.add(id, Warn, fmt.Sprintf("rootfs %s is not a directory", e.resolvedRootfs), "intuneme start")
		return
	}
	uid, gid, ok := owner(info)
	if !ok {
		e.add(id, Warn, fmt.Sprintf("cannot read the ownership of rootfs %s", e.resolvedRootfs), "intuneme start")
		return
	}
	mode := info.Mode()
	if uid == 0 && gid == 0 && mode.Perm() == 0o755 && mode&specialModeBits == 0 {
		e.add(id, Pass, fmt.Sprintf("rootfs %s is owned by 0:0 with mode 0755", e.resolvedRootfs), "")
		return
	}
	e.add(id, Warn, fmt.Sprintf("rootfs %s is owned by %d:%d with mode %s; want 0:0 and 0755",
		e.resolvedRootfs, uid, gid, modeString(mode)), "intuneme start")
}

// specialModeBits are the setuid, setgid and sticky bits, which a rootfs must
// not carry.
const specialModeBits = os.ModeSetuid | os.ModeSetgid | os.ModeSticky

// modeString renders the permissions the way chmod spells them, special bits
// included, so a message shows 02755 rather than 0755.
func modeString(mode os.FileMode) string {
	perm := uint32(mode.Perm())
	if mode&os.ModeSetuid != 0 {
		perm |= 0o4000
	}
	if mode&os.ModeSetgid != 0 {
		perm |= 0o2000
	}
	if mode&os.ModeSticky != 0 {
		perm |= 0o1000
	}
	return fmt.Sprintf("%04o", perm)
}

func owner(info os.FileInfo) (uid, gid uint32, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return stat.Uid, stat.Gid, true
}

// unsafeHelperProblem reports what is wrong with one installed helper file, or
// "" when it is a root-owned regular file that others cannot write. It stats
// only: sudoers.IsInstalled reads a denied stat as absent, which would report
// a rule this user may not read as a missing one.
func (e *evaluator) unsafeHelperProblem(path string) string {
	info, err := e.opts.Stat(path)
	if err != nil {
		return fmt.Sprintf("cannot stat %s: %v", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Sprintf("%s is not a regular file", path)
	}
	uid, _, ok := owner(info)
	if !ok {
		return fmt.Sprintf("cannot read the ownership of %s", path)
	}
	if uid != 0 {
		return fmt.Sprintf("%s is owned by uid %d, not root", path, uid)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Sprintf("%s is group- or world-writable", path)
	}
	return ""
}

// checkHelpers reports the helper files, their baked config and the sudoers
// rule independently: the status is the worst condition found and the message
// names every one of them, so a helper config for another root never hides a
// rule this user may not read. A rule this user may not stat is a warn, not a
// failure.
func (e *evaluator) checkHelpers() {
	const id = "host.helpers"
	var failParts, warnParts []string
	filesOK := true
	for _, path := range []string{helperPath, machineHelperPath, helperConfigPath} {
		if problem := e.unsafeHelperProblem(path); problem != "" {
			failParts = append(failParts, problem)
			filesOK = false
		}
	}

	// LoadConfig opens the path again, so it runs only after the stat above
	// called it a regular file: opening a FIFO or a device would block.
	mismatched := false
	if filesOK {
		helperCfg, err := nshelper.LoadConfig(helperConfigPath)
		if err != nil {
			failParts = append(failParts, fmt.Sprintf("helper config %s does not load: %v", helperConfigPath, err))
		} else if mismatch := e.helperMismatch(helperCfg); mismatch != "" {
			warnParts = append(warnParts, mismatch)
			mismatched = true
		}
	}

	switch status, message := e.sudoersRuleState(); status {
	case Fail:
		failParts = append(failParts, message)
	case Warn:
		warnParts = append(warnParts, message)
	}

	parts := append(append([]string{}, failParts...), warnParts...)
	switch {
	case len(failParts) > 0:
		e.add(id, Fail, strings.Join(parts, "; "), "intuneme start")
	case len(warnParts) > 0:
		fix := "intuneme start"
		if mismatched {
			fix = fmt.Sprintf("intuneme start --root %s", e.opts.Root)
		}
		e.add(id, Warn, strings.Join(parts, "; "), fix)
	default:
		e.add(id, Pass, "both helpers and the sudoers rule are installed for this root", "")
	}
}

// helperMismatch returns a message when the helper config serves another
// machine, rootfs or UID than this root's config, and "" when it matches.
func (e *evaluator) helperMismatch(helperCfg *nshelper.Config) string {
	if e.cfg == nil {
		return ""
	}
	helperRootfs := resolveBestEffort(helperCfg.Rootfs)
	if helperCfg.Machine == e.cfg.MachineName && helperRootfs == e.resolvedRootfs &&
		int(helperCfg.UID) == e.cfg.HostUID {
		return ""
	}
	return fmt.Sprintf("helper config serves machine %q at rootfs %s for uid %d; this root expects machine %q at %s for uid %d",
		helperCfg.Machine, helperRootfs, helperCfg.UID, e.cfg.MachineName, e.resolvedRootfs, e.cfg.HostUID)
}

// sudoersRuleState reports the host sudoers rule as present, absent or not
// readable by this user. An absent rule fails, an unreadable one only warns.
func (e *evaluator) sudoersRuleState() (Status, string) {
	info, err := e.opts.Stat(sudoersRulePath)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return Fail, fmt.Sprintf("sudoers rule %s is missing", sudoersRulePath)
		case errors.Is(err, fs.ErrPermission):
			return Warn, fmt.Sprintf("sudoers rule %s could not be read: %v", sudoersRulePath, err)
		default:
			return Fail, fmt.Sprintf("cannot stat sudoers rule %s: %v", sudoersRulePath, err)
		}
	}
	if !info.Mode().IsRegular() {
		return Fail, fmt.Sprintf("sudoers rule %s is not a regular file", sudoersRulePath)
	}
	return Pass, ""
}

// checkPolkit reports the host polkit rule. A rule this user may not read is a
// skip with that reason: the check cannot tell whether it is there.
func (e *evaluator) checkPolkit() {
	const id = "host.polkit"
	info, err := e.opts.Stat(polkitRulePath)
	if err != nil {
		switch {
		case errors.Is(err, fs.ErrNotExist):
			e.add(id, Fail, fmt.Sprintf("polkit rule %s is missing", polkitRulePath), "intuneme start")
		case errors.Is(err, fs.ErrPermission):
			e.add(id, Skip, fmt.Sprintf("polkit rule %s could not be read: %v", polkitRulePath, err),
				"run `intuneme doctor` as a user that may read /etc/polkit-1/rules.d")
		default:
			e.add(id, Fail, fmt.Sprintf("cannot stat polkit rule %s: %v", polkitRulePath, err), "intuneme start")
		}
		return
	}
	if !info.Mode().IsRegular() {
		e.add(id, Fail, fmt.Sprintf("polkit rule %s is not a regular file", polkitRulePath), "intuneme start")
		return
	}
	e.add(id, Pass, fmt.Sprintf("polkit rule %s is installed", polkitRulePath), "")
}

// checkContainer queries the machine state once. An unknown machine is a
// stopped container; any other query failure keeps its error, so a broken
// machinectl is never reported as "not running".
func (e *evaluator) checkContainer() {
	const id = "host.container"
	out, err := e.opts.Runner.Run("machinectl", "show", e.cfg.MachineName)
	switch {
	case err == nil:
		e.containerUp = true
		e.add(id, Pass, fmt.Sprintf("container %s is running", e.cfg.MachineName), "")
	case machineUnknown(out):
		e.containerDown = fmt.Sprintf("the container %s is not running", e.cfg.MachineName)
		e.add(id, Warn, e.containerDown, "intuneme start")
	default:
		e.containerDown = fmt.Sprintf("cannot query container %s: %v", e.cfg.MachineName, err)
		if detail := strings.TrimSpace(string(out)); detail != "" {
			e.containerDown += fmt.Sprintf(" (%s)", detail)
		}
		e.add(id, Warn, e.containerDown, "intuneme start")
	}
}

// machineUnknown reports whether machinectl's output says the machine is not
// registered: systemd prints "No machine '<name>' known", and a stopped
// machine's unit may report "is not running". Any other failure is a query
// error, not a stopped container.
func machineUnknown(out []byte) bool {
	text := string(out)
	return strings.Contains(text, "No machine") ||
		strings.Contains(text, "is not running") ||
		strings.Contains(text, "not found")
}

// checkProxies asks each enabled proxy about itself and never asks about a
// disabled one or the broker when the broker proxy is off. While the machine
// runs, `start` returns early, so the fix is stop and then start.
func (e *evaluator) checkProxies() {
	const id = "host.proxies"
	names := enabledProxies(e.cfg)
	if len(names) == 0 {
		e.add(id, Skip, "no proxy is enabled", "enable one with `intuneme config broker-proxy enable`")
		return
	}
	if !e.containerUp {
		e.add(id, Skip, "skipped: "+e.containerDown, "intuneme start")
		return
	}
	if e.opts.ProxyStatus == nil {
		e.add(id, Warn, "cannot query the proxies: no status function is available", "intuneme status")
		return
	}
	var notRunning []string
	for _, name := range names {
		state, detail := e.opts.ProxyStatus(name)
		if state == ProxyRunning {
			continue
		}
		notRunning = append(notRunning, proxyProblem(name, state, detail))
	}
	if len(notRunning) == 0 {
		e.add(id, Pass, fmt.Sprintf("enabled proxies are running: %s", strings.Join(names, ", ")), "")
		return
	}
	e.add(id, Warn, "not running: "+strings.Join(notRunning, "; "), "intuneme stop, then intuneme start")
}

func proxyProblem(name string, state ProxyState, detail string) string {
	var problem string
	switch state {
	case ProxyStopped:
		problem = fmt.Sprintf("%s proxy is not running", name)
	case ProxyUnknown:
		problem = fmt.Sprintf("%s proxy state is unknown", name)
	default:
		problem = fmt.Sprintf("%s proxy state is %q", name, state)
	}
	if detail != "" {
		problem += ": " + detail
	}
	return problem
}

func enabledProxies(cfg *config.Config) []string {
	var names []string
	if cfg.BrokerProxy {
		names = append(names, ProxyBroker)
	}
	if cfg.NotifyProxy {
		names = append(names, ProxyNotify)
	}
	if cfg.ScreencastProxy {
		names = append(names, ProxyScreencast)
	}
	return names
}

// checkUdev reports the two host udev rule files the container needs.
func (e *evaluator) checkUdev() {
	const id = "host.udev"
	if !e.containerUp {
		e.add(id, Skip, "skipped: "+e.containerDown, "intuneme start")
		return
	}
	var problems []string
	for _, path := range []string{udevRulesPath(), udevVideoRulesPath()} {
		info, err := e.opts.Stat(path)
		switch {
		case err != nil:
			problems = append(problems, fmt.Sprintf("%s: %v", path, err))
		case !info.Mode().IsRegular():
			problems = append(problems, fmt.Sprintf("%s is not a regular file", path))
		}
	}
	if len(problems) == 0 {
		e.add(id, Pass, "YubiKey and video udev rules are installed", "")
		return
	}
	e.add(id, Warn, "udev rules are not installed: "+strings.Join(problems, "; "), "intuneme udev install")
}

func (e *evaluator) isSocket(path string) bool {
	info, err := e.opts.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func resolveBestEffort(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
