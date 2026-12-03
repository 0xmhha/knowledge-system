package treesitter

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var anchoredLineRe = regexp.MustCompile(`^(\d+)\| (.*)$`)
var elidedMarkerRe = regexp.MustCompile(`(\d+) lines elided`)

// assertLineIntegrity verifies that every anchored line in res.Text matches the
// exact original line at that 1-based line number, that no fabricated line
// numbers exist, and that sum(elided markers) == res.ElidedLines == OriginalLines - KeptLines.
func assertLineIntegrity(t *testing.T, src string, startLine int, res ElideResult) {
	t.Helper()
	origLines := splitSourceLines(src)
	if res.OriginalLines != len(origLines) {
		t.Fatalf("OriginalLines = %d, want %d", res.OriginalLines, len(origLines))
	}
	if res.KeptLines+res.ElidedLines != res.OriginalLines {
		t.Fatalf("KeptLines(%d) + ElidedLines(%d) != OriginalLines(%d)",
			res.KeptLines, res.ElidedLines, res.OriginalLines)
	}

	outLines := strings.Split(res.Text, "\n")
	keptSeen := 0
	elidedSeen := 0
	prevLineNum := startLine - 1

	for _, ol := range outLines {
		if m := anchoredLineRe.FindStringSubmatch(ol); m != nil {
			ln, err := strconv.Atoi(m[1])
			if err != nil {
				t.Fatalf("invalid line number in %q: %v", ol, err)
			}
			if ln <= prevLineNum {
				t.Fatalf("line numbers not strictly increasing: %d after %d", ln, prevLineNum)
			}
			idx := ln - startLine
			if idx < 0 || idx >= len(origLines) {
				t.Fatalf("fabricated line number %d outside [%d, %d]", ln, startLine, startLine+len(origLines)-1)
			}
			if m[2] != origLines[idx] {
				t.Fatalf("line %d content mismatch:\ngot:  %q\nwant: %q", ln, m[2], origLines[idx])
			}
			prevLineNum = ln
			keptSeen++
			continue
		}
		if m := elidedMarkerRe.FindStringSubmatch(ol); m != nil {
			cnt, err := strconv.Atoi(m[1])
			if err != nil || cnt < 2 {
				t.Fatalf("invalid elided count in %q", ol)
			}
			elidedSeen += cnt
			continue
		}
		t.Fatalf("unexpected non-anchored, non-elision line: %q", ol)
	}

	if keptSeen != res.KeptLines {
		t.Fatalf("counted %d anchored lines, res.KeptLines = %d", keptSeen, res.KeptLines)
	}
	if elidedSeen != res.ElidedLines {
		t.Fatalf("counted %d elided lines in markers, res.ElidedLines = %d", elidedSeen, res.ElidedLines)
	}
}

func assertReductionAtLeast(t *testing.T, label string, src string, startLine int, res ElideResult, minRatio float64) {
	t.Helper()
	anchoredFull := AnchorLines(src, startLine)
	byteReduction := 1.0 - float64(len(res.Text))/float64(len(anchoredFull))
	lineReduction := 1.0 - float64(res.KeptLines)/float64(res.OriginalLines)
	t.Logf("%s: orig=%d lines (%d anchored bytes) -> elided=%d kept lines (%d bytes), line_reduction=%.1f%%, byte_reduction=%.1f%%",
		label, res.OriginalLines, len(anchoredFull), res.KeptLines, len(res.Text), lineReduction*100, byteReduction*100)
	if byteReduction < minRatio {
		t.Fatalf("%s byte reduction = %.1f%%, want >= %.1f%%\noutput:\n%s",
			label, byteReduction*100, minRatio*100, res.Text)
	}
}

func TestAnchorLines_Exactness(t *testing.T) {
	src := "func Add(a, b int) int {\n\n\treturn a + b\n}\n"
	got := AnchorLines(src, 812)
	want := "812| func Add(a, b int) int {\n813| \n814| \treturn a + b\n815| }"
	if got != want {
		t.Fatalf("AnchorLines mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if AnchorLines("", 10) != "" {
		t.Fatal("AnchorLines empty input should return empty string")
	}
}

func TestElideBody_ShortBodyUnelided(t *testing.T) {
	src := "func small(x int) int {\n\ty := x + 1\n\tz := y * 2\n\treturn z\n}"
	res := ElideBody("go", src, 50, DefaultElideOptions())
	if res.WasElided {
		t.Fatalf("expected short body not to be elided, got WasElided=true:\n%s", res.Text)
	}
	if res.Text != AnchorLines(src, 50) {
		t.Fatalf("short body should equal AnchorLines:\ngot:\n%s", res.Text)
	}
	if res.ElidedLines != 0 || res.KeptLines != 5 || res.OriginalLines != 5 {
		t.Fatalf("unexpected counts: %+v", res)
	}

	// Also verify MaxLines threshold suppresses elision when len <= MaxLines.
	var b strings.Builder
	b.WriteString("func medium() {\n")
	for i := range 12 {
		fmt.Fprintf(&b, "\tv%d := %d\n", i, i)
	}
	b.WriteString("}")
	opts := DefaultElideOptions()
	opts.MaxLines = 20
	res2 := ElideBody("go", b.String(), 10, opts)
	if res2.WasElided {
		t.Fatalf("expected body <= MaxLines (14 <= 20) not to be elided")
	}
}

func TestElideBody_GoAST(t *testing.T) {
	var b strings.Builder
	b.WriteString("func (pool *TxPool) PromoteExecutables(accounts []string, dryRun bool) (int, error) {\n") // line 100
	b.WriteString("\tpool.mu.Lock()\n")                                                                      // 101
	b.WriteString("\tdefer pool.mu.Unlock()\n")                                                              // 102
	for i := range 16 {
		fmt.Fprintf(&b, "\tmetricTmp%d := %d * 2\n", i, i) // 103..118 boilerplate
	}
	b.WriteString("\tfor _, addr := range accounts {\n")                                          // 119
	b.WriteString("\t\tdebugTag := addr + \"_trace\"\n")                                          // 120
	b.WriteString("\t\t_ = debugTag\n")                                                           // 121
	b.WriteString("\t\tif !dryRun {\n")                                                           // 122
	b.WriteString("\t\t\tpool.promoteTarget(addr) // salient call site\n")                        // 123 (SalientLines)
	b.WriteString("\t\t}\n")                                                                      // 124
	b.WriteString("\t}\n")                                                                        // 125
	for i := range 16 {
		fmt.Fprintf(&b, "\tlogLine%d := \"step_%d\"\n", i, i) // 126..141 boilerplate
	}
	b.WriteString("\tif err := pool.flushJournal(); err != nil {\n") // 142
	b.WriteString("\t\treturn 0, err\n")                              // 143
	b.WriteString("\t}\n")                                            // 144
	b.WriteString("\tpool.promotedCount++\n")                         // 145
	b.WriteString("\treturn pool.promotedCount, nil\n")               // 146
	b.WriteString("}")                                                // 147

	src := b.String()
	opts := DefaultElideOptions()
	opts.SalientLines = map[int]bool{123: true}

	res := ElideBody("go", src, 100, opts)
	if !res.WasElided {
		t.Fatal("expected Go function to be elided")
	}
	assertLineIntegrity(t, src, 100, res)
	assertReductionAtLeast(t, "Go AST", src, 100, res, 0.55)

	for _, want := range []string{
		"100| func (pool *TxPool) PromoteExecutables",
		"101| \tpool.mu.Lock()",
		"102| \tdefer pool.mu.Unlock()",
		"119| \tfor _, addr := range accounts {",
		"122| \t\tif !dryRun {",
		"123| \t\t\tpool.promoteTarget(addr)",
		"142| \tif err := pool.flushJournal(); err != nil {",
		"143| \t\treturn 0, err",
		"145| \tpool.promotedCount++",
		"146| \treturn pool.promotedCount, nil",
		"147| }",
		"lines elided",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("Go elided output missing %q\nfull:\n%s", want, res.Text)
		}
	}
	if strings.Contains(res.Text, "metricTmp0") || strings.Contains(res.Text, "logLine0") {
		t.Errorf("boilerplate should have been elided:\n%s", res.Text)
	}
}

func TestElideBody_GoAST_OptionFlags(t *testing.T) {
	var b strings.Builder
	b.WriteString("func (s *Store) Update(k string) {\n") // 10
	b.WriteString("\ts.mu.Lock()\n")                      // 11
	b.WriteString("\tdefer s.mu.Unlock()\n")              // 12
	for i := range 10 {
		fmt.Fprintf(&b, "\tpad%d := %d\n", i, i)
	}
	b.WriteString("\ts.lastKey = k\n") // 23
	for i := range 10 {
		fmt.Fprintf(&b, "\ttail%d := %d\n", i, i)
	}
	b.WriteString("}")
	src := b.String()

	opts := ElideOptions{
		MaxLines:      8,
		PreserveLocks: true,
		PreserveWrites: false,
	}
	res := ElideBody("go", src, 10, opts)
	assertLineIntegrity(t, src, 10, res)
	if !strings.Contains(res.Text, "11| \ts.mu.Lock()") {
		t.Fatalf("expected lock preserved:\n%s", res.Text)
	}
	if strings.Contains(res.Text, "s.lastKey = k") {
		t.Fatalf("expected field write elided when PreserveWrites=false:\n%s", res.Text)
	}
}

func TestElideBody_TypeScriptTreeSitter(t *testing.T) {
	var b strings.Builder
	b.WriteString("export async function syncLedger(client: Client, ids: string[]): Promise<number> {\n") // 200
	b.WriteString("  const lock = await client.acquireLock();\n")                                        // 201
	for i := range 16 {
		fmt.Fprintf(&b, "  const tmp%d = ids.length + %d;\n", i, i) // 202..217
	}
	b.WriteString("  try {\n")                                         // 218
	b.WriteString("    const scratch = 'noop';\n")                     // 219
	b.WriteString("    const scratch2 = 'noop2';\n")                   // 220
	b.WriteString("    this.state.dirty = true;\n")                    // 221
	b.WriteString("    client.dispatchBatch(ids); // salient line\n") // 222 (SalientLines)
	b.WriteString("  } catch (err) {\n")                               // 223
	b.WriteString("    throw new Error('sync failed');\n")             // 224
	b.WriteString("  }\n")                                             // 225
	for i := range 16 {
		fmt.Fprintf(&b, "  const metric%d = %d * 3;\n", i, i) // 226..241
	}
	b.WriteString("  return ids.length;\n") // 242
	b.WriteString("}")                      // 243

	src := b.String()
	opts := DefaultElideOptions()
	opts.SalientLines = map[int]bool{222: true}

	res := ElideBody("ts", src, 200, opts)
	if !res.WasElided {
		t.Fatal("expected TypeScript function to be elided")
	}
	assertLineIntegrity(t, src, 200, res)
	assertReductionAtLeast(t, "TypeScript Tree-sitter", src, 200, res, 0.55)

	for _, want := range []string{
		"200| export async function syncLedger",
		"201|   const lock = await client.acquireLock();",
		"218|   try {",
		"221|     this.state.dirty = true;",
		"222|     client.dispatchBatch(ids);",
		"224|     throw new Error('sync failed');",
		"242|   return ids.length;",
		"243| }",
		"lines elided",
	} {
		if !strings.Contains(res.Text, want) {
			t.Errorf("TS elided output missing %q\nfull:\n%s", want, res.Text)
		}
	}
}

func TestElideBody_JavaScriptTreeSitter(t *testing.T) {
	var b strings.Builder
	b.WriteString("function processQueue(items) {\n") // 1
	for i := range 20 {
		fmt.Fprintf(&b, "  const step%d = items.length + %d;\n", i, i)
	}
	b.WriteString("  if (!items) {\n")
	b.WriteString("    throw new Error('empty');\n")
	b.WriteString("  }\n")
	for i := range 18 {
		fmt.Fprintf(&b, "  const tail%d = %d;\n", i, i)
	}
	b.WriteString("  return items.length;\n")
	b.WriteString("}")

	src := b.String()
	res := ElideBody("js", src, 1, DefaultElideOptions())
	if !res.WasElided {
		t.Fatal("expected JS function to be elided")
	}
	assertLineIntegrity(t, src, 1, res)
	assertReductionAtLeast(t, "JavaScript Tree-sitter", src, 1, res, 0.55)
}

func TestElideBody_MultiLangStructural(t *testing.T) {
	t.Run("python", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("async def reconcile(self, batch):\n") // 300
		b.WriteString("    async with self._lock:\n")        // 301
		for i := range 18 {
			fmt.Fprintf(&b, "        tmp_%d = len(batch) + %d\n", i, i) // 302..319
		}
		b.WriteString("        if batch is None:\n")                // 320
		b.WriteString("            raise ValueError('nil batch')\n") // 321
		b.WriteString("        self.audit_hook(batch)\n")          // 322 (Salient)
		for i := range 18 {
			fmt.Fprintf(&b, "        pad_%d = %d\n", i, i) // 323..340
		}
		b.WriteString("        self.processed += len(batch)\n") // 341
		b.WriteString("        return self.processed")          // 342

		src := b.String()
		opts := DefaultElideOptions()
		opts.SalientLines = map[int]bool{322: true}
		res := ElideBody("py", src, 300, opts)
		assertLineIntegrity(t, src, 300, res)
		assertReductionAtLeast(t, "Python", src, 300, res, 0.55)
		for _, want := range []string{
			"300| async def reconcile(self, batch):",
			"301|     async with self._lock:",
			"321|             raise ValueError('nil batch')",
			"322|         self.audit_hook(batch)",
			"341|         self.processed += len(batch)",
			"342|         return self.processed",
			"# ... ",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("Python missing %q\n%s", want, res.Text)
			}
		}
	})

	t.Run("rust", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("pub async fn commit_frame(&self, frame: Frame) -> Result<usize, Error> {\n") // 400
		b.WriteString("    let mut guard = self.state.lock().unwrap();\n")                        // 401
		for i := range 18 {
			fmt.Fprintf(&b, "    let tmp_%d = frame.len() + %d;\n", i, i)
		}
		b.WriteString("    self.transport.send(frame).await?;\n") // 420
		b.WriteString("    guard.seq += 1;\n")                    // 421
		b.WriteString("    trace_commit(guard.seq); // salient\n") // 422
		for i := range 18 {
			fmt.Fprintf(&b, "    let pad_%d = %d;\n", i, i)
		}
		b.WriteString("    Ok(guard.seq)\n") // 441
		b.WriteString("}")

		src := b.String()
		opts := DefaultElideOptions()
		opts.SalientLines = map[int]bool{422: true}
		res := ElideBody("rs", src, 400, opts)
		assertLineIntegrity(t, src, 400, res)
		assertReductionAtLeast(t, "Rust", src, 400, res, 0.55)
		for _, want := range []string{
			"400| pub async fn commit_frame",
			"401|     let mut guard = self.state.lock().unwrap();",
			"420|     self.transport.send(frame).await?;",
			"422|     trace_commit(guard.seq);",
			"441|     Ok(guard.seq)",
		} {
			if !strings.Contains(res.Text, want) {
				t.Errorf("Rust missing %q\n%s", want, res.Text)
			}
		}
	})

	t.Run("c", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("int ring_push(ring_t *r, const void *item) {\n") // 500
		b.WriteString("    pthread_mutex_lock(&r->mu);\n")              // 501
		for i := range 18 {
			fmt.Fprintf(&b, "    int scratch_%d = %d;\n", i, i)
		}
		b.WriteString("    if (err != 0) {\n")
		b.WriteString("        goto cleanup;\n")
		b.WriteString("    }\n")
		b.WriteString("    r->head = (r->head + 1) % r->cap;\n")
		for i := range 18 {
			fmt.Fprintf(&b, "    int pad_%d = %d;\n", i, i)
		}
		b.WriteString("cleanup:\n")
		b.WriteString("    pthread_mutex_unlock(&r->mu);\n")
		b.WriteString("    return rc;\n")
		b.WriteString("}")

		src := b.String()
		res := ElideBody("c", src, 500, DefaultElideOptions())
		assertLineIntegrity(t, src, 500, res)
		assertReductionAtLeast(t, "C", src, 500, res, 0.55)
	})

	t.Run("cpp", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("void Ledger::apply(const Entry& e) {\n") // 600
		b.WriteString("    std::lock_guard<std::mutex> lk(mu_);\n")
		for i := range 18 {
			fmt.Fprintf(&b, "    int metric_%d = %d;\n", i, i)
		}
		b.WriteString("    if (!e.valid()) {\n")
		b.WriteString("        throw std::runtime_error(\"invalid\");\n")
		b.WriteString("    }\n")
		b.WriteString("    this->balance_ += e.amount();\n")
		for i := range 18 {
			fmt.Fprintf(&b, "    int tail_%d = %d;\n", i, i)
		}
		b.WriteString("    return;\n")
		b.WriteString("}")

		src := b.String()
		res := ElideBody("cpp", src, 600, DefaultElideOptions())
		assertLineIntegrity(t, src, 600, res)
		assertReductionAtLeast(t, "C++", src, 600, res, 0.55)
	})

	t.Run("java", func(t *testing.T) {
		var b strings.Builder
		b.WriteString("public synchronized void transfer(String id, long amount) {\n") // 700
		for i := range 18 {
			fmt.Fprintf(&b, "    long tmp%d = amount + %dL;\n", i, i)
		}
		b.WriteString("    try {\n")
		b.WriteString("        this.ledgerBalance += amount;\n")
		b.WriteString("    } catch (IllegalStateException ex) {\n")
		b.WriteString("        throw ex;\n")
		b.WriteString("    }\n")
		for i := range 18 {
			fmt.Fprintf(&b, "    long pad%d = %dL;\n", i, i)
		}
		b.WriteString("    return;\n")
		b.WriteString("}")

		src := b.String()
		res := ElideBody("java", src, 700, DefaultElideOptions())
		assertLineIntegrity(t, src, 700, res)
		assertReductionAtLeast(t, "Java", src, 700, res, 0.55)
	})
}
