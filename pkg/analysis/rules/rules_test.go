package rules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func analyzeTempSnippet(t *testing.T, files map[string]string) []Finding {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/ruletest\n\ngo 1.25\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	a := &Analyzer{}
	findings, err := a.AnalyzePackageDir(dir)
	if err != nil {
		t.Fatalf("AnalyzePackageDir: %v", err)
	}
	return findings
}

func assertZeroRuleFindings(t *testing.T, findings []Finding, ruleID string) {
	t.Helper()
	for _, f := range findings {
		if f.RuleID == ruleID {
			t.Fatalf("expected 0 findings for %s on clean code, got: %+v", ruleID, f)
		}
	}
}

func assertHasRuleFinding(t *testing.T, findings []Finding, ruleID string, symSubstr string) Finding {
	t.Helper()
	for _, f := range findings {
		if f.RuleID == ruleID && strings.Contains(f.SymbolQName, symSubstr) {
			return f
		}
	}
	t.Fatalf("expected finding %s matching %q; got %+v", ruleID, symSubstr, findings)
	return Finding{}
}

func TestRule01_LockOrderInversion(t *testing.T) {
	clean := `package p
import "sync"
type Vault struct {
	mu1 sync.Mutex
	mu2 sync.Mutex
	val int
}
func (v *Vault) OpA() {
	v.mu1.Lock()
	defer v.mu1.Unlock()
	v.mu2.Lock()
	defer v.mu2.Unlock()
	v.val++
}
func (v *Vault) OpB() {
	v.mu1.Lock()
	defer v.mu1.Unlock()
	v.mu2.Lock()
	defer v.mu2.Unlock()
	v.val += 2
}
func (v *Vault) SequentialRelease() {
	v.mu2.Lock()
	v.mu2.Unlock()
	v.mu1.Lock()
	v.mu1.Unlock()
}
`
	fs := analyzeTempSnippet(t, map[string]string{"vault.go": clean})
	assertZeroRuleFindings(t, fs, "LOCK_ORDER_INVERSION")

	buggy := `package p
import "sync"
type Account struct {
	first  sync.Mutex
	second sync.Mutex
	total  int
}
func (a *Account) StepOne() {
	a.first.Lock()
	defer a.first.Unlock()
	a.stepInner()
}
func (a *Account) stepInner() {
	a.second.Lock()
	defer a.second.Unlock()
	a.total++
}
func (a *Account) StepTwo() {
	a.second.Lock()
	defer a.second.Unlock()
	a.first.Lock()
	defer a.first.Unlock()
	a.total--
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"acct.go": buggy})
	f := assertHasRuleFinding(t, fs2, "LOCK_ORDER_INVERSION", "Account")
	if len(f.Witness) < 2 {
		t.Fatalf("expected >= 2 witness steps, got %+v", f.Witness)
	}
}

func TestRule02_UnprotectedSharedWrite(t *testing.T) {
	clean := `package p
import "sync"
type Counter struct {
	mu    sync.Mutex
	count int
}
func NewCounter() *Counter {
	c := &Counter{}
	c.count = 1
	return c
}
func (c *Counter) Inc() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.incLocked()
}
func (c *Counter) incLocked() {
	c.count++
}
`
	fs := analyzeTempSnippet(t, map[string]string{"counter.go": clean})
	assertZeroRuleFindings(t, fs, "UNPROTECTED_SHARED_WRITE")

	buggy := `package p
import "sync"
type Store struct {
	mu    sync.Mutex
	items int
}
func (s *Store) Add() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items++
}
func (s *Store) ClearUnsafe() {
	s.items = 0
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"store.go": buggy})
	assertHasRuleFinding(t, fs2, "UNPROTECTED_SHARED_WRITE", "(*Store).ClearUnsafe")
}

func TestRule03_GoroutineBlockingSendNoCancel(t *testing.T) {
	clean := `package p
import "context"
func SendWithCancel(ctx context.Context, ch chan int, v int) {
	go func() {
		select {
		case ch <- v:
		case <-ctx.Done():
		}
	}()
}
func SendBufferedOnce(v int) int {
	resCh := make(chan int, 1)
	go func() {
		resCh <- v
	}()
	return <-resCh
}
`
	fs := analyzeTempSnippet(t, map[string]string{"send.go": clean})
	assertZeroRuleFindings(t, fs, "GOROUTINE_BLOCKING_SEND_NO_CANCEL")

	buggy := `package p
func SendForever(ch chan string, msg string) {
	go func() {
		ch <- msg
	}()
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"send_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "GOROUTINE_BLOCKING_SEND_NO_CANCEL", "SendForever")
}

func TestRule04_DeferUnlockInLoop(t *testing.T) {
	clean := `package p
import "sync"
func ProcessClosureInLoop(mu *sync.Mutex, xs []int) int {
	sum := 0
	for _, x := range xs {
		func() {
			mu.Lock()
			defer mu.Unlock()
			sum += x
		}()
	}
	return sum
}
`
	fs := analyzeTempSnippet(t, map[string]string{"loop_clean.go": clean})
	assertZeroRuleFindings(t, fs, "DEFER_UNLOCK_IN_LOOP")

	buggy := `package p
import "sync"
func ProcessBadLoop(mu *sync.Mutex, xs []int) int {
	sum := 0
	for _, x := range xs {
		mu.Lock()
		defer mu.Unlock()
		sum += x
	}
	return sum
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"loop_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "DEFER_UNLOCK_IN_LOOP", "ProcessBadLoop")
}

func TestRule05_ShadowedErr(t *testing.T) {
	clean := `package p
import "errors"
func helper(n int) (int, error) {
	if n < 0 {
		return 0, errors.New("neg")
	}
	return n, nil
}
func CleanFlow(flag bool) (err error) {
	if flag {
		v, err := helper(1)
		if err != nil {
			return err
		}
		_ = v
	}
	return nil
}
func CleanReassign(flag bool) (err error) {
	if flag {
		_, err := helper(1)
		if err == nil {
			return nil
		}
	}
	err = errors.New("fallback")
	return err
}
`
	fs := analyzeTempSnippet(t, map[string]string{"shadow_clean.go": clean})
	assertZeroRuleFindings(t, fs, "SHADOWED_ERR")

	buggy := `package p
import "errors"
func failFn() (int, error) { return 0, errors.New("boom") }
func BuggyShadow(flag bool) (err error) {
	if flag {
		v, err := failFn()
		if err == nil && v > 0 {
			return nil
		}
	}
	return err
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"shadow_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "SHADOWED_ERR", "BuggyShadow")
}

func TestRule06_ResourceLeakEarlyReturn(t *testing.T) {
	clean := `package p
import (
	"errors"
	"io"
	"os"
)
func ReadClean(path string, needMagic bool) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if needMagic {
		buf := make([]byte, 2)
		if _, err := io.ReadFull(f, buf); err != nil {
			return nil, errors.New("bad")
		}
	}
	return io.ReadAll(f)
}
func OpenAndReturn(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return f, nil
}
`
	fs := analyzeTempSnippet(t, map[string]string{"res_clean.go": clean})
	assertZeroRuleFindings(t, fs, "RESOURCE_LEAK_EARLY_RETURN")

	buggy := `package p
import (
	"errors"
	"io"
	"os"
)
func ReadLeaky(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, err
	}
	if string(buf) != "OKAY" {
		return nil, errors.New("bad magic")
	}
	defer f.Close()
	return io.ReadAll(f)
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"res_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "RESOURCE_LEAK_EARLY_RETURN", "ReadLeaky")
}

func TestRule07_DiscardedErrorReturn(t *testing.T) {
	clean := `package p
import (
	"bytes"
	"errors"
	"fmt"
)
func checkItem(x int) error {
	if x < 0 {
		return errors.New("bad")
	}
	return nil
}
func CleanCalls(x int) error {
	var buf bytes.Buffer
	buf.WriteString("ok")
	fmt.Println("debug", x)
	if err := checkItem(x); err != nil {
		return err
	}
	return nil
}
`
	fs := analyzeTempSnippet(t, map[string]string{"err_clean.go": clean})
	assertZeroRuleFindings(t, fs, "DISCARDED_ERROR_RETURN")

	buggy := `package p
import "errors"
func verifyItem(x int) error {
	if x < 0 {
		return errors.New("bad")
	}
	return nil
}
func BadCall(x int) {
	verifyItem(x)
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"err_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "DISCARDED_ERROR_RETURN", "BadCall")
}

func TestRule08_UnguardedStateMutation(t *testing.T) {
	clean := `package p
import "errors"
type Item struct { Label string }
type Registry struct {
	items map[string]*Item
	vals  []string
}
func (r *Registry) validateList(xs []string) bool { return len(xs) > 0 }
func (r *Registry) SetA(xs []string) error {
	if !r.validateList(xs) {
		return errors.New("empty")
	}
	r.vals = xs
	return nil
}
func (r *Registry) SetB(xs []string) error {
	if !r.validateList(xs) {
		return errors.New("empty")
	}
	r.vals = xs
	return nil
}
func (r *Registry) GetCopy(k string) *Item {
	it := r.items[k]
	if it == nil {
		return nil
	}
	return &Item{Label: it.Label}
}
func ReadOnlyUser(r *Registry, k string) string {
	it := r.GetCopy(k)
	if it == nil {
		return ""
	}
	it.Label = "safe-copy"
	return it.Label
}
`
	fs := analyzeTempSnippet(t, map[string]string{"state_clean.go": clean})
	assertZeroRuleFindings(t, fs, "UNGUARDED_STATE_MUTATION")

	buggy := `package p
import "errors"
type Record struct { Note string }
type Manager struct {
	records map[string]*Record
	members []string
}
func (m *Manager) verifyMembers(xs []string) bool { return len(xs) > 0 }
func (m *Manager) Commit(xs []string) error {
	if !m.verifyMembers(xs) {
		return errors.New("bad")
	}
	m.members = xs
	return nil
}
func (m *Manager) ForceWrite(xs []string) {
	m.members = xs
}
func (m *Manager) Borrow(k string) *Record {
	return m.records[k]
}
func MutateCaller(m *Manager, k string) {
	rec := m.Borrow(k)
	if rec != nil {
		rec.Note = "mutated"
	}
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"state_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "UNGUARDED_STATE_MUTATION", "(*Manager).ForceWrite")
	assertHasRuleFinding(t, fs2, "UNGUARDED_STATE_MUTATION", "MutateCaller")
}

func TestRule09_TaintSQLInjection(t *testing.T) {
	clean := `package p
import (
	"database/sql"
	"net/http"
	"strconv"
)
func HandleSafe(db *sql.DB, r *http.Request) (*sql.Rows, error) {
	name := r.URL.Query().Get("name")
	idStr := r.FormValue("id")
	id, err := strconv.Atoi(idStr)
	if err != nil {
		return nil, err
	}
	_ = id
	return db.Query("SELECT id FROM users WHERE name = $1", name)
}
`
	fs := analyzeTempSnippet(t, map[string]string{"sqli_clean.go": clean})
	assertZeroRuleFindings(t, fs, "TAINT_SQL_INJECTION")

	buggy := `package p
import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
)
func cleanInput(s string) string { return strings.TrimSpace(s) }
func HandleUnsafe(db *sql.DB, r *http.Request) (*sql.Rows, error) {
	u := cleanInput(r.FormValue("user"))
	q := fmt.Sprintf("SELECT * FROM users WHERE name = '%s'", u)
	return db.Query(q)
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"sqli_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "TAINT_SQL_INJECTION", "HandleUnsafe")
}

func TestRule10_SecretExposureLog(t *testing.T) {
	clean := `package p
import (
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
)
func SafeAuth(password string, tokenCount int) {
	sum := sha256.Sum256([]byte(password))
	passwordHash := hex.EncodeToString(sum[:])
	slog.Info("auth check", "hash", passwordHash, "len", len(password), "tokens", tokenCount)
}
`
	fs := analyzeTempSnippet(t, map[string]string{"sec_clean.go": clean})
	assertZeroRuleFindings(t, fs, "SECRET_EXPOSURE_LOG")

	buggy := `package p
import "log/slog"
func LeakAuth(apiKey string) {
	slog.Warn("auth retry", "key", apiKey)
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"sec_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "SECRET_EXPOSURE_LOG", "LeakAuth")
}

func TestRule11_IntegerOverflowUncheckedCast(t *testing.T) {
	clean := `package p
import (
	"errors"
	"math"
	"math/bits"
)
func SafeMulCast(a, b uint64) (int64, error) {
	hi, prod := bits.Mul64(a, b)
	if hi != 0 || prod > math.MaxInt64 {
		return 0, errors.New("overflow")
	}
	return int64(prod), nil
}
func SafeMask(x uint64) uint8 {
	return uint8(x & 0xff)
}
`
	fs := analyzeTempSnippet(t, map[string]string{"ovf_clean.go": clean})
	assertZeroRuleFindings(t, fs, "INTEGER_OVERFLOW_UNCHECKED_CAST")

	buggy := `package p
func UnsafeCast(limit, price uint64) int64 {
	total := limit * price
	return int64(total)
}
`
	fs2 := analyzeTempSnippet(t, map[string]string{"ovf_bad.go": buggy})
	assertHasRuleFinding(t, fs2, "INTEGER_OVERFLOW_UNCHECKED_CAST", "UnsafeCast")
}

func TestGoldenFixtures_PrecisionRecallF1(t *testing.T) {
	fixtureRoot := filepath.Join("..", "..", "..", "eval", "golden", "fixtures", "go")
	if _, err := os.Stat(fixtureRoot); err != nil {
		t.Fatalf("golden fixture root missing (%s): %v", fixtureRoot, err)
	}

	a := &Analyzer{}
	allFindings, err := a.AnalyzePackageDir(fixtureRoot)
	if err != nil {
		t.Fatalf("AnalyzePackageDir(%s): %v", fixtureRoot, err)
	}

	// Filter findings to the 3 target packages (concur, logic, secrat).
	var findings []Finding
	for _, f := range allFindings {
		if strings.Contains(f.SymbolQName, "/pkg/concur:") ||
			strings.Contains(f.SymbolQName, "/pkg/logic:") ||
			strings.Contains(f.SymbolQName, "/pkg/secrat:") {
			findings = append(findings, f)
		}
	}

	for _, f := range findings {
		t.Logf("FINDING %s | %s | %s:%d | %s", f.RuleID, f.SymbolQName, filepath.Base(f.FilePath), f.FileLine, f.Evidence)
	}

	type expectation struct {
		gtID     string
		ruleID   string
		fileBase string
		minLine  int
		maxLine  int
		symSub   string
	}

	// Ground truth for GT-GO-11..14 and GT-GO-16..23 (12 expected rule detections).
	expected := []expectation{
		{gtID: "GT-GO-11", ruleID: "LOCK_ORDER_INVERSION", fileBase: "ledger.go", minLine: 28, maxLine: 47, symSub: "(*Ledger)."},
		{gtID: "GT-GO-12", ruleID: "UNPROTECTED_SHARED_WRITE", fileBase: "ledger.go", minLine: 50, maxLine: 52, symSub: "(*Ledger).UnsafeReset"},
		{gtID: "GT-GO-13", ruleID: "GOROUTINE_BLOCKING_SEND_NO_CANCEL", fileBase: "ledger.go", minLine: 56, maxLine: 60, symSub: "(*Ledger).EmitAsync"},
		{gtID: "GT-GO-14", ruleID: "DEFER_UNLOCK_IN_LOOP", fileBase: "ledger.go", minLine: 64, maxLine: 69, symSub: "(*Ledger).BatchUpdate"},
		{gtID: "GT-GO-16", ruleID: "SHADOWED_ERR", fileBase: "block.go", minLine: 10, maxLine: 15, symSub: "ProcessBlock"},
		{gtID: "GT-GO-17", ruleID: "UNGUARDED_STATE_MUTATION", fileBase: "cache.go", minLine: 31, maxLine: 37, symSub: "FormatHeaderRPC"},
		{gtID: "GT-GO-18", ruleID: "UNGUARDED_STATE_MUTATION", fileBase: "epoch.go", minLine: 42, maxLine: 45, symSub: "(*EpochManager).ApplyOverride"},
		{gtID: "GT-GO-19", ruleID: "RESOURCE_LEAK_EARLY_RETURN", fileBase: "snapshot.go", minLine: 12, maxLine: 25, symSub: "ParseSnapshot"},
		{gtID: "GT-GO-20", ruleID: "DISCARDED_ERROR_RETURN", fileBase: "pool.go", minLine: 31, maxLine: 36, symSub: "(*Pool).Reorg"},
		{gtID: "GT-GO-21", ruleID: "TAINT_SQL_INJECTION", fileBase: "audit.go", minLine: 15, maxLine: 20, symSub: "HandleAuditSearch"},
		{gtID: "GT-GO-22", ruleID: "SECRET_EXPOSURE_LOG", fileBase: "keystore.go", minLine: 20, maxLine: 25, symSub: "(*KeyStore).Unlock"},
		{gtID: "GT-GO-23", ruleID: "INTEGER_OVERFLOW_UNCHECKED_CAST", fileBase: "gas.go", minLine: 6, maxLine: 9, symSub: "CalcEffectiveGasCost"},
	}

	matchedFinding := make([]bool, len(findings))
	tp := 0
	for _, exp := range expected {
		hit := false
		for i, f := range findings {
			if f.RuleID == exp.ruleID &&
				filepath.Base(f.FilePath) == exp.fileBase &&
				f.FileLine >= exp.minLine && f.FileLine <= exp.maxLine &&
				strings.Contains(f.SymbolQName, exp.symSub) {
				hit = true
				matchedFinding[i] = true
			}
		}
		if hit {
			tp++
		} else {
			t.Errorf("MISSED %s (%s in %s:%d-%d on %s)", exp.gtID, exp.ruleID, exp.fileBase, exp.minLine, exp.maxLine, exp.symSub)
		}
	}

	fp := 0
	for i, f := range findings {
		if !matchedFinding[i] {
			fp++
			t.Errorf("FALSE POSITIVE: %s | %s | %s:%d | %s", f.RuleID, f.SymbolQName, filepath.Base(f.FilePath), f.FileLine, f.Evidence)
		}
	}

	fn := len(expected) - tp
	precision := 0.0
	if tp+fp > 0 {
		precision = float64(tp) / float64(tp+fp)
	}
	recall := float64(tp) / float64(len(expected))
	f1 := 0.0
	if precision+recall > 0 {
		f1 = 2 * precision * recall / (precision + recall)
	}

	t.Logf("Golden Fixtures Score: TP=%d FP=%d FN=%d Precision=%.3f Recall=%.3f F1=%.3f", tp, fp, fn, precision, recall, f1)
	if f1 < 0.90 {
		t.Fatalf("F1 = %.3f < 0.90", f1)
	}
}
