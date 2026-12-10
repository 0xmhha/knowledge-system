package mcpcli

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	kmcp "github.com/0xmhha/knowledge-system/pkg/mcp"
	"github.com/0xmhha/knowledge-system/pkg/vector/ollama"
)

const (
	// defaultSanitizeRulesPath is the baseline sanitize ruleset path relative to repo root.
	defaultSanitizeRulesPath = "configs/sanitization_rules.yaml"
	configSchemaVersion      = 1
)

var (
	errEmptyDocument = errors.New("config: empty YAML document")
	namespaceRoot    = kmcp.Root("", "cks")
)

func defaultInstanceName() string { return namespaceRoot }

type mcpConfig struct {
	Version     int               `yaml:"version"`
	Name        string            `yaml:"name"`
	Description string            `yaml:"description"`
	Backends    backendsConfig    `yaml:"backends"`
	Listen      listenConfig      `yaml:"listen"`
	Logging     loggingConfig     `yaml:"logging"`
	Sanitize    sanitizeConfig    `yaml:"sanitize"`
	Vocab       vocabConfig       `yaml:"vocab"`
	Domain      domainConfig      `yaml:"domain"`
	Semantic    semanticConfig    `yaml:"semantic"`
	Service     serviceConfig     `yaml:"service"`
	Retrieval   retrievalConfig   `yaml:"retrieval,omitempty"`
	Collection  collectionConfig  `yaml:"collection,omitempty"`
	Maintenance maintenanceConfig `yaml:"maintenance,omitempty"`
}

type retrievalConfig struct {
	RecallK       int  `yaml:"recall_k,omitempty"`
	TypeNeighbors bool `yaml:"type_neighbors,omitempty"`
}

type semanticConfig struct {
	StorePath        string `yaml:"store_path"`
	OntologyMode     string `yaml:"ontology_mode,omitempty"`
	OntologyBudgetMS int    `yaml:"ontology_budget_ms,omitempty"`
}

type serviceConfig struct {
	LabelPrefix string `yaml:"label_prefix"`
}

type domainConfig struct {
	ProjectDir string `yaml:"project_dir"`
	CorpusDir  string `yaml:"corpus_dir"`
}

type vocabConfig struct {
	GlossaryPath string `yaml:"glossary_path"`
}

type backendsConfig struct {
	CKG ckgConfig `yaml:"ckg"`
	CKV ckvConfig `yaml:"ckv"`
}

type ckgConfig struct {
	Path         string `yaml:"path"`
	SourceRoot   string `yaml:"source_root"`
	TimeoutMS    int    `yaml:"timeout_ms"`
	BinaryPath   string `yaml:"binary_path"`
	PolicyFile   string `yaml:"policy_file"`
	BuildProfile string `yaml:"build_profile"`
}

type ckvConfig struct {
	Path                  string `yaml:"path"`
	Provider              string `yaml:"provider"`
	BinaryPath            string `yaml:"binary_path"`
	TimeoutMS             int    `yaml:"timeout_ms"`
	EmbedModel            string `yaml:"embed_model"`
	EmbedDim              int    `yaml:"embed_dim,omitempty"`
	QueryPrefixPolicy     string `yaml:"query_prefix_policy,omitempty"`
	EmbeddingCacheEntries int    `yaml:"embedding_cache_entries,omitempty"`
	OllamaURL             string `yaml:"ollama_url"`
}

type listenConfig struct {
	HTTPAddr     string   `yaml:"http_addr"`
	MCPStdio     bool     `yaml:"mcp_stdio"`
	Transport    string   `yaml:"transport"`
	AllowRemote  bool     `yaml:"allow_remote"`
	AllowedCIDRs []string `yaml:"allowed_cidrs"`
}

func (l listenConfig) resolvedTransport() string {
	if l.Transport != "" {
		return strings.ToLower(l.Transport)
	}
	return "stdio"
}

type loggingConfig struct {
	Level               string `yaml:"level"`
	Mode                string `yaml:"mode"`
	FootprintDir        string `yaml:"footprint_dir"`
	AuditDir            string `yaml:"audit_dir"`
	MeasureBackendCalls bool   `yaml:"measure_backend_calls,omitempty"`
}

type sanitizeConfig struct {
	RulesPath               string `yaml:"rules_path"`
	DefaultAction           string `yaml:"default_action"`
	FailClosedOnUnknownRule bool   `yaml:"fail_closed_on_unknown_rule"`
}

type collectionConfig struct {
	CatalogPath   string   `yaml:"catalog_path,omitempty"`
	MemberConfigs []string `yaml:"member_configs,omitempty"`
}

type maintenanceConfig struct {
	Profiles []maintenanceProfile `yaml:"profiles,omitempty"`
}

type maintenanceProfile struct {
	ID                string         `yaml:"id"`
	ProjectID         string         `yaml:"project_id"`
	SetupConfig       string         `yaml:"setup_config"`
	AllowedActivation []string       `yaml:"allowed_activation"`
	TimeoutSeconds    int            `yaml:"timeout_seconds"`
	SourceCheck       map[string]any `yaml:"source_check,omitempty"`
}

type generateConfigOptions struct {
	Name                 string
	Description          string
	DatasetDir           string
	GraphPath            string
	VectorPath           string
	SourceRoot           string
	GraphBinary          string
	VectorBinary         string
	PolicyFile           string
	EmbedModel           string
	OllamaURL            string
	EmbedDim             int
	QueryPrefixPolicy    string
	HTTPAddr             string
	AllowRemote          bool
	SanitizeRulesPath    string
	DomainProjectDir     string
	DomainCorpusDir      string
	GlossaryPath         string
	SemanticStorePath    string
	SemanticOntologyMode string
	SemanticBudgetMS     int
	FootprintDir         string
	AuditDir             string
	ServiceLabelPrefix   string
}

func defaultMCPConfig() *mcpConfig {
	return &mcpConfig{
		Version: configSchemaVersion,
		Backends: backendsConfig{
			CKG: ckgConfig{TimeoutMS: 5000},
			CKV: ckvConfig{TimeoutMS: 3000},
		},
		Listen: listenConfig{
			HTTPAddr: "127.0.0.1:8080",
			MCPStdio: true,
		},
		Logging: loggingConfig{
			Level:        "info",
			Mode:         "prod",
			FootprintDir: "./logs/footprint",
			AuditDir:     "./logs/audit",
		},
		Sanitize: sanitizeConfig{
			RulesPath:               defaultSanitizeRulesPath,
			DefaultAction:           "drop",
			FailClosedOnUnknownRule: true,
		},
	}
}

func loadConfig(path string) (*mcpConfig, error) {
	if path == "" {
		c := defaultMCPConfig()
		if err := c.Validate(); err != nil {
			return nil, err
		}
		return c, nil
	}
	return loadConfigFile(path)
}

func loadConfigFile(path string) (*mcpConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config: read %q: %w", path, err)
	}
	return loadConfigBytes([]byte(os.ExpandEnv(string(data))))
}

func loadConfigBytes(data []byte) (*mcpConfig, error) {
	var c mcpConfig
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errEmptyDocument
		}
		return nil, fmt.Errorf("config: decode: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *mcpConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("config: nil")
	}
	if err := c.Collection.validate(); err != nil {
		return err
	}
	if c.Retrieval.RecallK < 0 || c.Retrieval.RecallK > 1000 {
		return errors.New("config: retrieval.recall_k must be 0 (default 20) or 1..1000")
	}
	if c.Version != configSchemaVersion {
		return fmt.Errorf("config: version=%d, want %d", c.Version, configSchemaVersion)
	}
	if c.Backends.CKV.EmbedDim < 0 {
		return fmt.Errorf("config: backends.ckv.embed_dim must be nonnegative")
	}
	if c.Backends.CKV.EmbeddingCacheEntries < 0 || c.Backends.CKV.EmbeddingCacheEntries > 65536 {
		return fmt.Errorf("config: backends.ckv.embedding_cache_entries must be 0..65536")
	}
	switch c.Semantic.OntologyMode {
	case "", "off", "baseline", "relations", "concept_text", "combined":
	default:
		return fmt.Errorf("config: semantic.ontology_mode must be off, baseline, concept_text, relations or combined")
	}
	if c.Semantic.OntologyBudgetMS < 0 || c.Semantic.OntologyBudgetMS > 5000 {
		return fmt.Errorf("config: semantic.ontology_budget_ms must be 0..5000 (0 selects 1000ms)")
	}
	switch c.Backends.CKV.QueryPrefixPolicy {
	case "", "registry", "none":
	default:
		return fmt.Errorf("config: backends.ckv.query_prefix_policy must be registry or none")
	}
	switch strings.ToLower(c.Logging.Level) {
	case "", "debug", "info", "warn", "warning", "error":
	default:
		return fmt.Errorf("config: logging.level=%q invalid (debug|info|warn|error)", c.Logging.Level)
	}
	switch strings.ToLower(c.Logging.Mode) {
	case "", "prod", "dev":
	default:
		return fmt.Errorf("config: logging.mode=%q invalid (prod|dev)", c.Logging.Mode)
	}
	if c.Logging.MeasureBackendCalls {
		mode, level := strings.ToLower(c.Logging.Mode), strings.ToLower(c.Logging.Level)
		if c.Logging.FootprintDir == "" || mode == "dev" || (level != "" && level != "info" && level != "debug") {
			return fmt.Errorf("config: logging.measure_backend_calls requires footprint_dir, prod mode and info/debug level")
		}
	}
	switch strings.ToLower(c.Listen.Transport) {
	case "", "stdio", "http":
	default:
		return fmt.Errorf("config: listen.transport=%q invalid (stdio|http)", c.Listen.Transport)
	}
	if strings.ToLower(c.Listen.Transport) == "http" && c.Listen.HTTPAddr == "" {
		return fmt.Errorf("config: listen.transport=http requires listen.http_addr")
	}
	if c.Listen.HTTPAddr != "" && !c.Listen.AllowRemote {
		if err := validateLoopback(c.Listen.HTTPAddr); err != nil {
			return fmt.Errorf("config: listen.http_addr: %w (set listen.allow_remote: true to bind a routable address)", err)
		}
	}
	for _, cidr := range c.Listen.AllowedCIDRs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return fmt.Errorf("config: listen.allowed_cidrs: %q is not a valid CIDR: %w", cidr, err)
		}
	}
	switch c.Sanitize.DefaultAction {
	case "", "mask", "drop", "fail_closed":
	default:
		return fmt.Errorf("config: sanitize.default_action=%q invalid", c.Sanitize.DefaultAction)
	}
	if c.Sanitize.RulesPath == "" && strings.ToLower(c.Logging.Mode) != "dev" {
		return fmt.Errorf("config: sanitize.rules_path is required unless logging.mode=dev " +
			"(an empty path disables secret redaction at the LLM boundary)")
	}
	if (c.Domain.ProjectDir == "") != (c.Domain.CorpusDir == "") {
		return fmt.Errorf("config: domain.project_dir and domain.corpus_dir must both be set or both empty")
	}
	return nil
}

func (c collectionConfig) validate() error {
	if c.CatalogPath == "" && len(c.MemberConfigs) == 0 {
		return nil
	}
	if !filepath.IsAbs(c.CatalogPath) || len(c.MemberConfigs) == 0 || len(c.MemberConfigs) > 128 {
		return errors.New("config: collection requires an absolute catalog_path and 1..128 member_configs")
	}
	seen := map[string]bool{}
	for _, name := range c.MemberConfigs {
		if !filepath.IsAbs(name) || filepath.Clean(name) != name || seen[name] {
			return errors.New("config: collection member_configs must be unique absolute paths")
		}
		seen[name] = true
	}
	return nil
}

func validateLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid host:port %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return fmt.Errorf("host %q is not an IP and not 'localhost'; non-loopback bindings are rejected", host)
	}
	if !ip.IsLoopback() {
		return fmt.Errorf("host %q is not a loopback address", host)
	}
	return nil
}

func generateConfig(o generateConfigOptions) *mcpConfig {
	name := o.Name
	if name == "" {
		name = defaultInstanceName()
	}
	embedModel := o.EmbedModel
	if embedModel == "" {
		embedModel = ollama.DefaultModel
	}
	ollamaURL := o.OllamaURL
	if ollamaURL == "" {
		ollamaURL = "http://localhost:11434"
	}
	httpAddr := o.HTTPAddr
	if httpAddr == "" {
		httpAddr = "127.0.0.1:8080"
	}
	sanitizeRules := o.SanitizeRulesPath
	if sanitizeRules == "" {
		sanitizeRules = defaultSanitizeRulesPath
	}
	allowRemote := o.AllowRemote || validateLoopback(httpAddr) != nil

	graphPath := o.GraphPath
	if graphPath == "" {
		graphPath = filepath.Join(o.DatasetDir, "graph", "graph.db")
	}
	vectorPath := o.VectorPath
	if vectorPath == "" {
		vectorPath = filepath.Join(o.DatasetDir, "vector")
	}
	ontologyMode := o.SemanticOntologyMode
	if ontologyMode == "off" {
		ontologyMode = ""
	}
	return &mcpConfig{
		Version:     configSchemaVersion,
		Name:        name,
		Description: o.Description,
		Backends: backendsConfig{
			CKG: ckgConfig{
				Path:       graphPath,
				SourceRoot: o.SourceRoot,
				BinaryPath: o.GraphBinary,
				PolicyFile: o.PolicyFile,
				TimeoutMS:  5000,
			},
			CKV: ckvConfig{
				Path:              vectorPath,
				BinaryPath:        o.VectorBinary,
				EmbedModel:        embedModel,
				OllamaURL:         ollamaURL,
				EmbedDim:          o.EmbedDim,
				QueryPrefixPolicy: o.QueryPrefixPolicy,
				TimeoutMS:         3000,
			},
		},
		Listen: listenConfig{
			Transport:   "http",
			HTTPAddr:    httpAddr,
			AllowRemote: allowRemote,
		},
		Logging: loggingConfig{
			Level:        "info",
			Mode:         "prod",
			FootprintDir: o.FootprintDir,
			AuditDir:     o.AuditDir,
		},
		Sanitize: sanitizeConfig{
			RulesPath:               sanitizeRules,
			DefaultAction:           "drop",
			FailClosedOnUnknownRule: true,
		},
		Domain: domainConfig{
			ProjectDir: o.DomainProjectDir,
			CorpusDir:  o.DomainCorpusDir,
		},
		Semantic: semanticConfig{
			StorePath:        o.SemanticStorePath,
			OntologyMode:     ontologyMode,
			OntologyBudgetMS: o.SemanticBudgetMS,
		},
		Service: serviceConfig{LabelPrefix: o.ServiceLabelPrefix},
		Vocab:   vocabConfig{GlossaryPath: o.GlossaryPath},
	}
}

func saveConfig(path string, c *mcpConfig) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("config: write %q: %w", path, err)
	}
	return nil
}

func saveConfigNew(path string, c *mcpConfig) error {
	data, err := yaml.Marshal(c)
	if err != nil {
		return fmt.Errorf("config: marshal: %w", err)
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".cks-config-*")
	if err != nil {
		return fmt.Errorf("config: stage new %q: %w", path, err)
	}
	defer func() { _ = os.Remove(file.Name()) }()
	if _, err = file.Write(data); err != nil {
		_ = file.Close()
		return fmt.Errorf("config: write new %q: %w", path, err)
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("config: sync new %q: %w", path, err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("config: close new %q: %w", path, err)
	}
	if err = os.Chmod(file.Name(), 0o644); err != nil {
		return fmt.Errorf("config: chmod new %q: %w", path, err)
	}
	if err = os.Link(file.Name(), path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("output_exists: config: %q already exists; generated configs never replace a file", path)
		}
		return fmt.Errorf("config: publish new %q: %w", path, err)
	}
	return nil
}

// advertiseHost resolves a concrete host for a client connecting to a server
// bound to bindHost.
func advertiseHost(bindHost string) string {
	switch bindHost {
	case "", "0.0.0.0", "::", "[::]":
		if ip := primaryLANIP(); ip != "" {
			return ip
		}
		return "127.0.0.1"
	default:
		return bindHost
	}
}

func primaryLANIP() string {
	if ip := defaultRouteIP(); ip != "" {
		return ip
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	return pickLANIP(addrs)
}

func defaultRouteIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return ""
	}
	defer func() { _ = conn.Close() }()
	ua, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	ip4 := ua.IP.To4()
	if ip4 == nil || ip4.IsLoopback() {
		return ""
	}
	return ip4.String()
}

func pickLANIP(addrs []net.Addr) string {
	var fallback string
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		ip4 := ip.To4()
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			continue
		}
		if ip4.IsPrivate() {
			return ip4.String()
		}
		if fallback == "" {
			fallback = ip4.String()
		}
	}
	return fallback
}

// advertiseHostPort rewrites wildcard bind hosts to a routable LAN address for display.
func advertiseHostPort(bindAddr string) string {
	host, port, err := net.SplitHostPort(bindAddr)
	if err != nil {
		return bindAddr
	}
	return net.JoinHostPort(advertiseHost(host), port)
}
