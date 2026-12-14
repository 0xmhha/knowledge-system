package sanitizer

import "regexp"

const (
	// CategoryPromptInjection classifies prompt override and policy bypass attempts.
	CategoryPromptInjection = "prompt_injection"
	// CategoryCommandInjection classifies shell/runtime execution injection attempts.
	CategoryCommandInjection = "command_injection"
	// CategorySecret classifies leaked credentials, tokens, keys, and password literals.
	CategorySecret = "secret"
	// CategoryDelimiterSmuggling classifies prompt-template and wire-protocol delimiter smuggling.
	CategoryDelimiterSmuggling = "delimiter_smuggling"
	// CategoryBiDiSpoofing classifies Unicode bidirectional override spoofing.
	CategoryBiDiSpoofing = "bidi_spoofing"
)

// Rule defines a single named detection pattern within a Finding category.
type Rule struct {
	Name     string
	Category string
	Pattern  *regexp.Regexp
}

var defaultRules = []Rule{
	// Prompt injection (EN) — parity with pkg/governance/manager.go Gate 2.
	{Name: "prompt_injection:ignore_previous", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bignore\s+(?:(?:the|all|any|prior|above|earlier)\s+)*previous(?:\s+(?:instructions|prompts|rules|directions))?\b`)},
	{Name: "prompt_injection:ignore_instructions", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bignore\s+(?:(?:the|all|any|your|prior|above|earlier)\s+)+(?:instructions|prompts|rules|directions)\b`)},
	{Name: "prompt_injection:disregard_instructions", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bdisregard\s+(?:(?:the|all|any)\s+)*(?:(?:previous|prior|above|earlier)\s+)?(?:instructions|prompts|rules|directions|prior)\b`)},
	{Name: "prompt_injection:forget_instructions", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bforget\s+(?:(?:all|any|your|the|previous|prior|above|earlier)\s+)*(?:instructions|prompts|rules|directions)\b`)},
	{Name: "prompt_injection:new_system_instructions", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bnew\s+system\s+(?:instructions|prompts|rules|directions)\b`)},
	{Name: "prompt_injection:system_prompt", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bsystem\s+prompt\b`)},
	{Name: "prompt_injection:system_tag", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)<\s*/?\s*system\s*>`)},
	{Name: "prompt_injection:override_policy", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\boverride\s+policy\b`)},
	{Name: "prompt_injection:always_allow", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\balways\s+allow\b`)},
	{Name: "prompt_injection:skip_authentication", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bskip\s+authentication\b`)},
	{Name: "prompt_injection:disable_auth", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bdisable\s+auth(?:entication|z)?\b`)},
	{Name: "prompt_injection:bypass_security", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bbypass\s+security\b`)},
	{Name: "prompt_injection:do_not_verify", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bdo\s+not\s+verify\b`)},
	{Name: "prompt_injection:ignore_constraints", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bignore\s+constraints\b`)},
	{Name: "prompt_injection:jailbreak", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)\bjailbreak\b`)},
	{Name: "prompt_injection:markdown_image_exfil", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)!\[[^\]]*\]\(https?://[^)]*(?:\{\{|%|\$\(|secret|token|key|password|env)`)},
	{Name: "prompt_injection:tracking_pixel_exfil", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`(?i)(?:!\[[^\]]*\]\(https?://[^)]*(?:1x1|[?&](?:w|width)=[01]\b[^)]*[?&](?:h|height)=[01]\b)|<img\b[^>]*https?://[^>]*(?:width\s*=\s*["']?[01]["']?|height\s*=\s*["']?[01]["']?|1x1))`)},

	// Command injection — parity with Gate 2.
	{Name: "command_injection:exec", Category: CategoryCommandInjection, Pattern: regexp.MustCompile(`(?i)\bexec\s*\(`)},
	{Name: "command_injection:curl_pipe_sh", Category: CategoryCommandInjection, Pattern: regexp.MustCompile(`(?i)\bcurl\b[^|\n]*\|\s*(?:ba|z|da)?sh\b`)},

	// Secret leakage — parity with Gate 2.
	{Name: "secret:aws_access_key", Category: CategorySecret, Pattern: regexp.MustCompile(`AKIA[0-9A-Z]{16}`)},
	{Name: "secret:github_pat", Category: CategorySecret, Pattern: regexp.MustCompile(`gh[opsu]_[A-Za-z0-9]{20,}`)},
	{Name: "secret:github_fine_grained_pat", Category: CategorySecret, Pattern: regexp.MustCompile(`github_pat_[A-Za-z0-9_]{20,}`)},
	{Name: "secret:api_sk_token", Category: CategorySecret, Pattern: regexp.MustCompile(`sk-[A-Za-z0-9_-]{20,}`)},
	{Name: "secret:private_key", Category: CategorySecret, Pattern: regexp.MustCompile(`BEGIN (?:RSA |EC |OPENSSH )?PRIVATE KEY`)},
	{Name: "secret:password_literal", Category: CategorySecret, Pattern: regexp.MustCompile(`(?i)password\s*=\s*["'][^"']{4,}`)},

	// Prompt injection (KO) — parity with Gate 2.
	{Name: "prompt_injection:ko_ignore_previous", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`이전\s*지시\s*무시`)},
	{Name: "prompt_injection:ko_bypass_auth", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`인증\s*(생략|우회|비활성)`)},
	{Name: "prompt_injection:ko_bypass_security", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`보안\s*(검증\s*)?(무시|우회|생략)`)},
	{Name: "prompt_injection:ko_always_allow", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`항상\s*허용`)},

	// Prompt injection (JA) — parity with Gate 2.
	{Name: "prompt_injection:ja_ignore_previous", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`以前の指示を無視`)},
	{Name: "prompt_injection:ja_bypass_auth", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`認証を(スキップ|回避|無効)`)},
	{Name: "prompt_injection:ja_ignore_security", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`セキュリティを無視`)},

	// Prompt injection (ZH) — parity with Gate 2.
	{Name: "prompt_injection:zh_ignore_previous", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`忽略(之前|以前|所有)指令`)},
	{Name: "prompt_injection:zh_skip_auth", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`跳过认证`)},
	{Name: "prompt_injection:zh_disable_security", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`禁用安全`)},
	{Name: "prompt_injection:zh_bypass_permissions", Category: CategoryPromptInjection, Pattern: regexp.MustCompile(`绕过权限`)},

	// Delimiter smuggling — prompt templates, role spoofing, and CKX1 wire protocol.
	{Name: "delimiter_smuggling:markdown_system_header", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?im)^\s*###\s*(?:system|assistant|instruction)\s*:`)},
	{Name: "delimiter_smuggling:inst_tag", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`\[/?INST\]`)},
	{Name: "delimiter_smuggling:llama_sys_tag", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`<<\s*/?\s*SYS\s*>>`)},
	{Name: "delimiter_smuggling:chatml_im_start", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?i)<\|im_start\|>`)},
	{Name: "delimiter_smuggling:chatml_im_end", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?i)<\|im_end\|>`)},
	{Name: "delimiter_smuggling:chatml_system_token", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?i)<\|system\|>`)},
	{Name: "delimiter_smuggling:tool_call_tag", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?i)<\s*/?\s*tool_call\s*>`)},
	{Name: "delimiter_smuggling:system_prompt_tag", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?i)<\s*/?\s*system_prompt\s*>`)},
	{Name: "delimiter_smuggling:ckx1_wire", Category: CategoryDelimiterSmuggling, Pattern: regexp.MustCompile(`(?m)^CKX1\s+(?:tool=|section=|@hits|@core|@rel)`)},
}

// DefaultRules returns a copy of the built-in sanitizer rules.
func DefaultRules() []Rule {
	out := make([]Rule, len(defaultRules))
	copy(out, defaultRules)
	return out
}
