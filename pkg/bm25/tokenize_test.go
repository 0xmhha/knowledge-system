package bm25

import (
	"reflect"
	"testing"
)

func TestTokenize_KoreanSuffixStrippingAndBigrams(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "verbal ending 하는",
			input: "검증하는",
			want:  []string{"검증하는", "검증", "증하", "하는"},
		},
		{
			name:  "postposition 에서",
			input: "합의에서",
			want:  []string{"합의에서", "합의", "의에", "에서"},
		},
		{
			name:  "postposition 으로 longest match",
			input: "블록으로",
			want:  []string{"블록으로", "블록", "록으", "으로"},
		},
		{
			name:  "single-char postposition 의",
			input: "노드의",
			want:  []string{"노드의", "노드", "드의"},
		},
		{
			name:  "2-rune Hangul no duplicate bigram",
			input: "합의",
			want:  []string{"합의"},
		},
		{
			name:  "short stem < 2 runes not emitted",
			input: "가에서",
			want:  []string{"가에서", "가에", "에서"},
		},
		{
			name:  "unspaced Korean clause",
			input: "합의알고리즘",
			want:  []string{"합의알고리즘", "합의", "의알", "알고", "고리", "리즘"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Tokenize(tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Tokenize(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestTokenize_CodeSwitching(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "TxPool에서",
			input: "TxPool에서",
			want:  []string{"txpool", "tx", "pool", "에서"},
		},
		{
			name:  "TxPool은 drops 1-rune Hangul particle",
			input: "TxPool은",
			want:  []string{"txpool", "tx", "pool"},
		},
		{
			name:  "WaveDispatcher에서",
			input: "WaveDispatcher에서",
			want:  []string{"wavedispatcher", "wave", "dispatcher", "에서"},
		},
		{
			name:  "policyEvaluatorのロール",
			input: "policyEvaluatorのロール",
			want:  []string{"policyevaluator", "policy", "evaluator", "ロール", "ロー", "ール"},
		},
		{
			name:  "snake_case with Korean",
			input: "read_file에서",
			want:  []string{"read_file", "read", "file", "에서"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Tokenize(tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Tokenize(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestTokenize_JapaneseChineseAndRuneLength(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "Chinese unspaced clause",
			input: "共识算法验证",
			want:  []string{"共识算法验证", "共识", "识算", "算法", "法验", "验证"},
		},
		{
			name:  "Japanese Han + Hiragana",
			input: "設定する",
			want:  []string{"設定", "する"},
		},
		{
			name:  "Japanese Katakana with prolonged sound mark",
			input: "トークン",
			want:  []string{"トークン", "トー", "ーク", "クン"},
		},
		{
			name:  "1-rune Han morpheme preserved",
			input: "鍵",
			want:  []string{"鍵"},
		},
		{
			name:  "1-rune ASCII/Hangul/Hiragana dropped",
			input: "a 은 の",
			want:  []string{},
		},
		{
			name:  "CJK punctuation splits cleanly",
			input: "検証、設定。",
			want:  []string{"検証", "設定"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Tokenize(tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Tokenize(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestOkapi_KoreanAndCodeSwitchingRanking(t *testing.T) {
	o := NewOkapi()
	o.Index([]Document{
		{ID: "txpool", Tokens: Tokenize("TxPool 트랜잭션 풀 검증 로직")},
		{ID: "consensus", Tokens: Tokenize("합의 알고리즘 블록 검증")},
		{ID: "other", Tokens: Tokenize("HTTPServer router handler")},
	})

	hits := o.TopK(Tokenize("TxPool에서 검증하는"), 3)
	if len(hits) == 0 || hits[0].ID != "txpool" {
		t.Fatalf("expected txpool first for code-switching query, got %+v", hits)
	}

	hits2 := o.TopK(Tokenize("합의에서"), 3)
	if len(hits2) == 0 || hits2[0].ID != "consensus" {
		t.Fatalf("expected consensus first for Korean particle query, got %+v", hits2)
	}
}
