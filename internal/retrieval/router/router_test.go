package router

import (
	"slices"
	"testing"
)

func TestClassify_ExactAndQualified(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		wantKind QueryKind
		wantSym  string
		minAlpha float64
	}{
		{
			name:     "bare camelCase",
			query:    "PairingCheck",
			wantKind: KindExact,
			wantSym:  "PairingCheck",
			minAlpha: 0.80,
		},
		{
			name:     "single capitalized symbol",
			query:    "Unlock",
			wantKind: KindExact,
			wantSym:  "Unlock",
			minAlpha: 0.80,
		},
		{
			name:     "package qualified",
			query:    "bn256.PairingCheck",
			wantKind: KindExact,
			wantSym:  "bn256.PairingCheck",
			minAlpha: 0.80,
		},
		{
			name:     "go pointer receiver",
			query:    "(*TxPool).ReorgReset",
			wantKind: KindExact,
			wantSym:  "(*TxPool).ReorgReset",
			minAlpha: 0.80,
		},
		{
			name:     "go generic receiver in impact query",
			query:    "Impact of changing generic method (*RingBuffer[T]).Push signature",
			wantKind: KindExact,
			wantSym:  "(*RingBuffer[T]).Push",
			minAlpha: 0.80,
		},
		{
			name:     "canonical symbol id",
			query:    "go:fixture/core:Genesis",
			wantKind: KindExact,
			wantSym:  "go:fixture/core:Genesis",
			minAlpha: 0.80,
		},
		{
			name:     "rust/cpp scope path",
			query:    "net::Router::dispatch",
			wantKind: KindExact,
			wantSym:  "net::Router::dispatch",
			minAlpha: 0.80,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cls := Classify(tc.query)
			if cls.Kind != tc.wantKind {
				t.Fatalf("Kind = %q, want %q (cls=%+v)", cls.Kind, tc.wantKind, cls)
			}
			if cls.IsRegex {
				t.Fatalf("did not expect IsRegex=true for %q", tc.query)
			}
			if cls.Alpha < tc.minAlpha || cls.Alpha > 0.85 {
				t.Fatalf("Alpha = %.2f, want [%.2f, 0.85]", cls.Alpha, tc.minAlpha)
			}
			if !slices.Contains(cls.ExtractedSymbols, tc.wantSym) {
				t.Fatalf("ExtractedSymbols = %v, want %q", cls.ExtractedSymbols, tc.wantSym)
			}
		})
	}
}

func TestClassify_Regex(t *testing.T) {
	cases := []struct {
		query   string
		wantPat string
	}{
		{"regex:func\\s+\\(.*\\*TxPool\\)", `func\s+\(.*\*TxPool\)`},
		{"Pairing.*Check", "Pairing.*Check"},
		{"^Handle[A-Z][a-z]+", "^Handle[A-Z][a-z]+"},
		{"Transfer|Reconcile", "Transfer|Reconcile"},
	}

	for _, tc := range cases {
		cls := Classify(tc.query)
		if cls.Kind != KindRegex {
			t.Fatalf("%q: Kind = %q, want %q", tc.query, cls.Kind, KindRegex)
		}
		if !cls.IsRegex {
			t.Fatalf("%q: expected IsRegex=true", tc.query)
		}
		if cls.RegexPattern != tc.wantPat {
			t.Fatalf("%q: RegexPattern = %q, want %q", tc.query, cls.RegexPattern, tc.wantPat)
		}
		if cls.Alpha != 0.85 {
			t.Fatalf("%q: Alpha = %.2f, want 0.85", tc.query, cls.Alpha)
		}
	}
}

func TestClassify_SymptomRootCauseSecurityRationaleMultiHop(t *testing.T) {
	t.Run("deadlock root cause", func(t *testing.T) {
		cls := Classify("Why does Ledger.Transfer intermittently deadlock with Ledger.Reconcile under concurrent load?")
		if cls.Kind != KindRootCause {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindRootCause)
		}
		if !cls.NeedsSafetyCheck {
			t.Fatalf("expected NeedsSafetyCheck=true")
		}
		if !cls.NeedsRationale {
			t.Fatalf("expected NeedsRationale=true for Why question")
		}
		if !slices.Contains(cls.ExtractedSymbols, "Ledger.Transfer") || !slices.Contains(cls.ExtractedSymbols, "Ledger.Reconcile") {
			t.Fatalf("ExtractedSymbols = %v", cls.ExtractedSymbols)
		}
		if cls.Alpha < 0.30 || cls.Alpha > 0.85 {
			t.Fatalf("Alpha = %.2f out of bounds", cls.Alpha)
		}
	})

	t.Run("korean symptom NL", func(t *testing.T) {
		cls := Classify("왜 ProcessBlock이 decodeHeader 실패 시 nil을 반환하나요?")
		if cls.Kind != KindRootCause {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindRootCause)
		}
		if !cls.NeedsSafetyCheck || !cls.NeedsRationale {
			t.Fatalf("expected NeedsSafetyCheck=true and NeedsRationale=true, got %+v", cls)
		}
		if !slices.Contains(cls.ExtractedSymbols, "ProcessBlock") && !slices.Contains(cls.ExtractedSymbols, "decodeHeader") {
			t.Fatalf("expected extracted symbols, got %v", cls.ExtractedSymbols)
		}
	})

	t.Run("security taint", func(t *testing.T) {
		cls := Classify("Check whether user HTTP query parameter flows unsanitized into exec.Command or SQL query")
		if cls.Kind != KindSecurity {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindSecurity)
		}
		if !cls.NeedsSafetyCheck {
			t.Fatalf("expected NeedsSafetyCheck=true")
		}
	})

	t.Run("security secret exposure", func(t *testing.T) {
		cls := Classify("Audit whether validator private key material can leak into structured logs or error returns")
		if cls.Kind != KindSecurity {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindSecurity)
		}
		if !cls.NeedsSafetyCheck {
			t.Fatalf("expected NeedsSafetyCheck=true")
		}
	})

	t.Run("rationale and constraint", func(t *testing.T) {
		cls := Classify("Why is tipCache preserved across (*TxPool).ReorgReset? What is the design constraint?")
		if cls.Kind != KindRationale {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindRationale)
		}
		if !cls.NeedsRationale {
			t.Fatalf("expected NeedsRationale=true")
		}
		if !slices.Contains(cls.ExtractedSymbols, "(*TxPool).ReorgReset") {
			t.Fatalf("ExtractedSymbols = %v", cls.ExtractedSymbols)
		}
	})

	t.Run("korean rationale", func(t *testing.T) {
		cls := Classify("txpool tipCache 설계 의도와 제약사항이 무엇인가요?")
		if cls.Kind != KindRationale {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindRationale)
		}
		if !cls.NeedsRationale {
			t.Fatalf("expected NeedsRationale=true")
		}
	})

	t.Run("multi-hop dispatch", func(t *testing.T) {
		cls := Classify("Which concrete implementation runs when consensus.Engine.VerifyHeader is invoked in production?")
		if cls.Kind != KindMultiHop {
			t.Fatalf("Kind = %q, want %q", cls.Kind, KindMultiHop)
		}
		if !slices.Contains(cls.ExtractedSymbols, "consensus.Engine.VerifyHeader") {
			t.Fatalf("ExtractedSymbols = %v", cls.ExtractedSymbols)
		}
	})

	t.Run("pure NL no symbols", func(t *testing.T) {
		cls := Classify("Where must a new hardfork system-contract upgrade handler be registered?")
		if cls.Alpha < 0.30 || cls.Alpha > 0.65 {
			t.Fatalf("Alpha = %.2f, want [0.30, 0.65]", cls.Alpha)
		}
		if len(cls.ExtractedSymbols) != 0 {
			t.Fatalf("expected no false symbol extractions, got %v", cls.ExtractedSymbols)
		}
	})
}

func TestScriptDetection_CJKAndHangul(t *testing.T) {
	if !containsHangul("pkceVerifier에서") {
		t.Fatalf("expected containsHangul=true for Korean")
	}
	if containsHangul("policyEvaluatorのロール継承") {
		t.Fatalf("expected containsHangul=false for Japanese")
	}
	if containsHangul("为什么汇率换算不用float64") {
		t.Fatalf("expected containsHangul=false for Chinese")
	}

	cjkCases := []string{
		"pkceVerifier에서",
		"policyEvaluatorのロール継承",
		"ロール",
		"为什么汇率换算不用float64",
	}
	for _, s := range cjkCases {
		if !containsCJKOrHangul(s) {
			t.Fatalf("expected containsCJKOrHangul=true for %q", s)
		}
	}
	if containsCJKOrHangul("Ledger.Transfer concurrent deadlock") {
		t.Fatalf("expected containsCJKOrHangul=false for ASCII query")
	}
}

func TestClassify_CJKCodeSwitchingAndKeywords(t *testing.T) {
	tests := []struct {
		name          string
		query         string
		wantKind      QueryKind
		wantSym       string
		wantNoSym     bool
		wantSafety    bool
		wantRationale bool
		minAlpha      float64
		maxAlpha      float64
	}{
		{
			name:     "korean code-switching pkceVerifier",
			query:    "pkceVerifier에서 plain 막는 코드",
			wantKind: KindNL,
			wantSym:  "pkceVerifier",
			minAlpha: 0.40,
			maxAlpha: 0.70,
		},
		{
			name:     "korean code-switching WaveDispatcher",
			query:    "WaveDispatcher에서 이벤트 처리",
			wantKind: KindNL,
			wantSym:  "WaveDispatcher",
			minAlpha: 0.45,
			maxAlpha: 0.75,
		},
		{
			name:          "korean particle attached to single capitalized symbol",
			query:         "Unlock에서 왜 실패하나요?",
			wantKind:      KindRootCause,
			wantSym:       "Unlock",
			wantSafety:    true,
			wantRationale: true,
			minAlpha:      0.40,
			maxAlpha:      0.70,
		},
		{
			name:          "japanese code-switching policyEvaluator",
			query:         "policyEvaluatorのロール継承",
			wantKind:      KindNL,
			wantSym:       "policyEvaluator",
			wantRationale: false,
			minAlpha:      0.40,
			maxAlpha:      0.70,
		},
		{
			name:          "japanese rationale with dotted symbol",
			query:         "なぜ TxPool.ReorgReset で設計上の制約があるのか",
			wantKind:      KindRationale,
			wantSym:       "TxPool.ReorgReset",
			wantRationale: true,
			minAlpha:      0.35,
			maxAlpha:      0.70,
		},
		{
			name:       "japanese incident root cause",
			query:      "障害の原因を調べて",
			wantKind:   KindRootCause,
			wantNoSym:  true,
			wantSafety: true,
			minAlpha:   0.22,
			maxAlpha:   0.22,
		},
		{
			name:       "japanese security audit",
			query:      "セキュリティ監査で入力サニタイズを確認",
			wantKind:   KindSecurity,
			wantNoSym:  true,
			wantSafety: true,
			minAlpha:   0.22,
			maxAlpha:   0.22,
		},
		{
			name:     "japanese multi-hop",
			query:    "どの実装が実行フローでディスパッチされるか",
			wantKind: KindMultiHop,
			minAlpha: 0.22,
			maxAlpha: 0.22,
		},
		{
			name:          "chinese rationale with float64",
			query:         "为什么汇率换算不用float64",
			wantKind:      KindRationale,
			wantSym:       "float64",
			wantRationale: true,
			minAlpha:      0.35,
			maxAlpha:      0.70,
		},
		{
			name:          "chinese root cause with symptom",
			query:         "为什么 SyncWorker 会死锁或崩溃",
			wantKind:      KindRootCause,
			wantSym:       "SyncWorker",
			wantSafety:    true,
			wantRationale: true,
			minAlpha:      0.35,
			maxAlpha:      0.70,
		},
		{
			name:       "chinese security",
			query:      "检查私钥是否会泄漏",
			wantKind:   KindSecurity,
			wantNoSym:  true,
			wantSafety: true,
			minAlpha:   0.22,
			maxAlpha:   0.22,
		},
		{
			name:     "chinese multi-hop",
			query:    "调用路径在哪里注册并分发",
			wantKind: KindMultiHop,
			minAlpha: 0.22,
			maxAlpha: 0.22,
		},
		{
			name:     "canonical id followed by korean particle",
			query:    "go:pkg/auth:TokenManager#L10에서 호출 위치",
			wantKind: KindNL,
			wantSym:  "go:pkg/auth:TokenManager#L10",
			minAlpha: 0.40,
			maxAlpha: 0.70,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cls := Classify(tc.query)
			if cls.Kind != tc.wantKind {
				t.Fatalf("Kind = %q, want %q (cls=%+v)", cls.Kind, tc.wantKind, cls)
			}
			if cls.NeedsSafetyCheck != tc.wantSafety {
				t.Fatalf("NeedsSafetyCheck = %v, want %v (cls=%+v)", cls.NeedsSafetyCheck, tc.wantSafety, cls)
			}
			if cls.NeedsRationale != tc.wantRationale {
				t.Fatalf("NeedsRationale = %v, want %v (cls=%+v)", cls.NeedsRationale, tc.wantRationale, cls)
			}
			if tc.wantSym != "" && !slices.Contains(cls.ExtractedSymbols, tc.wantSym) {
				t.Fatalf("ExtractedSymbols = %v, want %q", cls.ExtractedSymbols, tc.wantSym)
			}
			if tc.wantNoSym && len(cls.ExtractedSymbols) != 0 {
				t.Fatalf("expected no ExtractedSymbols, got %v", cls.ExtractedSymbols)
			}
			if cls.Alpha < tc.minAlpha-1e-9 || cls.Alpha > tc.maxAlpha+1e-9 {
				t.Fatalf("Alpha = %.4f, want [%.2f, %.2f]", cls.Alpha, tc.minAlpha, tc.maxAlpha)
			}
		})
	}

	// Verify continuous alpha increases smoothly as code identifier density rises.
	pureCJK := Classify("为什么需要保留缓存历史")
	oneSym := Classify("为什么汇率换算不用float64")
	twoSym := Classify("TxPool.ReorgReset에서 tipCache 보존 이유")
	pureSym := Classify("TxPool.ReorgReset")
	if !(pureCJK.Alpha < oneSym.Alpha && oneSym.Alpha < twoSym.Alpha && twoSym.Alpha < pureSym.Alpha) {
		t.Fatalf("expected monotonic alpha progression: pureCJK=%.4f < oneSym=%.4f < twoSym=%.4f < pureSym=%.4f",
			pureCJK.Alpha, oneSym.Alpha, twoSym.Alpha, pureSym.Alpha)
	}
}

func TestClassify_SingleTokenPascalCaseExactSymbols(t *testing.T) {
	symbols := []string{
		"Handler",
		"Validator",
		"Shutdown",
		"Threshold",
		"Query",
		"Key",
		"Error",
	}
	for _, sym := range symbols {
		t.Run(sym, func(t *testing.T) {
			cls := Classify(sym)
			if cls.Kind != KindExact {
				t.Fatalf("%q: Kind = %q, want %q (cls=%+v)", sym, cls.Kind, KindExact, cls)
			}
			if cls.Alpha != 0.85 {
				t.Fatalf("%q: Alpha = %.2f, want 0.85", sym, cls.Alpha)
			}
			if !slices.Contains(cls.ExtractedSymbols, sym) {
				t.Fatalf("%q: ExtractedSymbols = %v, want [%q]", sym, cls.ExtractedSymbols, sym)
			}
		})
	}

	// Ensure multi-word prose sentences still filter out capitalized prose stop words.
	prose := Classify("Handler error threshold query key validator shutdown")
	if len(prose.ExtractedSymbols) != 0 {
		t.Fatalf("multi-word prose should extract 0 symbols, got %v", prose.ExtractedSymbols)
	}
	if prose.Kind == KindExact {
		t.Fatalf("multi-word prose should not classify as KindExact, got %+v", prose)
	}
}

func TestClassify_CJKAdjacentShortAcronymsNotExtracted(t *testing.T) {
	noSymbolQueries := []string{
		"領収書PDFに金額を印字する",
		"GPUメモリ使用率の確認",
		"HPA設定のしきい値",
		"DSP処理の最適化",
		"APIから取得したデータ",
		"SQL文を組み立てる",
		"JWT検証に失敗する",
		"SSNマスキング処理",
		"DOB項目のフォーマット",
		"TTL設定の変更",
		"OOM発生時の挙動",
		"DST変換ロジック",
		"PR作成時のテンプレート",
		"ADR記録の確認",
		"HTTPS通信の設定",
	}
	for _, q := range noSymbolQueries {
		t.Run(q, func(t *testing.T) {
			cls := Classify(q)
			if len(cls.ExtractedSymbols) != 0 {
				t.Fatalf("%q: expected 0 extracted symbols, got %v", q, cls.ExtractedSymbols)
			}
		})
	}

	// Verify valid CJK-adjacent symbols are still extracted.
	validCases := []struct {
		query   string
		wantSym string
	}{
		{"pkceVerifier에서 검증", "pkceVerifier"},
		{"WaveDispatcher에서 처리", "WaveDispatcher"},
		{"ProcessRefund의 실행", "ProcessRefund"},
		{"mask_phi_fieldsの実装", "mask_phi_fields"},
		{"Unlock에서 왜 실패하나요?", "Unlock"},
	}
	for _, tc := range validCases {
		cls := Classify(tc.query)
		if !slices.Contains(cls.ExtractedSymbols, tc.wantSym) {
			t.Fatalf("%q: ExtractedSymbols = %v, want %q", tc.query, cls.ExtractedSymbols, tc.wantSym)
		}
	}
}

func TestClassify_FromAndPolicyFalseTriggers(t *testing.T) {
	// Generic English "from " must not trigger KindMultiHop.
	for _, q := range []string{
		"Read configuration from disk at startup",
		"Returns cached value from memory",
	} {
		cls := Classify(q)
		if cls.Kind == KindMultiHop {
			t.Fatalf("%q: falsely triggered KindMultiHop (cls=%+v)", q, cls)
		}
	}

	// Explicit trace/flow/call path from triggers KindMultiHop.
	for _, q := range []string{
		"Trace from AuthHandler to TokenStore",
		"Execution flow from Ledger.Transfer to DB",
		"Call path from Router to Handler",
	} {
		cls := Classify(q)
		if cls.Kind != KindMultiHop {
			t.Fatalf("%q: Kind = %q, want %q", q, cls.Kind, KindMultiHop)
		}
	}

	// Substring "policy" or "adr" inside identifiers must not trigger KindRationale.
	for _, q := range []string{
		"policyEvaluatorのロール継承",
		"addressBook lookup",
		"headerParser implementation",
	} {
		cls := Classify(q)
		if cls.Kind == KindRationale {
			t.Fatalf("%q: falsely triggered KindRationale (cls=%+v)", q, cls)
		}
		if cls.NeedsRationale {
			t.Fatalf("%q: falsely set NeedsRationale=true (cls=%+v)", q, cls)
		}
	}

	// Whole-word rationale keywords still trigger KindRationale.
	for _, q := range []string{
		"What is the retry policy for RPC calls?",
		"Check ADR-012 for token rotation",
	} {
		cls := Classify(q)
		if cls.Kind != KindRationale || !cls.NeedsRationale {
			t.Fatalf("%q: expected KindRationale with NeedsRationale=true, got %+v", q, cls)
		}
	}
}

func TestClassify_MultilingualNegationExtraction(t *testing.T) {
	tests := []struct {
		name         string
		query        string
		wantNegTerms []string
		wantNoNeg    bool
		wantSyms     []string
		forbidSyms   []string
	}{
		{
			name:         "korean parenthesized malgo",
			query:        "OAuth 리프레시 token 재사용 (재고 fencing token 말고)",
			wantNegTerms: []string{"재고", "fencing", "token"},
			wantSyms:     []string{"OAuth"},
		},
		{
			name:         "korean comma malgo",
			query:        "OAuth 리프레시 token 재사용, 재고 fencing token 말고",
			wantNegTerms: []string{"재고", "fencing", "token"},
			wantSyms:     []string{"OAuth"},
		},
		{
			name:         "korean anim",
			query:        "토큰 검증 로직 (단순 캐시 아님)",
			wantNegTerms: []string{"단순", "캐시"},
		},
		{
			name:         "korean jewoe excludes symbol only in negated clause",
			query:        "AuthService 호출 흐름 (MockAuthService 제외)",
			wantNegTerms: []string{"mockauthservice"},
			wantSyms:     []string{"AuthService"},
			forbidSyms:   []string{"MockAuthService"},
		},
		{
			name:         "korean symbol in both positive and negated remains extracted",
			query:        "AuthService와 MockService 비교 (MockService 제외)",
			wantNegTerms: []string{"mockservice"},
			wantSyms:     []string{"AuthService", "MockService"},
		},
		{
			name:         "english comma not",
			query:        "OAuth refresh token reuse, not e-commerce checkout cart holds",
			wantNegTerms: []string{"commerce", "checkout", "cart", "holds"},
			wantSyms:     []string{"OAuth"},
		},
		{
			name:         "english parenthesized not",
			query:        "OAuth refresh token reuse (not e-commerce checkout cart holds)",
			wantNegTerms: []string{"commerce", "checkout", "cart", "holds"},
			wantSyms:     []string{"OAuth"},
		},
		{
			name:         "english excluding",
			query:        "Auth handlers excluding MockAuthHandler and LegacyAuthHandler",
			wantNegTerms: []string{"mockauthhandler", "legacyauthhandler"},
			forbidSyms:   []string{"MockAuthHandler", "LegacyAuthHandler"},
		},
		{
			name:         "english instead of",
			query:        "Use PkceVerifier instead of LegacyVerifier",
			wantNegTerms: []string{"legacyverifier"},
			wantSyms:     []string{"PkceVerifier"},
			forbidSyms:   []string{"LegacyVerifier"},
		},
		{
			name:      "english grammatical not is not treated as scoping negation",
			query:     "Why is tipCache preserved? Do not delete it",
			wantNoNeg: true,
			wantSyms:  []string{"tipCache"},
		},
		{
			name:         "japanese dewanaku",
			query:        "OAuthリフレッシュトークンの再利用（在庫fencingトークンではなく）",
			wantNegTerms: []string{"在庫", "fencing", "トークン"},
			wantSyms:     []string{"OAuth"},
		},
		{
			name:         "japanese igai",
			query:        "AuthServiceの呼び出し（MockService以外）",
			wantNegTerms: []string{"mockservice"},
			wantSyms:     []string{"AuthService"},
			forbidSyms:   []string{"MockService"},
		},
		{
			name:         "chinese bushi",
			query:        "OAuth刷新token复用（不是库存fencing token）",
			wantNegTerms: []string{"库存", "fencing", "token"},
			wantSyms:     []string{"OAuth"},
		},
		{
			name:         "chinese erfei",
			query:        "使用PkceVerifier而非LegacyVerifier",
			wantNegTerms: []string{"legacyverifier"},
			wantSyms:     []string{"PkceVerifier"},
			forbidSyms:   []string{"LegacyVerifier"},
		},
		{
			name:      "chinese shibushi is not scoping negation",
			query:     "SyncWorker是不是有死锁",
			wantNoNeg: true,
			wantSyms:  []string{"SyncWorker"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cls := Classify(tc.query)
			if tc.wantNoNeg {
				if len(cls.NegatedTerms) != 0 {
					t.Fatalf("expected no NegatedTerms, got %v", cls.NegatedTerms)
				}
			} else {
				for _, term := range tc.wantNegTerms {
					if !slices.Contains(cls.NegatedTerms, term) {
						t.Fatalf("NegatedTerms = %v, missing %q", cls.NegatedTerms, term)
					}
				}
			}
			for _, sym := range tc.wantSyms {
				if !slices.Contains(cls.ExtractedSymbols, sym) {
					t.Fatalf("ExtractedSymbols = %v, missing %q", cls.ExtractedSymbols, sym)
				}
			}
			for _, sym := range tc.forbidSyms {
				if slices.Contains(cls.ExtractedSymbols, sym) {
					t.Fatalf("ExtractedSymbols = %v, unexpectedly contains negated-only %q", cls.ExtractedSymbols, sym)
				}
			}
		})
	}
}

func TestClassify_SafetyWordBoundaryAvoidsFalseTriggers(t *testing.T) {
	// Substrings like "lock" inside "Unlock"/"clock" or "key" inside "monkey"
	// must not falsely set NeedsSafetyCheck=true or misclassify as security/root_cause.
	for _, q := range []string{
		"Unlock",
		"clock",
		"clock drift check",
		"monkey patch helper",
	} {
		cls := Classify(q)
		if cls.NeedsSafetyCheck {
			t.Fatalf("%q: falsely set NeedsSafetyCheck=true (cls=%+v)", q, cls)
		}
		if cls.Kind == KindSecurity || cls.Kind == KindRootCause {
			t.Fatalf("%q: falsely classified as %q (cls=%+v)", q, cls.Kind, cls)
		}
	}

	// Whole-word safety keywords and non-ASCII KO/JA/ZH terms still trigger NeedsSafetyCheck.
	for _, q := range []string{
		"lock order between Ledger and TxPool",
		"deadlock in SyncWorker",
		"데드락 발생 원인",
		"뮤텍스 경합 확인",
	} {
		cls := Classify(q)
		if !cls.NeedsSafetyCheck {
			t.Fatalf("%q: expected NeedsSafetyCheck=true, got false (cls=%+v)", q, cls)
		}
	}
}
