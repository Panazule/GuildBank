package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/platform/opendkp"
)

// rosterPageHarness enables OpenDKP against the harness's real SQLite cache and
// seeds three cached names: one claimed by a Discord-linked account, one claimed
// by an account without Discord, and one unclaimed.
func rosterPageHarness(t *testing.T) (*harness, *apiRosterFetcher) {
	t.Helper()
	fetcher := &apiRosterFetcher{}
	h := newHarnessWithRoster(t, false, nil, fetcher)
	h.completeSetup()
	enableOpenDkp(t, h.store)
	h.seedUser(t, "member1", domain.RoleMember, false)
	h.seedUser(t, "member2", domain.RoleMember, false)
	h.seedUser(t, "officer1", domain.RoleOfficer, false)

	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := h.store.DB().Exec(`
		UPDATE Users SET DiscordUserID = ?, DiscordUserName = ? WHERE UserName = ?`,
		"123456789012345678", "keldor", "member1"); err != nil {
		t.Fatalf("seed discord identity: %v", err)
	}
	var member1ID, member2ID int64
	if err := h.store.DB().QueryRow(`SELECT UserID FROM Users WHERE UserName = 'member1'`).Scan(&member1ID); err != nil {
		t.Fatalf("member1 id: %v", err)
	}
	if err := h.store.DB().QueryRow(`SELECT UserID FROM Users WHERE UserName = 'member2'`).Scan(&member2ID); err != nil {
		t.Fatalf("member2 id: %v", err)
	}
	if _, err := h.store.AddCharacter(ctx, member1ID, "Aragorn", now, "seed"); err != nil {
		t.Fatalf("AddCharacter(Aragorn): %v", err)
	}
	if _, err := h.store.AddCharacter(ctx, member2ID, "Bilbo", now, "seed"); err != nil {
		t.Fatalf("AddCharacter(Bilbo): %v", err)
	}

	className, rank := "Ranger", "Raider"
	level := 60
	entries := []domain.RosterEntry{
		{Name: "Aragorn", ClassName: &className, Level: &level, RankLabel: &rank},
		{Name: "Bilbo"},
		{Name: "Celeborn"},
	}
	if err := h.store.ReplaceRoster(ctx, entries, domain.RosterSyncState{
		LastAttemptAt: &now, LastSuccessAt: &now,
		SourceURL: "https://opendkp.example/roster",
	}); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}
	return h, fetcher
}

func TestOpenDkpCharactersPageAuthorization(t *testing.T) {
	h, _ := rosterPageHarness(t)
	h.seedUser(t, "admin2", domain.RoleAdmin, false)

	h.loginAs(t, "member1")
	resp, body := h.request(http.MethodGet, "/admin/opendkp/characters", "", nil, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member page = %d, want 403: %s", resp.StatusCode, body)
	}
	form := url.Values{"csrf_token": {h.csrf()}}
	resp, body = h.requestForm(http.MethodPost, "/admin/opendkp/characters/refresh", form.Get("csrf_token"), form, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member refresh = %d, want 403: %s", resp.StatusCode, body)
	}

	h.loginAs(t, "officer1")
	resp, body = h.request(http.MethodGet, "/admin/opendkp/characters", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("officer page = %d: %s", resp.StatusCode, body)
	}

	h.logout(t)
	h.loginAs(t, "admin2")
	resp, body = h.request(http.MethodGet, "/admin/opendkp/characters", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("administrator page = %d: %s", resp.StatusCode, body)
	}
}

func TestOpenDkpCharactersPageShowsClaimsDiscordAndSummary(t *testing.T) {
	h, _ := rosterPageHarness(t)
	h.loginAs(t, "officer1")

	resp, body := h.request(http.MethodGet, "/admin/opendkp/characters", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page = %d: %s", resp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{
		"<h1>OpenDKP Character List</h1>",
		"Last successful sync:",
		"Characters cached: 3",
		"Claimed characters: 2",
		"Unclaimed characters: 1",
		"Aragorn", "member1", "keldor", "Ranger", "<td class=\"cell-nowrap\">60</td>",
		"Bilbo", "member2", "Celeborn",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("page missing %q\n%s", want, page)
		}
	}
	// Aragorn is linked, Bilbo is not. Both labels must appear in the Discord
	// Linked column.
	if !strings.Contains(page, "<td class=\"cell-nowrap\">Yes</td>") ||
		!strings.Contains(page, "<td class=\"cell-nowrap\">No</td>") {
		t.Fatalf("page missing discord linked labels\n%s", page)
	}
}

func TestOpenDkpCharactersFiltersAndSearch(t *testing.T) {
	h, _ := rosterPageHarness(t)
	h.loginAs(t, "officer1")

	cases := []struct {
		name  string
		query string
		want  []string
		avoid []string
	}{
		{name: "search character name", query: "?q=arag",
			want: []string{"Aragorn"}, avoid: []string{"Bilbo", "Celeborn"}},
		{name: "search account", query: "?q=member2",
			want: []string{"Bilbo"}, avoid: []string{"Aragorn", "Celeborn"}},
		{name: "search discord username", query: "?q=keldor",
			want: []string{"Aragorn"}, avoid: []string{"Bilbo", "Celeborn"}},
		{name: "claimed only", query: "?claim=claimed",
			want: []string{"Aragorn", "Bilbo"}, avoid: []string{"Celeborn"}},
		{name: "unclaimed only", query: "?claim=unclaimed",
			want: []string{"Celeborn"}, avoid: []string{"Aragorn", "Bilbo"}},
		{name: "linked only", query: "?discord=linked",
			want: []string{"Aragorn"}, avoid: []string{"Bilbo", "Celeborn"}},
		{name: "not linked only", query: "?discord=not-linked",
			want: []string{"Bilbo", "Celeborn"}, avoid: []string{"Aragorn"}},
		{name: "combined filters", query: "?claim=unclaimed&discord=not-linked&q=cele",
			want: []string{"Celeborn"}, avoid: []string{"Aragorn", "Bilbo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := h.request(http.MethodGet, "/admin/opendkp/characters"+tc.query, "", nil, "text/html")
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("page = %d: %s", resp.StatusCode, body)
			}
			page := string(body)
			for _, want := range tc.want {
				if !strings.Contains(page, want) {
					t.Fatalf("page missing %q for %s\n%s", want, tc.query, page)
				}
			}
			for _, avoid := range tc.avoid {
				if strings.Contains(page, avoid) {
					t.Fatalf("page still shows %q for %s\n%s", avoid, tc.query, page)
				}
			}
		})
	}
}

func TestOpenDkpCharactersSorting(t *testing.T) {
	h, _ := rosterPageHarness(t)
	h.loginAs(t, "officer1")

	// Aragorn has the only level value, so descending level puts it first.
	resp, body := h.request(http.MethodGet, "/admin/opendkp/characters?sort=level&dir=desc", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page = %d: %s", resp.StatusCode, body)
	}
	page := string(body)
	aragorn := strings.Index(page, "<td class=\"cell-nowrap\">Aragorn</td>")
	celeborn := strings.Index(page, "<td class=\"cell-nowrap\">Celeborn</td>")
	if aragorn < 0 || celeborn < 0 || aragorn > celeborn {
		t.Fatalf("descending level sort did not put Aragorn first (aragorn=%d celeborn=%d)\n%s",
			aragorn, celeborn, page)
	}
}

func TestOpenDkpCharactersRefreshReusesSettingsAction(t *testing.T) {
	h, fetcher := rosterPageHarness(t)
	fetcher.mu.Lock()
	fetcher.result = opendkp.Result{
		Entries:   []domain.RosterEntry{{Name: "Samwise"}},
		SourceURL: "https://opendkp.example/roster",
	}
	fetcher.mu.Unlock()
	h.loginAs(t, "officer1")

	form := url.Values{"csrf_token": {h.csrf()}}
	resp, body := h.requestForm(http.MethodPost, "/admin/opendkp/characters/refresh",
		form.Get("csrf_token"), form, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/opendkp/characters?opendkp=refreshed" {
		t.Fatalf("refresh = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if fetcher.callCount() != 1 {
		t.Fatalf("fetch calls = %d, want 1", fetcher.callCount())
	}

	resp, body = h.request(http.MethodGet, "/admin/opendkp/characters?opendkp=refreshed", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page after refresh = %d: %s", resp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{"OpenDKP roster refreshed.", "Samwise", "Characters cached: 1"} {
		if !strings.Contains(page, want) {
			t.Fatalf("page after refresh missing %q\n%s", want, page)
		}
	}
	if strings.Contains(page, "Aragorn") {
		t.Fatalf("page after refresh still shows the replaced roster\n%s", page)
	}
}

func TestOpenDkpCharactersRefreshFailureKeepsCacheAndReportsState(t *testing.T) {
	h, fetcher := rosterPageHarness(t)
	fetcher.mu.Lock()
	fetcher.err = &opendkp.ClientError{Code: domain.RosterErrorUnreachable}
	fetcher.mu.Unlock()
	h.loginAs(t, "officer1")

	form := url.Values{"csrf_token": {h.csrf()}}
	resp, body := h.requestForm(http.MethodPost, "/admin/opendkp/characters/refresh",
		form.Get("csrf_token"), form, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/opendkp/characters?opendkp=failed" {
		t.Fatalf("failed refresh = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	resp, body = h.request(http.MethodGet, "/admin/opendkp/characters?opendkp=failed", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page after failure = %d: %s", resp.StatusCode, body)
	}
	page := string(body)
	for _, want := range []string{"OpenDKP roster refresh failed", "Aragorn", "Characters cached: 3"} {
		if !strings.Contains(page, want) {
			t.Fatalf("page after failure missing %q\n%s", want, page)
		}
	}
}
