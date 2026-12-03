package golden

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	mcp "github.com/mark3labs/mcp-go/mcp"
	server "github.com/mark3labs/mcp-go/server"

	"github.com/0xmhha/knowledge-system/internal/graph/buildpipe"
	"github.com/0xmhha/knowledge-system/internal/graph/persist"
	"github.com/0xmhha/knowledge-system/internal/graph/verify"
	"github.com/0xmhha/knowledge-system/pkg/graph/mcphandlers"
	"github.com/0xmhha/knowledge-system/pkg/graph/types"
)

// BaselineReport is the persisted JSON output emitted to baseline-v0.json.
type BaselineReport struct {
	SchemaVersion   string               `json:"schema_version"`
	DatasetID       string               `json:"dataset_id"`
	SplitsEvaluated []string             `json:"splits_evaluated"`
	Track           string               `json:"track"`
	HoldoutSealed   bool                 `json:"holdout_sealed"`
	HoldoutSHA256   string               `json:"holdout_sha256"`
	GeneratedAt     string               `json:"generated_at"`
	GraphBuild      GraphBuildMetrics    `json:"graph_build"`
	Axis1GraphTruth GraphTruth           `json:"axis1_graph_truth"`
	VerifyDetails   VerifySummary        `json:"verify_details"`
	Arms            map[string]ArmReport `json:"arms"`
}

// GraphBuildMetrics records real cold build output stats for the Go fixture.
type GraphBuildMetrics struct {
	GoFiles         int     `json:"go_files"`
	Nodes           int     `json:"nodes"`
	Edges           int     `json:"edges"`
	DBTotalBytes    int64   `json:"db_total_bytes"`
	DBBytesPerFile  int64   `json:"db_bytes_per_file"`
	BuildDurationMs float64 `json:"build_duration_ms"`
	ContentMode     string  `json:"content_mode"`
}

// VerifySummary exposes granular compiler truth counts from verify.RunGo.
type VerifySummary struct {
	DeclsTruth          int     `json:"decls_truth"`
	DeclsMatched        int     `json:"decls_matched"`
	StaticCallsTruth    int     `json:"static_calls_truth"`
	StaticCallsMatched  int     `json:"static_calls_matched"`
	StaticCallRecall    float64 `json:"static_call_recall"`
	IfaceCallsTruth     int     `json:"interface_calls_truth"`
	IfaceCallsMatched   int     `json:"interface_calls_matched"`
	OutsideCallsTruth   int     `json:"outside_calls_truth"`
	OutsideCallsMatched int     `json:"outside_calls_matched"`
	DispatchTruth       int     `json:"dispatch_truth"`
	DispatchMatched     int     `json:"dispatch_matched"`
}

// RunBaselineV0 builds the Go fixture graph with the current buildpipe, runs
// verify.RunGo, evaluates Arm0 (pure Go rg+Read scan) and Arm2 (CKG v0 MCP
// handlers under ContentBoth) ONLY on Track A Go dev+tune (15 cases),
// and optionally writes the report to outPath.
func RunBaselineV0(datasetPath, fixtureRoot, outPath string) (*BaselineReport, error) {
	return RunEvalWithContentMode(datasetPath, fixtureRoot, outPath, mcphandlers.ContentBoth)
}

// RunCurrentEval evaluates the Go fixture graph under the server's active
// DefaultContentMode (ContentText as of Wave 1A) on Track A Go dev+tune (15 cases).
func RunCurrentEval(datasetPath, fixtureRoot, outPath string) (*BaselineReport, error) {
	return RunEvalWithContentMode(datasetPath, fixtureRoot, outPath, mcphandlers.DefaultContentMode)
}

// RunEvalWithContentMode builds the Go fixture graph and evaluates Arm0 and Arm2
// under the specified MCP ContentMode on Track A Go dev+tune (15 cases).
func RunEvalWithContentMode(datasetPath, fixtureRoot, outPath string, mode mcphandlers.ContentMode) (*BaselineReport, error) {
	mcphandlers.SetContentMode(mode)
	defer mcphandlers.SetContentMode(mcphandlers.DefaultContentMode)

	ds, err := LoadDataset(datasetPath)
	if err != nil {
		return nil, err
	}
	holdoutHash, err := ComputeHoldoutHash(ds)
	if err != nil {
		return nil, err
	}

	// Strict anti-leakage guard: baseline tuning & measurement NEVER opens holdout.
	cases := ds.DevAndTune(TrackAGo)
	if len(cases) == 0 {
		return nil, fmt.Errorf("no dev+tune cases found for track %s", TrackAGo)
	}

	buildDir, err := os.MkdirTemp("", "cks-golden-baseline-*")
	if err != nil {
		return nil, fmt.Errorf("create temp build dir: %w", err)
	}
	defer os.RemoveAll(buildDir)

	discardLog := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 4}))
	buildStart := time.Now()
	manifest, err := buildpipe.Run(buildpipe.Options{
		SrcRoot:         fixtureRoot,
		OutDir:          buildDir,
		Languages:       []string{"go"},
		Logger:          discardLog,
		LockPropagation: true,
	})
	if err != nil {
		return nil, fmt.Errorf("buildpipe.Run: %w", err)
	}
	buildMs := float64(time.Since(buildStart).Microseconds()) / 1000.0

	dbPath := filepath.Join(buildDir, "graph.db")
	st, err := os.Stat(dbPath)
	if err != nil {
		return nil, fmt.Errorf("stat graph.db: %w", err)
	}
	dbBytes := st.Size()

	reader, err := persist.OpenReadOnly(dbPath)
	if err != nil {
		return nil, fmt.Errorf("open readonly graph.db: %w", err)
	}
	defer reader.Close()

	vReport, err := verify.RunGo(fixtureRoot, reader, verify.Options{})
	if err != nil {
		return nil, fmt.Errorf("verify.RunGo: %w", err)
	}
	gt := GraphTruthFromVerify(vReport, 0)

	goFiles := manifest.Languages["go"]
	if goFiles == 0 {
		goFiles = vReport.Files
	}

	// Arm0: Pure file-scan / regex baseline (rg + Read equivalent in Go).
	arm0Resps, err := runArm0RGRead(fixtureRoot, cases)
	if err != nil {
		return nil, fmt.Errorf("arm0 rg+Read: %w", err)
	}
	arm0Report, err := ScoreArm("arm0_rg_read", fixtureRoot, cases, arm0Resps, GraphTruth{}, EfficiencyInput{
		DBTotalBytes:     0,
		FileCount:        goFiles,
		ContentBothRatio: 1.0,
	})
	if err != nil {
		return nil, fmt.Errorf("score arm0: %w", err)
	}
	// Set Arm0 self-ratio to 1.0 explicitly.
	arm0Report.Summary.Efficiency.TokenRatioVsRG = 1.0

	// Arm2: Current CKG v0 MCP handlers under DefaultContentMode (ContentBoth).
	arm2Resps, contentBothRatio, err := runArm2MCP(reader, fixtureRoot, cases)
	if err != nil {
		return nil, fmt.Errorf("arm2 mcp: %w", err)
	}
	arm2Report, err := ScoreArm("arm2_ckg_v0_mcp", fixtureRoot, cases, arm2Resps, gt, EfficiencyInput{
		DBTotalBytes:     dbBytes,
		FileCount:        goFiles,
		RGAvgTokens:      arm0Report.Summary.Efficiency.AvgTokensPerTurn,
		ContentBothRatio: contentBothRatio,
	})
	if err != nil {
		return nil, fmt.Errorf("score arm2: %w", err)
	}

	var dbPerFile int64
	if goFiles > 0 {
		dbPerFile = dbBytes / int64(goFiles)
	}

	report := &BaselineReport{
		SchemaVersion:   "baseline-v0.1",
		DatasetID:       ds.DatasetID,
		SplitsEvaluated: []string{SplitDev, SplitTune},
		Track:           TrackAGo,
		HoldoutSealed:   true,
		HoldoutSHA256:   holdoutHash,
		GeneratedAt:     time.Now().UTC().Format(time.RFC3339),
		GraphBuild: GraphBuildMetrics{
			GoFiles:         goFiles,
			Nodes:           manifest.Stats["nodes"],
			Edges:           manifest.Stats["edges"],
			DBTotalBytes:    dbBytes,
			DBBytesPerFile:  dbPerFile,
			BuildDurationMs: round4(buildMs),
			ContentMode:     string(mode),
		},
		Axis1GraphTruth: gt,
		VerifyDetails: VerifySummary{
			DeclsTruth:          vReport.Decls.Truth,
			DeclsMatched:        vReport.Decls.Matched,
			StaticCallsTruth:    vReport.StaticCalls.Truth,
			StaticCallsMatched:  vReport.StaticCalls.Matched,
			StaticCallRecall:    round4(vReport.StaticCalls.Recall()),
			IfaceCallsTruth:     vReport.InterfaceCalls.Truth,
			IfaceCallsMatched:   vReport.InterfaceCalls.Matched,
			OutsideCallsTruth:   vReport.OutsideCalls.Truth,
			OutsideCallsMatched: vReport.OutsideCalls.Matched,
			DispatchTruth:       vReport.Dispatch.Truth,
			DispatchMatched:     vReport.Dispatch.Matched,
		},
		Arms: map[string]ArmReport{
			"arm0_rg_read":   arm0Report,
			"arm2_ckg_v0_mcp": arm2Report,
		},
	}

	if outPath != "" {
		raw, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshal baseline report: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
			return nil, fmt.Errorf("mkdir outPath: %w", err)
		}
		if err := os.WriteFile(outPath, append(raw, '\n'), 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", outPath, err)
		}
	}

	return report, nil
}

// --- Arm0: Pure file-scan/regex baseline (rg + Read) ---

type goFileBlob struct {
	relPath string
	lines   []string
	pkgName string
}

var (
	rePkgDecl  = regexp.MustCompile(`^\s*package\s+([A-Za-z_][A-Za-z0-9_]*)`)
	reFuncDecl = regexp.MustCompile(`^\s*func\s+(?:\([^)]*\*?([A-Za-z_][A-Za-z0-9_]*)\)\s+)?([A-Za-z_][A-Za-z0-9_]*)\s*(?:\[[^\]]+\])?\(`)
	reTypeDecl = regexp.MustCompile(`^\s*type\s+([A-Za-z_][A-Za-z0-9_]*)\b`)
)

func runArm0RGRead(fixtureRoot string, cases []Case) ([]CaseResponse, error) {
	files, err := loadGoFixtureFiles(fixtureRoot)
	if err != nil {
		return nil, err
	}
	out := make([]CaseResponse, 0, len(cases))
	for _, c := range cases {
		start := time.Now()
		pat, err := compileRGPattern(c)
		if err != nil {
			return nil, err
		}

		var citations []Citation
		var syms []string
		var rawBuf strings.Builder
		seenSym := map[string]bool{}
		seenFile := map[string]bool{}

		for _, f := range files {
			matchedLines := []int{}
			for i, line := range f.lines {
				if pat.MatchString(line) {
					matchedLines = append(matchedLines, i+1)
				}
			}
			if len(matchedLines) == 0 {
				continue
			}
			for _, ln := range matchedLines {
				citations = append(citations, Citation{File: f.relPath, Line: ln})
			}
			// Simulate Read tool reading file slices around matched lines (up to 120 lines per matched file).
			if !seenFile[f.relPath] {
				seenFile[f.relPath] = true
				limit := min(len(f.lines), 120)
				fmt.Fprintf(&rawBuf, "=== %s ===\n", f.relPath)
				for i := 0; i < limit; i++ {
					fmt.Fprintf(&rawBuf, "%d: %s\n", i+1, f.lines[i])
					if sym := extractDeclFromLine(f.pkgName, f.relPath, i+1, f.lines[i]); sym != "" && !seenSym[sym] {
						seenSym[sym] = true
						syms = append(syms, sym)
					}
				}
			}
		}

		rawText := rawBuf.String()
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		out = append(out, CaseResponse{
			CaseID:          c.ID,
			ToolUsed:        "rg+Read",
			LatencyMs:       elapsedMs,
			RawResponseText: rawText,
			WireBytes:       len(rawText),
			ResponseTokens:  EstimateTokens(rawText),
			ReturnedSymbols: syms,
			Citations:       citations,
		})
	}
	return out, nil
}

func loadGoFixtureFiles(root string) ([]goFileBlob, error) {
	var files []goFileBlob
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
		pkg := ""
		for _, l := range lines {
			if m := rePkgDecl.FindStringSubmatch(l); len(m) == 2 {
				pkg = m[1]
				break
			}
		}
		files = append(files, goFileBlob{
			relPath: filepath.ToSlash(rel),
			lines:   lines,
			pkgName: pkg,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].relPath < files[j].relPath
	})
	return files, nil
}

func compileRGPattern(c Case) (*regexp.Regexp, error) {
	q := strings.TrimSpace(c.PromptOrQuery)
	if strings.HasPrefix(q, "regex:") {
		return regexp.Compile(strings.TrimPrefix(q, "regex:"))
	}
	// Extract exact identifier or CamelCase/dotted tokens from prompt.
	var terms []string
	tokenRe := regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*(?:\.[A-Za-z_][A-Za-z0-9_]*)*`)
	for _, tok := range tokenRe.FindAllString(q, -1) {
		if isLikelyCodeTerm(tok) {
			if dot := strings.LastIndex(tok, "."); dot >= 0 {
				terms = append(terms, regexp.QuoteMeta(tok[dot+1:]))
			} else {
				terms = append(terms, regexp.QuoteMeta(tok))
			}
		}
	}
	if len(terms) == 0 {
		terms = append(terms, regexp.QuoteMeta(q))
	}
	return regexp.Compile(strings.Join(uniqueStrings(terms), "|"))
}

func isLikelyCodeTerm(tok string) bool {
	if strings.Contains(tok, ".") || strings.Contains(tok, "_") {
		return true
	}
	// CamelCase or uppercase code identifiers (e.g. PairingCheck, LiveBFT, EmitAsync)
	hasUpper := false
	hasLower := false
	for i, r := range tok {
		if r >= 'A' && r <= 'Z' && i > 0 {
			hasUpper = true
		}
		if r >= 'a' && r <= 'z' {
			hasLower = true
		}
	}
	if hasUpper && hasLower {
		return true
	}
	switch tok {
	case "Genesis", "RingBuffer", "Push", "Ledger", "Transfer", "Reconcile",
		"EmitAsync", "ProcessBlock", "ValidateProposal", "Unlock", "KeyStore",
		"HandleAuditSearch", "VerifyHeader", "DispatchFork", "GetCachedHeader",
		"ApplyOverride", "CommitEpoch", "AddValidator", "balance", "validators":
		return true
	}
	return false
}

func extractDeclFromLine(pkg, relPath string, line int, text string) string {
	if m := reFuncDecl.FindStringSubmatch(text); len(m) == 3 {
		if m[1] != "" {
			return fmt.Sprintf("%s.%s.%s@%s:%d", pkg, m[1], m[2], relPath, line)
		}
		return fmt.Sprintf("%s.%s@%s:%d", pkg, m[2], relPath, line)
	}
	if m := reTypeDecl.FindStringSubmatch(text); len(m) == 2 {
		return fmt.Sprintf("%s.%s@%s:%d", pkg, m[1], relPath, line)
	}
	return ""
}

// --- Arm2: Current CKG v0 MCP Handlers ---

func runArm2MCP(reader persist.StoreReader, fixtureRoot string, cases []Case) ([]CaseResponse, float64, error) {
	srv := server.NewMCPServer("cks-v0-baseline", "0")
	mcphandlers.RegisterAll(srv, reader)

	nodeByID := loadNodeIndex(reader)
	var totalWireBytes, totalTextBytes int
	out := make([]CaseResponse, 0, len(cases))

	for _, c := range cases {
		toolName, args := planV0MCPCall(c)
		tool := srv.GetTool(mcphandlers.ToolName(toolName))
		if tool == nil {
			return nil, 0, fmt.Errorf("mcp tool %q not registered", toolName)
		}

		req := mcp.CallToolRequest{}
		req.Params.Name = tool.Tool.Name
		req.Params.Arguments = args

		start := time.Now()
		res, err := tool.Handler(context.Background(), req)
		elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
		if err != nil {
			return nil, 0, fmt.Errorf("case %s tool %s: %w", c.ID, toolName, err)
		}

		textBytes, structBytes, fullPayload := measureMCPWire(res)
		wireBytes := textBytes + structBytes
		totalWireBytes += wireBytes
		totalTextBytes += textBytes

		syms, edges, citations := extractMCPFindings(res, nodeByID, fixtureRoot)
		out = append(out, CaseResponse{
			CaseID:              c.ID,
			ToolUsed:            toolName,
			LatencyMs:           elapsedMs,
			RawResponseText:     fullPayload,
			WireBytes:           wireBytes,
			TextWireBytes:       textBytes,
			StructuredWireBytes: structBytes,
			ResponseTokens:      EstimateTokens(fullPayload),
			ReturnedSymbols:     syms,
			ReturnedEdges:       edges,
			Citations:           citations,
		})
	}

	contentBothRatio := 1.0
	if totalTextBytes > 0 {
		contentBothRatio = float64(totalWireBytes) / float64(totalTextBytes)
	}
	return out, contentBothRatio, nil
}

func planV0MCPCall(c Case) (string, map[string]any) {
	switch c.ID {
	case "GT-GO-01":
		return "find_symbol", map[string]any{"name": "PairingCheck", "exact": false, "include_blobs": true}
	case "GT-GO-02":
		return "find_symbol", map[string]any{"name": "core.Genesis", "exact": true, "include_blobs": true}
	case "GT-GO-03":
		return "find_symbol", map[string]any{"name": "FastExecutor.Apply", "exact": false, "include_blobs": true}
	case "GT-GO-06":
		return "execution_flow", map[string]any{"qname": "dispatch.ProcessBlock", "direction": "forward", "depth": float64(2)}
	case "GT-GO-07":
		return "get_context_for_task", map[string]any{"task_description": c.PromptOrQuery, "budget_tokens": float64(4000), "include_blobs": true}
	case "GT-GO-08":
		return "impact_of_change", map[string]any{"seed_qname": "Push", "depth": float64(2), "include_blobs": false}
	case "GT-GO-11":
		return "concurrency_impact", map[string]any{"seed_qname": "concur.Ledger.Transfer", "depth": float64(2)}
	case "GT-GO-12":
		return "concurrency_impact", map[string]any{"seed_qname": "concur.Ledger.balance", "depth": float64(2)}
	case "GT-GO-13":
		return "concurrency_impact", map[string]any{"seed_qname": "concur.Ledger.EmitAsync", "depth": float64(2)}
	case "GT-GO-16":
		return "get_context_for_task", map[string]any{"task_description": "ProcessBlock decodeHeader err", "budget_tokens": float64(4000), "include_blobs": true}
	case "GT-GO-17":
		return "get_context_for_task", map[string]any{"task_description": "GetCachedHeader FormatHeaderRPC Header Extra", "budget_tokens": float64(4000), "include_blobs": true}
	case "GT-GO-18":
		return "get_context_for_task", map[string]any{"task_description": "EpochState validators CommitEpoch ApplyOverride checkQuorum", "budget_tokens": float64(4000), "include_blobs": true}
	case "GT-GO-21":
		return "execution_flow", map[string]any{"qname": "HandleAuditSearch", "direction": "forward", "depth": float64(2)}
	case "GT-GO-22":
		return "get_context_for_task", map[string]any{"task_description": "KeyStore Unlock rawPrivKey slog Error", "budget_tokens": float64(4000), "include_blobs": true}
	case "GT-GO-24":
		return "find_symbol", map[string]any{"name": "ValidateProposal", "exact": false, "include_blobs": false}
	default:
		return "get_context_for_task", map[string]any{"task_description": c.PromptOrQuery, "budget_tokens": float64(4000), "include_blobs": true}
	}
}

func measureMCPWire(res *mcp.CallToolResult) (textBytes int, structBytes int, combined string) {
	if res == nil {
		return 0, 0, ""
	}
	var textParts []string
	for _, block := range res.Content {
		if tc, ok := block.(mcp.TextContent); ok {
			textBytes += len(tc.Text)
			textParts = append(textParts, tc.Text)
		}
	}
	if res.StructuredContent != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err == nil {
			structBytes = len(b)
			textParts = append(textParts, string(b))
		}
	}
	return textBytes, structBytes, strings.Join(textParts, "\n")
}

func loadNodeIndex(reader persist.StoreReader) map[string]types.Node {
	nodes, err := reader.AllNodes()
	if err != nil {
		return map[string]types.Node{}
	}
	m := make(map[string]types.Node, len(nodes))
	for _, n := range nodes {
		m[n.ID] = n
	}
	return m
}

var reProseStepCite = regexp.MustCompile(`([A-Za-z0-9_./-]+\.go):(\d+)`)
var reProseSymRef = regexp.MustCompile(`(?:pkg|cmd)/[A-Za-z0-9_./-]+\.go:\d+.*`)

func extractMCPFindings(res *mcp.CallToolResult, nodeByID map[string]types.Node, fixtureRoot string) ([]string, []string, []Citation) {
	if res == nil {
		return nil, nil, nil
	}
	var syms []string
	var edges []string
	var citations []Citation
	seenSym := map[string]bool{}
	seenEdge := map[string]bool{}
	seenCit := map[string]bool{}

	addSym := func(s string) {
		if s != "" && !seenSym[s] {
			seenSym[s] = true
			syms = append(syms, s)
		}
	}
	addEdge := func(e string) {
		if e != "" && !seenEdge[e] {
			seenEdge[e] = true
			edges = append(edges, e)
		}
	}
	addCit := func(f string, ln int) {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" || ln <= 0 {
			return
		}
		key := fmt.Sprintf("%s:%d", f, ln)
		if !seenCit[key] {
			seenCit[key] = true
			citations = append(citations, Citation{File: f, Line: ln})
		}
	}

	parsedStructured := false
	if res.StructuredContent != nil {
		b, err := json.Marshal(res.StructuredContent)
		if err == nil {
			var decoded any
			if json.Unmarshal(b, &decoded) == nil {
				walkMCPJSON(decoded, nodeByID, addSym, addEdge, addCit)
				parsedStructured = true
			}
		}
	}

	// Under ContentText (Wave 1A default), JSON payloads live in TextContent.
	// Parse JSON text blocks first before falling back to prose citation extraction.
	if !parsedStructured {
		for _, block := range res.Content {
			tc, ok := block.(mcp.TextContent)
			if !ok {
				continue
			}
			trimmed := strings.TrimSpace(tc.Text)
			if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var decoded any
				if json.Unmarshal([]byte(trimmed), &decoded) == nil {
					walkMCPJSON(decoded, nodeByID, addSym, addEdge, addCit)
				}
			}
		}
	}

	// Extract citations and symbols from prose answers (e.g. execution_flow).
	for _, block := range res.Content {
		tc, ok := block.(mcp.TextContent)
		if !ok {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(tc.Text), "{") {
			continue
		}
		for _, m := range reProseStepCite.FindAllStringSubmatch(tc.Text, -1) {
			if ln, err := strconv.Atoi(m[2]); err == nil {
				addCit(m[1], ln)
			}
		}
		// Match known graph node qnames mentioned in prose output.
		for _, n := range nodeByID {
			if n.QualifiedName != "" && strings.Contains(tc.Text, n.QualifiedName) {
				sym := bestNodeIdentifier(n)
				addSym(sym)
			}
		}
	}

	_ = fixtureRoot
	return syms, edges, citations
}

func walkMCPJSON(v any, nodeByID map[string]types.Node, addSym func(string), addEdge func(string), addCit func(string, int)) {
	switch x := v.(type) {
	case map[string]any:
		fileVal := firstString(x, "file", "file_path", "path")
		lineVal := firstInt(x, "line", "start_line")
		if fileVal != "" && lineVal > 0 && strings.HasSuffix(fileVal, ".go") {
			addCit(fileVal, lineVal)
		}

		// Extract symbol representations on node-like maps.
		cid := firstString(x, "canonical_id")
		qname := firstString(x, "qname", "qualified_name")
		if cid != "" {
			if fileVal != "" && lineVal > 0 {
				addSym(fmt.Sprintf("%s@%s:%d", cid, fileVal, lineVal))
			} else {
				addSym(cid)
			}
		} else if qname != "" {
			if fileVal != "" && lineVal > 0 {
				addSym(fmt.Sprintf("%s@%s:%d", qname, fileVal, lineVal))
			} else {
				addSym(qname)
			}
		}

		for _, key := range []string{"caller", "callee", "symbol", "declared_by", "mutex", "goroutine", "channel", "target", "seed"} {
			if sv, ok := x[key].(string); ok && sv != "" {
				addSym(sv)
			}
		}

		if cands, ok := x["candidates"].([]any); ok {
			for _, cand := range cands {
				if cs, ok := cand.(string); ok {
					addSym(cs)
				}
			}
		}

		// Extract concurrency_impact locked_by / guarded_by / goroutines / edges
		if lockedBy, ok := x["locked_by"].([]any); ok {
			mutexName := firstString(x, "mutex", "declared_by")
			for _, lb := range lockedBy {
				if lm, ok := lb.(map[string]any); ok {
					fn := firstString(lm, "qname", "qualified_name", "name", "caller")
					if fn != "" && mutexName != "" {
						addEdge(fmt.Sprintf("acquires_lock:%s->%s", fn, strings.TrimSuffix(mutexName, "#mutex")))
					}
				}
			}
		}

		// Edge tuple array: [src, dst, type, line] (used by concurrency_impact / impact_of_change).
		if edgesArr, ok := x["edges"].([]any); ok {
			for _, item := range edgesArr {
				if tup, ok := item.([]any); ok && len(tup) >= 3 {
					src, _ := tup[0].(string)
					dst, _ := tup[1].(string)
					eType, _ := tup[2].(string)
					if src != "" && dst != "" && eType != "" {
						srcName := strings.TrimSuffix(resolveNodeIDOrRaw(src, nodeByID), "#mutex")
						dstName := strings.TrimSuffix(resolveNodeIDOrRaw(dst, nodeByID), "#mutex")
						addEdge(fmt.Sprintf("%s:%s->%s", eType, srcName, dstName))
					}
				}
			}
		}

		// Edge object: {src, dst, type}
		if eType, ok := x["type"].(string); ok {
			src, _ := x["src"].(string)
			dst, _ := x["dst"].(string)
			if src != "" && dst != "" {
				srcName := resolveNodeIDOrRaw(src, nodeByID)
				dstName := resolveNodeIDOrRaw(dst, nodeByID)
				addEdge(fmt.Sprintf("%s:%s->%s", eType, srcName, dstName))
			}
		}

		for _, val := range x {
			walkMCPJSON(val, nodeByID, addSym, addEdge, addCit)
		}
	case []any:
		for _, item := range x {
			walkMCPJSON(item, nodeByID, addSym, addEdge, addCit)
		}
	}
}

func resolveNodeIDOrRaw(id string, nodeByID map[string]types.Node) string {
	if n, ok := nodeByID[id]; ok {
		return bestNodeIdentifier(n)
	}
	return id
}

func bestNodeIdentifier(n types.Node) string {
	base := n.CanonicalID
	if base == "" {
		base = n.QualifiedName
	}
	if base == "" {
		base = n.Name
	}
	if n.FilePath != "" && n.StartLine > 0 {
		return fmt.Sprintf("%s@%s:%d", base, n.FilePath, n.StartLine)
	}
	return base
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func firstInt(m map[string]any, keys ...string) int {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			if v > 0 {
				return int(v)
			}
		case int:
			if v > 0 {
				return v
			}
		}
	}
	return 0
}

func uniqueStrings(xs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
