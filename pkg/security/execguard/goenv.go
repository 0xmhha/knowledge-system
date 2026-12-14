package execguard

import (
	"maps"
	"os"
	"slices"
	"strings"
)

const (
	envGoProxy     = "GOPROXY"
	envGoToolchain = "GOTOOLCHAIN"
	envGoEnv       = "GOENV"
)

var defaultGoEnvAllowlist = append(
	DefaultAllowedEnvKeys(),
	"HOME",
	"XDG_CACHE_HOME",
	"GOROOT",
	"GOPATH",
	"GOMODCACHE",
	"GOCACHE",
	"GOTMPDIR",
	"GOTOOLCHAIN",
	"GOPROXY",
	"GONOPROXY",
	"GOSUMDB",
	"GONOSUMDB",
	"GOPRIVATE",
	"GOENV",
	"TMP",
	"TEMP",
	"GOOS",
	"GOARCH",
	"GOARM",
	"GOAMD64",
	"CGO_ENABLED",
	"CC",
	"CXX",
	"AR",
	"SDKROOT",
	"DEVELOPER_DIR",
)

var defaultGoEnvAllowlistSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(defaultGoEnvAllowlist))
	for _, k := range defaultGoEnvAllowlist {
		if k != "" {
			m[k] = struct{}{}
		}
	}
	return m
}()

// DefaultGoEnvAllowlist returns a fresh copy of the canonical Go subprocess
// environment variable allowlist shared by scope, buildscope, and frontend
// callers.
func DefaultGoEnvAllowlist() []string {
	return slices.Clone(defaultGoEnvAllowlist)
}

// GoEnvOptions configures sanitized Go subprocess environment construction.
type GoEnvOptions struct {
	// RepoDir is the untrusted repository directory used to sanitize PATH
	// when Guard is nil.
	RepoDir string
	// Guard optionally provides an existing RepoGuard (for example guarding
	// multiple roots) used to sanitize PATH.
	Guard *RepoGuard
	// BaseEnv supplies source KEY=VALUE entries to filter through
	// DefaultGoEnvAllowlist. When nil, os.Environ() is read.
	BaseEnv []string
	// Extra provides caller-supplied allowlisted overrides (such as GOOS,
	// GOARCH, CGO_ENABLED, or GOCACHE).
	Extra map[string]string
	// AllowNetworkProxy opts in to inheriting/setting GOPROXY instead of
	// forcing GOPROXY=off.
	AllowNetworkProxy bool
	// AllowToolchainDownload opts in to inheriting/setting GOTOOLCHAIN instead
	// of forcing GOTOOLCHAIN=local.
	AllowToolchainDownload bool
}

// BuildGoEnvMap builds a hardened Go subprocess environment map according to
// opts. By default it strips non-allowlisted variables (secrets, loader hooks),
// forces GOPROXY=off, GOTOOLCHAIN=local, GOENV=off, GOFLAGS="", GOWORK=off,
// applies GitIsolatedEnv, and sanitizes PATH against RepoDir/Guard.
func BuildGoEnvMap(opts GoEnvOptions) map[string]string {
	base := opts.BaseEnv
	if base == nil {
		base = os.Environ()
	}

	envMap := make(map[string]string, len(defaultGoEnvAllowlist)+16)
	for _, entry := range base {
		k, v, ok := strings.Cut(entry, "=")
		if !ok || k == "" {
			continue
		}
		if _, allowed := defaultGoEnvAllowlistSet[k]; !allowed {
			continue
		}
		if (k == envGoProxy && !opts.AllowNetworkProxy) ||
			(k == envGoToolchain && !opts.AllowToolchainDownload) ||
			k == envGoEnv {
			continue
		}
		envMap[k] = v
	}

	for k, v := range opts.Extra {
		if k == "" {
			continue
		}
		if _, allowed := defaultGoEnvAllowlistSet[k]; !allowed {
			continue
		}
		if (k == envGoProxy && !opts.AllowNetworkProxy) ||
			(k == envGoToolchain && !opts.AllowToolchainDownload) ||
			k == envGoEnv {
			continue
		}
		envMap[k] = v
	}

	// Enforce Go and Git isolation unconditionally on top of inherited and
	// caller-supplied entries.
	maps.Copy(envMap, GoIsolatedEnv())
	maps.Copy(envMap, GitIsolatedEnv())
	envMap[envGoEnv] = "off"
	if !opts.AllowNetworkProxy {
		envMap[envGoProxy] = "off"
	}
	if !opts.AllowToolchainDownload {
		envMap[envGoToolchain] = "local"
	}

	if pathVal, ok := envMap[envPath]; ok {
		var guard RepoGuard
		switch {
		case opts.Guard != nil:
			guard = *opts.Guard
		case opts.RepoDir != "":
			guard = NewRepoGuard(opts.RepoDir)
		}
		envMap[envPath] = guard.SanitizePath(pathVal)
	}

	return envMap
}

// BuildGoEnv returns the sorted KEY=VALUE subprocess environment slice built
// by BuildGoEnvMap.
func BuildGoEnv(opts GoEnvOptions) []string {
	return flattenEnv(BuildGoEnvMap(opts))
}
