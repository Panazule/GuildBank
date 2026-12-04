package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/platform/opendkp"
)

type rosterAttempt struct {
	at     time.Time
	code   string
	source string
}

type fakeRosterStore struct {
	mu         sync.Mutex
	names      []string
	characters []domain.RosterCharacter
	state      domain.RosterSyncState
	listErr    error
	statusErr  error
	replaceErr error
	markErr    error
	replaced   [][]domain.RosterEntry
	attempts   []rosterAttempt
}

func (f *fakeRosterStore) ListRosterCharacters(context.Context) ([]domain.RosterCharacter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]domain.RosterCharacter, len(f.characters))
	copy(out, f.characters)
	return out, nil
}

func (f *fakeRosterStore) ListRosterNames(_ context.Context, limit int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	if limit <= 0 || limit > len(f.names) {
		limit = len(f.names)
	}
	out := make([]string, limit)
	copy(out, f.names[:limit])
	return out, nil
}

func (f *fakeRosterStore) ReplaceRoster(_ context.Context, entries []domain.RosterEntry,
	sync domain.RosterSyncState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.replaceErr != nil {
		return f.replaceErr
	}
	copied := make([]domain.RosterEntry, len(entries))
	copy(copied, entries)
	f.replaced = append(f.replaced, copied)
	f.state.CharacterCount = len(entries)
	f.state.SkippedCount = sync.SkippedCount
	f.state.SourceURL = sync.SourceURL
	f.state.ETag = sync.ETag
	f.state.LastAttemptAt = sync.LastAttemptAt
	f.state.LastSuccessAt = sync.LastSuccessAt
	f.state.LastErrorCode = ""
	f.state.LastErrorAt = nil
	return nil
}

func (f *fakeRosterStore) RosterSyncStatus(context.Context) (domain.RosterSyncState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return domain.RosterSyncState{}, f.statusErr
	}
	return f.state, nil
}

func (f *fakeRosterStore) MarkRosterAttempt(_ context.Context, at time.Time, code, source string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markErr != nil {
		return f.markErr
	}
	f.attempts = append(f.attempts, rosterAttempt{at: at, code: code, source: source})
	if code == "" {
		f.state.LastSuccessAt = &at
		f.state.LastErrorCode = ""
		f.state.LastErrorAt = nil
	} else {
		f.state.LastErrorCode = code
		f.state.LastErrorAt = &at
	}
	return nil
}

func (f *fakeRosterStore) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.attempts)
}

func (f *fakeRosterStore) replaceCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.replaced)
}

type fakeRosterFetcher struct {
	mu      sync.Mutex
	calls   int
	result  opendkp.Result
	err     error
	started chan struct{}
	release chan struct{}
}

func (f *fakeRosterFetcher) FetchRoster(context.Context, string, string) (opendkp.Result, error) {
	f.mu.Lock()
	f.calls++
	started, release := f.started, f.release
	result, err := f.result, f.err
	f.mu.Unlock()
	if started != nil {
		select {
		case started <- struct{}{}:
		default:
		}
	}
	if release != nil {
		<-release
	}
	return result, err
}

func (f *fakeRosterFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeRosterFetcher) set(result opendkp.Result, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.result, f.err = result, err
}

// syncLogBuffer is a bytes.Buffer safe for concurrent use. A lazy roster
// refresh writes its "shrank" warning from a background goroutine launched by
// MaybeRefresh, while the test reads the captured output, so the writer and
// reader must be serialised.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func rosterSettingsService(enabled bool, source string, hours int) *SettingsService {
	enabledValue := "false"
	if enabled {
		enabledValue = "true"
	}
	return NewSettingsService(&fakeSettingsStore{rows: []domain.Setting{
		{Key: "OpenDkpEnabled", Value: enabledValue, Type: domain.SettingBoolean},
		{Key: "OpenDkpRosterUrl", Value: source, Type: domain.SettingURL},
		{Key: "OpenDkpRosterRefreshHours", Value: itoaSettings(hours), Type: domain.SettingInteger},
	}})
}

func itoaSettings(n int) string {
	if n == 0 {
		return "24"
	}
	return strconv.Itoa(n)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newTestRoster(store *fakeRosterStore, fetcher *fakeRosterFetcher,
	settings *SettingsService, log *slog.Logger) *RosterService {
	return NewRosterService(context.Background(), settings, store, fetcher, log)
}

func TestRefreshRespectsTTL(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	last := now.Add(-30 * time.Minute)
	store := &fakeRosterStore{state: domain.RosterSyncState{LastSuccessAt: &last}}
	fetcher := &fakeRosterFetcher{result: opendkp.Result{Entries: []domain.RosterEntry{{Name: "Aragorn"}}}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 1), nil)
	roster.now = func() time.Time { return now }

	roster.MaybeRefresh(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := fetcher.callCount(); got != 0 {
		t.Fatalf("fetch calls = %d inside the TTL, want 0", got)
	}
	if got := store.replaceCount(); got != 0 {
		t.Fatalf("replace calls = %d inside the TTL, want 0", got)
	}
}

func TestRefreshBacksOffAfterFailures(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeRosterStore{}
	fetcher := &fakeRosterFetcher{err: &opendkp.ClientError{Code: domain.RosterErrorUnreachable}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)
	roster.now = func() time.Time { return now }

	for attempt := 1; attempt <= 3; attempt++ {
		roster.MaybeRefresh(context.Background())
		want := attempt
		waitFor(t, "the failed attempt to be recorded", func() bool {
			return store.attemptCount() == want
		})
		switch attempt {
		case 1:
			now = now.Add(5 * time.Minute)
		case 2:
			now = now.Add(15 * time.Minute)
		}
	}
	if got := fetcher.callCount(); got != 3 {
		t.Fatalf("fetch calls = %d, want 3", got)
	}

	// The third failure sets the 60-minute cap: nothing runs inside it.
	roster.MaybeRefresh(context.Background())
	time.Sleep(50 * time.Millisecond)
	if got := fetcher.callCount(); got != 3 {
		t.Fatalf("fetch calls inside the 60-minute backoff = %d, want 3", got)
	}
	now = now.Add(60 * time.Minute)
	roster.MaybeRefresh(context.Background())
	waitFor(t, "the attempt after the backoff", func() bool {
		return store.attemptCount() == 4
	})
	if got := fetcher.callCount(); got != 4 {
		t.Fatalf("fetch calls after the backoff = %d, want 4", got)
	}
}

func TestRefreshSingleFlight(t *testing.T) {
	store := &fakeRosterStore{}
	fetcher := &fakeRosterFetcher{
		result:  opendkp.Result{Entries: []domain.RosterEntry{{Name: "Aragorn"}}},
		started: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)

	roster.MaybeRefresh(context.Background())
	select {
	case <-fetcher.started:
	case <-time.After(3 * time.Second):
		t.Fatal("the first refresh did not start")
	}
	roster.MaybeRefresh(context.Background())
	roster.MaybeRefresh(context.Background())
	close(fetcher.release)
	waitFor(t, "the first refresh to finish", func() bool {
		return store.replaceCount() == 1
	})
	if got := fetcher.callCount(); got != 1 {
		t.Fatalf("fetch calls = %d under single flight, want 1", got)
	}
}

func TestRefreshDisabledWritesNothing(t *testing.T) {
	cases := []struct {
		name    string
		enabled bool
		source  string
	}{
		{"disabled", false, "https://opendkp.example/roster"},
		{"blank url", true, ""},
		{"plain http", true, "http://opendkp.example/roster"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeRosterStore{}
			fetcher := &fakeRosterFetcher{result: opendkp.Result{Entries: []domain.RosterEntry{{Name: "Aragorn"}}}}
			roster := newTestRoster(store, fetcher, rosterSettingsService(tc.enabled, tc.source, 24), nil)

			roster.MaybeRefresh(context.Background())
			time.Sleep(50 * time.Millisecond)
			if got := fetcher.callCount(); got != 0 {
				t.Fatalf("fetch calls = %d, want 0", got)
			}
			if got := store.attemptCount(); got != 0 {
				t.Fatalf("attempt writes = %d, want 0", got)
			}
			if got := store.replaceCount(); got != 0 {
				t.Fatalf("replace calls = %d, want 0", got)
			}
		})
	}
}

func manyRosterEntries(n int) []domain.RosterEntry {
	entries := make([]domain.RosterEntry, 0, n)
	for i := 0; i < n; i++ {
		name := []byte{
			byte('A' + (i/676)%26),
			byte('A' + (i/26)%26),
			byte('A' + i%26),
		}
		entries = append(entries, domain.RosterEntry{Name: string(name)})
	}
	return entries
}

func manyRosterNames(n int) []string {
	entries := manyRosterEntries(n)
	names := make([]string, 0, n)
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return names
}

func TestRefresh304KeepsCounts(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeRosterStore{state: domain.RosterSyncState{CharacterCount: 7, ETag: `"e"`}}
	fetcher := &fakeRosterFetcher{result: opendkp.Result{NotModified: true, ETag: `"e"`, SourceURL: "https://opendkp.example/roster"}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)
	roster.now = func() time.Time { return now }

	roster.MaybeRefresh(context.Background())
	waitFor(t, "the 304 attempt", func() bool { return store.attemptCount() == 1 })
	if got := store.replaceCount(); got != 0 {
		t.Fatalf("a 304 replaced the snapshot (%d calls)", got)
	}
	store.mu.Lock()
	attempt := store.attempts[0]
	count, success := store.state.CharacterCount, store.state.LastSuccessAt
	store.mu.Unlock()
	if attempt.code != "" {
		t.Fatalf("304 recorded the error code %q", attempt.code)
	}
	if count != 7 {
		t.Fatalf("CharacterCount = %d after a 304, want 7", count)
	}
	if success == nil || !success.Equal(now) {
		t.Fatalf("LastSuccessAt = %v, want %v", success, now)
	}
}

func TestRefreshRecordsCodedError(t *testing.T) {
	store := &fakeRosterStore{state: domain.RosterSyncState{CharacterCount: 4, ETag: `"e"`}}
	fetcher := &fakeRosterFetcher{err: &opendkp.ClientError{Code: domain.RosterErrorNotFound, Status: 404}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)

	roster.MaybeRefresh(context.Background())
	waitFor(t, "the failed attempt", func() bool { return store.attemptCount() == 1 })
	store.mu.Lock()
	code := store.attempts[0].code
	count, etag := store.state.CharacterCount, store.state.ETag
	store.mu.Unlock()
	if code != domain.RosterErrorNotFound {
		t.Fatalf("recorded code = %q", code)
	}
	if got := store.replaceCount(); got != 0 {
		t.Fatalf("a failed refresh replaced the snapshot (%d calls)", got)
	}
	if count != 4 || etag != `"e"` {
		t.Fatalf("failure changed the cache metadata: count=%d etag=%q", count, etag)
	}
}

func TestShrinkWarns(t *testing.T) {
	var buffer syncLogBuffer
	logger := slog.New(slog.NewTextHandler(&buffer, nil))
	store := &fakeRosterStore{state: domain.RosterSyncState{CharacterCount: 100}}
	fetcher := &fakeRosterFetcher{result: opendkp.Result{Entries: manyRosterEntries(40), SourceURL: "https://opendkp.example/roster"}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), logger)

	roster.MaybeRefresh(context.Background())
	// MaybeRefresh runs the refresh in a background goroutine that logs the
	// shrink warning after the swap. Wait for that warning to be captured (not
	// merely for the store write) so the assertions read a complete record
	// instead of racing the writer.
	waitFor(t, "the shrink warning", func() bool {
		return strings.Contains(buffer.String(), "opendkp roster shrank")
	})
	if got := store.replaceCount(); got != 1 {
		t.Fatalf("replace calls = %d, want 1", got)
	}
	logged := buffer.String()
	if !strings.Contains(logged, "opendkp roster shrank") {
		t.Fatalf("shrink warning missing from log: %s", logged)
	}
	if !strings.Contains(logged, "previous=100") || !strings.Contains(logged, "current=40") {
		t.Fatalf("shrink warning lacks both counts: %s", logged)
	}
}

func TestSuggestionsCapsAtCap(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeRosterStore{
		names: manyRosterNames(RosterDatalistCap + 1),
		state: domain.RosterSyncState{CharacterCount: RosterDatalistCap + 1, LastSuccessAt: &now},
	}
	fetcher := &fakeRosterFetcher{}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)
	roster.now = func() time.Time { return now }

	names, err := roster.Suggestions(context.Background(), RosterDatalistCap)
	if err != nil || names != nil {
		t.Fatalf("Suggestions = %v, %v; want nil, nil above the cap", names, err)
	}
	status, err := roster.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !status.DatalistCapped {
		t.Fatalf("Status.DatalistCapped = false at %d names", status.CharacterCount)
	}
	if got := fetcher.callCount(); got != 0 {
		t.Fatalf("a fresh cache fetched (%d calls)", got)
	}
}

func TestSuggestionsNilSafe(t *testing.T) {
	roster := NewRosterService(nil, nil, nil, nil, nil)
	names, err := roster.Suggestions(context.Background(), RosterDatalistCap)
	if names != nil || err != nil {
		t.Fatalf("Suggestions = %v, %v; want nil, nil", names, err)
	}
	status, err := roster.Status(context.Background())
	if err != nil || status.Enabled {
		t.Fatalf("Status = %+v, %v; want a disabled zero view", status, err)
	}
	roster.MaybeRefresh(context.Background())
	if err := roster.Refresh(context.Background(), "admin"); err == nil {
		t.Fatal("Refresh on a nil-dependency service returned nil")
	}
	if roster.Enabled(context.Background()) {
		t.Fatal("Enabled on a nil-dependency service returned true")
	}
}

func TestManualRefreshThrottled(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeRosterStore{state: domain.RosterSyncState{LastSuccessAt: &now}}
	fetcher := &fakeRosterFetcher{result: opendkp.Result{Entries: []domain.RosterEntry{{Name: "Aragorn"}}}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)
	roster.now = func() time.Time { return now }

	if err := roster.Refresh(context.Background(), "admin"); err != nil {
		t.Fatalf("first Refresh: %v", err)
	}
	if err := roster.Refresh(context.Background(), "admin"); !errors.Is(err, ErrRefreshThrottled) {
		t.Fatalf("second Refresh err = %v, want ErrRefreshThrottled", err)
	}
	if got := fetcher.callCount(); got != 1 {
		t.Fatalf("fetch calls = %d, want 1", got)
	}
}

func TestManualRefreshClearsBackoff(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	store := &fakeRosterStore{}
	fetcher := &fakeRosterFetcher{err: &opendkp.ClientError{Code: domain.RosterErrorUnreachable}}
	roster := newTestRoster(store, fetcher, rosterSettingsService(true, "https://opendkp.example/roster", 24), nil)
	roster.now = func() time.Time { return now }

	roster.MaybeRefresh(context.Background())
	waitFor(t, "the first failure", func() bool { return store.attemptCount() == 1 })

	fetcher.set(opendkp.Result{Entries: []domain.RosterEntry{{Name: "Aragorn"}}}, nil)
	if err := roster.Refresh(context.Background(), "admin"); err != nil {
		t.Fatalf("manual Refresh: %v", err)
	}
	if got := fetcher.callCount(); got != 2 {
		t.Fatalf("fetch calls after the manual refresh = %d, want 2", got)
	}

	// Remove the fresh timestamp so only the backoff could block the next
	// automatic decision; PD-6 must have cleared it.
	store.mu.Lock()
	store.state.LastSuccessAt = nil
	store.mu.Unlock()
	now = now.Add(time.Minute)
	roster.MaybeRefresh(context.Background())
	waitFor(t, "the automatic refresh after the manual success", func() bool {
		return store.replaceCount() == 2
	})
	if got := fetcher.callCount(); got != 3 {
		t.Fatalf("fetch calls = %d, want 3", got)
	}
}
