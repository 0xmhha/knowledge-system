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
