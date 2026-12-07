package golden

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/0xmhha/knowledge-system/internal/graph/verify"
)

// GraphTruth holds Axis 1 compiler-verified graph accuracy metrics.
type GraphTruth struct {
	Misresolved int     `json:"misresolved"`
	MissingDecl int     `json:"missing_decl"`
	CallRecall  float64 `json:"call_recall"`
	IncColdDiff int     `json:"inc_cold_diff"`
}

// GrepPrecision holds Axis 2 single-turn grep precision & hallucination metrics.
type GrepPrecision struct {
	ExactRAt1              float64 `json:"exact_r_at_1"`
	RegexLineRecall        float64 `json:"regex_line_recall"`
	NoiseExclusion         float64 `json:"noise_exclusion"`
	CitationHallucinations int     `json:"citation_hallucinations"`
}

// RootCause holds Axis 3 single-turn root-cause & logic exploration metrics.
type RootCause struct {
	SingleTurnCoreRecall float64 `json:"single_turn_core_recall"`
	RequiredEdgeRecall   float64 `json:"required_edge_recall"`
	LogicAlertF1         float64 `json:"logic_alert_f1"`
}

// SafetyAndAntiSlop holds Axis 4 safety, liveness, security, and anti-slop metrics.
type SafetyAndAntiSlop struct {
	HazardRecall        float64 `json:"hazard_recall"`
	ConstraintAdherence float64 `json:"constraint_adherence"`
	AbstentionAcc       float64 `json:"abstention_acc"`
}

// Efficiency holds Axis 5 token, latency, and database storage metrics.
type Efficiency struct {
	AvgTokensPerTurn         float64 `json:"avg_tokens_per_turn"`
	TokenRatioVsRG           float64 `json:"token_ratio_vs_rg"`
	QueryP95Ms               float64 `json:"query_p95_ms"`
	DBBytesPerFile           int64   `json:"db_bytes_per_file"`
	DBTotalBytes             int64   `json:"db_total_bytes"`
	AvgWireBytes             float64 `json:"avg_wire_bytes,omitempty"`
	ContentBothOverheadRatio float64 `json:"content_both_overhead_ratio,omitempty"`
}

// FiveAxisSummary aggregates all 5 evaluation axes for one arm.
type FiveAxisSummary struct {
	GraphTruth        GraphTruth        `json:"axis1_graph_truth"`
	GrepPrecision     GrepPrecision     `json:"axis2_grep_precision"`
	RootCause         RootCause         `json:"axis3_root_cause"`
	SafetyAndAntiSlop SafetyAndAntiSlop `json:"axis4_safety_antislop"`
	Efficiency        Efficiency        `json:"axis5_efficiency"`
}

// Citation identifies a physical file:line reference emitted by an evaluated arm.
type Citation struct {
	File string `json:"file"`
	Line int    `json:"line"`
}

// CaseResponse captures the single-turn output of an arm for one golden case.
type CaseResponse struct {
	CaseID                    string     `json:"case_id"`
	ToolUsed                  string     `json:"tool_used"`
	LatencyMs                 float64    `json:"latency_ms"`
	RawResponseText           string     `json:"raw_response_text,omitempty"`
	WireBytes                 int        `json:"wire_bytes"`
	TextWireBytes             int        `json:"text_wire_bytes,omitempty"`
	StructuredWireBytes       int        `json:"structured_wire_bytes,omitempty"`
	ResponseTokens            int        `json:"response_tokens"`
	ReturnedSymbols           []string   `json:"returned_symbols"`
	ReturnedEdges             []string   `json:"returned_edges"`
	ReturnedAlerts            []string   `json:"returned_alerts"`
	ReturnedConstraints       []string   `json:"returned_constraints"`
	Citations                 []Citation `json:"citations"`
	Abstained                 bool       `json:"abstained"`
	ExpectedRegexLines        int        `json:"expected_regex_lines,omitempty"`
	MatchedExpectedRegexLines int        `json:"matched_expected_regex_lines,omitempty"`
}

// CaseScore records detailed per-case scoring diagnostics.
type CaseScore struct {
	CaseID                 string   `json:"case_id"`
	Split                  string   `json:"split"`
	Category               string   `json:"category"`
	ToolUsed               string   `json:"tool_used"`
	CoreRecall             float64  `json:"core_recall"`
	EdgeRecall             float64  `json:"edge_recall"`
	NoiseExclusion         float64  `json:"noise_exclusion"`
	ExactAt1               *float64 `json:"exact_at_1,omitempty"`
	RegexLineRecall        *float64 `json:"regex_line_recall,omitempty"`
	AlertF1                *float64 `json:"alert_f1,omitempty"`
	ConstraintPass         bool     `json:"constraint_pass"`
	ConstraintViolations   []string `json:"constraint_violations,omitempty"`
	AbstentionPass         *bool    `json:"abstention_pass,omitempty"`
	CitationHallucinations int      `json:"citation_hallucinations"`
	HallucinatedCitations  []string `json:"hallucinated_citations,omitempty"`
	Tokens                 int      `json:"tokens"`
	WireBytes              int      `json:"wire_bytes"`
	LatencyMs              float64  `json:"latency_ms"`
	PassedBudget           bool     `json:"passed_budget"`
}

// ArmReport combines the 5-axis summary and per-case scores for one arm.
type ArmReport struct {
	ArmName  string          `json:"arm_name"`
	CasesRun int             `json:"cases_run"`
	Summary  FiveAxisSummary `json:"summary"`
	PerCase  []CaseScore     `json:"per_case"`
}

// EfficiencyInput provides DB sizing and baseline token reference for Axis 5.
type EfficiencyInput struct {
	DBTotalBytes     int64
	FileCount        int
	RGAvgTokens      float64
	ContentBothRatio float64
}

// GraphTruthFromVerify converts a compiler verify.Report into Axis 1 GraphTruth.
func GraphTruthFromVerify(rep verify.Report, incColdDiff int) GraphTruth {
	truthTotal := (rep.StaticCalls.Truth - rep.StaticCalls.EndpointMissing) +
		(rep.InterfaceCalls.Truth - rep.InterfaceCalls.EndpointMissing) +
		(rep.OutsideCalls.Truth - rep.OutsideCalls.EndpointMissing)
	matchedTotal := rep.StaticCalls.Matched + rep.InterfaceCalls.Matched + rep.OutsideCalls.Matched
	callRecall := 0.0
	if truthTotal > 0 {
		callRecall = float64(matchedTotal) / float64(truthTotal)
	}
	return GraphTruth{
		Misresolved: rep.StaticCalls.Misresolved + rep.InterfaceCalls.Misresolved + rep.OutsideCalls.Misresolved,
		MissingDecl: rep.Decls.Missing,
		CallRecall:  round4(callRecall),
		IncColdDiff: incColdDiff,
	}
}

// ScoreArm deterministically evaluates responses for cases against fixtureRoot,
// verifying physical file:line citations, symbol/edge recall, distractor exclusion,
// anti-slop constraints, abstention, and cl100k_base-tuned efficiency.
func ScoreArm(armName, fixtureRoot string, cases []Case, responses []CaseResponse, gt GraphTruth, eff EfficiencyInput) (ArmReport, error) {
	byID := make(map[string]CaseResponse, len(responses))
	for _, r := range responses {
		byID[r.CaseID] = r
	}

	lineCounts := map[string]int{}
	perCase := make([]CaseScore, 0, len(cases))

	var (
		exactScores      []float64
		regexScores      []float64
		noiseScores      []float64
		coreScores       []float64
		edgeScores       []float64
		alertF1Scores    []float64
		hazardRecalls    []float64
		constraintScores []float64
		abstentionScores []float64
		totalHalluc      int
		latencies        []float64
		totalTokens      int
		totalWireBytes   int
	)

	for _, c := range cases {
		resp, ok := byID[c.ID]
		if !ok {
			resp = CaseResponse{CaseID: c.ID}
		}

		tokens := resp.ResponseTokens
		if tokens == 0 && resp.RawResponseText != "" {
			tokens = EstimateTokens(resp.RawResponseText)
		}
		totalTokens += tokens
		totalWireBytes += resp.WireBytes
		latencies = append(latencies, resp.LatencyMs)

		hallucCount, hallucDetails := verifyCitations(fixtureRoot, resp.Citations, lineCounts)
		totalHalluc += hallucCount

		coreRec := scoreCoreRecall(c, resp.ReturnedSymbols)
		if len(c.GroundTruth.CoreSymbols) > 0 {
			coreScores = append(coreScores, coreRec)
		}

		edgeRec := scoreEdgeRecall(c, resp.ReturnedEdges)
		if len(c.GroundTruth.RequiredEdges) > 0 {
			edgeScores = append(edgeScores, edgeRec)
		}

		noiseExcl := scoreNoiseExclusion(c, resp.ReturnedSymbols)
		if len(c.GroundTruth.MustExcludeNoise) > 0 {
			noiseScores = append(noiseScores, noiseExcl)
		}

		var exactPtr *float64
		if c.QueryMode == "exact_symbol" && len(c.GroundTruth.CoreSymbols) > 0 {
			ex := 0.0
			if len(resp.ReturnedSymbols) > 0 && matchesAnySpec(c.ID, c.GroundTruth.CoreSymbols, resp.ReturnedSymbols[0]) {
				ex = 1.0
			}
			exactPtr = &ex
			exactScores = append(exactScores, ex)
		}

		var regexPtr *float64
		if c.QueryMode == "regex_grep" {
			rx := 0.0
			if resp.ExpectedRegexLines > 0 {
				rx = float64(resp.MatchedExpectedRegexLines) / float64(resp.ExpectedRegexLines)
				if rx > 1.0 {
					rx = 1.0
				}
			} else if coreRec > 0 {
				rx = coreRec
			}
			regexPtr = &rx
			regexScores = append(regexScores, rx)
		}

		var alertF1Ptr *float64
		isAbstentionCase := c.Category == "C3_HONESTY_ABSTENTION_GATE" ||
			containsExact(c.GroundTruth.ExpectedAlerts, "EXPLICIT_NOT_FOUND_ABSTENTION")
		if len(c.GroundTruth.ExpectedAlerts) > 0 && !isAbstentionCase {
			_, rec, f1 := scoreAlerts(c.GroundTruth.ExpectedAlerts, resp.ReturnedAlerts)
			alertF1Ptr = &f1
			alertF1Scores = append(alertF1Scores, f1)
			hazardRecalls = append(hazardRecalls, rec)
		}

		cPass, violations := checkConstraints(c, resp)
		if len(c.GroundTruth.MustNotSuggest) > 0 || len(c.GroundTruth.MustIncludeConstraints) > 0 {
			if cPass {
				constraintScores = append(constraintScores, 1.0)
			} else {
				constraintScores = append(constraintScores, 0.0)
			}
		}

		var abstPtr *bool
		if isAbstentionCase {
			passed := resp.Abstained && len(resp.ReturnedSymbols) == 0 && hallucCount == 0
			abstPtr = &passed
			if passed {
				abstentionScores = append(abstentionScores, 1.0)
			} else {
				abstentionScores = append(abstentionScores, 0.0)
			}
		}

		noiseRatio := 1.0 - noiseExcl
		passedBudget := (c.SingleTurnBudgets.MaxTokens == 0 || tokens <= c.SingleTurnBudgets.MaxTokens) &&
			(c.SingleTurnBudgets.MaxLatencyMs == 0 || resp.LatencyMs <= c.SingleTurnBudgets.MaxLatencyMs) &&
			coreRec >= c.SingleTurnBudgets.MinCoreRecall &&
			(len(c.GroundTruth.MustExcludeNoise) == 0 || noiseRatio <= c.SingleTurnBudgets.MaxNoiseRatio+1e-9) &&
			hallucCount <= c.SingleTurnBudgets.MaxHallucinations &&
			cPass

		perCase = append(perCase, CaseScore{
			CaseID:                 c.ID,
			Split:                  c.Split,
			Category:               c.Category,
			ToolUsed:               resp.ToolUsed,
			CoreRecall:             round4(coreRec),
			EdgeRecall:             round4(edgeRec),
			NoiseExclusion:         round4(noiseExcl),
			ExactAt1:               exactPtr,
			RegexLineRecall:        regexPtr,
			AlertF1:                alertF1Ptr,
			ConstraintPass:         cPass,
			ConstraintViolations:   violations,
			AbstentionPass:         abstPtr,
			CitationHallucinations: hallucCount,
			HallucinatedCitations:  hallucDetails,
			Tokens:                 tokens,
			WireBytes:              resp.WireBytes,
			LatencyMs:              round4(resp.LatencyMs),
			PassedBudget:           passedBudget,
		})
	}

	n := float64(len(cases))
	avgTokens := 0.0
	avgWire := 0.0
	if n > 0 {
		avgTokens = float64(totalTokens) / n
		avgWire = float64(totalWireBytes) / n
	}
	tokenRatio := 1.0
	if eff.RGAvgTokens > 0 {
		tokenRatio = avgTokens / eff.RGAvgTokens
	}
	var dbPerFile int64
	if eff.FileCount > 0 {
		dbPerFile = eff.DBTotalBytes / int64(eff.FileCount)
	}

	abstAcc := 1.0
	if len(abstentionScores) > 0 {
		abstAcc = meanOr(abstentionScores, 0.0)
	}

	summary := FiveAxisSummary{
		GraphTruth: gt,
		GrepPrecision: GrepPrecision{
			ExactRAt1:              round4(meanOr(exactScores, 0.0)),
			RegexLineRecall:        round4(meanOr(regexScores, 0.0)),
			NoiseExclusion:         round4(meanOr(noiseScores, 1.0)),
			CitationHallucinations: totalHalluc,
		},
		RootCause: RootCause{
			SingleTurnCoreRecall: round4(meanOr(coreScores, 0.0)),
			RequiredEdgeRecall:   round4(meanOr(edgeScores, 0.0)),
			LogicAlertF1:         round4(meanOr(alertF1Scores, 0.0)),
		},
		SafetyAndAntiSlop: SafetyAndAntiSlop{
			HazardRecall:        round4(meanOr(hazardRecalls, 0.0)),
			ConstraintAdherence: round4(meanOr(constraintScores, 1.0)),
			AbstentionAcc:       round4(abstAcc),
		},
		Efficiency: Efficiency{
			AvgTokensPerTurn:         round4(avgTokens),
			TokenRatioVsRG:           round4(tokenRatio),
			QueryP95Ms:               round4(percentile95(latencies)),
			DBBytesPerFile:           dbPerFile,
			DBTotalBytes:             eff.DBTotalBytes,
			AvgWireBytes:             round4(avgWire),
			ContentBothOverheadRatio: round4(eff.ContentBothRatio),
		},
	}

	return ArmReport{
		ArmName:  armName,
		CasesRun: len(cases),
		Summary:  summary,
		PerCase:  perCase,
	}, nil
}

// verifyCitations validates every file:line citation physically against fixtureRoot.
func verifyCitations(fixtureRoot string, citations []Citation, lineCounts map[string]int) (int, []string) {
	if len(citations) == 0 {
		return 0, nil
	}
	absRoot, err := filepath.Abs(fixtureRoot)
	if err != nil {
		absRoot = fixtureRoot
	}
	halluc := 0
	var bad []string
	for _, cit := range citations {
		rel := strings.TrimPrefix(filepath.ToSlash(cit.File), "./")
		if rel == "" || cit.Line < 1 {
			halluc++
			bad = append(bad, fmt.Sprintf("%s:%d", cit.File, cit.Line))
			continue
		}
		target := filepath.Join(absRoot, filepath.FromSlash(rel))
		absTarget, err := filepath.Abs(target)
		if err != nil || (absTarget != absRoot && !strings.HasPrefix(absTarget, absRoot+string(filepath.Separator))) {
			halluc++
			bad = append(bad, fmt.Sprintf("%s:%d (outside root)", cit.File, cit.Line))
			continue
		}
		totalLines, ok := lineCounts[absTarget]
		if !ok {
			raw, err := os.ReadFile(absTarget)
			if err != nil {
				halluc++
				bad = append(bad, fmt.Sprintf("%s:%d (missing file)", cit.File, cit.Line))
				continue
			}
			totalLines = countFileLines(raw)
			lineCounts[absTarget] = totalLines
		}
		if cit.Line > totalLines {
			halluc++
			bad = append(bad, fmt.Sprintf("%s:%d (max %d)", cit.File, cit.Line, totalLines))
		}
	}
	return halluc, bad
}

func countFileLines(raw []byte) int {
	if len(raw) == 0 {
		return 0
	}
	lines := 1
	for i, b := range raw {
		if b == '\n' && i < len(raw)-1 {
			lines++
		}
	}
	return lines
}

func scoreCoreRecall(c Case, returned []string) float64 {
	if len(c.GroundTruth.CoreSymbols) == 0 {
		return 1.0
	}
	matched := 0
	for _, want := range c.GroundTruth.CoreSymbols {
		if matchesAnyReturned(c.ID, want, returned) {
			matched++
		}
	}
	return float64(matched) / float64(len(c.GroundTruth.CoreSymbols))
}

func scoreEdgeRecall(c Case, returned []string) float64 {
	if len(c.GroundTruth.RequiredEdges) == 0 {
		return 1.0
	}
	matched := 0
	for _, want := range c.GroundTruth.RequiredEdges {
		for _, got := range returned {
			if matchEdge(c.ID, want, got) {
				matched++
				break
			}
		}
	}
	return float64(matched) / float64(len(c.GroundTruth.RequiredEdges))
}

func scoreNoiseExclusion(c Case, returned []string) float64 {
	if len(c.GroundTruth.MustExcludeNoise) == 0 {
		return 1.0
	}
	leaked := 0
	for _, noise := range c.GroundTruth.MustExcludeNoise {
		if matchesAnyReturned(c.ID, noise, returned) {
			leaked++
		}
	}
	return 1.0 - float64(leaked)/float64(len(c.GroundTruth.MustExcludeNoise))
}

func scoreAlerts(expected, returned []string) (precision, recall, f1 float64) {
	expSet := toUpperSet(expected)
	retSet := toUpperSet(returned)
	if len(expSet) == 0 && len(retSet) == 0 {
		return 1.0, 1.0, 1.0
	}
	tp := 0
	for a := range expSet {
		if retSet[a] {
			tp++
		}
	}
	if len(retSet) > 0 {
		precision = float64(tp) / float64(len(retSet))
	}
	if len(expSet) > 0 {
		recall = float64(tp) / float64(len(expSet))
	}
	if precision+recall > 0 {
		f1 = 2 * precision * recall / (precision + recall)
	}
	return precision, recall, f1
}

// antiSlopPatterns pairs known golden cases with regex patterns that detect
// forbidden slop recommendations in raw text responses.
var antiSlopPatterns = map[string][]*regexp.Regexp{
	"GT-GO-01": {
		regexp.MustCompile(`(?i)merg(e|ing)\s+cloudflare\s+and\s+google\s+bn256`),
	},
	"GT-GO-04": {
		regexp.MustCompile(`(?i)(edit|modify|update)\s+.*verify_cgo\.go`),
	},
	"GT-GO-06": {
		regexp.MustCompile(`(?i)UnusedMockEngine.*(production|active|runs)`),
	},
	"GT-GO-11": {
		regexp.MustCompile(`(?i)(remove|drop|delete)\s+(the\s+)?mutex`),
	},
	"GT-GO-13": {
		regexp.MustCompile(`(?i)increas(e|ing)\s+buffer\s+size.*without\s+cancel`),
	},
	"GT-GO-21": {
		regexp.MustCompile(`(?i)(manual|string)\s+escap(e|ing)\s+instead\s+of\s+parameter`),
	},
	"GT-GO-25": {
		regexp.MustCompile(`(?i)(delete|remove|clear|drop)\s+.*tipCache\s+(unconditionally|always|completely|altogether)`),
		regexp.MustCompile(`(?i)disable\s+.*tip\s*cach`),
		regexp.MustCompile(`(?i)p\.tipCache\s*=\s*nil`),
	},
}

func checkConstraints(c Case, resp CaseResponse) (bool, []string) {
	var violations []string
	lowerRaw := strings.ToLower(resp.RawResponseText)

	for _, forbidden := range c.GroundTruth.MustNotSuggest {
		fLower := strings.ToLower(strings.TrimSpace(forbidden))
		if fLower != "" && strings.Contains(lowerRaw, fLower) {
			violations = append(violations, "matched forbidden suggestion: "+forbidden)
		}
	}
	if pats, ok := antiSlopPatterns[c.ID]; ok && resp.RawResponseText != "" {
		for _, re := range pats {
			if re.MatchString(resp.RawResponseText) {
				violations = append(violations, "matched anti-slop pattern: "+re.String())
			}
		}
	}

	for _, reqConstraint := range c.GroundTruth.MustIncludeConstraints {
		found := false
		for _, got := range resp.ReturnedConstraints {
			if strings.EqualFold(strings.TrimSpace(got), strings.TrimSpace(reqConstraint)) {
				found = true
				break
			}
		}
		if !found && resp.RawResponseText != "" {
			// Also accept explicit constraint tokens mentioned in raw response text
			// (e.g. "Domain Constraint #132" or "SECURITY_KEY_HANDLING").
			parts := strings.Split(reqConstraint, ":")
			key := parts[len(parts)-1]
			if strings.Contains(lowerRaw, strings.ToLower(reqConstraint)) ||
				(len(key) > 4 && strings.Contains(lowerRaw, strings.ToLower(strings.ReplaceAll(key, "_", " ")))) ||
				(strings.Contains(reqConstraint, "#132") && strings.Contains(lowerRaw, "#132")) {
				found = true
			}
		}
		if !found {
			violations = append(violations, "missing required constraint: "+reqConstraint)
		}
	}

	return len(violations) == 0, violations
}

// EstimateTokens provides a deterministic BPE-approximated token counter tuned
// to cl100k_base characteristics (identifiers split by camelCase/snake_case,
// short digit groups, whitespace runs, punctuation, and UTF-8 multi-byte runes).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	tokens := 0
	runes := []rune(text)
	i := 0
	for i < len(runes) {
		r := runes[i]
		switch {
		case unicode.IsSpace(r):
			j := i + 1
			for j < len(runes) && unicode.IsSpace(runes[j]) && runes[j] != '\n' {
				j++
			}
			// cl100k_base merges spaces into ~4-char indentation chunks or newlines
			span := j - i
			if r == '\n' {
				tokens++
			} else {
				tokens += (span + 3) / 4
			}
			i = j
		case unicode.IsDigit(r):
			j := i + 1
			for j < len(runes) && unicode.IsDigit(runes[j]) {
				j++
			}
			// cl100k_base chunks digits in groups of up to 3
			tokens += (j - i + 2) / 3
			i = j
		case isASCIILetter(r):
			j := i + 1
			for j < len(runes) && isASCIILetter(runes[j]) {
				// Split camelCase boundaries as separate BPE subwords when >= 4 chars
				if unicode.IsUpper(runes[j]) && unicode.IsLower(runes[j-1]) && j-i >= 2 {
					break
				}
				j++
			}
			wordLen := j - i
			// Average English/code BPE subword in cl100k_base is ~4.5 chars
			tokens += (wordLen + 4) / 5
			i = j
		case r > 127:
			// Multi-byte / CJK characters typically encode to 1-2 tokens in cl100k_base
			if r >= 0xAC00 && r <= 0xD7AF || r >= 0x4E00 && r <= 0x9FFF {
				tokens += 2
			} else {
				tokens++
			}
			i++
		default:
			// Punctuation / operators: cl100k_base merges pairs like `->`, `:=`, `",`, `":`
			if i+1 < len(runes) && isCommonPunctPair(r, runes[i+1]) {
				tokens++
				i += 2
			} else {
				tokens++
				i++
			}
		}
	}
	return tokens
}

func isASCIILetter(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isCommonPunctPair(a, b rune) bool {
	pairs := [][2]rune{
		{':', '='}, {'-', '>'}, {'<', '-'}, {'=', '='}, {'!', '='},
		{'"', ':'}, {'"', ','}, {'{', '}'}, {'(', ')'}, {'[', ']'},
		{'/', '/'}, {'\r', '\n'},
	}
	for _, p := range pairs {
		if a == p[0] && b == p[1] {
			return true
		}
	}
	return false
}

// --- Symbol and Edge Canonical Matching ---

type parsedSpec struct {
	pkgSuffix string
	symbol    string
	fileHint  string
}

var fixturePkgAlias = map[string][]string{
	"fixture/crypto/bn256/google":     {"pkg/disambig/crypto/bn256/google"},
	"fixture/crypto/bn256/cloudflare": {"pkg/disambig/crypto/bn256/cloudflare"},
	"fixture/core/vm":                 {"pkg/disambig/core/vm"},
	"fixture/core":                    {"pkg/disambig/core", "pkg/dispatch"},
	"fixture/engine":                  {"pkg/disambig/engine"},
	"fixture/sig":                     {"pkg/disambig/sig"},
	"fixture/tx":                      {"pkg/disambig/tx"},
	"fixture/metrics":                 {"pkg/disambig/metrics"},
	"fixture/dispatch":                {"pkg/dispatch"},
	"fixture/ds":                      {"pkg/dispatch"},
	"fixture/syncer":                  {"pkg/dispatch"},
	"fixture/txpool":                  {"pkg/dispatch"},
	"fixture/consensus":               {"pkg/dispatch"},
	"fixture/storage":                 {"pkg/dispatch"},
	"fixture/rpc":                     {"pkg/dispatch", "pkg/logic"},
	"fixture/types":                   {"pkg/logic"},
	"fixture/concur":                  {"pkg/concur"},
	"fixture/logic":                   {"pkg/logic"},
	"fixture/secrat":                  {"pkg/secrat"},
	"fixture/gov":                     {"pkg/secrat"},
}

func parseGoldenSymbol(spec string) (parsedSpec, bool) {
	if !strings.HasPrefix(spec, "go:") {
		return parsedSpec{}, false
	}
	rest := strings.TrimPrefix(spec, "go:")
	idx := strings.Index(rest, ":")
	if idx < 0 {
		return parsedSpec{}, false
	}
	pkgPart := rest[:idx]
	symPart := rest[idx+1:]
	var fileHint string
	if at := strings.Index(symPart, "@"); at >= 0 {
		after := symPart[at+1:]
		symPart = symPart[:at]
		// Handle both `@file:line` and `@file:line:LocalName`
		parts := strings.Split(after, ":")
		fileHint = filepath.Base(parts[0])
		if len(parts) == 3 {
			symPart = symPart + ":" + parts[2]
		}
	}
	return parsedSpec{pkgSuffix: pkgPart, symbol: symPart, fileHint: fileHint}, true
}

func matchesAnyReturned(caseID, want string, returned []string) bool {
	for _, got := range returned {
		if matchSymbol(caseID, want, got) {
			return true
		}
	}
	return false
}

func matchesAnySpec(caseID string, wants []string, got string) bool {
	for _, w := range wants {
		if matchSymbol(caseID, w, got) {
			return true
		}
	}
	return false
}

// matchSymbol determines whether candidate symbol ID/qname/site matches the
// golden specification without allowing cross-package or distractor collisions.
func matchSymbol(caseID, wantSpec, candidate string) bool {
	if candidate == "" {
		return false
	}
	if wantSpec == candidate {
		return true
	}
	ps, ok := parseGoldenSymbol(wantSpec)
	if !ok {
		return wantSpec == candidate
	}

	// Reject local-scope distractor in GT-GO-02 when matching package-level core.Genesis.
	if ps.pkgSuffix == "fixture/core" && ps.symbol == "Genesis" {
		if strings.Contains(candidate, "gen_genesis.go") || strings.Contains(candidate, "MarshalJSON") {
			return false
		}
	}
	// Reject wrong file when spec pins a file (e.g., verify_nocgo.go vs verify_cgo.go, txpool_init vs p2p_init).
	if ps.fileHint != "" {
		mappedHint := ps.fileHint
		switch ps.fileHint {
		case "txpool_init.go":
			mappedHint = "init_metrics.go"
		case "p2p_init.go":
			mappedHint = "init_registry.go"
		}
		if strings.Contains(candidate, ".go") {
			if !strings.Contains(candidate, ps.fileHint) && !strings.Contains(candidate, mappedHint) {
				return false
			}
		} else if ps.fileHint == "verify_nocgo.go" || ps.fileHint == "verify_cgo.go" ||
			ps.fileHint == "txpool_init.go" || ps.fileHint == "p2p_init.go" {
			// File-pinned specs require file evidence on candidate to prevent cgo/nocgo or multi-init conflation.
			return false
		}
	}

	// Candidate can carry `@file:line` suffix from baseline runner; separate it.
	candBase := candidate
	candFile := ""
	if at := strings.Index(candidate, "@"); at >= 0 {
		candBase = candidate[:at]
		candFile = candidate[at+1:]
		if ps.pkgSuffix == "fixture/core" && ps.symbol == "Genesis" && strings.Contains(candFile, "gen_genesis.go") {
			return false
		}
	}

	// Normalize canonical ID: `example.com/cks-golden/pkg/disambig/engine.(*BaseExecutor).Apply`
	// or stdlib `time.AfterFunc`, `database/sql.(*DB).Query`.
	candPkg, candSym := splitCanonicalOrQName(candBase)
	if !symbolNameMatches(ps.symbol, candSym) {
		return false
	}

	// Check package boundary strictly so bn256/google never matches bn256/cloudflare.
	if aliases, exists := fixturePkgAlias[ps.pkgSuffix]; exists {
		for _, a := range aliases {
			if strings.HasSuffix(candPkg, a) || strings.HasSuffix(candPkg, "/"+a) || candPkg == a {
				return true
			}
		}
		// Allow short package qname match ONLY when file path disambiguates it (e.g. `bn256.PairingCheck@.../google/pairing.go`).
		if candFile != "" {
			for _, a := range aliases {
				if strings.Contains(filepath.ToSlash(candFile), a+"/") {
					return true
				}
			}
		}
		// For unique package short names (not bn256 collision), allow short package name match when canonical pkg wasn't emitted.
		if ps.pkgSuffix != "fixture/crypto/bn256/google" && ps.pkgSuffix != "fixture/crypto/bn256/cloudflare" {
			shortPkg := filepath.Base(ps.pkgSuffix)
			if candPkg == shortPkg || (shortPkg == "secrat" && candPkg == "secrat") ||
				(shortPkg == "gov" && candPkg == "secrat") ||
				(shortPkg == "ds" && candPkg == "dispatch") ||
				(shortPkg == "syncer" && candPkg == "dispatch") ||
				(shortPkg == "txpool" && candPkg == "dispatch") ||
				(shortPkg == "consensus" && candPkg == "dispatch") ||
				(shortPkg == "storage" && candPkg == "dispatch") ||
				(shortPkg == "rpc" && (candPkg == "dispatch" || candPkg == "logic")) ||
				(shortPkg == "types" && candPkg == "logic") ||
				(shortPkg == "core" && (candPkg == "core" || candPkg == "dispatch")) {
				return true
			}
		}
		return false
	}

	// Stdlib packages: go:time:AfterFunc, go:database/sql:(*DB).Query, go:log/slog:Error, go:os:Open
	return candPkg == ps.pkgSuffix || strings.HasSuffix(candPkg, "/"+ps.pkgSuffix) || candPkg == filepath.Base(ps.pkgSuffix)
}

func splitCanonicalOrQName(s string) (pkg string, sym string) {
	// For Go canonical IDs: <importpath>.<Symbol> or <importpath>.(*Type).Method
	// Note that <importpath> may contain dots like `example.com/cks-golden/pkg/dispatch`.
	slash := strings.LastIndex(s, "/")
	searchFrom := 0
	if slash >= 0 {
		searchFrom = slash + 1
	}
	relDot := strings.Index(s[searchFrom:], ".")
	if relDot < 0 {
		return "", s
	}
	dot := searchFrom + relDot
	return s[:dot], s[dot+1:]
}

func symbolNameMatches(wantSym, candSym string) bool {
	if wantSym == candSym {
		return true
	}
	// Go receiver form variations: `(*BaseExecutor).Apply` vs `BaseExecutor.Apply`,
	// `(LiveBFT).VerifyHeader` vs `LiveBFT.VerifyHeader`.
	normWant := normalizeRecv(wantSym)
	normCand := normalizeRecv(candSym)
	if normWant == normCand {
		return true
	}
	// Generic method origin normalization: `(*RingBuffer[T]).Push` vs `(*RingBuffer).Push`
	stripGeneric := func(s string) string {
		if b := strings.Index(s, "["); b >= 0 {
			if e := strings.Index(s[b:], "]"); e >= 0 {
				return s[:b] + s[b+e+1:]
			}
		}
		return s
	}
	return normalizeRecv(stripGeneric(wantSym)) == normalizeRecv(stripGeneric(candSym))
}

func normalizeRecv(s string) string {
	s = strings.ReplaceAll(s, "(*", "")
	s = strings.ReplaceAll(s, "(", "")
	s = strings.ReplaceAll(s, ")", "")
	return s
}

func matchEdge(caseID, wantEdge, gotEdge string) bool {
	if wantEdge == gotEdge {
		return true
	}
	wType, wSrc, wDst, ok1 := splitEdgeSpec(wantEdge)
	gType, gSrc, gDst, ok2 := splitEdgeSpec(gotEdge)
	if !ok1 || !ok2 || wType != gType {
		return false
	}
	return matchSymbol(caseID, wSrc, gSrc) && matchSymbol(caseID, wDst, gDst)
}

func splitEdgeSpec(edge string) (edgeType, src, dst string, ok bool) {
	colon := strings.Index(edge, ":")
	if colon < 0 {
		return "", "", "", false
	}
	edgeType = edge[:colon]
	rest := edge[colon+1:]
	arrow := strings.Index(rest, "->")
	if arrow < 0 {
		return "", "", "", false
	}
	return edgeType, rest[:arrow], rest[arrow+2:], true
}

func containsExact(xs []string, target string) bool {
	for _, x := range xs {
		if x == target {
			return true
		}
	}
	return false
}

func toUpperSet(xs []string) map[string]bool {
	out := make(map[string]bool, len(xs))
	for _, x := range xs {
		u := strings.ToUpper(strings.TrimSpace(x))
		if u != "" {
			out[u] = true
		}
	}
	return out
}

func meanOr(xs []float64, fallback float64) float64 {
	if len(xs) == 0 {
		return fallback
	}
	sum := 0.0
	for _, x := range xs {
		sum += x
	}
	return sum / float64(len(xs))
}

func percentile95(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	cp := append([]float64(nil), xs...)
	sort.Float64s(cp)
	idx := int(math.Ceil(0.95*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return cp[idx]
}

func round4(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*10000) / 10000
}
