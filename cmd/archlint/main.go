// Command archlint enforces AST and package-graph architectural fitness
// functions (AF-01 through AF-09) across the knowledge-system module,
// superseding scripts/check-boundaries.sh.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
)

func main() {
	var cfg Config
	flag.StringVar(&cfg.RootDir, "root", ".", "repository root directory containing go.mod")
	flag.BoolVar(&cfg.JSONOutput, "json", false, "emit structured JSON report")
	flag.BoolVar(&cfg.CheckMetrics, "strict-metrics", false, "enforce AF-06 package LOC/fan-out and AST function size/complexity gates")
	flag.BoolVar(&cfg.EnforceNoTransitional, "enforce-no-transitional", false, "disable transitional legacy exemptions (strict v2 target mode)")
	flag.Parse()

	report, err := Run(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "archlint: error: %v\n", err)
		os.Exit(2)
	}

	if cfg.JSONOutput {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			fmt.Fprintf(os.Stderr, "archlint: encode json: %v\n", err)
			os.Exit(2)
		}
		if !report.Passed {
			os.Exit(1)
		}
		return
	}

	if report.Passed {
		fmt.Printf("archlint: OK (%d packages, 0 violations)\n", report.PackagesChecked)
		return
	}

	for _, v := range report.Violations {
		loc := v.Package
		if v.File != "" {
			if v.Line > 0 {
				loc = fmt.Sprintf("%s (%s:%d)", v.Package, v.File, v.Line)
			} else {
				loc = fmt.Sprintf("%s (%s)", v.Package, v.File)
			}
		}
		fmt.Fprintf(os.Stderr, "[%s] %s %s: %s\n", v.RuleID, v.Severity, loc, v.Detail)
	}
	fmt.Fprintf(os.Stderr, "archlint: FAILED (%d packages, %d violations)\n", report.PackagesChecked, len(report.Violations))
	os.Exit(1)
}
