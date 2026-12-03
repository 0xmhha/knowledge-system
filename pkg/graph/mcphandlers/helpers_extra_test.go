package mcphandlers

import (
	"encoding/json"
	"testing"
)

// ---------------------------------------------------------------------------
// textResult
// ---------------------------------------------------------------------------

// TestTextResultNonNil verifies textResult returns a non-nil *mcp.CallToolResult
// preserving the payload as JSON in TextContent under ContentText (default), and
// in StructuredContent under ContentBoth.
func TestTextResultNonNil(t *testing.T) {
	payload := map[string]any{"hello": "world", "count": 42}
	result := textResult(payload)
	if result == nil {
		t.Fatal("textResult returned nil")
	}
	if text, n := resultText(result); n != 1 || text == "" {
		t.Fatalf("expected 1 text block under default ContentText, got n=%d text=%q", n, text)
	} else {
		var m map[string]any
		if err := json.Unmarshal([]byte(text), &m); err != nil {
			t.Fatalf("unmarshal text block: %v", err)
		}
		if m["hello"] != "world" {
			t.Errorf("hello field: got %v, want \"world\"", m["hello"])
		}
	}

	withContentMode(t, ContentBoth)
	bothRes := textResult(payload)
	sc := bothRes.StructuredContent
	if sc == nil {
		t.Fatal("StructuredContent is nil under ContentBoth; expected payload to be preserved")
	}
	m, ok := sc.(map[string]any)
	if !ok {
		t.Fatalf("StructuredContent type mismatch: got %T, want map[string]any", sc)
	}
	if m["hello"] != "world" {
		t.Errorf("hello field: got %v, want \"world\"", m["hello"])
	}
}

// TestTextResultNilPayload verifies textResult does not panic when given nil.
func TestTextResultNilPayload(t *testing.T) {
	result := textResult(nil)
	if result == nil {
		t.Fatal("textResult returned nil for nil payload")
	}
}

// TestTextResultIsNotError confirms the returned result does not have IsError set.
func TestTextResultIsNotError(t *testing.T) {
	result := textResult(map[string]any{"ok": true})
	if result.IsError {
		t.Error("textResult should not set IsError=true")
	}
}
