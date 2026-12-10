package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeModuleFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		full := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(full), err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
}

func assertHasRule(t *testing.T, report *Report, ruleID string) {
	t.Helper()
	for _, v := range report.Violations {
		if v.RuleID == ruleID {
			return
		}
	}
	t.Fatalf("expected violation with rule %s, got: %+v", ruleID, report.Violations)
}

func assertNoRule(t *testing.T, report *Report, ruleID string) {
	t.Helper()
	for _, v := range report.Violations {
		if v.RuleID == ruleID {
			t.Fatalf("unexpected violation for rule %s: %+v", ruleID, v)
		}
	}
}

func TestAF01_PkgCannotImportInternal(t *testing.T) {
	t.Run("clean pkg passes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":               "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/model/model.go":   "package model\n\ntype ID string\n",
			"internal/core/a/a.go": "package a\n\nimport _ \"example.com/testmod/pkg/model\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !rep.Passed {
			t.Fatalf("expected pass, got violations: %+v", rep.Violations)
		}
	})

	t.Run("new pkg importing internal fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/storage/s/s.go": "package s\n\nvar X = 1\n",
			"pkg/security/bad/bad.go": "package bad\n\nimport _ \"example.com/testmod/internal/storage/s\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if rep.Passed {
			t.Fatal("expected failure")
		}
		assertHasRule(t, rep, "AF-01")
	})

	t.Run("pkg importing internal fails in both default and strict modes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                      "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/graph/persist/p.go": "package persist\n\nvar P = 1\n",
			"pkg/graph/store/store.go":    "package store\n\nimport _ \"example.com/testmod/internal/graph/persist\"\n",
		})
		repDefault, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run default: %v", err)
		}
		assertHasRule(t, repDefault, "AF-01")

		repStrict, err := Run(Config{RootDir: root, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run strict: %v", err)
		}
		assertHasRule(t, repStrict, "AF-01")
	})
}

func TestAF02_StrictFiveLayerDAG(t *testing.T) {
	t.Run("valid top-down DAG passes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/model/m.go":        "package model\n\ntype Node struct{}\n",
			"pkg/store/sqlite/s.go": "package sqlite\n\nimport _ \"example.com/testmod/pkg/model\"\n",
			"pkg/scope/go/scope.go": "package goscope\n\nimport _ \"example.com/testmod/pkg/store/sqlite\"\n",
			"pkg/cks/eng/eng.go":    "package eng\n\nimport _ \"example.com/testmod/pkg/scope/go\"\n",
			"cmd/cks/main.go":       "package main\n\nimport _ \"example.com/testmod/pkg/cks/eng\"\n\nfunc main() {}\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if !rep.Passed {
			t.Fatalf("expected pass, got: %+v", rep.Violations)
		}
	})

	layerCases := []struct {
		name  string
		files map[string]string
	}{
		{
			name: "L0 imports L1",
			files: map[string]string{
				"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
				"pkg/store/sqlite/s.go": "package sqlite\n",
				"pkg/model/m.go":        "package model\n\nimport _ \"example.com/testmod/pkg/store/sqlite\"\n",
			},
		},
		{
			name: "L1 imports L2",
			files: map[string]string{
				"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/core/m/m.go":    "package m\n",
				"internal/storage/s/s.go": "package s\n\nimport _ \"example.com/testmod/internal/core/m\"\n",
			},
		},
		{
			name: "L2 imports L3",
			files: map[string]string{
				"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/knowledge/k.go": "package knowledge\n",
				"internal/core/m/m.go":    "package m\n\nimport _ \"example.com/testmod/internal/knowledge\"\n",
			},
		},
		{
			name: "L3 imports L4",
			files: map[string]string{
				"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/mcp/f/f.go":     "package f\n",
				"internal/knowledge/k.go": "package knowledge\n\nimport _ \"example.com/testmod/internal/mcp/f\"\n",
			},
		},
		{
			name: "scope imports frontend",
			files: map[string]string{
				"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
				"pkg/frontend/go/fe.go": "package gofe\n",
				"pkg/scope/go/scope.go": "package goscope\n\nimport _ \"example.com/testmod/pkg/frontend/go\"\n",
			},
		},
		{
			name: "import cycle detected by Tarjan SCC",
			files: map[string]string{
				"go.mod":          "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/a/a.go": "package a\n\nimport _ \"example.com/testmod/internal/b\"\n",
				"internal/b/b.go": "package b\n\nimport _ \"example.com/testmod/internal/a\"\n",
			},
		},
	}

	for _, tc := range layerCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeModuleFiles(t, root, tc.files)
			rep, err := Run(Config{RootDir: root})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			assertHasRule(t, rep, "AF-02")
		})
	}

	t.Run("L3 v2build->knowledge passes and L2->L3 fails in default and strict modes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/knowledge/k.go": "package knowledge\n",
			"internal/v2build/b.go":   "package v2build\n\nimport _ \"example.com/testmod/internal/knowledge\"\n",
		})
		repDefault, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run default: %v", err)
		}
		assertNoRule(t, repDefault, "AF-02")

		repStrict, err := Run(Config{RootDir: root, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run strict: %v", err)
		}
		assertNoRule(t, repStrict, "AF-02")

		badRoot := t.TempDir()
		writeModuleFiles(t, badRoot, map[string]string{
			"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/knowledge/k.go": "package knowledge\n",
			"internal/core/x/x.go":    "package x\n\nimport _ \"example.com/testmod/internal/knowledge\"\n",
		})
		badStrict, err := Run(Config{RootDir: badRoot, EnforceNoTransitional: true})
		if err != nil {
			t.Fatalf("Run bad strict: %v", err)
		}
		assertHasRule(t, badStrict, "AF-02")
	})

	burnedDownCases := []struct {
		name  string
		files map[string]string
	}{
		{
			name: "scope/typescript -> frontends/treesitter rejected in default and strict modes",
			files: map[string]string{
				"go.mod":                             "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/frontends/treesitter/t.go": "package treesitter\n",
				"internal/scope/typescript/s.go":     "package typescript\n\nimport _ \"example.com/testmod/internal/frontends/treesitter\"\n",
			},
		},
		{
			name: "storage/vector -> core/model rejected in default and strict modes",
			files: map[string]string{
				"go.mod":                       "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/core/model/m.go":     "package model\n",
				"internal/storage/vector/v.go": "package vector\n\nimport _ \"example.com/testmod/internal/core/model\"\n",
			},
		},
		{
			name: "core/merge -> retrieval/trigram rejected in default and strict modes",
			files: map[string]string{
				"go.mod":                          "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/retrieval/trigram/t.go": "package trigram\n",
				"internal/core/merge/m.go":        "package merge\n\nimport _ \"example.com/testmod/internal/retrieval/trigram\"\n",
			},
		},
		{
			name: "retrieval/composer -> mcp/wire rejected in default and strict modes",
			files: map[string]string{
				"go.mod":                           "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/mcp/wire/w.go":           "package wire\n",
				"internal/retrieval/composer/c.go": "package composer\n\nimport _ \"example.com/testmod/internal/mcp/wire\"\n",
			},
		},
	}

	for _, tc := range burnedDownCases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeModuleFiles(t, root, tc.files)
			repDefault, err := Run(Config{RootDir: root})
			if err != nil {
				t.Fatalf("Run default: %v", err)
			}
			assertHasRule(t, repDefault, "AF-02")

			repStrict, err := Run(Config{RootDir: root, EnforceNoTransitional: true})
			if err != nil {
				t.Fatalf("Run strict: %v", err)
			}
			assertHasRule(t, repStrict, "AF-02")
		})
	}
}

func TestAF03_PureGoCoreNoCGO(t *testing.T) {
	t.Run("pure Go L0 passes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/security/guard/g.go": "package guard\n\nfunc Clean(s string) string { return s }\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-03")
	})

	t.Run("CGO import in pure-Go package fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/security/guard/g.go": "package guard\n\nimport \"C\"\n\nfunc Bad() {}\n",
			"pkg/store/sqlite/s.go":   "package sqlite\n\nimport \"C\"\n\nfunc Bad() {}\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-03")
	})
}

func TestAF04_V2MustNotImportLegacyV1(t *testing.T) {
	t.Run("clean v2 passes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":             "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/model/m.go":     "package model\n",
			"pkg/cks/eng/eng.go": "package eng\n\nimport _ \"example.com/testmod/pkg/model\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-04")
	})

	t.Run("v2 importing legacy v1 fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                      "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/graph/persist/p.go": "package persist\n",
			"pkg/cks/eng/eng.go":          "package eng\n\nimport _ \"example.com/testmod/internal/graph/persist\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-04")
	})

	t.Run("v2 importing legacy v1 rejected in default and strict modes", func(t *testing.T) {
		cases := []struct {
			name  string
			files map[string]string
		}{
			{
				name: "storage/sqlite -> graph/persist",
				files: map[string]string{
					"go.mod":                       "module example.com/testmod\n\ngo 1.25.0\n",
					"internal/graph/persist/p.go":  "package persist\n",
					"internal/storage/sqlite/s.go": "package sqlite\n\nimport _ \"example.com/testmod/internal/graph/persist\"\n",
				},
			},
			{
				name: "storage/vector -> vector/query",
				files: map[string]string{
					"go.mod":                       "module example.com/testmod\n\ngo 1.25.0\n",
					"internal/vector/query/q.go":   "package query\n",
					"internal/storage/vector/v.go": "package vector\n\nimport _ \"example.com/testmod/internal/vector/query\"\n",
				},
			},
			{
				name: "core/merge -> system/cfg",
				files: map[string]string{
					"go.mod":                     "module example.com/testmod\n\ngo 1.25.0\n",
					"internal/system/cfg/cfg.go": "package cfg\n",
					"internal/core/merge/m.go":   "package merge\n\nimport _ \"example.com/testmod/internal/system/cfg\"\n",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				writeModuleFiles(t, root, tc.files)
				repDefault, err := Run(Config{RootDir: root})
				if err != nil {
					t.Fatalf("Run default: %v", err)
				}
				assertHasRule(t, repDefault, "AF-04")

				repStrict, err := Run(Config{RootDir: root, EnforceNoTransitional: true})
				if err != nil {
					t.Fatalf("Run strict: %v", err)
				}
				assertHasRule(t, repStrict, "AF-04")
			})
		}
	})
}

func TestAF05_CoreL2NoOntologyRPCPluginOrLLMSDK(t *testing.T) {
	t.Run("clean L2 passes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":         "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/model/m.go": "package model\n",
			"pkg/graph/g.go": "package graph\n\nimport _ \"example.com/testmod/pkg/model\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-05")
	})

	cases := []struct {
		name  string
		files map[string]string
	}{
		{
			name: "L2 imports pkg/ontology",
			files: map[string]string{
				"go.mod":                 "module example.com/testmod\n\ngo 1.25.0\n",
				"pkg/ontology/onto/o.go": "package onto\n",
				"pkg/graph/g.go":         "package graph\n\nimport _ \"example.com/testmod/pkg/ontology/onto\"\n",
			},
		},
		{
			name: "L2 imports pkg/ext/rpcplugin",
			files: map[string]string{
				"go.mod":                   "module example.com/testmod\n\ngo 1.25.0\n",
				"pkg/ext/rpcplugin/rpc.go": "package rpcplugin\n",
				"internal/core/m/m.go":     "package m\n\nimport _ \"example.com/testmod/pkg/ext/rpcplugin\"\n",
			},
		},
		{
			name: "L2 imports openai SDK",
			files: map[string]string{
				"go.mod":               "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/core/m/m.go": "package m\n\nimport _ \"github.com/openai/openai-go\"\n",
			},
		},
		{
			name: "L2 imports anthropic SDK",
			files: map[string]string{
				"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
				"pkg/scope/go/scope.go": "package goscope\n\nimport _ \"github.com/anthropics/anthropic-sdk-go\"\n",
			},
		},
		{
			name: "L2 imports genai SDK",
			files: map[string]string{
				"go.mod":          "module example.com/testmod\n\ngo 1.25.0\n",
				"pkg/vector/v.go": "package vector\n\nimport _ \"google.golang.org/genai\"\n",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeModuleFiles(t, root, tc.files)
			rep, err := Run(Config{RootDir: root})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			assertHasRule(t, rep, "AF-05")
		})
	}
}

func TestAF06_MetricsGate(t *testing.T) {
	t.Run("LOC gate triggered when CheckMetrics is true", func(t *testing.T) {
		root := t.TempDir()
		var sb strings.Builder
		sb.WriteString("package big\n")
		for i := 0; i < 60; i++ {
			fmt.Fprintf(&sb, "var V%d = %d\n", i, i)
		}
		writeModuleFiles(t, root, map[string]string{
			"go.mod":         "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/big/big.go": sb.String(),
		})
		repOff, err := Run(Config{RootDir: root, CheckMetrics: false, MaxPkgLOC: 20})
		if err != nil {
			t.Fatalf("Run off: %v", err)
		}
		assertNoRule(t, repOff, "AF-06")

		repOn, err := Run(Config{RootDir: root, CheckMetrics: true, MaxPkgLOC: 20})
		if err != nil {
			t.Fatalf("Run on: %v", err)
		}
		assertHasRule(t, repOn, "AF-06")
	})

	t.Run("FanOut gate triggered when CheckMetrics is true", func(t *testing.T) {
		root := t.TempDir()
		files := map[string]string{
			"go.mod": "module example.com/testmod\n\ngo 1.25.0\n",
		}
		var imp strings.Builder
		imp.WriteString("package coupled\n\nimport (\n")
		for i := 0; i < 4; i++ {
			pkg := fmt.Sprintf("pkg/d%d", i)
			files[pkg+"/d.go"] = fmt.Sprintf("package d%d\n", i)
			fmt.Fprintf(&imp, "\t_ \"example.com/testmod/%s\"\n", pkg)
		}
		imp.WriteString(")\n")
		files["pkg/coupled/c.go"] = imp.String()
		writeModuleFiles(t, root, files)

		rep, err := Run(Config{RootDir: root, CheckMetrics: true, MaxPkgFanOut: 2})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-06")
	})
}

func TestAF07_ASTPackLeakCheck(t *testing.T) {
	t.Run("comments placeholders imports and tests are allowed", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                   "module example.com/testmod\n\ngo 1.25.0\n",
			"projects/acme/pack.yaml":  "name: acme\n",
			"pkg/acmehelper/h.go":      "// Example: acme pack\npackage acmehelper\n\nconst Marker = \"projects/\"\nconst Hint = \"projects/<pack>/config.yaml\"\n",
			"pkg/acmehelper/h_test.go": "package acmehelper\n\nconst testFixture = \"projects/acme/test\"\n",
			"cmd/app/main.go":          "package main\n\nimport _ \"example.com/testmod/pkg/acmehelper\"\n\nfunc main() {}\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-07")
	})

	t.Run("hardcoded projects/<pack> literal fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":              "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/eng/eng.go": "package eng\n\nconst DefaultPath = \"projects/widget/config.yaml\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-07")
	})

	t.Run("case-insensitive pack name literal fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                  "module example.com/testmod\n\ngo 1.25.0\n",
			"projects/acme/pack.yaml": "name: acme\n",
			"pkg/wire/w.go":           "package wire\n\nconst Label = `AcmeKnowledge`\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-07")
	})

	t.Run("zero AF-07 exemptions remain", func(t *testing.T) {
		if len(af07PermanentExemptFiles) != 0 || len(af07TransitionalExemptFiles) != 0 {
			t.Fatalf("expected 0 AF-07 exemptions, got permanent=%v transitional=%v", af07PermanentExemptFiles, af07TransitionalExemptFiles)
		}
		if isAF07Exempt("pkg/mcp/namespace.go", false) || isAF07Exempt("pkg/mcp/namespace.go", true) {
			t.Fatalf("pkg/mcp/namespace.go must not be AF-07 exempt")
		}
	})
}

func TestAF08_ForbiddenCGOSQLiteDrivers(t *testing.T) {
	t.Run("modernc.org/sqlite passes", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/store/sqlite/s.go": "package sqlite\n\nimport _ \"modernc.org/sqlite\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertNoRule(t, rep, "AF-08")
	})

	t.Run("go-sqlite3 fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
			"pkg/store/sqlite/s.go": "package sqlite\n\nimport _ \"github.com/mattn/go-sqlite3\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-08")
	})

	t.Run("sqlite-vec-go-bindings fails", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":                       "module example.com/testmod\n\ngo 1.25.0\n",
			"internal/storage/sqlite/s.go": "package sqlite\n\nimport _ \"github.com/asg017/sqlite-vec-go-bindings/cgo\"\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-08")
	})

	t.Run("cmd importing go-sqlite3 and go.mod requiring CGO SQLite fail", func(t *testing.T) {
		root := t.TempDir()
		writeModuleFiles(t, root, map[string]string{
			"go.mod":          "module example.com/testmod\n\ngo 1.25.0\n\nrequire github.com/mattn/go-sqlite3 v1.14.44\n",
			"cmd/app/main.go": "package main\n\nimport _ \"github.com/mattn/go-sqlite3\"\n\nfunc main() {}\n",
		})
		rep, err := Run(Config{RootDir: root})
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		assertHasRule(t, rep, "AF-08")
		var sawGoMod, sawCmd bool
		for _, v := range rep.Violations {
			if v.RuleID != "AF-08" {
				continue
			}
			if v.File == "go.mod" {
				sawGoMod = true
			}
			if v.Package == "cmd/app" {
				sawCmd = true
			}
		}
		if !sawGoMod || !sawCmd {
			t.Fatalf("expected AF-08 violations on both go.mod and cmd/app, got: %+v", rep.Violations)
		}
	})
}

func TestAF09_LegacyEngineIsolation(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
	}{
		{
			name: "graph imports vector",
			files: map[string]string{
				"go.mod":                 "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/vector/q/q.go": "package q\n",
				"internal/graph/g/g.go":  "package g\n\nimport _ \"example.com/testmod/internal/vector/q\"\n",
			},
		},
		{
			name: "setup imports system",
			files: map[string]string{
				"go.mod":                     "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/system/cfg/cfg.go": "package cfg\n",
				"internal/setup/s.go":        "package setup\n\nimport _ \"example.com/testmod/internal/system/cfg\"\n",
			},
		},
		{
			name: "cmd/cks imports graph",
			files: map[string]string{
				"go.mod":                "module example.com/testmod\n\ngo 1.25.0\n",
				"internal/graph/g/g.go": "package g\n",
				"cmd/cks/sub/sub.go":    "package sub\n\nimport _ \"example.com/testmod/internal/graph/g\"\n",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeModuleFiles(t, root, tc.files)
			rep, err := Run(Config{RootDir: root})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			assertHasRule(t, rep, "AF-09")
		})
	}
}

func TestLiveRepository(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repoRoot, "go.mod")); err != nil {
		t.Fatalf("repo root %s missing go.mod: %v", repoRoot, err)
	}

	rep, err := Run(Config{
		RootDir:      repoRoot,
		CheckMetrics: true,
	})
	if err != nil {
		t.Fatalf("Run on live repo: %v", err)
	}
	if rep.PackagesChecked == 0 {
		t.Fatal("expected non-zero packages checked")
	}
	if !rep.Passed || len(rep.Violations) != 0 {
		t.Fatalf("expected 0 violations on live repo with transitional baseline, got %d: %+v", len(rep.Violations), rep.Violations)
	}

	strictRep, err := Run(Config{
		RootDir:               repoRoot,
		CheckMetrics:          true,
		EnforceNoTransitional: true,
	})
	if err != nil {
		t.Fatalf("Run strict on live repo: %v", err)
	}
	if !strictRep.Passed || len(strictRep.Violations) != 0 {
		t.Fatalf("expected 0 violations on live repo with EnforceNoTransitional, got %d: %+v", len(strictRep.Violations), strictRep.Violations)
	}
}
