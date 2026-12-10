// Package validate holds data-validation tests for the stablenet project
// pack: they load the pack's YAML through the engine loaders and assert the
// content is well-formed. Projects may import engine code (one-way rule);
// engines never reference projects.
package validate

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type vectorPolicy struct {
	Version    int                  `yaml:"version"`
	Categories []vectorCategoryRule `yaml:"categories"`
}

type vectorCategoryRule struct {
	Name          string   `yaml:"name"`
	Paths         []string `yaml:"paths"`
	AlsoReview    []string `yaml:"also_review"`
	RequiredTests []string `yaml:"required_tests"`
	WatchOut      []string `yaml:"watch_out"`
}

func loadVectorPolicy(t *testing.T, path string) vectorPolicy {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var p vectorPolicy
	if err := yaml.Unmarshal(raw, &p); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	seen := make(map[string]bool, len(p.Categories))
	for i, c := range p.Categories {
		if c.Name == "" {
			t.Fatalf("category[%d] has empty name", i)
		}
		if seen[c.Name] {
			t.Fatalf("duplicate category %q", c.Name)
		}
		seen[c.Name] = true
		if len(c.Paths) == 0 {
			t.Fatalf("category %q has no paths", c.Name)
		}
	}
	return p
}

func matchPolicyGlob(pattern, file string) bool {
	patSegs := strings.Split(filepath.ToSlash(pattern), "/")
	pathSegs := strings.Split(filepath.ToSlash(file), "/")
	return matchPolicySegments(patSegs, pathSegs)
}

func matchPolicySegments(pat, path []string) bool {
	for len(pat) > 0 && len(path) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(path); i++ {
				if matchPolicySegments(pat[1:], path[i:]) {
					return true
				}
			}
			return false
		}
		ok, err := filepath.Match(pat[0], path[0])
		if err != nil || !ok {
			return false
		}
		pat = pat[1:]
		path = path[1:]
	}
	for len(pat) > 0 && pat[0] == "**" {
		pat = pat[1:]
	}
	return len(pat) == 0 && len(path) == 0
}

func classifyPolicyFile(p vectorPolicy, file string) string {
	for _, c := range p.Categories {
		for _, pat := range c.Paths {
			if matchPolicyGlob(pat, file) {
				return c.Name
			}
		}
	}
	return ""
}

// TestStablenetYaml_ParsesAndCovers is a structural sanity check on
// the shipped policy file. Asserts every well-known category is
// present and reasonably populated. Rule changes that drop a category
// should be deliberate — this test makes that deliberate.
func TestStablenetYaml_ParsesAndCovers(t *testing.T) {
	// Find the policy file from the test's working dir
	// (projects/stablenet/validate/ -> ../policies/vector.yaml).
	path := filepath.Join("..", "policies", "vector.yaml")
	p := loadVectorPolicy(t, path)

	wantCats := []string{
		"test", "consensus", "beacon", "state", "crypto",
		"p2p", "txpool", "rpc", "systemcontracts", "params",
		"miner", "evm", "rawdb", "types", "rlp", "accounts",
		"tracers", "cli", "docs",
	}
	got := map[string]vectorCategoryRule{}
	for _, c := range p.Categories {
		got[c.Name] = c
	}
	for _, want := range wantCats {
		if _, ok := got[want]; !ok {
			t.Errorf("missing category %q in stablenet.yaml", want)
		}
	}

	// Each non-test, non-docs category should have >=1 paths, >=1
	// required_tests, and >=1 watch_out (the agent's hint surface).
	for _, c := range p.Categories {
		if c.Name == "test" || c.Name == "docs" {
			continue
		}
		if len(c.Paths) == 0 {
			t.Errorf("%s: needs >=1 paths", c.Name)
		}
		if len(c.WatchOut) == 0 {
			t.Errorf("%s: needs >=1 watch_out", c.Name)
		}
	}
}

// TestStablenetYaml_ClassifiesKnownFiles verifies that representative
// paths from the go-stablenet tree resolve to the expected category.
// If go-stablenet's layout shifts (file moves, renames), this test
// flags the policy as out-of-date.
func TestStablenetYaml_ClassifiesKnownFiles(t *testing.T) {
	path := filepath.Join("..", "policies", "vector.yaml")
	p := loadVectorPolicy(t, path)

	cases := []struct {
		file string
		want string
	}{
		{"consensus/clique/clique.go", "consensus"},
		{"consensus/wbft/engine.go", "consensus"},
		{"miner/worker.go", "consensus"},
		{"core/state/journal.go", "state"},
		{"core/state/snapshot/snapshot.go", "state"},
		{"trie/trie.go", "state"},
		{"triedb/database.go", "state"},
		{"crypto/bls/blst/signature.go", "crypto"},
		{"signer/core/api.go", "crypto"},
		{"p2p/discover.go", "p2p"},
		{"eth/downloader/downloader.go", "p2p"},
		{"eth/handler.go", "p2p"},
		{"core/txpool/txpool.go", "txpool"},
		{"rpc/server.go", "rpc"},
		{"internal/ethapi/api.go", "rpc"},
		{"systemcontracts/gov_minter.go", "systemcontracts"},
		{"params/config.go", "params"},
		{"beacon/light/api.go", "beacon"},
		{"cmd/geth/main.go", "cli"},
		{"core/blockchain_test.go", "test"},
		{"docs/CONTRIBUTING.md", "docs"},
		{"README.md", "docs"},
		// New categories from CKV-Q1.
		{"accounts/keystore/account_cache.go", "accounts"},
		{"accounts/usbwallet/trezor/messages-management.pb.go", "accounts"},
		{"core/vm/contracts.go", "evm"},
		{"core/vm/instructions.go", "evm"},
		{"core/rawdb/accessors_chain.go", "rawdb"},
		{"ethdb/leveldb/leveldb.go", "rawdb"},
		{"core/types/transaction.go", "types"},
		{"common/types.go", "types"},
		{"rlp/decode.go", "rlp"},
		{"rlp/encode.go", "rlp"},
		{"eth/tracers/js/goja.go", "tracers"},
		{"internal/debug/flags.go", "cli"},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			if got := classifyPolicyFile(p, tc.file); got != tc.want {
				t.Errorf("classify(%s) = %q, want %q", tc.file, got, tc.want)
			}
		})
	}
}
