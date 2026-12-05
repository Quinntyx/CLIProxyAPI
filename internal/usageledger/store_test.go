package usageledger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

type testClock struct{ now time.Time }

func (c *testClock) Now() time.Time { return c.now }

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 12, 5, 11, 20, 0, 0, time.UTC)}
}

func openTestStore(t *testing.T, dir string, retention int, clock *testClock) *Store {
	t.Helper()
	store, err := Open(dir, retention, clock.Now)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func appendTagged(t *testing.T, store *Store, tag string) uint64 {
	t.Helper()
	seq, err := store.AppendRecord(coreusage.Record{UsageTag: tag, Provider: "claude", Model: "claude-opus-5-5"})
	if err != nil {
		t.Fatalf("AppendRecord: %v", err)
	}
	return seq
}

func querySeqs(t *testing.T, store *Store, after uint64, limit int, prefix string) (Page, []uint64) {
	t.Helper()
	page, err := store.Query(after, limit, prefix)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	seqs := make([]uint64, 0, len(page.Requests))
	for _, row := range page.Requests {
		seqs = append(seqs, row.Seq)
	}
	return page, seqs
}

func equalSeqs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestAppendRecordStoresContractRow(t *testing.T) {
	clock := newTestClock()
	store := openTestStore(t, t.TempDir(), 30, clock)
	started := time.Date(2026, 12, 5, 11, 20, 1, 118_000_000, time.UTC)
	seq, err := store.AppendRecord(coreusage.Record{
		RequestID:     "5d0c1a52-8f0e-4f6e-b7a0-2f1f6c1f9f10",
		UsageTag:      "t3:1:env:claudeAgent:claudeAgent:thread",
		AgentID:       "agent-1",
		Provider:      "claude",
		Model:         "claude-opus-5-5",
		ResponseModel: "claude-opus-5-5",
		ResponseID:    "msg_01ABC",
		APIKey:        "sk-secret",
		AuthID:        "auth-secret",
		RequestedAt:   started,
		Latency:       8423 * time.Millisecond,
		Detail: coreusage.Detail{
			InputTokens: 88300, OutputTokens: 950, ReasoningTokens: 400,
			CacheReadTokens: 84000, CacheCreationTokens: 3100,
		},
	})
	if err != nil || seq != 1 {
		t.Fatalf("AppendRecord = %d, %v; want 1, nil", seq, err)
	}
	page, _ := querySeqs(t, store, 0, 10, "")
	if len(page.Requests) != 1 {
		t.Fatalf("rows = %d, want 1", len(page.Requests))
	}
	row := page.Requests[0]
	if row.StartedAt != "2026-12-05T11:20:01.118Z" || row.FinishedAt != "2026-12-05T11:20:09.541Z" {
		t.Fatalf("times = %s .. %s", row.StartedAt, row.FinishedAt)
	}
	if row.ResponseID == nil || *row.ResponseID != "msg_01ABC" || row.AgentID == nil || *row.AgentID != "agent-1" || row.ParentAgentID != nil {
		t.Fatalf("attribution fields = %+v", row)
	}
	if row.StatusCode == nil || *row.StatusCode != 200 || row.ServiceTier != nil {
		t.Fatalf("status/tier = %v / %v", row.StatusCode, row.ServiceTier)
	}
	want := coreusage.EnsureTokenBreakdownForProvider(coreusage.Detail{
		InputTokens: 88300, OutputTokens: 950, ReasoningTokens: 400,
		CacheReadTokens: 84000, CacheCreationTokens: 3100,
	}, "claude", "").TokenBreakdown
	if row.Tokens != (Tokens{
		Quality: string(want.Quality), InputUncached: want.Input.UncachedTokens, CacheRead: want.Input.CacheReadTokens,
		CacheWrite: want.Input.CacheWriteTokens, Output: want.Output.TotalTokens, Reasoning: want.Output.ReasoningTokens,
		Unclassified: want.UnclassifiedTokens,
	}) || row.Tokens.CacheRead != 84000 || row.Tokens.Reasoning != 400 {
		t.Fatalf("tokens = %+v, breakdown %+v", row.Tokens, want)
	}
	raw, errRead := os.ReadFile(filepath.Join(store.dir, "requests-2026-12-05.jsonl"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	for _, secret := range []string{"sk-secret", "auth-secret"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("ledger file leaks %q", secret)
		}
	}
}

func TestFailedRecordWithoutStatusHasNullStatus(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 30, newTestClock())
	if _, err := store.AppendRecord(coreusage.Record{UsageTag: "t", Failed: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AppendRecord(coreusage.Record{UsageTag: "t", Failed: true, Fail: coreusage.Failure{StatusCode: 529, Body: "overloaded"}}); err != nil {
		t.Fatal(err)
	}
	page, _ := querySeqs(t, store, 0, 10, "")
	if page.Requests[0].StatusCode != nil || *page.Requests[1].StatusCode != 529 || !page.Requests[1].Failed {
		t.Fatalf("rows = %+v", page.Requests)
	}
}

func TestSeqContinuesAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock()
	store, err := Open(dir, 30, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	ledgerID := store.LedgerID()
	for i := 0; i < 3; i++ {
		appendTagged(t, store, "t")
	}
	if errClose := store.Close(); errClose != nil {
		t.Fatal(errClose)
	}

	reopened := openTestStore(t, dir, 30, clock)
	if reopened.LedgerID() != ledgerID {
		t.Fatalf("ledger id changed across reopen: %s -> %s", ledgerID, reopened.LedgerID())
	}
	if seq := appendTagged(t, reopened, "t"); seq != 4 {
		t.Fatalf("seq after reopen = %d, want 4", seq)
	}
}

func TestSeqContinuesAfterEveryFileIsPruned(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock()
	store, err := Open(dir, 1, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	appendTagged(t, store, "t")
	appendTagged(t, store, "t")
	if errClose := store.Close(); errClose != nil {
		t.Fatal(errClose)
	}

	clock.now = clock.now.AddDate(0, 0, 5)
	reopened := openTestStore(t, dir, 1, clock)
	page, seqs := querySeqs(t, reopened, 0, 10, "")
	if len(seqs) != 0 || page.OldestSeq != 0 {
		t.Fatalf("expired rows still served: %v oldest=%d", seqs, page.OldestSeq)
	}
	if seq := appendTagged(t, reopened, "t"); seq != 3 {
		t.Fatalf("seq after full prune = %d, want 3", seq)
	}
}

func TestRetentionPrunesWholeExpiredDays(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock()
	store := openTestStore(t, dir, 2, clock)
	appendTagged(t, store, "t") // 2026-12-05
	clock.now = clock.now.AddDate(0, 0, 1)
	appendTagged(t, store, "t") // 2026-12-06
	clock.now = clock.now.AddDate(0, 0, 1)
	appendTagged(t, store, "t") // 2026-12-07

	page, seqs := querySeqs(t, store, 0, 10, "")
	if !equalSeqs(seqs, []uint64{1, 2, 3}) || page.OldestSeq != 1 {
		t.Fatalf("within retention: seqs=%v oldest=%d", seqs, page.OldestSeq)
	}

	// On 2026-12-08 with two days of retention, 2026-12-05 is expired.
	clock.now = clock.now.AddDate(0, 0, 1)
	page, seqs = querySeqs(t, store, 0, 10, "")
	if !equalSeqs(seqs, []uint64{2, 3}) || page.OldestSeq != 2 {
		t.Fatalf("after expiry: seqs=%v oldest=%d", seqs, page.OldestSeq)
	}
	if _, err := os.Stat(filepath.Join(dir, "requests-2026-12-05.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("expired day file still on disk: %v", err)
	}

	// A reader that already consumed seq 1 sees no gap; one that stopped at 0 still restarts at the oldest row.
	if page, seqs = querySeqs(t, store, 1, 10, ""); !equalSeqs(seqs, []uint64{2, 3}) || page.NextCursor != 3 {
		t.Fatalf("after=1: seqs=%v next=%d", seqs, page.NextCursor)
	}
}

func TestQueryPagesWithCursorAndTagPrefix(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 30, newTestClock())
	tags := []string{"t3:1:a:x", "other", "t3:1:a:y", "t3:1:b:z", "other", "t3:1:a:w"}
	for _, tag := range tags {
		appendTagged(t, store, tag)
	}

	page, seqs := querySeqs(t, store, 0, 2, "")
	if !equalSeqs(seqs, []uint64{1, 2}) || page.NextCursor != 2 || !page.HasMore || page.OldestSeq != 1 {
		t.Fatalf("page 1 = seqs %v next %d more %v oldest %d", seqs, page.NextCursor, page.HasMore, page.OldestSeq)
	}

	// limit bounds the rows scanned, so a filtered page can be short but always advances.
	page, seqs = querySeqs(t, store, 0, 2, "t3:1:a:")
	if !equalSeqs(seqs, []uint64{1}) || page.NextCursor != 2 || !page.HasMore {
		t.Fatalf("filtered page 1 = seqs %v next %d more %v", seqs, page.NextCursor, page.HasMore)
	}
	page, seqs = querySeqs(t, store, page.NextCursor, 2, "t3:1:a:")
	if !equalSeqs(seqs, []uint64{3}) || page.NextCursor != 4 || !page.HasMore {
		t.Fatalf("filtered page 2 = seqs %v next %d more %v", seqs, page.NextCursor, page.HasMore)
	}
	page, seqs = querySeqs(t, store, page.NextCursor, 2, "t3:1:a:")
	if !equalSeqs(seqs, []uint64{6}) || page.NextCursor != 6 || page.HasMore {
		t.Fatalf("filtered page 3 = seqs %v next %d more %v", seqs, page.NextCursor, page.HasMore)
	}

	// A scan that stops exactly at the last row has nothing more.
	if page, _ = querySeqs(t, store, 4, 2, ""); page.HasMore || page.NextCursor != 6 {
		t.Fatalf("final page = next %d more %v", page.NextCursor, page.HasMore)
	}
	// Past the end the cursor echoes after.
	if page, seqs = querySeqs(t, store, 9, 2, ""); len(seqs) != 0 || page.NextCursor != 9 || page.HasMore {
		t.Fatalf("past end = seqs %v next %d more %v", seqs, page.NextCursor, page.HasMore)
	}
}

func TestQueryUsesCheckpointsAcrossManyRows(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 30, newTestClock())
	const total = markInterval*3 + 17
	for i := 0; i < total; i++ {
		appendTagged(t, store, "t")
	}
	for _, after := range []uint64{0, markInterval - 1, markInterval, markInterval + 1, total - 1} {
		page, seqs := querySeqs(t, store, after, 3, "")
		if len(seqs) == 0 || seqs[0] != after+1 {
			t.Fatalf("after=%d: first seq %v", after, seqs)
		}
		if wantMore := after+3 < total; page.HasMore != wantMore {
			t.Fatalf("after=%d: has_more=%v want %v", after, page.HasMore, wantMore)
		}
	}
}

func TestEmptyLedgerPage(t *testing.T) {
	store := openTestStore(t, t.TempDir(), 30, newTestClock())
	page, err := store.Query(7, 500, "")
	if err != nil {
		t.Fatal(err)
	}
	if page.OldestSeq != 0 || page.NextCursor != 7 || page.HasMore || page.Requests == nil || len(page.Requests) != 0 {
		t.Fatalf("empty page = %+v", page)
	}
	if page.ServerTime != "2026-12-05T11:20:00.000Z" || page.LedgerID == "" {
		t.Fatalf("page header = %+v", page)
	}
}

func TestTornTailIsSkippedAndNotReused(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock()
	store, err := Open(dir, 30, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	appendTagged(t, store, "t")
	if errClose := store.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	path := filepath.Join(dir, "requests-2026-12-05.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(`{"seq":2,"tag":"t","star`); err != nil {
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openTestStore(t, dir, 30, clock)
	if seq := appendTagged(t, reopened, "t"); seq != 2 {
		t.Fatalf("seq after torn tail = %d, want 2", seq)
	}
	_, seqs := querySeqs(t, reopened, 0, 10, "")
	if !equalSeqs(seqs, []uint64{1, 2}) {
		t.Fatalf("seqs = %v, want [1 2]", seqs)
	}
}

func TestSecondWriterIsRefused(t *testing.T) {
	dir := t.TempDir()
	clock := newTestClock()
	openTestStore(t, dir, 30, clock)
	if second, err := Open(dir, 30, clock.Now); err == nil {
		_ = second.Close()
		t.Fatal("second Open of a locked ledger succeeded")
	}
}

func TestCorruptMetadataIsNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, metaFileName)
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if store, err := Open(dir, 30, nil); err == nil {
		_ = store.Close()
		t.Fatal("Open accepted corrupt metadata")
	}
	if raw, _ := os.ReadFile(path); string(raw) != "not json" {
		t.Fatalf("metadata rewritten: %q", raw)
	}
}
