package domaincli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

const (
	anchorKindDef = "def"
	anchorKindLoc = "loc"
)

type domainSeverity string

const (
	severityError   domainSeverity = "error"
	severityWarning domainSeverity = "warn"
)

type domainIssue struct {
	Severity domainSeverity
	EntryID  string
	File     string
	Message  string
}

type domainProject struct {
	Dir               string
	ID                string
	Name              string
	CodeRoot          string
	SchemaVersion     int
	Subsystems        map[string]domainSubsystem
	SubsystemOrder    []string
	Entries           map[string]domainEntry
	AuthoritativeDocs []domainAuthoritativeDoc
	WorksheetPacks    []domainWorksheetPackSelection
}

type domainWorksheetPackSelection struct {
	PackID  string `yaml:"pack_id"`
	Version string `yaml:"version"`
	Source  string `yaml:"source"`
	SHA256  string `yaml:"sha256"`
}

type domainSubsystem struct {
	ID          string   `yaml:"id"`
	Name        string   `yaml:"name"`
	Description string   `yaml:"description"`
	CodePaths   []string `yaml:"code_paths"`
}

type domainEntry struct {
	SourcePath string `yaml:"-"`

	ID            string `yaml:"id"`
	Subsystem     string `yaml:"subsystem"`
	KnowledgeType string `yaml:"knowledge_type"`
	Title         string `yaml:"title"`
	Summary       string `yaml:"summary"`
	Status        string `yaml:"status"`
	Priority      string `yaml:"priority"`

	CodeAnchors     []domainCodeAnchor `yaml:"code_anchors,omitempty"`
	CodeKeywords    []string           `yaml:"code_keywords,omitempty"`
	KoreanAliases   []string           `yaml:"korean_aliases,omitempty"`
	EnglishAliases  []string           `yaml:"english_aliases,omitempty"`
	RelatedConcepts []string           `yaml:"related_concepts,omitempty"`
	ExistingDocRef  []domainDocRef     `yaml:"existing_doc_ref,omitempty"`

	Invariants     []string         `yaml:"invariants,omitempty"`
	Pitfalls       []string         `yaml:"pitfalls,omitempty"`
	ProcedureSteps []string         `yaml:"procedure_steps,omitempty"`
	Constants      []domainConstant `yaml:"constants,omitempty"`

	RiskLevel      string `yaml:"risk_level,omitempty"`
	SourceOfTruth  string `yaml:"source_of_truth,omitempty"`
	LastVerifiedAt string `yaml:"last_verified_at,omitempty"`
	VerifiedBy     string `yaml:"verified_by,omitempty"`
}

type domainCodeAnchor struct {
	File            string `yaml:"file"`
	Symbol          string `yaml:"symbol,omitempty"`
	Line            int    `yaml:"line,omitempty"`
	Kind            string `yaml:"kind,omitempty"`
	EnclosingSymbol string `yaml:"enclosing_symbol,omitempty"`
	Reason          string `yaml:"reason,omitempty"`
}

func (a domainCodeAnchor) resolvedKind() string {
	if a.Kind == anchorKindLoc {
		return anchorKindLoc
	}
	return anchorKindDef
}

type domainDocRef struct {
	File       string `yaml:"file"`
	Section    string `yaml:"section,omitempty"`
	Subsection string `yaml:"subsection,omitempty"`
}

type domainAuthoritativeDoc struct {
	File string `yaml:"file"`
	Role string `yaml:"role,omitempty"`
}

type domainConstant struct {
	Name       string `yaml:"name"`
	Value      any    `yaml:"value"`
	Unit       string `yaml:"unit,omitempty"`
	SourceFile string `yaml:"source_file,omitempty"`
}

func (p *domainProject) entryIDsSorted() []string {
	ids := make([]string, 0, len(p.Entries))
	for id := range p.Entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (p *domainProject) countByStatus() map[string]int {
	out := map[string]int{
		"verified":           0,
		"needs_verification": 0,
		"draft":              0,
		"needs_author":       0,
	}
	for _, e := range p.Entries {
		if _, ok := out[e.Status]; ok {
			out[e.Status]++
		}
	}
	return out
}

func (p *domainProject) countByKnowledgeType() map[string]int {
	out := map[string]int{
		"B1": 0, "B2": 0, "B3": 0, "B4": 0, "B5": 0, "B6": 0, "B7": 0,
	}
	for _, e := range p.Entries {
		if _, ok := out[e.KnowledgeType]; ok {
			out[e.KnowledgeType]++
		}
	}
	return out
}

func (p *domainProject) countBySubsystem() map[string]struct{ Verified, Total int } {
	out := make(map[string]struct{ Verified, Total int }, len(p.Subsystems))
	for id := range p.Subsystems {
		out[id] = struct{ Verified, Total int }{}
	}
	for _, e := range p.Entries {
		cur, ok := out[e.Subsystem]
		if !ok {
			continue
		}
		cur.Total++
		if e.Status == "verified" {
			cur.Verified++
		}
		out[e.Subsystem] = cur
	}
	return out
}

type projectHeaderFile struct {
	ID                string                         `yaml:"id"`
	Name              string                         `yaml:"name"`
	CodeRoot          string                         `yaml:"code_root"`
	SchemaVersion     int                            `yaml:"schema_version"`
	AuthoritativeDocs []domainAuthoritativeDoc       `yaml:"authoritative_docs"`
	WorksheetPacks    []domainWorksheetPackSelection `yaml:"worksheet_packs"`
}

func loadDomainProject(dir string) (*domainProject, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("inventory: abs %q: %w", dir, err)
	}
	pf, err := loadDomainProjectYAML(filepath.Join(absDir, "project.yaml"))
	if err != nil {
		return nil, err
	}
	subsystems, order, err := loadDomainSubsystems(filepath.Join(absDir, "subsystems.yaml"))
	if err != nil {
		return nil, err
	}
	entries, err := loadDomainEntries(filepath.Join(absDir, "entries"))
	if err != nil {
		return nil, err
	}
	codeRoot := os.Getenv("CKS_CODE_ROOT")
	if codeRoot == "" {
		codeRoot = os.ExpandEnv(pf.CodeRoot)
	}
	if codeRoot != "" && !filepath.IsAbs(codeRoot) {
		codeRoot = filepath.Join(absDir, codeRoot)
	}
	return &domainProject{
		Dir:               absDir,
		ID:                pf.ID,
		Name:              pf.Name,
		CodeRoot:          codeRoot,
		SchemaVersion:     pf.SchemaVersion,
		Subsystems:        subsystems,
		SubsystemOrder:    order,
		Entries:           entries,
		AuthoritativeDocs: pf.AuthoritativeDocs,
		WorksheetPacks:    pf.WorksheetPacks,
	}, nil
}

func loadDomainProjectYAML(path string) (*projectHeaderFile, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("inventory: read %q: %w", path, err)
	}
	var pf projectHeaderFile
	if err := yaml.Unmarshal(buf, &pf); err != nil {
		return nil, fmt.Errorf("inventory: parse %q: %w", path, err)
	}
	if pf.ID == "" {
		return nil, fmt.Errorf("inventory: %q missing required field id", path)
	}
	return &pf, nil
}

func loadDomainSubsystems(path string) (map[string]domainSubsystem, []string, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("inventory: read %q: %w", path, err)
	}
	var list []domainSubsystem
	if err := yaml.Unmarshal(buf, &list); err != nil {
		return nil, nil, fmt.Errorf("inventory: parse %q: %w", path, err)
	}
	if len(list) == 0 {
		return nil, nil, fmt.Errorf("inventory: %q declares no subsystems", path)
	}
	out := make(map[string]domainSubsystem, len(list))
	order := make([]string, 0, len(list))
	for _, s := range list {
		if s.ID == "" {
			return nil, nil, fmt.Errorf("inventory: %q has subsystem with empty id", path)
		}
		if _, dup := out[s.ID]; dup {
			return nil, nil, fmt.Errorf("inventory: %q has duplicate subsystem id %q", path, s.ID)
		}
		out[s.ID] = s
		order = append(order, s.ID)
	}
	return out, order, nil
}

func loadDomainEntries(dir string) (map[string]domainEntry, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("inventory: glob %q: %w", dir, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("inventory: no entries found at %q", dir)
	}
	sort.Strings(files)

	out := make(map[string]domainEntry, len(files))
	for _, f := range files {
		e, err := loadDomainEntry(f)
		if err != nil {
			return nil, err
		}
		if _, dup := out[e.ID]; dup {
			return nil, fmt.Errorf("inventory: duplicate entry id %q (second seen at %s)", e.ID, f)
		}
		out[e.ID] = e
	}
	return out, nil
}

func loadDomainEntry(path string) (domainEntry, error) {
	buf, err := os.ReadFile(path)
	if err != nil {
		return domainEntry{}, fmt.Errorf("inventory: read %q: %w", path, err)
	}
	var e domainEntry
	if err := yaml.Unmarshal(buf, &e); err != nil {
		return domainEntry{}, fmt.Errorf("inventory: parse %q: %w", path, err)
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return domainEntry{}, fmt.Errorf("inventory: abs %q: %w", path, err)
	}
	e.SourcePath = absPath
	if e.ID == "" {
		return domainEntry{}, fmt.Errorf("inventory: %q missing required field id", path)
	}
	return e, nil
}

var (
	entryIDPattern        = regexp.MustCompile(`^[A-Z][0-9]+\.[a-z0-9_]+(\.[a-z0-9_]+)+$`)
	subsystemPattern      = regexp.MustCompile(`^[A-Z][0-9]+$`)
	dateYYYYMMDDPattern   = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)
	knowledgeTypesAllowed = map[string]bool{
		"B1": true, "B2": true, "B3": true, "B4": true, "B5": true, "B6": true, "B7": true,
	}
	statusesAllowed = map[string]bool{
		"needs_author":       true,
		"draft":              true,
		"needs_verification": true,
		"verified":           true,
	}
	prioritiesAllowed = map[string]bool{"P0": true, "P1": true, "P2": true}
	riskLevelsAllowed = map[string]bool{"low": true, "medium": true, "high": true}
	sourcesAllowed    = map[string]bool{
		"code": true, "docs": true, "paper": true,
		"domain_expert": true, "multiple": true, "code+docs": true,
	}
)

func validateDomainProject(p *domainProject) []domainIssue {
	var issues []domainIssue
	if p == nil {
		return []domainIssue{{Severity: severityError, Message: "project is nil"}}
	}
	for _, id := range p.entryIDsSorted() {
		issues = append(issues, validateDomainEntry(p, p.Entries[id])...)
	}
	return issues
}

func validateDomainEntry(p *domainProject, e domainEntry) []domainIssue {
	var out []domainIssue
	add := func(sev domainSeverity, msg string) {
		out = append(out, domainIssue{
			Severity: sev,
			EntryID:  e.ID,
			File:     e.SourcePath,
			Message:  msg,
		})
	}

	wantBase := e.ID + ".yaml"
	if base := filepath.Base(e.SourcePath); base != wantBase {
		add(severityError, fmt.Sprintf("filename %q does not match id (want %q)", base, wantBase))
	}
	if !entryIDPattern.MatchString(e.ID) {
		add(severityError, fmt.Sprintf("id %q does not match %s", e.ID, entryIDPattern.String()))
	}
	if !subsystemPattern.MatchString(e.Subsystem) {
		add(severityError, fmt.Sprintf("subsystem %q does not match %s", e.Subsystem, subsystemPattern.String()))
	}
	if !knowledgeTypesAllowed[e.KnowledgeType] {
		add(severityError, fmt.Sprintf("knowledge_type %q not in B1..B7", e.KnowledgeType))
	}
	if !statusesAllowed[e.Status] {
		add(severityError, fmt.Sprintf("status %q not in {needs_author, draft, needs_verification, verified}", e.Status))
	}
	if !prioritiesAllowed[e.Priority] {
		add(severityError, fmt.Sprintf("priority %q not in {P0, P1, P2}", e.Priority))
	}
	if n := len(e.Title); n < 4 || n > 120 {
		add(severityError, fmt.Sprintf("title length %d outside [4, 120]", n))
	}
	if len(e.Summary) < 10 {
		add(severityError, fmt.Sprintf("summary length %d below minimum 10", len(e.Summary)))
	}
	if e.RiskLevel != "" && !riskLevelsAllowed[e.RiskLevel] {
		add(severityError, fmt.Sprintf("risk_level %q not in {low, medium, high}", e.RiskLevel))
	}
	if e.SourceOfTruth != "" && !sourcesAllowed[e.SourceOfTruth] {
		add(severityError, fmt.Sprintf("source_of_truth %q not in {code, docs, paper, domain_expert, multiple, code+docs}", e.SourceOfTruth))
	}
	if e.LastVerifiedAt != "" && !dateYYYYMMDDPattern.MatchString(e.LastVerifiedAt) {
		add(severityError, fmt.Sprintf("last_verified_at %q must match YYYY-MM-DD", e.LastVerifiedAt))
	}

	switch e.Status {
	case "verified":
		if len(e.CodeAnchors) == 0 {
			add(severityError, "verified status requires at least one code_anchor")
		}
		if e.LastVerifiedAt == "" {
			add(severityError, "verified status requires last_verified_at")
		}
		if e.VerifiedBy == "" {
			add(severityError, "verified status requires verified_by")
		}
		if e.RiskLevel == "" {
			add(severityWarning, "verified status without risk_level — set low/medium/high so the resolver can rank aliases")
		}
	case "needs_verification":
		if len(e.CodeAnchors) == 0 {
			add(severityError, "needs_verification status requires at least one code_anchor")
		}
	}

	if e.Subsystem != "" {
		if _, ok := p.Subsystems[e.Subsystem]; !ok {
			add(severityError, fmt.Sprintf("subsystem %q not declared in subsystems.yaml", e.Subsystem))
		}
	}
	for _, ref := range e.RelatedConcepts {
		if _, ok := p.Entries[ref]; !ok {
			add(severityError, fmt.Sprintf("related_concepts entry %q does not exist", ref))
		}
		if ref == e.ID {
			add(severityError, "related_concepts must not reference itself")
		}
	}

	if p.CodeRoot != "" {
		for i, a := range e.CodeAnchors {
			abs := filepath.Join(p.CodeRoot, a.File)
			if _, err := os.Stat(abs); err != nil {
				add(severityError, fmt.Sprintf("code_anchors[%d].file %q not found under code_root", i, a.File))
			}
		}
		for i, d := range e.ExistingDocRef {
			abs := filepath.Join(p.CodeRoot, d.File)
			if _, err := os.Stat(abs); err != nil {
				add(severityError, fmt.Sprintf("existing_doc_ref[%d].file %q not found under code_root", i, d.File))
			}
		}
	}

	if len(e.CodeKeywords) == 0 && e.Status != "needs_author" {
		add(severityWarning, "code_keywords is empty — BM25 retrieval will not match this entry")
	}
	if len(e.KoreanAliases)+len(e.EnglishAliases) == 0 && e.Status != "needs_author" {
		add(severityWarning, "no aliases (korean_aliases, english_aliases) — vocab resolver cannot match this entry")
	}

	return out
}

func markEntryVerified(path, date, reviewer string) error {
	if date == "" {
		return fmt.Errorf("domain verify: date is required")
	}
	if !dateYYYYMMDDPattern.MatchString(date) {
		return fmt.Errorf("domain verify: date %q must match YYYY-MM-DD", date)
	}
	if reviewer == "" {
		return fmt.Errorf("domain verify: reviewer is required")
	}

	buf, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("domain verify: read %q: %w", path, err)
	}

	var root yaml.Node
	if err := yaml.Unmarshal(buf, &root); err != nil {
		return fmt.Errorf("domain verify: parse %q: %w", path, err)
	}
	if root.Kind != yaml.DocumentNode || len(root.Content) != 1 {
		return fmt.Errorf("domain verify: %q: unexpected YAML document shape", path)
	}
	mapNode := root.Content[0]
	if mapNode.Kind != yaml.MappingNode {
		return fmt.Errorf("domain verify: %q: top-level value is not a mapping", path)
	}

	for _, kv := range []struct {
		key, value string
		style      yaml.Style
	}{
		{"status", "verified", 0},
		{"last_verified_at", date, yaml.DoubleQuotedStyle},
		{"verified_by", reviewer, 0},
	} {
		if err := setYAMLMapScalar(mapNode, kv.key, kv.value, kv.style); err != nil {
			return fmt.Errorf("domain verify: %q: %w", path, err)
		}
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		return fmt.Errorf("domain verify: encode %q: %w", path, err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("domain verify: encode %q: %w", path, err)
	}
	return os.WriteFile(path, out.Bytes(), 0o644)
}

func setYAMLMapScalar(m *yaml.Node, key, value string, style yaml.Style) error {
	if m.Kind != yaml.MappingNode {
		return fmt.Errorf("target is not a mapping")
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i]
		v := m.Content[i+1]
		if k.Kind == yaml.ScalarNode && k.Value == key {
			v.Kind = yaml.ScalarNode
			v.Tag = ""
			v.Style = style
			v.Value = value
			v.Content = nil
			return nil
		}
	}
	return fmt.Errorf("key %q not present in mapping", key)
}

var knowledgeTypeDescriptions = []struct {
	ID, Desc string
}{
	{"B1", "Architecture"},
	{"B2", "Data Structure"},
	{"B3", "Algorithm / Flow"},
	{"B4", "Invariant / Constraint"},
	{"B5", "Pitfall / Anti-pattern"},
	{"B6", "Procedure / Checklist"},
	{"B7", "Reference (constants)"},
}

func updateInventoryCounts(path string, p *domainProject) error {
	buf, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("inventory: read %q: %w", path, err)
	}
	updated := renderInventoryMD(string(buf), p)
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return fmt.Errorf("inventory: write %q: %w", path, err)
	}
	return nil
}

func renderInventoryMD(input string, p *domainProject) string {
	knownSections := map[string][]string{
		"## Status summary":          renderStatusSummary(p),
		"## Subsystem coverage":      renderSubsystemCoverage(p),
		"## Knowledge-type coverage": renderKnowledgeTypeCoverage(p),
		"## Current entries":         renderCurrentEntries(p),
	}

	lines := strings.Split(input, "\n")
	type section struct {
		header string
		body   []string
	}
	var sections []section
	cur := section{}
	for _, ln := range lines {
		trimmed := strings.TrimRight(ln, " \t")
		if strings.HasPrefix(trimmed, "## ") {
			sections = append(sections, cur)
			cur = section{header: trimmed}
			continue
		}
		cur.body = append(cur.body, ln)
	}
	sections = append(sections, cur)

	var out []string
	for i, s := range sections {
		if i > 0 {
			out = append(out, s.header)
		}
		if newBody, ok := knownSections[s.header]; ok {
			out = append(out, "")
			out = append(out, newBody...)
			out = append(out, "")
		} else {
			out = append(out, s.body...)
		}
	}
	return strings.Join(out, "\n")
}

func renderStatusSummary(p *domainProject) []string {
	counts := p.countByStatus()
	return []string{
		"| Status | Count |",
		"|---|---|",
		fmt.Sprintf("| verified | %d |", counts["verified"]),
		fmt.Sprintf("| needs_verification | %d |", counts["needs_verification"]),
		fmt.Sprintf("| draft | %d |", counts["draft"]),
		fmt.Sprintf("| needs_author | %d |", counts["needs_author"]),
	}
}

func renderSubsystemCoverage(p *domainProject) []string {
	bySubsystem := p.countBySubsystem()
	rows := []string{
		"| Subsystem | Name | Entries (verified / total) |",
		"|---|---|---|",
	}
	for _, id := range p.SubsystemOrder {
		s := p.Subsystems[id]
		c := bySubsystem[id]
		rows = append(rows, fmt.Sprintf("| %s | %s | %d / %d |", id, s.Name, c.Verified, c.Total))
	}
	return rows
}

func renderKnowledgeTypeCoverage(p *domainProject) []string {
	counts := p.countByKnowledgeType()
	rows := []string{
		"| Type | Description | Count |",
		"|---|---|---|",
	}
	for _, kt := range knowledgeTypeDescriptions {
		rows = append(rows, fmt.Sprintf("| %s | %s | %d |", kt.ID, kt.Desc, counts[kt.ID]))
	}
	return rows
}

func renderCurrentEntries(p *domainProject) []string {
	rows := []string{
		"| ID | Subsystem | Type | Title | Status | Priority |",
		"|---|---|---|---|---|---|",
	}
	for _, id := range p.entryIDsSorted() {
		e := p.Entries[id]
		rows = append(rows, fmt.Sprintf("| %s | %s | %s | %s | %s | %s |",
			e.ID, e.Subsystem, e.KnowledgeType, e.Title, e.Status, e.Priority))
	}
	return rows
}
