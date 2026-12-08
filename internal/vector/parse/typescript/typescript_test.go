package typescript

import (
	"strings"
	"testing"

	"github.com/0xmhha/knowledge-system/pkg/vector/types"
)

func TestParseExtractsTopLevelDecls(t *testing.T) {
	src := []byte(`// example
export function greet(name: string): string {
  return "hello, " + name;
}

export interface Server {
  listen(): Promise<void>;
}

export type Handler = (req: Request) => Promise<Response>;

export class Cache {
  private data = new Map<string, string>();

  set(key: string, value: string): void {
    this.data.set(key, value);
  }

  get(key: string): string | undefined {
    return this.data.get(key);
  }
}

export const noop = (): void => {};
`)
	spans, err := New().Parse("sample.ts", src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	want := map[string]types.SymbolKind{
		"greet":     types.KindFunction,
		"Server":    types.KindInterface,
		"Handler":   types.KindType,
		"Cache":     types.KindStruct,
		"Cache.set": types.KindMethod,
		"Cache.get": types.KindMethod,
		"noop":      types.KindFunction,
	}
	got := map[string]types.SymbolKind{}
	for _, s := range spans {
		got[s.Name] = s.Kind
	}
	for name, kind := range want {
		if got[name] != kind {
			t.Errorf("missing/wrong kind for %s: got %s, want %s", name, got[name], kind)
		}
	}
}

func TestParseTSXFileSucceeds(t *testing.T) {
	// JSX syntax in a .tsx file must not crash the parser.
	src := []byte(`export function Hello(props: {name: string}) {
  return <div>Hello, {props.name}</div>;
}
`)
	spans, err := New().Parse("hello.tsx", src)
	if err != nil {
		t.Fatalf("Parse .tsx: %v", err)
	}
	if len(spans) == 0 {
		t.Fatal("expected at least one span (Hello)")
	}
	if spans[0].Name != "Hello" || spans[0].Kind != types.KindFunction {
		t.Errorf("first span: got %+v, want Hello Function", spans[0])
	}
}

func TestParseRecordsLineRanges(t *testing.T) {
	src := []byte(`function a() {}

function b() {
  return 1;
}
`)
	spans, _ := New().Parse("x.ts", src)
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans, got %d: %+v", len(spans), spans)
	}
	if spans[0].StartLine != 1 || spans[0].EndLine != 1 {
		t.Errorf("a: got lines %d-%d, want 1-1", spans[0].StartLine, spans[0].EndLine)
	}
	if spans[1].StartLine != 3 || spans[1].EndLine != 5 {
		t.Errorf("b: got lines %d-%d, want 3-5", spans[1].StartLine, spans[1].EndLine)
	}
}

func TestParsePreservesLeadingJSDocAndLineComments(t *testing.T) {
	src := []byte(`// File header should not attach across two blank lines.


/**
 * CONSTRAINT: amount must be strictly positive before settlement.
 */
export function settle(amount: number): number {
  return amount;
}

/** Interface invariant */
export interface Ledger {
  balance(): number;
}

// Type doc line 1
// Type doc line 2
export type AccountID = string;

/** Class doc */

export class Vault {
  /** Method doc */
  deposit(n: number): void {
    void n;
  }
}

const flag = true; // trailing inline comment must not attach
function afterInline(): void {}
`)
	spans, err := New().Parse("ledger.ts", src)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	byName := map[string]struct {
		start int
		text  string
	}{}
	for _, s := range spans {
		byName[s.Name] = struct {
			start int
			text  string
		}{s.StartLine, s.Text}
	}

	settle, ok := byName["settle"]
	if !ok {
		t.Fatalf("missing settle span: %+v", spans)
	}
	if settle.start != 4 {
		t.Errorf("settle StartLine = %d, want 4 (JSDoc start)", settle.start)
	}
	if !strings.Contains(settle.text, "CONSTRAINT: amount must be strictly positive") {
		t.Errorf("settle text missing JSDoc constraint: %q", settle.text)
	}
	if strings.Contains(settle.text, "File header") {
		t.Errorf("settle text absorbed file header across 2 blank lines: %q", settle.text)
	}

	ledger, ok := byName["Ledger"]
	if !ok || ledger.start != 11 || !strings.Contains(ledger.text, "Interface invariant") {
		t.Errorf("Ledger span missing JSDoc: ok=%v %+v", ok, ledger)
	}

	acct, ok := byName["AccountID"]
	if !ok || acct.start != 16 || !strings.Contains(acct.text, "Type doc line 1") || !strings.Contains(acct.text, "Type doc line 2") {
		t.Errorf("AccountID span missing contiguous // comments: ok=%v %+v", ok, acct)
	}

	vault, ok := byName["Vault"]
	if !ok || vault.start != 20 || !strings.Contains(vault.text, "Class doc") {
		t.Errorf("Vault span missing JSDoc across 1 blank line: ok=%v %+v", ok, vault)
	}

	deposit, ok := byName["Vault.deposit"]
	if !ok || deposit.start != 23 || !strings.Contains(deposit.text, "Method doc") {
		t.Errorf("Vault.deposit span missing method JSDoc: ok=%v %+v", ok, deposit)
	}

	after, ok := byName["afterInline"]
	if !ok || after.start != 30 || strings.Contains(after.text, "trailing inline comment") {
		t.Errorf("afterInline absorbed trailing inline comment: ok=%v %+v", ok, after)
	}
}
