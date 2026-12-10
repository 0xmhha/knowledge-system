package mcpcli

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"
)

const defaultPortBase = 8801

type supervisor struct {
	RunDir     string
	Binary     string
	Env        []string
	Args       func(name, config, addr string) []string
	StartGrace time.Duration
}

type supervisedInstance struct {
	Name    string `json:"name"`
	PID     int    `json:"pid"`
	Running bool   `json:"running"`
	Addr    string `json:"addr,omitempty"`
}

type daemonRegistryEntry struct {
	Name    string `yaml:"name"`
	Dataset string `yaml:"dataset"`
	Config  string `yaml:"config"`
	Port    int    `yaml:"port"`
}

type daemonRegistry struct {
	PortBase     int                   `yaml:"port_base"`
	Bind         string                `yaml:"bind"`
	AllowRemote  bool                  `yaml:"allow_remote"`
	OllamaURL    string                `yaml:"ollama_url"`
	GraphBinary  string                `yaml:"graph_binary"`
	VectorBinary string                `yaml:"vector_binary"`
	Instances    []daemonRegistryEntry `yaml:"instances"`
}

type startedInstance struct {
	supervisedInstance
	Addr string
}

type reloadOptions struct {
	TempAddr string
	Probe    func(addr string) bool
	Timeout  time.Duration
	Interval time.Duration
}

func (s *supervisor) pidfile(name string) string  { return filepath.Join(s.RunDir, name+".pid") }
func (s *supervisor) logfile(name string) string  { return filepath.Join(s.RunDir, name+".log") }
func (s *supervisor) addrfile(name string) string { return filepath.Join(s.RunDir, name+".addr") }

func (s *supervisor) readAddr(name string) string {
	b, err := os.ReadFile(s.addrfile(name))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (s *supervisor) argv(name, config, addr string) []string {
	if s.Args != nil {
		return s.Args(name, config, addr)
	}
	a := []string{"--config", config, "--name", name}
	if addr != "" {
		a = append(a, "--http-addr", addr)
	}
	return a
}

func (s *supervisor) readPID(name string) int {
	b, err := os.ReadFile(s.pidfile(name))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, 0) == nil
}

func (s *supervisor) running(name string) (int, bool) {
	pid := s.readPID(name)
	return pid, processAlive(pid)
}

func (s *supervisor) Start(name, config, addr string) (supervisedInstance, error) {
	if pid, up := s.running(name); up {
		return supervisedInstance{Name: name, PID: pid, Running: true, Addr: s.readAddr(name)}, nil
	}
	if err := os.MkdirAll(s.RunDir, 0o755); err != nil {
		return supervisedInstance{}, fmt.Errorf("daemon: prepare run dir: %w", err)
	}
	logf, err := os.OpenFile(s.logfile(name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return supervisedInstance{}, fmt.Errorf("daemon: open log: %w", err)
	}
	defer func() { _ = logf.Close() }()

	cmd := exec.Command(s.Binary, s.argv(name, config, addr)...)
	cmd.Stdout, cmd.Stderr = logf, logf
	if len(s.Env) > 0 {
		cmd.Env = append(os.Environ(), s.Env...)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return supervisedInstance{}, fmt.Errorf("daemon: start %s: %w", name, err)
	}
	pid := cmd.Process.Pid
	if err := os.WriteFile(s.pidfile(name), []byte(strconv.Itoa(pid)), 0o644); err != nil {
		return supervisedInstance{}, fmt.Errorf("daemon: write pidfile: %w", err)
	}
	if addr != "" {
		_ = os.WriteFile(s.addrfile(name), []byte(addr), 0o644)
	}

	grace := s.StartGrace
	if grace == 0 {
		grace = time.Second
	}
	time.Sleep(grace)
	if crashedDuringStartup(pid) {
		_ = os.Remove(s.pidfile(name))
		_ = os.Remove(s.addrfile(name))
		return supervisedInstance{Name: name}, fmt.Errorf("daemon: %s exited during startup — see %s", name, s.logfile(name))
	}
	_ = cmd.Process.Release()
	return supervisedInstance{Name: name, PID: pid, Running: true, Addr: addr}, nil
}

func crashedDuringStartup(pid int) bool {
	var ws syscall.WaitStatus
	wpid, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil)
	return err == nil && wpid == pid
}

func (s *supervisor) Stop(name string) error {
	pid, up := s.running(name)
	if !up {
		_ = os.Remove(s.pidfile(name))
		_ = os.Remove(s.addrfile(name))
		return nil
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 50; i++ {
		if !processAlive(pid) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if processAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	_ = os.Remove(s.pidfile(name))
	_ = os.Remove(s.addrfile(name))
	return nil
}

func (s *supervisor) Restart(name, config, addr string) (supervisedInstance, error) {
	if err := s.Stop(name); err != nil {
		return supervisedInstance{}, err
	}
	return s.Start(name, config, addr)
}

func (s *supervisor) Status(name string) supervisedInstance {
	pid, up := s.running(name)
	return supervisedInstance{Name: name, PID: pid, Running: up, Addr: s.readAddr(name)}
}

func (s *supervisor) List() ([]supervisedInstance, error) {
	entries, err := filepath.Glob(filepath.Join(s.RunDir, "*.pid"))
	if err != nil {
		return nil, err
	}
	out := make([]supervisedInstance, 0, len(entries))
	for _, pf := range entries {
		name := strings.TrimSuffix(filepath.Base(pf), ".pid")
		out = append(out, s.Status(name))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func loadDaemonRegistry(path string) (*daemonRegistry, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("registry: read %s: %w", path, err)
	}
	var r daemonRegistry
	if err := yaml.Unmarshal(buf, &r); err != nil {
		return nil, fmt.Errorf("registry: parse %s: %w", path, err)
	}
	if err := r.validate(); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *daemonRegistry) validate() error {
	if len(r.Instances) == 0 {
		return fmt.Errorf("registry: no instances declared")
	}
	seen := map[string]bool{}
	seenPort := map[int]string{}
	for _, e := range r.Instances {
		if e.Name == "" {
			return fmt.Errorf("registry: an instance is missing a name")
		}
		if seen[e.Name] {
			return fmt.Errorf("registry: duplicate instance name %q", e.Name)
		}
		seen[e.Name] = true
		if e.Dataset == "" && e.Config == "" {
			return fmt.Errorf("registry: instance %q needs a dataset or config", e.Name)
		}
		if e.Port != 0 {
			if other, dup := seenPort[e.Port]; dup {
				return fmt.Errorf("registry: instances %q and %q both pin port %d", other, e.Name, e.Port)
			}
			seenPort[e.Port] = e.Name
		}
	}
	return nil
}

func (r *daemonRegistry) bindHost() string {
	if r.Bind == "" {
		return "127.0.0.1"
	}
	return r.Bind
}

func portFreeOn(host string, port int) bool {
	if host == "" {
		host = "127.0.0.1"
	}
	l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

func pickFreePort(base int, free func(int) bool) (int, error) {
	if base <= 0 {
		base = defaultPortBase
	}
	for p := base; p < base+1000; p++ {
		if free(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free port in [%d,%d)", base, base+1000)
}

func (r *daemonRegistry) resolveAddrs(free func(int) bool) (map[string]string, error) {
	base := r.PortBase
	if base <= 0 {
		base = defaultPortBase
	}
	used := map[int]bool{}
	for _, e := range r.Instances {
		if e.Port != 0 {
			used[e.Port] = true
		}
	}
	addrs := make(map[string]string, len(r.Instances))
	for _, e := range r.Instances {
		port := e.Port
		if port == 0 {
			p, err := pickFreePort(base, func(p int) bool { return !used[p] && free(p) })
			if err != nil {
				return nil, fmt.Errorf("instance %q: %w", e.Name, err)
			}
			port = p
			used[port] = true
		}
		addrs[e.Name] = net.JoinHostPort(r.bindHost(), strconv.Itoa(port))
	}
	return addrs, nil
}

func (s *supervisor) configFor(r *daemonRegistry, e daemonRegistryEntry, addr string) (string, error) {
	if e.Config != "" {
		return e.Config, nil
	}
	cfg := generateConfig(generateConfigOptions{
		Name:         e.Name,
		DatasetDir:   e.Dataset,
		HTTPAddr:     addr,
		AllowRemote:  r.AllowRemote,
		OllamaURL:    r.OllamaURL,
		GraphBinary:  r.GraphBinary,
		VectorBinary: r.VectorBinary,
	})
	if err := os.MkdirAll(s.RunDir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(s.RunDir, e.Name+".yaml")
	if err := saveConfig(path, cfg); err != nil {
		return "", fmt.Errorf("instance %q: write config: %w", e.Name, err)
	}
	return path, nil
}

func (s *supervisor) Up(r *daemonRegistry, free func(int) bool) ([]startedInstance, error) {
	if free == nil {
		free = func(p int) bool { return portFreeOn(r.bindHost(), p) }
	}
	addrs, err := r.resolveAddrs(free)
	if err != nil {
		return nil, err
	}
	out := make([]startedInstance, 0, len(r.Instances))
	for _, e := range r.Instances {
		cfg, err := s.configFor(r, e, addrs[e.Name])
		if err != nil {
			return out, err
		}
		inst, err := s.Start(e.Name, cfg, addrs[e.Name])
		if err != nil {
			return out, err
		}
		out = append(out, startedInstance{supervisedInstance: inst, Addr: addrs[e.Name]})
	}
	return out, nil
}

func (s *supervisor) Down(r *daemonRegistry) error {
	var first error
	for _, e := range r.Instances {
		if err := s.Stop(e.Name); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func httpHealth(addr string) bool {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get("http://" + addr + "/healthz")
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

func (s *supervisor) Reload(name, config, addr string, o reloadOptions) (supervisedInstance, error) {
	probe := o.Probe
	if probe == nil {
		probe = httpHealth
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	interval := o.Interval
	if interval == 0 {
		interval = 500 * time.Millisecond
	}

	tempAddr, err := s.tempAddr(o.TempAddr, addr)
	if err != nil {
		return s.Status(name), fmt.Errorf("reload %s: %w", name, err)
	}
	greenName := name + ".green"
	_ = s.Stop(greenName)
	if _, err := s.Start(greenName, config, tempAddr); err != nil {
		return s.Status(name), fmt.Errorf("reload %s: start green: %w", name, err)
	}
	defer func() { _ = s.Stop(greenName) }()

	if !waitHealthy(probe, probeAddr(tempAddr), timeout, interval) {
		return s.Status(name), fmt.Errorf("reload %s: new instance did not become healthy at %s within %s — keeping current instance",
			name, tempAddr, timeout)
	}
	inst, err := s.Restart(name, config, addr)
	if err != nil {
		return inst, fmt.Errorf("reload %s: restart on %s: %w", name, addr, err)
	}
	if !waitHealthy(probe, probeAddr(addr), timeout, interval) {
		return inst, fmt.Errorf("reload %s: restarted on %s but it is not reporting healthy yet", name, addr)
	}
	return inst, nil
}

func probeAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

func (s *supervisor) tempAddr(override, target string) (string, error) {
	if override != "" {
		return override, nil
	}
	host, _, err := net.SplitHostPort(target)
	if err != nil || host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	p, err := pickFreePort(defaultPortBase+100, func(p int) bool { return portFreeOn("127.0.0.1", p) })
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(p)), nil
}

func waitReady(addr string, timeout, interval time.Duration) bool {
	return waitHealthy(httpHealth, probeAddr(addr), timeout, interval)
}

func serviceable(addr string) bool { return httpHealth(probeAddr(addr)) }

func waitHealthy(probe func(string) bool, addr string, timeout, interval time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if probe(addr) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(interval)
	}
}
