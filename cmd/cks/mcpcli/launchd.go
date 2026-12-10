package mcpcli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultLabelPrefix       = "knowledge-system"
	caffeinatePath           = "/usr/bin/caffeinate"
	launchAgentsDir          = "Library/LaunchAgents"
	defaultWatchdogInterval  = time.Minute
	defaultLinkAgentInterval = 20 * time.Second
	throttleInterval         = 10 * time.Second

	launchctlPath   = "/bin/launchctl"
	runnerTimeout   = 15 * time.Second
	unloadTimeout   = 10 * time.Second
	unloadInterval  = 250 * time.Millisecond
	bootstrapTries  = 5
	bootstrapDelay  = time.Second
	pmsetPath       = "/usr/bin/pmset"
	acProfile       = "AC Power"
	recoverTimeout  = 90 * time.Second
	recoverInterval = 2 * time.Second
	recoverCooldown = 5 * time.Minute
	dependencyWait  = 60 * time.Second
	recoverFile     = "recover-state.json"
	linkInterval    = 20 * time.Second
	disconnectGrace = 2 * time.Minute
	linkStateFile   = "network-state.json"
)

type cmdRunner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, runnerTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("run %s %s: %w", name, strings.Join(args, " "), err)
	}
	return string(out), nil
}

type launchdController struct {
	Runner        cmdRunner
	UID           int
	Sleep         func(time.Duration)
	UnloadTimeout time.Duration
}

func (c launchdController) sleep(d time.Duration) {
	if c.Sleep != nil {
		c.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (c launchdController) Replace(ctx context.Context, label, plistPath string) error {
	if err := c.Bootout(ctx, label); err != nil {
		return err
	}
	if err := c.waitUnloaded(ctx, label); err != nil {
		return err
	}
	var err error
	for attempt := 0; attempt < bootstrapTries; attempt++ {
		if attempt > 0 {
			c.sleep(bootstrapDelay)
		}
		if err = c.Bootstrap(ctx, plistPath); err == nil {
			return nil
		}
	}
	return fmt.Errorf("load %s after %d attempts: %w", label, bootstrapTries, err)
}

func (c launchdController) waitUnloaded(ctx context.Context, label string) error {
	timeout := c.UnloadTimeout
	if timeout <= 0 {
		timeout = unloadTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		loaded, err := c.Loaded(ctx, label)
		if err != nil {
			return err
		}
		if !loaded {
			return nil
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return fmt.Errorf("%s is still loaded %s after bootout", label, timeout)
		}
		c.sleep(unloadInterval)
	}
}

func (c launchdController) Domain() string { return "gui/" + strconv.Itoa(c.UID) }

func (c launchdController) target(label string) string { return c.Domain() + "/" + label }

func (c launchdController) Bootstrap(ctx context.Context, plistPath string) error {
	out, err := c.Runner.Run(ctx, launchctlPath, "bootstrap", c.Domain(), plistPath)
	if err != nil {
		return fmt.Errorf("bootstrap %s: %w: %s", plistPath, err, strings.TrimSpace(out))
	}
	return nil
}

func (c launchdController) Bootout(ctx context.Context, label string) error {
	out, err := c.Runner.Run(ctx, launchctlPath, "bootout", c.target(label))
	if err == nil || isNotLoaded(out) {
		return nil
	}
	return fmt.Errorf("bootout %s: %w: %s", label, err, strings.TrimSpace(out))
}

func (c launchdController) Kickstart(ctx context.Context, label string) error {
	out, err := c.Runner.Run(ctx, launchctlPath, "kickstart", "-k", c.target(label))
	if err != nil {
		return fmt.Errorf("kickstart %s: %w: %s", label, err, strings.TrimSpace(out))
	}
	return nil
}

func (c launchdController) Loaded(ctx context.Context, label string) (bool, error) {
	out, err := c.Runner.Run(ctx, launchctlPath, "print", c.target(label))
	if err == nil {
		return true, nil
	}
	if isNotLoaded(out) {
		return false, nil
	}
	return false, fmt.Errorf("print %s: %w: %s", label, err, strings.TrimSpace(out))
}

func isNotLoaded(out string) bool {
	low := strings.ToLower(out)
	for _, m := range []string{"could not find service", "no such process", "service not found"} {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

type agentSpec struct {
	Label             string
	ProgramArguments  []string
	WorkingDirectory  string
	StandardOutPath   string
	StandardErrorPath string
	Environment       map[string]string
	RunAtLoad         bool
	KeepAlive         bool
	StartInterval     time.Duration
	ThrottleInterval  time.Duration
}

type serviceDeployment struct {
	Instance         string
	LabelPrefix      string
	Binary           string
	Config           string
	WorkDir          string
	LogDir           string
	HomeDir          string
	Env              map[string]string
	WatchdogInterval time.Duration
	LinkInterval     time.Duration
}

func (d serviceDeployment) labelPrefix() string {
	if d.LabelPrefix != "" {
		return d.LabelPrefix
	}
	return defaultLabelPrefix
}

func (d serviceDeployment) ServerLabel() string   { return d.labelPrefix() + "." + d.Instance }
func (d serviceDeployment) WatchdogLabel() string { return d.ServerLabel() + ".watchdog" }
func (d serviceDeployment) LinkLabel() string     { return d.ServerLabel() + ".network" }
func (d serviceDeployment) PlistPath(label string) string {
	return filepath.Join(d.HomeDir, launchAgentsDir, label+".plist")
}

func (d serviceDeployment) ServerAgent() agentSpec {
	return agentSpec{
		Label: d.ServerLabel(),
		ProgramArguments: []string{
			caffeinatePath, "-s", "-i",
			d.Binary, "mcp", "--config", d.Config, "--name", d.Instance,
		},
		WorkingDirectory:  d.WorkDir,
		StandardOutPath:   filepath.Join(d.LogDir, d.Instance+".launchd.log"),
		StandardErrorPath: filepath.Join(d.LogDir, d.Instance+".launchd.log"),
		Environment:       d.Env,
		RunAtLoad:         true,
		KeepAlive:         true,
		ThrottleInterval:  throttleInterval,
	}
}

func (d serviceDeployment) WatchdogAgent() agentSpec {
	interval := d.WatchdogInterval
	if interval == 0 {
		interval = defaultWatchdogInterval
	}
	return agentSpec{
		Label: d.WatchdogLabel(),
		ProgramArguments: []string{
			d.Binary, "mcp", "service", "recover",
			"--config", d.Config, "--name", d.Instance, "--quiet",
		},
		WorkingDirectory:  d.WorkDir,
		StandardOutPath:   filepath.Join(d.LogDir, d.Instance+".watchdog.log"),
		StandardErrorPath: filepath.Join(d.LogDir, d.Instance+".watchdog.log"),
		Environment:       d.Env,
		StartInterval:     interval,
	}
}

func (d serviceDeployment) LinkAgent() agentSpec {
	interval := d.LinkInterval
	if interval == 0 {
		interval = defaultLinkAgentInterval
	}
	return agentSpec{
		Label: d.LinkLabel(),
		ProgramArguments: []string{
			d.Binary, "mcp", "service", "watch-network",
			"--config", d.Config, "--name", d.Instance, "--once",
		},
		WorkingDirectory:  d.WorkDir,
		StandardOutPath:   filepath.Join(d.LogDir, d.Instance+".network.log"),
		StandardErrorPath: filepath.Join(d.LogDir, d.Instance+".network.log"),
		Environment:       d.Env,
		StartInterval:     interval,
	}
}

func (s agentSpec) Render() ([]byte, error) {
	if s.Label == "" {
		return nil, fmt.Errorf("service: agent spec has no label")
	}
	if len(s.ProgramArguments) == 0 {
		return nil, fmt.Errorf("service: agent %s has no program arguments", s.Label)
	}
	var b bytes.Buffer
	b.WriteString(xml.Header)
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	writePlistStringKey(&b, "Label", s.Label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, a := range s.ProgramArguments {
		b.WriteString("\t\t<string>")
		writePlistEscaped(&b, a)
		b.WriteString("</string>\n")
	}
	b.WriteString("\t</array>\n")
	writePlistOptKey(&b, "WorkingDirectory", s.WorkingDirectory)
	writePlistOptKey(&b, "StandardOutPath", s.StandardOutPath)
	writePlistOptKey(&b, "StandardErrorPath", s.StandardErrorPath)
	if len(s.Environment) > 0 {
		b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
		keys := make([]string, 0, len(s.Environment))
		for k := range s.Environment {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString("\t\t<key>")
			writePlistEscaped(&b, k)
			b.WriteString("</key>\n\t\t<string>")
			writePlistEscaped(&b, s.Environment[k])
			b.WriteString("</string>\n")
		}
		b.WriteString("\t</dict>\n")
	}
	writePlistBoolKey(&b, "RunAtLoad", s.RunAtLoad)
	writePlistBoolKey(&b, "KeepAlive", s.KeepAlive)
	if s.StartInterval > 0 {
		writePlistIntKey(&b, "StartInterval", int(s.StartInterval.Seconds()))
	}
	if s.ThrottleInterval > 0 {
		writePlistIntKey(&b, "ThrottleInterval", int(s.ThrottleInterval.Seconds()))
	}
	b.WriteString("</dict>\n</plist>\n")
	return b.Bytes(), nil
}

func writePlistStringKey(b *bytes.Buffer, key, value string) {
	b.WriteString("\t<key>")
	writePlistEscaped(b, key)
	b.WriteString("</key>\n\t<string>")
	writePlistEscaped(b, value)
	b.WriteString("</string>\n")
}

func writePlistOptKey(b *bytes.Buffer, key, value string) {
	if value != "" {
		writePlistStringKey(b, key, value)
	}
}

func writePlistBoolKey(b *bytes.Buffer, key string, value bool) {
	if !value {
		return
	}
	b.WriteString("\t<key>")
	writePlistEscaped(b, key)
	b.WriteString("</key>\n\t<true/>\n")
}

func writePlistIntKey(b *bytes.Buffer, key string, value int) {
	b.WriteString("\t<key>")
	writePlistEscaped(b, key)
	b.WriteString("</key>\n\t<integer>")
	b.WriteString(strconv.Itoa(value))
	b.WriteString("</integer>\n")
}

func writePlistEscaped(b *bytes.Buffer, s string) { _ = xml.EscapeText(b, []byte(s)) }

type powerSetting string

const (
	settingSleep       powerSetting = "sleep"
	settingStandby     powerSetting = "standby"
	settingWakeOnLAN   powerSetting = "womp"
	settingAutoRestart powerSetting = "autorestart"
)

type powerRequirement struct {
	Setting powerSetting
	Want    int
	Why     string
}

type powerViolation struct {
	powerRequirement
	Got int
}

type powerProfile map[powerSetting]int

func requiredPowerPolicy() []powerRequirement {
	return []powerRequirement{
		{settingSleep, 0, "idle system sleep takes the listener down; a client sees a dead port, not a slow one"},
		{settingStandby, 0, "standby hibernates to disk, so waking is slow enough to time a client out"},
		{settingWakeOnLAN, 1, "a magic packet is the only way to wake this host remotely if it does sleep"},
		{settingAutoRestart, 1, "after a power cut the host must come back without someone pressing the button"},
	}
}

func parsePMSet(out string) map[string]powerProfile {
	profiles := make(map[string]powerProfile)
	current := ""
	for _, line := range strings.Split(out, "\n") {
		if header, ok := strings.CutSuffix(strings.TrimSpace(line), ":"); ok {
			current = header
			profiles[current] = powerProfile{}
			continue
		}
		if current == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		value, err := strconv.Atoi(fields[1])
		if err != nil {
			continue
		}
		profiles[current][powerSetting(fields[0])] = value
	}
	return profiles
}

func powerViolations(p powerProfile) []powerViolation {
	var out []powerViolation
	for _, req := range requiredPowerPolicy() {
		got, present := p[req.Setting]
		if !present || got == req.Want {
			continue
		}
		out = append(out, powerViolation{powerRequirement: req, Got: got})
	}
	return out
}

func powerRemediationCommand(vs []powerViolation) string {
	if len(vs) == 0 {
		return ""
	}
	parts := make([]string, 0, len(vs)*2+3)
	parts = append(parts, "sudo", pmsetPath, "-a")
	for _, v := range vs {
		parts = append(parts, string(v.Setting), strconv.Itoa(v.Want))
	}
	return strings.Join(parts, " ")
}

func readPowerProfile(ctx context.Context, r cmdRunner) (powerProfile, error) {
	out, err := r.Run(ctx, pmsetPath, "-g", "custom")
	if err != nil {
		return nil, fmt.Errorf("read power settings: %w", err)
	}
	profiles := parsePMSet(out)
	p, ok := profiles[acProfile]
	if !ok {
		return nil, fmt.Errorf("read power settings: no %q block in pmset output", acProfile)
	}
	return p, nil
}

type recoveryOutcome string

const (
	outcomeHealthy    recoveryOutcome = "healthy"
	outcomeRecovered  recoveryOutcome = "recovered"
	outcomeFailed     recoveryOutcome = "failed"
	outcomeSuppressed recoveryOutcome = "suppressed"
)

type serviceDependency struct {
	Name  string
	Probe func(ctx context.Context) bool
	Start func(ctx context.Context) error
	Wait  time.Duration
}

type recoveryReport struct {
	Instance string          `json:"instance"`
	Addr     string          `json:"addr"`
	Outcome  recoveryOutcome `json:"outcome"`
	Actions  []string        `json:"actions,omitempty"`
	Detail   string          `json:"detail,omitempty"`
}

type serviceRecoverer struct {
	Probe      func(addr string) bool
	Restart    func(ctx context.Context) error
	Timeout    time.Duration
	Interval   time.Duration
	Dependency *serviceDependency
	Cooldown   time.Duration
	StatePath  string
	Now        func() time.Time
	Sleep      func(time.Duration)
}

func recoverStatePath(runDir string) string { return filepath.Join(runDir, recoverFile) }

func (r serviceRecoverer) Recover(ctx context.Context, instance, addr string, force bool) (recoveryReport, error) {
	if r.Probe == nil || r.Restart == nil {
		return recoveryReport{}, fmt.Errorf("service: recoverer needs both Probe and Restart")
	}
	rep := recoveryReport{Instance: instance, Addr: addr}
	if r.Probe(addr) && !force {
		rep.Outcome = outcomeHealthy
		rep.Detail = "instance is serving; no action taken"
		return rep, nil
	}
	if force {
		rep.Actions = append(rep.Actions, "restart requested with --force")
	} else {
		rep.Actions = append(rep.Actions, "health probe failed at "+addr)
	}
	if !force {
		if done, err := r.tryDependency(ctx, addr, &rep); done {
			return rep, err
		}
		if since, blocked := r.inCooldown(); blocked {
			rep.Outcome = outcomeSuppressed
			rep.Detail = fmt.Sprintf("not serving, and the last restart was %s ago (cooldown %s)",
				since.Round(time.Second), r.cooldown())
			return rep, fmt.Errorf("recover %s: %s", instance, rep.Detail)
		}
	}
	if err := r.Restart(ctx); err != nil {
		rep.Outcome = outcomeFailed
		rep.Detail = err.Error()
		return rep, fmt.Errorf("recover %s: %w", instance, err)
	}
	rep.Actions = append(rep.Actions, "restarted the launchd job")
	r.recordRestart(&rep)
	timeout, interval := r.Timeout, r.Interval
	if timeout <= 0 {
		timeout = recoverTimeout
	}
	if interval <= 0 {
		interval = recoverInterval
	}
	if !r.waitServing(ctx, addr, timeout, interval) {
		rep.Outcome = outcomeFailed
		rep.Detail = fmt.Sprintf("still not serving %s after %s", addr, timeout)
		return rep, fmt.Errorf("recover %s: %s", instance, rep.Detail)
	}
	rep.Outcome = outcomeRecovered
	rep.Detail = "instance is serving again"
	return rep, nil
}

func (r serviceRecoverer) tryDependency(ctx context.Context, addr string, rep *recoveryReport) (bool, error) {
	d := r.Dependency
	if d == nil || d.Probe == nil || d.Start == nil {
		return false, nil
	}
	if d.Probe(ctx) {
		return false, nil
	}
	rep.Actions = append(rep.Actions, d.Name+" is down")
	if err := d.Start(ctx); err != nil {
		rep.Actions = append(rep.Actions, "could not start "+d.Name+": "+err.Error())
		return false, nil
	}
	wait := d.Wait
	if wait <= 0 {
		wait = dependencyWait
	}
	if !r.waitFor(ctx, func() bool { return d.Probe(ctx) }, wait) {
		rep.Actions = append(rep.Actions, d.Name+" did not come back")
		return false, nil
	}
	rep.Actions = append(rep.Actions, "started "+d.Name)
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = recoverTimeout
	}
	if !r.waitFor(ctx, func() bool { return r.Probe(addr) }, timeout) {
		rep.Actions = append(rep.Actions, "instance still not serving; falling through to a restart")
		return false, nil
	}
	rep.Outcome = outcomeRecovered
	rep.Detail = "recovered by restoring " + d.Name + "; the instance was not restarted"
	return true, nil
}

func (r serviceRecoverer) cooldown() time.Duration {
	if r.Cooldown > 0 {
		return r.Cooldown
	}
	return recoverCooldown
}

func (r serviceRecoverer) inCooldown() (time.Duration, bool) {
	last, ok := r.loadLastRestart()
	if !ok {
		return 0, false
	}
	since := r.now().Sub(last)
	return since, since < r.cooldown()
}

type recoverStateContents struct {
	LastRestart time.Time `json:"last_restart"`
}

func (r serviceRecoverer) loadLastRestart() (time.Time, bool) {
	if r.StatePath == "" {
		return time.Time{}, false
	}
	b, err := os.ReadFile(r.StatePath)
	if err != nil {
		return time.Time{}, false
	}
	var st recoverStateContents
	if err := json.Unmarshal(b, &st); err != nil || st.LastRestart.IsZero() {
		return time.Time{}, false
	}
	return st.LastRestart, true
}

func (r serviceRecoverer) recordRestart(rep *recoveryReport) {
	if r.StatePath == "" {
		return
	}
	b, err := json.Marshal(recoverStateContents{LastRestart: r.now()})
	if err == nil {
		err = os.WriteFile(r.StatePath, b, 0o644)
	}
	if err != nil {
		rep.Actions = append(rep.Actions, "could not record the restart time: "+err.Error())
	}
}

func (r serviceRecoverer) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r serviceRecoverer) waitFor(ctx context.Context, cond func() bool, timeout time.Duration) bool {
	sleep := r.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	interval := r.Interval
	if interval <= 0 {
		interval = recoverInterval
	}
	deadline := r.now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if ctx.Err() != nil || !r.now().Before(deadline) {
			return false
		}
		sleep(interval)
	}
}

func (r serviceRecoverer) waitServing(ctx context.Context, addr string, timeout, interval time.Duration) bool {
	sleep := r.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	deadline := time.Now().Add(timeout)
	for {
		if r.Probe(addr) {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		sleep(interval)
	}
}

type linkState string

const (
	linkConnected    linkState = "connected"
	linkDisconnected linkState = "disconnected"
	linkMoved        linkState = "moved"
)

type linkChange struct {
	State     linkState       `json:"state"`
	Published string          `json:"published,omitempty"`
	Current   string          `json:"current,omitempty"`
	URL       string          `json:"url,omitempty"`
	Outcome   recoveryOutcome `json:"outcome,omitempty"`
	Detail    string          `json:"detail,omitempty"`
	DownFor   string          `json:"down_for,omitempty"`
}

type linkWatcher struct {
	Instance        string
	Port            string
	Addrs           func() ([]string, error)
	Recoverer       serviceRecoverer
	StatePath       string
	Interval        time.Duration
	DisconnectGrace time.Duration
	Now             func() time.Time
	Sleep           func(time.Duration)
}

type linkStateContents struct {
	Published    string    `json:"published"`
	DownSince    time.Time `json:"down_since,omitempty"`
	DownReported bool      `json:"down_reported,omitempty"`
}

func linkStatePath(runDir string) string { return filepath.Join(runDir, linkStateFile) }

func serviceURLFor(host, port string) string {
	if host == "" {
		return ""
	}
	return "http://" + net.JoinHostPort(host, port) + "/mcp"
}

func pickExternalAddr(addrs []string) string {
	var v6 string
	for _, a := range addrs {
		ip := parseHostCIDR(a)
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			continue
		}
		if ip.To4() != nil {
			return ip.String()
		}
		if v6 == "" {
			v6 = ip.String()
		}
	}
	return v6
}

func parseHostCIDR(s string) net.IP {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	if ip, _, err := net.ParseCIDR(s); err == nil {
		return ip
	}
	return net.ParseIP(s)
}

func hostAddrs() ([]string, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, fmt.Errorf("service: list interfaces: %w", err)
	}
	var out []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			out = append(out, a.String())
		}
	}
	return out, nil
}

func (w linkWatcher) now() time.Time {
	if w.Now == nil {
		return time.Now()
	}
	return w.Now()
}

func (w linkWatcher) Check(ctx context.Context) (*linkChange, error) {
	if w.Addrs == nil {
		return nil, fmt.Errorf("service: link watcher needs Addrs")
	}
	addrs, err := w.Addrs()
	if err != nil {
		return nil, fmt.Errorf("service: read host addresses: %w", err)
	}
	current := pickExternalAddr(addrs)
	st, err := w.loadState()
	if err != nil {
		return nil, err
	}
	switch current {
	case "":
		return w.observeDisconnected(st)
	case st.Published:
		return w.observeSameAddress(st)
	default:
		return w.observeMoved(ctx, st, current)
	}
}

func (w linkWatcher) observeDisconnected(st linkStateContents) (*linkChange, error) {
	grace := w.DisconnectGrace
	if grace <= 0 {
		grace = disconnectGrace
	}
	now := w.now()
	if st.DownSince.IsZero() {
		st.DownSince = now
		return nil, w.saveState(st)
	}
	down := now.Sub(st.DownSince)
	if st.DownReported || down < grace {
		return nil, nil
	}
	st.DownReported = true
	if err := w.saveState(st); err != nil {
		return nil, err
	}
	return &linkChange{
		State:     linkDisconnected,
		Published: st.Published,
		DownFor:   down.Round(time.Second).String(),
		Detail: "host has no externally reachable address; the published address is kept " +
			"so a return to it costs no restart",
	}, nil
}

func (w linkWatcher) observeSameAddress(st linkStateContents) (*linkChange, error) {
	if st.DownSince.IsZero() {
		return nil, nil
	}
	down := w.now().Sub(st.DownSince)
	reported := st.DownReported
	st.DownSince = time.Time{}
	st.DownReported = false
	if err := w.saveState(st); err != nil {
		return nil, err
	}
	if !reported {
		return nil, nil
	}
	return &linkChange{
		State:     linkConnected,
		Published: st.Published,
		Current:   st.Published,
		URL:       serviceURLFor(st.Published, w.Port),
		DownFor:   down.Round(time.Second).String(),
		Detail:    "back on the same address; clients need no change",
	}, nil
}

func (w linkWatcher) observeMoved(ctx context.Context, st linkStateContents, current string) (*linkChange, error) {
	change := &linkChange{
		State:     linkMoved,
		Published: st.Published,
		Current:   current,
		URL:       serviceURLFor(current, w.Port),
	}
	if st.Published == "" {
		change.State = linkConnected
		change.Outcome = outcomeHealthy
		change.Detail = "publishing the current address; nothing was pinned to a previous one"
	} else {
		rep, rerr := w.Recoverer.Recover(ctx, w.Instance, net.JoinHostPort(current, w.Port), true)
		change.Outcome = rep.Outcome
		change.Detail = rep.Detail
		if rerr != nil {
			st.Published, st.DownSince, st.DownReported = current, time.Time{}, false
			if serr := w.saveState(st); serr != nil {
				return change, fmt.Errorf("%w (and: %w)", rerr, serr)
			}
			return change, rerr
		}
	}
	st.Published, st.DownSince, st.DownReported = current, time.Time{}, false
	if err := w.saveState(st); err != nil {
		return change, err
	}
	return change, nil
}

func (w linkWatcher) Run(ctx context.Context, report func(linkChange, error)) error {
	interval := w.Interval
	if interval <= 0 {
		interval = linkInterval
	}
	sleep := w.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	for {
		change, err := w.Check(ctx)
		if report != nil && (change != nil || err != nil) {
			var c linkChange
			if change != nil {
				c = *change
			}
			report(c, err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sleep(interval)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
}

func (w linkWatcher) loadState() (linkStateContents, error) {
	var st linkStateContents
	if w.StatePath == "" {
		return st, nil
	}
	b, err := os.ReadFile(w.StatePath)
	if os.IsNotExist(err) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("service: read %s: %w", w.StatePath, err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return linkStateContents{}, nil
	}
	return st, nil
}

func (w linkWatcher) saveState(st linkStateContents) error {
	if w.StatePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(w.StatePath), 0o755); err != nil {
		return fmt.Errorf("service: create state dir: %w", err)
	}
	b, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("service: encode link state: %w", err)
	}
	if err := os.WriteFile(w.StatePath, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("service: write %s: %w", w.StatePath, err)
	}
	return nil
}
