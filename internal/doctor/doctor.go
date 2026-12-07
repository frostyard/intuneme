// Package doctor implements the read-only readiness report behind
// `intuneme doctor` (ADR-0006).
//
// Every check reads real state. An absent path, a path the user may not read
// and a present path are three different results; a loader default or a
// fallback value is never taken for state, and a failed query is never a
// pass. The package runs no sudo, writes no file and records no problem.
package doctor

import (
	"errors"
	"fmt"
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

type Status string

const (
	Pass Status = "pass"
	Warn Status = "warn"
	Fail Status = "fail"
	Skip Status = "skip"
)

type Check struct {
	ID      string `json:"id"`
	Status  Status `json:"status"`
	Message string `json:"message"`
	Fix     string `json:"fix,omitempty"`
}

type Summary struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
	Skip int `json:"skip"`
}

type Report struct {
	Checks  []Check `json:"checks"`
	Summary Summary `json:"summary"`
}

var ErrChecksFailed = errors.New("one or more checks failed")

func (r Report) HasFailure() bool {
	for _, c := range r.Checks {
		if c.Status == Fail {
			return true
		}
	}
	return false
}

func (r Report) TextLines() []string {
	lines := make([]string, 0, len(r.Checks)*2)
	for _, c := range r.Checks {
		lines = append(lines, fmt.Sprintf("%s %s: %s", c.Status, c.ID, c.Message))
		if c.Status != Pass && c.Fix != "" {
			lines = append(lines, "    fix: "+c.Fix)
		}
	}
	return lines
}

const (
	ProxyBroker     = "broker"
	ProxyNotify     = "notify"
	ProxyScreencast = "screencast"
)

type ProxyStatus func(name string) (running bool, detail string)

type Options struct {
	Root        string
	Runner      runner.Runner
	ProxyStatus ProxyStatus
}

var (
	statPath           = os.Stat
	helperPath         = nshelper.Path
	machineHelperPath  = nshelper.MachineHelperPath
	helperConfigPath   = nshelper.ConfigPath
	sudoersRulePath    = "/etc/sudoers.d/intuneme-exec"
	polkitRulePath     = "/etc/polkit-1/rules.d/50-intuneme.rules"
	x11SocketDir       = "/tmp/.X11-unix"
	udevRulesPath      = udev.RulesPath
	udevVideoRulesPath = udev.VideoRulesPath
	hostWaylandSocket  = nspawn.HostWaylandSocket
	hostRuntimeDir     = func() string {
		if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
			return dir
		}
		return fmt.Sprintf("/run/user/%d", os.Getuid())
	}
)
var hostCheckIDs = strings.Fields("host.nspawn host.image-tool host.display host.audio host.config host.rootfs host.helpers host.polkit host.container host.proxies host.udev")

type evaluator struct {
	opts           Options
	report         Report
	cfg            *config.Config
	resolvedRootfs string
	configOK       bool
	containerUp    bool
}

func Run(opts Options) Report {
	if opts.Runner == nil {
		opts.Runner = &runner.SystemRunner{}
	}
	e := &evaluator{opts: opts}
	e.checkNspawn()
	e.checkImageTool()
	e.checkDisplay()
	e.checkAudio()
	e.checkConfig()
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
	e.report.Summary = summarize(e.report.Checks)
	return e.report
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
	e.report.Checks = append(e.report.Checks, Check{
		ID:      id,
		Status:  status,
		Message: message,
		Fix:     fix,
	})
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
func (e *evaluator) checkImageTool() {
	const id = "host.image-tool"
	_, statErr := statPath(filepath.Join(e.opts.Root, "config.toml"))
	afterInit := !errors.Is(statErr, fs.ErrNotExist)
	p, err := puller.Detect(e.opts.Runner)
	if err == nil {
		e.add(id, Pass, fmt.Sprintf("image tool %s is available", p.Name()), "")
		return
	}
	const fix = "install podman, skopeo+umoci, or docker"
	if afterInit {
		e.add(id, Warn, "no image tool found; `intuneme recreate` needs podman, skopeo+umoci, or docker", fix)
		return
	}
	e.add(id, Fail, "no image tool found; `intuneme init` cannot pull the image", fix)
}
func (e *evaluator) checkDisplay() {
	const id = "host.display"
	runtimeDir := hostRuntimeDir()
	var reasons []string
	if display := os.Getenv("WAYLAND_DISPLAY"); display != "" {
		socket := hostWaylandSocket(runtimeDir)
		if isSocket(socket) {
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
			if isSocket(socket) {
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

func localDisplayNumber(display string) (string, bool) {
	m := localDisplayRe.FindStringSubmatch(display)
	if m == nil {
		return "", false
	}
	return m[1], true
}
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
		info, err := statPath(path)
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
func (e *evaluator) checkConfig() {
	const id = "host.config"
	configPath := filepath.Join(e.opts.Root, "config.toml")
	if _, err := statPath(configPath); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			message := fmt.Sprintf("not initialized: %s does not exist", configPath)
			defaultRootfs, absErr := filepath.Abs(filepath.Join(e.opts.Root, "rootfs"))
			if absErr == nil {
				if info, rootfsErr := statPath(defaultRootfs); rootfsErr == nil && info.IsDir() {
					message += fmt.Sprintf("; a leftover rootfs exists at %s", defaultRootfs)
				}
			}
			e.add(id, Warn, message, "intuneme init")
			return
		}
		e.add(id, Fail, fmt.Sprintf("cannot stat %s: %v", configPath, err),
			"fix the permissions on the data root, then run `intuneme doctor` again")
		return
	}
	cfg, err := config.Load(e.opts.Root)
	if err != nil {
		e.add(id, Fail, fmt.Sprintf("%s is invalid: %v", configPath, err),
			fmt.Sprintf("fix %s, then run `intuneme doctor` again", configPath))
		return
	}
	resolved, err := filepath.EvalSymlinks(cfg.RootfsPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.add(id, Warn, fmt.Sprintf("config is valid but rootfs %s is missing", cfg.RootfsPath), "intuneme init")
			return
		}
		e.add(id, Fail, fmt.Sprintf("cannot resolve rootfs %s: %v", cfg.RootfsPath, err),
			"fix the rootfs path permissions, then run `intuneme doctor` again")
		return
	}
	info, err := statPath(resolved)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			e.add(id, Warn, fmt.Sprintf("config is valid but rootfs %s is missing", resolved), "intuneme init")
			return
		}
		e.add(id, Fail, fmt.Sprintf("cannot stat rootfs %s: %v", resolved, err),
			"fix the rootfs path permissions, then run `intuneme doctor` again")
		return
	}
	if !info.IsDir() {
		e.add(id, Warn, fmt.Sprintf("config is valid but rootfs %s is not a directory", resolved), "intuneme init")
		return
	}
	e.cfg = cfg
	e.resolvedRootfs = resolved
	e.configOK = true
	e.add(id, Pass, fmt.Sprintf("config %s is valid and rootfs %s exists", configPath, resolved), "")
}
func (e *evaluator) skipAfterConfig() {
	const reason = "skipped: host.config did not pass"
	const fix = "fix the `host.config` check, then run `intuneme doctor` again"
	for _, id := range hostCheckIDs[5:] {
		e.add(id, Skip, reason, fix)
	}
}
func (e *evaluator) checkRootfs() {
	const id = "host.rootfs"
	info, err := statPath(e.resolvedRootfs)
	if err != nil {
		e.add(id, Warn, fmt.Sprintf("cannot stat rootfs %s: %v", e.resolvedRootfs, err), "intuneme start")
		return
	}
	uid, gid, ok := owner(info)
	if !ok {
		e.add(id, Warn, fmt.Sprintf("cannot read the ownership of rootfs %s", e.resolvedRootfs), "intuneme start")
		return
	}
	mode := info.Mode().Perm()
	if uid == 0 && gid == 0 && mode == 0o755 {
		e.add(id, Pass, fmt.Sprintf("rootfs %s is owned by 0:0 with mode 0755", e.resolvedRootfs), "")
		return
	}
	e.add(id, Warn, fmt.Sprintf("rootfs %s is owned by %d:%d with mode %04o; want 0:0 and 0755",
		e.resolvedRootfs, uid, gid, mode), "intuneme start")
}
func owner(info os.FileInfo) (uid, gid uint32, ok bool) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return stat.Uid, stat.Gid, true
}

func helperProblem(path string) string {
	info, err := statPath(path)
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
func (e *evaluator) checkHelpers() {
	const id = "host.helpers"
	for _, path := range []string{helperPath, machineHelperPath, helperConfigPath} {
		if problem := helperProblem(path); problem != "" {
			e.add(id, Fail, problem, "intuneme start")
			return
		}
	}
	helperCfg, err := nshelper.LoadConfig(helperConfigPath)
	if err != nil {
		e.add(id, Fail, fmt.Sprintf("helper config %s does not load: %v", helperConfigPath, err), "intuneme start")
		return
	}
	ruleStatus, ruleMessage := e.sudoersRuleState()
	if ruleStatus == Fail {
		e.add(id, Fail, ruleMessage, "intuneme start")
		return
	}
	helperRootfs := resolveBestEffort(helperCfg.Rootfs)
	if helperCfg.Machine != e.cfg.MachineName || helperRootfs != e.resolvedRootfs || int(helperCfg.UID) != e.cfg.HostUID {
		e.add(id, Warn, fmt.Sprintf("helper config serves machine %q at rootfs %s for uid %d; this root expects machine %q at %s for uid %d",
			helperCfg.Machine, helperRootfs, helperCfg.UID, e.cfg.MachineName, e.resolvedRootfs, e.cfg.HostUID),
			fmt.Sprintf("intuneme start --root %s", e.opts.Root))
		return
	}
	if ruleStatus == Warn {
		e.add(id, Warn, ruleMessage, "intuneme start")
		return
	}
	e.add(id, Pass, "both helpers and the sudoers rule are installed for this root", "")
}
func (e *evaluator) sudoersRuleState() (Status, string) {
	info, err := statPath(sudoersRulePath)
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
func (e *evaluator) checkPolkit() {
	const id = "host.polkit"
	info, err := statPath(polkitRulePath)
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
func (e *evaluator) checkContainer() {
	const id = "host.container"
	e.containerUp = nspawn.IsRunning(e.opts.Runner, e.cfg.MachineName)
	if e.containerUp {
		e.add(id, Pass, fmt.Sprintf("container %s is running", e.cfg.MachineName), "")
		return
	}
	e.add(id, Warn, fmt.Sprintf("container %s is not running", e.cfg.MachineName), "intuneme start")
}
func (e *evaluator) checkProxies() {
	const id = "host.proxies"
	names := enabledProxies(e.cfg)
	if len(names) == 0 {
		e.add(id, Skip, "no proxy is enabled", "enable one with `intuneme config broker-proxy enable`")
		return
	}
	if !e.containerUp {
		e.add(id, Skip, "skipped: the container is not running", "intuneme start")
		return
	}
	if e.opts.ProxyStatus == nil {
		e.add(id, Warn, "cannot query the proxies: no status function is available", "intuneme status")
		return
	}
	var notRunning []string
	for _, name := range names {
		running, detail := e.opts.ProxyStatus(name)
		if !running {
			if detail == "" {
				detail = "not running"
			}
			notRunning = append(notRunning, fmt.Sprintf("%s proxy (%s)", name, detail))
		}
	}
	if len(notRunning) == 0 {
		e.add(id, Pass, fmt.Sprintf("enabled proxies are running: %s", strings.Join(names, ", ")), "")
		return
	}
	e.add(id, Warn, "not running: "+strings.Join(notRunning, "; "), "intuneme start")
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
func (e *evaluator) checkUdev() {
	const id = "host.udev"
	if !e.containerUp {
		e.add(id, Skip, "skipped: the container is not running", "intuneme start")
		return
	}
	var missing []string
	for _, path := range []string{udevRulesPath(), udevVideoRulesPath()} {
		info, err := statPath(path)
		switch {
		case err != nil:
			missing = append(missing, fmt.Sprintf("%s: %v", path, err))
		case !info.Mode().IsRegular():
			missing = append(missing, fmt.Sprintf("%s is not a regular file", path))
		}
	}
	if len(missing) == 0 {
		e.add(id, Pass, "YubiKey and video udev rules are installed", "")
		return
	}
	e.add(id, Warn, "udev rules are not installed: "+strings.Join(missing, "; "), "intuneme udev install")
}
func isSocket(path string) bool {
	info, err := statPath(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}
func resolveBestEffort(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
