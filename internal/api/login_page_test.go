package api

import (
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// storedLastLogin reads the account's timestamp, returning the zero time when
// the column is NULL.
func (h *harness) storedLastLogin(t *testing.T, name string) time.Time {
	t.Helper()
	var raw sql.NullString
	if err := h.store.DB().QueryRow(`SELECT LastLogin FROM Users WHERE UserName = ?`, name).Scan(&raw); err != nil {
		t.Fatalf("last login for %s: %v", name, err)
	}
	if !raw.Valid || raw.String == "" {
		return time.Time{}
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw.String)
	if err != nil {
		t.Fatalf("parse last login for %s: %v", name, err)
	}
	return parsed
}

// setLastLogin writes a deterministic sentinel so the next sign-in has to move
// the value forward to pass.
func (h *harness) setLastLogin(t *testing.T, name string, at time.Time) {
	t.Helper()
	if _, err := h.store.DB().Exec(`UPDATE Users SET LastLogin = ? WHERE UserName = ?`,
		at.UTC().Format(time.RFC3339Nano), name); err != nil {
		t.Fatalf("set last login for %s: %v", name, err)
	}
}

// TestLoginPagesSeparateDiscordAndPassword pins the two-page flow: /login is the
// Discord-led landing page, and the credential form lives at /login/password.
func TestLoginPagesSeparateDiscordAndPassword(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	h.logout(t)

	_, landing := h.request(http.MethodGet, "/login?next=%2Faccount%2Fprofile", "", nil, "text/html")
	if strings.Contains(string(landing), `action="/api/v1/auth/login"`) {
		t.Fatalf("the landing page still renders the password form: %s", landing)
	}
	for _, want := range []string{
		"Discord is the preferred way to sign in",
		`href="/login/password?next=%2Faccount%2Fprofile"`,
	} {
		if !strings.Contains(string(landing), want) {
			t.Fatalf("landing page missing %q: %s", want, landing)
		}
	}

	resp, page := h.request(http.MethodGet, "/login/password?next=%2Faccount%2Fprofile", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login/password = %d: %s", resp.StatusCode, page)
	}
	for _, want := range []string{
		`action="/api/v1/auth/login"`, `name="UserName"`, `name="Password"`,
		`name="next" value="/account/profile"`, `href="/login?next=%2Faccount%2Fprofile"`,
	} {
		if !strings.Contains(string(page), want) {
			t.Fatalf("password page missing %q: %s", want, page)
		}
	}

	// The HTML form posts to the unchanged endpoint and still honours next.
	csrf := h.csrf()
	form := url.Values{
		"csrf_token": {csrf}, "UserName": {"admin"}, "Password": {seedPassword},
		"next": {"/account/profile"},
	}
	resp, body := h.requestForm(http.MethodPost, "/api/v1/auth/login", csrf, form, "text/html")
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/account/profile" {
		t.Fatalf("password form login = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
}

// TestPasswordLoginErrorStaysOnDedicatedPage keeps a failed credential attempt
// from sending the visitor back to the Discord landing page, where the fields
// are intentionally absent.
func TestPasswordLoginErrorStaysOnDedicatedPage(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	h.logout(t)

	csrf := h.csrf()
	form := url.Values{"csrf_token": {csrf}, "UserName": {"admin"}, "Password": {"wrong password"}}
	resp, body := h.requestForm(http.MethodPost, "/api/v1/auth/login", csrf, form, "text/html")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad password = %d: %s", resp.StatusCode, body)
	}
	for _, want := range []string{"Sign in with password", "Invalid username or password.", `name="UserName"`} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("error page missing %q: %s", want, body)
		}
	}
	if strings.Contains(string(body), `href="/auth/discord"`) {
		t.Fatalf("the password error page competes with Discord sign-in: %s", body)
	}
}

// TestBothLoginMethodsRecordLastLogin is the regression test for the defect:
// password login already wrote the column, while Discord sign-in reached
// IssueSession directly and left it untouched.
func TestBothLoginMethodsRecordLastLogin(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	h.saveSettings(t, discordSettingsPayload())
	h.seedUser(t, "member1", domain.RoleMember, false)
	h.linkDiscordDirect(t, "member1", "123456789012345678")
	h.logout(t)

	sentinel := time.Date(2000, 1, 2, 3, 4, 5, 0, time.UTC)

	h.setLastLogin(t, "member1", sentinel)
	if resp, body := h.loginWith(t, "member1", seedPassword); resp.StatusCode != http.StatusOK {
		t.Fatalf("password login = %d: %s", resp.StatusCode, body)
	}
	passwordLogin := h.storedLastLogin(t, "member1")
	if !passwordLogin.After(sentinel) {
		t.Fatalf("password login LastLogin = %v, want after %v", passwordLogin, sentinel)
	}
	h.logout(t)

	h.setLastLogin(t, "member1", sentinel)
	state := h.startDiscordLogin(t, "")
	resp := h.loginCallback(url.Values{"code": {"login-code"}, "state": {state}})
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/" {
		t.Fatalf("Discord login = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	discordLogin := h.storedLastLogin(t, "member1")
	if !discordLogin.After(sentinel) {
		t.Fatalf("Discord login LastLogin = %v, want after %v", discordLogin, sentinel)
	}
}
