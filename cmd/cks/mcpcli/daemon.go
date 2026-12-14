package mcpcli

import (
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	flag "github.com/spf13/pflag"
)

// runDaemon dispatches `system-mcp daemon <up|down|reload|start|stop|restart|status|list>`.
// It supervises HTTP instances of this same binary; each managed instance is a
// child `system-mcp --config <cfg> --name <name> [--http-addr <addr>]` process.
// `up`/`down` bring a whole registry (instances.yaml) of datasets up or down,
// one port per dataset, and print a LAN-reachable connection URL per instance;
// `up --wait` polls each instance's /healthz until it is serviceable before
// returning, so a caller never gets a URL that is not yet ready.
// `reload` health-gates a blue-green swap (start green on a temp port, verify
// /healthz, then restart on the real port), so a broken new dataset version
// never takes the running instance down.
func runDaemon(args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: daemon <up|down|reload|start|stop|restart|status|list> [flags]")
	}
	sub := args[0]

	fs := flag.NewFlagSet("daemon "+sub, flag.ContinueOnError)
	name := fs.String("name", "", "instance name (pidfile/log key)")
	config := fs.String("config", "", "cks config passed to the instance (start/restart)")
	port := fs.String("port", "", "run the instance on this port; the host comes from its config or the registry bind")
	addr := fs.String("http-addr", "", "full host:port override for the instance; prefer --port")
	lan := fs.Bool("lan", false, "up: bind every interface so machines on this subnet can reach the instances")
	registry := fs.String("registry", envOr("CKS_REGISTRY", "instances.yaml"), "instance registry file (up/down)")
	wait := fs.Bool("wait", false, "up: poll each instance's /healthz until it is serviceable before returning")
	waitTimeout := fs.Duration("wait-timeout", 60*time.Second, "up --wait: max time to wait per instance for readiness")
	ready := fs.Bool("ready", false, "status/list: also probe /healthz and show whether each instance is serviceable")
	runDir := fs.String("run-dir", envOr("CKS_RUN_DIR", "run"), "directory holding per-instance pidfiles + logs")
	ollamaURL := fs.String("ollama-url", os.Getenv("CKV_OLLAMA_ENDPOINT"), "ollama endpoint exported to the instance")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *port != "" && *addr != "" {
		return fmt.Errorf("--port and --http-addr are mutually exclusive (--http-addr already carries a port)")
	}

	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve own binary: %w", err)
	}
	absRunDir, err := filepath.Abs(*runDir)
	if err != nil {
		return fmt.Errorf("resolve run-dir %q: %w", *runDir, err)
	}
	// The supervised instance is this binary's `mcp` subcommand. Whatever
	// address this level resolved is handed down whole, so the address the
	// supervisor records — the one `status`, `reload` and the printed URL all
	// use — is provably the address the child binds.
	sup := &supervisor{RunDir: absRunDir, Binary: self, Args: func(name, config, addr string) []string {
		a := []string{"mcp", "--config", config, "--name", name}
		if addr != "" {
			a = append(a, "--http-addr", addr)
		}
		return a
	}}
	if *ollamaURL != "" {
		sup.Env = []string{"CKV_OLLAMA_ENDPOINT=" + *ollamaURL}
	}

	needName := func() error {
		if *name == "" {
			return fmt.Errorf("daemon %s: --name is required", sub)
		}
		return nil
	}

	switch sub {
	case "up":
		return runDaemonUp(sup, *registry, *port, *addr, *lan, *wait, *waitTimeout, stdout)
	case "down":
		reg, err := loadDaemonRegistry(*registry)
		if err != nil {
			return err
		}
		if err := sup.Down(reg); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "stopped %d instance(s) from %s\n", len(reg.Instances), *registry)
		return nil
	case "reload":
		reg, err := loadDaemonRegistry(*registry)
		if err != nil {
			return err
		}
		return runReload(sup, reg, *name, absRunDir, stdout)
	case "start", "restart":
		if err := needName(); err != nil {
			return err
		}
		return runDaemonStartOrRestart(sup, sub, *name, *config, *addr, *port, stdout)
	case "stop":
		if err := needName(); err != nil {
			return err
		}
		if err := sup.Stop(*name); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "[%s] stopped\n", *name)
	case "status":
		if *name != "" {
			printInstance(stdout, sup.Status(*name), *ready)
			return nil
		}
		fallthrough
	case "list":
		list, err := sup.List()
		if err != nil {
			return err
		}
		if len(list) == 0 {
			_, _ = fmt.Fprintln(stdout, "(no managed instances)")
			return nil
		}
		for _, inst := range list {
			printInstance(stdout, inst, *ready)
		}
	default:
		return fmt.Errorf("daemon: unknown subcommand %q (want start|stop|restart|status|list)", sub)
	}
	return nil
}

func runDaemonUp(sup *supervisor, registry, port, addr string, lan, wait bool, waitTimeout time.Duration, stdout io.Writer) error {
	reg, err := loadDaemonRegistry(registry)
	if err != nil {
		return err
	}
	if err := applyUpOverrides(reg, port, addr, lan); err != nil {
		return err
	}
	started, err := sup.Up(reg, nil)
	for _, st := range started {
		url := advertiseHostPort(st.Addr)
		state := "running"
		if wait && st.Running {
			if waitReady(st.Addr, waitTimeout, 500*time.Millisecond) {
				state = "ready"
			} else {
				state = fmt.Sprintf("running but NOT serviceable after %s", waitTimeout)
			}
		}
		_, _ = fmt.Fprintf(stdout, "[%s] %s (pid %d) — http://%s/mcp\n", st.Name, state, st.PID, url)
		if notice := loopbackNotice(st.Addr, registry); notice != "" {
			_, _ = fmt.Fprintf(stdout, "    %s\n", notice)
		}
	}
	return err
}

func runDaemonStartOrRestart(sup *supervisor, sub, name, config, addr, port string, stdout io.Writer) error {
	if config == "" {
		return fmt.Errorf("daemon %s: --config is required", sub)
	}
	fn := sup.Start
	if sub == "restart" {
		fn = sup.Restart
	}
	bind := addr
	if port != "" {
		cfg, err := loadConfig(config)
		if err != nil {
			return fmt.Errorf("daemon %s: --port: load config: %w", sub, err)
		}
		if bind, err = addrForPort(cfg.Listen.HTTPAddr, port); err != nil {
			return fmt.Errorf("daemon %s: %w", sub, err)
		}
	}
	inst, err := fn(name, config, bind)
	if err != nil {
		return err
	}
	printInstance(stdout, inst, false)
	return nil
}

// wildcardBind is the bind host that reaches every interface. `up --lan` uses
// it rather than pinning this host's current LAN IP: a pinned address stops
// resolving the moment DHCP hands out a different one, and the instance then
// fails to bind at all. The printed URL still shows a routable address —
// netutil.AdvertiseHostPort resolves the wildcard for display.
const wildcardBind = "0.0.0.0"

// addrForPort combines a configured address with a --port override: the host
// is kept, only the port moves. It is the same rule overrideListen applies
// inside the server, used here so the address the supervisor records is the
// one the child will bind, rather than two derivations that can disagree.
func addrForPort(configuredAddr, port string) (string, error) {
	host, err := hostForPortOverride(configuredAddr)
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(host, port), nil
}

// applyUpOverrides folds the command-line reachability flags into the registry
// before it is resolved into addresses.
//
// --port previously did nothing here at all: the registry always produces an
// address, that address became --http-addr, and the flag was dropped without a
// word — so an operator who asked for a port got the registry's auto-assigned
// one on the registry's default bind, which is loopback. Silently serving
// somewhere other than where the operator asked is the failure this whole flag
// pair exists to avoid.
func applyUpOverrides(reg *daemonRegistry, port, httpAddr string, lan bool) error {
	if httpAddr != "" {
		return fmt.Errorf("daemon up: --http-addr does not apply to a registry (it assigns one address per instance); " +
			"use --lan and --port for a single instance, or set bind/port in the registry")
	}
	if lan {
		reg.Bind = wildcardBind
	}
	if port == "" {
		return nil
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return fmt.Errorf("daemon up: --port %q is not a valid port", port)
	}
	if len(reg.Instances) != 1 {
		return fmt.Errorf("daemon up: --port names one instance's port, but the registry declares %d; "+
			"pin each instance's port in the registry instead", len(reg.Instances))
	}
	reg.Instances[0].Port = p
	return nil
}

// loopbackNotice returns the warning to print for an instance bound to
// loopback, or "" when the address is reachable from elsewhere.
//
// Loopback stays the registry default because widening it is a security
// decision an operator must make deliberately. Saying nothing about it is a
// different matter: this deployment exists to serve agents on other machines,
// and a loopback bind means they get connection-refused with nothing in the
// output that explains why.
func loopbackNotice(addr, registryPath string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !isLoopbackHost(host) {
		return ""
	}
	return fmt.Sprintf("loopback only — other machines on this subnet cannot reach it. "+
		"Pass --lan, or set `bind: %s` in %s.", wildcardBind, registryPath)
}

// isLoopbackHost reports whether a bind host answers only on this machine. An
// empty host is the wildcard form (every interface), not loopback.
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func printInstance(w io.Writer, i supervisedInstance, probeReady bool) {
	state := "stopped"
	if i.Running {
		state = fmt.Sprintf("running (pid %d)", i.PID)
		if i.Addr != "" {
			state += fmt.Sprintf(" — http://%s/mcp", advertiseHostPort(i.Addr))
			if probeReady {
				if serviceable(i.Addr) {
					state += " [serviceable]"
				} else {
					state += " [not serviceable]"
				}
			}
		}
	}
	_, _ = fmt.Fprintf(w, "[%s] %s\n", i.Name, state)
}

// runReload health-gated blue-green reloads registry instances (all, or the one
// named by nameFilter), reusing each running instance's recorded address and its
// config (explicit, or the one generated under runDir). It reports per instance
// and returns an error if any reload did not come up healthy.
func runReload(sup *supervisor, reg *daemonRegistry, nameFilter, runDir string, stdout io.Writer) error {
	var firstErr error
	matched := false
	for _, e := range reg.Instances {
		if nameFilter != "" && e.Name != nameFilter {
			continue
		}
		matched = true
		cur := sup.Status(e.Name)
		if !cur.Running || cur.Addr == "" {
			_, _ = fmt.Fprintf(stdout, "[%s] not running — start it with `daemon up`\n", e.Name)
			if firstErr == nil {
				firstErr = fmt.Errorf("daemon reload: %s is not running", e.Name)
			}
			continue
		}
		cfg := e.Config
		if cfg == "" {
			cfg = filepath.Join(runDir, e.Name+".yaml")
		}
		inst, err := sup.Reload(e.Name, cfg, cur.Addr, reloadOptions{})
		if err != nil {
			_, _ = fmt.Fprintf(stdout, "[%s] %v\n", e.Name, err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		_, _ = fmt.Fprintf(stdout, "[%s] reloaded (pid %d) — http://%s/mcp\n",
			inst.Name, inst.PID, advertiseHostPort(cur.Addr))
	}
	if nameFilter != "" && !matched {
		return fmt.Errorf("daemon reload: no instance named %q in the registry", nameFilter)
	}
	return firstErr
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
