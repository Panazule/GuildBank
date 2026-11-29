package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/platform/opendkp"
	"github.com/Panazule/guildbank/internal/service"
)

// apiRosterStore is the service.RosterStore seam for API tests.
type apiRosterStore struct {
	mu         sync.Mutex
	names      []string
	characters []domain.RosterCharacter
	state      domain.RosterSyncState
	listErr    error
	markErr    error
	attempts   int
	replaced   int
}

func (f *apiRosterStore) ListRosterCharacters(context.Context) ([]domain.RosterCharacter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := make([]domain.RosterCharacter, len(f.characters))
	copy(out, f.characters)
	return out, nil
}

func (f *apiRosterStore) ListRosterNames(_ context.Context, limit int) ([]string, error) {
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

func (f *apiRosterStore) ReplaceRoster(_ context.Context, entries []domain.RosterEntry,
	sync domain.RosterSyncState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replaced++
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

func (f *apiRosterStore) RosterSyncStatus(context.Context) (domain.RosterSyncState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *apiRosterStore) MarkRosterAttempt(_ context.Context, at time.Time, code, source string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markErr != nil {
		return f.markErr
	}
	f.attempts++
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

// apiRosterFetcher is the service.RosterFetcher seam for API tests.
type apiRosterFetcher struct {
	mu     sync.Mutex
	calls  int
	result opendkp.Result
	err    error
}

func (f *apiRosterFetcher) FetchRoster(context.Context, string, string) (opendkp.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.result, f.err
}

func (f *apiRosterFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// enableOpenDkp turns the feature on through the ordinary settings service, which
// also proves the three keys are writable.
func enableOpenDkp(t *testing.T, store service.SettingsStore) *service.SettingsService {
	t.Helper()
	settings := service.NewSettingsService(store)
	if _, err := settings.Update(context.Background(), map[string]string{
		"OpenDkpEnabled":            "true",
		"OpenDkpRosterUrl":          "https://opendkp.example/roster",
		"OpenDkpRosterRefreshHours": "24",
	}, "admin"); err != nil {
		t.Fatalf("enable OpenDKP: %v", err)
	}
	return settings
}

func definitionIndex(key string) int {
	for i, def := range service.SettingDefinitions {
		if def.Key == key {
			return i
		}
	}
	return -1
}

func TestOpenDkpSettingDefinitions(t *testing.T) {
	selfRegistration := definitionIndex("SelfRegistrationEnabled")
	if selfRegistration < 0 {
		t.Fatal("SelfRegistrationEnabled is missing")
	}
	keys := []string{"OpenDkpEnabled", "OpenDkpRosterUrl", "OpenDkpRosterRefreshHours"}
	for i, key := range keys {
		index := definitionIndex(key)
		if index < 0 {
			t.Fatalf("%s is missing", key)
		}
		if index <= selfRegistration {
			t.Fatalf("%s is not ordered after SelfRegistrationEnabled", key)
		}
		def := service.SettingDefinitions[index]
		if def.Hidden {
			t.Fatalf("%s is hidden", key)
		}
		if i > 0 && index != definitionIndex(keys[i-1])+1 {
			t.Fatalf("%s is not adjacent to its predecessor", key)
		}
	}
}

func TestOpenDkpSettingValidation(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	settings := service.NewSettingsService(h.store)
	ctx := context.Background()

	accepted := []map[string]string{
		{"OpenDkpEnabled": "true"},
		{"OpenDkpEnabled": "false"},
		{"OpenDkpRosterUrl": ""},
		{"OpenDkpRosterUrl": "https://opendkp.example/api/roster"},
		{"OpenDkpRosterRefreshHours": "1"},
		{"OpenDkpRosterRefreshHours": "168"},
	}
	for i, update := range accepted {
		if _, err := settings.Update(ctx, update, "admin"); err != nil {
			t.Fatalf("accepted case %d (%v): %v", i, update, err)
		}
	}
	rejected := []map[string]string{
		{"OpenDkpEnabled": "yes"},
		{"OpenDkpRosterUrl": "http://opendkp.example/roster"},
		{"OpenDkpRosterUrl": "https://user:pw@opendkp.example/roster"},
		{"OpenDkpRosterRefreshHours": "0"},
		{"OpenDkpRosterRefreshHours": "169"},
	}
	for i, update := range rejected {
		_, err := settings.Update(ctx, update, "admin")
		var validation *domain.ValidationError
		if !errors.As(err, &validation) {
			t.Fatalf("rejected case %d (%v) err = %v, want a validation error", i, update, err)
		}
	}
}

func (h *harness) getSettingsPage(t *testing.T) (int, string) {
	t.Helper()
	resp, body := h.request(http.MethodGet, "/admin/settings", "", nil, "text/html")
	return resp.StatusCode, string(body)
}

func TestSettingsPageShowsRosterDiagnostics(t *testing.T) {
	attempt := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	store := &apiRosterStore{state: domain.RosterSyncState{
		CharacterCount: 12, SkippedCount: 2, DuplicateCount: 1,
		LastAttemptAt: &attempt, LastErrorCode: domain.RosterErrorUnreachable,
		LastErrorAt: &attempt,
	}}
	h := newHarnessWithRoster(t, false, store, &apiRosterFetcher{})
	h.completeSetup()
	enableOpenDkp(t, h.store)

	status, body := h.getSettingsPage(t)
	if status != http.StatusOK {
		t.Fatalf("settings page = %d: %s", status, body)
	}
	for _, want := range []string{
		"Last error: " + domain.RosterErrorUnreachable,
		"Names cached: 12",
		"Source: https://opendkp.example/roster",
		"Refresh now",
		`action="/admin/settings/opendkp/refresh"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings page missing %q", want)
		}
	}
	if strings.Contains(body, "Character suggestions are disabled.") {
		t.Fatal("an enabled roster rendered the disabled line")
	}
}

func TestSettingsPageWithoutRosterIsDisabledAndStillSaves(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	status, body := h.getSettingsPage(t)
	if status != http.StatusOK {
		t.Fatalf("settings page = %d: %s", status, body)
	}
	if !strings.Contains(body, "Character suggestions are disabled.") {
		t.Fatal("the default roster service did not render the disabled line")
	}
	if strings.Contains(body, "Refresh now") {
		t.Fatal("a disabled roster offered the refresh action")
	}

	csrf := h.csrf()
	resp, data := h.request(http.MethodPut, "/api/v1/settings", csrf,
		[]byte(`{"settings":{"GuildName":"Renamed"}}`), "application/json")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings save = %d: %s", resp.StatusCode, data)
	}
}

func TestRefreshRouteRequiresAdminAndCSRF(t *testing.T) {
	store := &apiRosterStore{}
	fetcher := &apiRosterFetcher{result: opendkp.Result{
		Entries:   []domain.RosterEntry{{Name: "Aragorn"}},
		SourceURL: "https://opendkp.example/roster",
	}}
	h := newHarnessWithRoster(t, false, store, fetcher)
	h.completeSetup()
	enableOpenDkp(t, h.store)
	h.seedUser(t, "officer1", domain.RoleOfficer, false)

	h.loginAs(t, "officer1")
	csrf := h.csrf()
	form := url.Values{"csrf_token": {csrf}}
	resp, _ := h.requestForm(http.MethodPost, "/admin/settings/opendkp/refresh", csrf, form, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("officer refresh = %d, want 403", resp.StatusCode)
	}
	if got := fetcher.callCount(); got != 0 {
		t.Fatalf("a forbidden refresh fetched (%d calls)", got)
	}

	h.loginAs(t, "admin")
	resp, _ = h.requestForm(http.MethodPost, "/admin/settings/opendkp/refresh", "", url.Values{}, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("refresh without CSRF = %d, want 403", resp.StatusCode)
	}
	if got := fetcher.callCount(); got != 0 {
		t.Fatalf("a CSRF-rejected refresh fetched (%d calls)", got)
	}

	csrf = h.csrf()
	form = url.Values{"csrf_token": {csrf}}
	resp, data := h.requestForm(http.MethodPost, "/admin/settings/opendkp/refresh", csrf, form, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/settings?opendkp=refreshed" {
		t.Fatalf("admin refresh = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), data)
	}
	if got := fetcher.callCount(); got != 1 {
		t.Fatalf("fetch calls = %d, want 1", got)
	}
}
