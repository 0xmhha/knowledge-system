package setup

import (
	"testing"
)

func TestResolveToolchainExtra_DefaultsToLocalAndOffline(t *testing.T) {
	t.Run("unset defaults to GOTOOLCHAIN=local and GOPROXY=off", func(t *testing.T) {
		extra := resolveToolchainExtra(func(string) string { return "" }, func(name string) string {
			if name == "GOPATH" {
				return "/operator/go"
			}
			return ""
		})
		if extra["GOPATH"] != "/operator/go" {
			t.Errorf("GOPATH = %q, want /operator/go", extra["GOPATH"])
		}
		if extra["GOTOOLCHAIN"] != "local" {
			t.Errorf("GOTOOLCHAIN = %q, want local", extra["GOTOOLCHAIN"])
		}
		if extra["GOPROXY"] != "off" {
			t.Errorf("GOPROXY = %q, want off", extra["GOPROXY"])
		}
	})

	t.Run("respects explicit operator env values", func(t *testing.T) {
		env := map[string]string{
			"GOPATH":      "/custom/go",
			"GOTOOLCHAIN": "go1.25.0",
			"GOPROXY":     "file:///cache",
		}
		extra := resolveToolchainExtra(func(k string) string { return env[k] }, func(string) string {
			t.Fatal("resolveVar should not be called when GOPATH is set")
			return ""
		})
		if _, has := extra["GOPATH"]; has {
			t.Errorf("unexpected GOPATH override in %v", extra)
		}
		if _, has := extra["GOTOOLCHAIN"]; has {
			t.Errorf("unexpected GOTOOLCHAIN override in %v", extra)
		}
		if _, has := extra["GOPROXY"]; has {
			t.Errorf("unexpected GOPROXY override in %v", extra)
		}
	})
}
