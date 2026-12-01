package api

import (
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/Panazule/guildbank/internal/domain"
)

const adminDiscordID = "123456789012345678"

func (h *harness) accountPage(t *testing.T, id int64) string {
	t.Helper()
	resp, body := h.request(http.MethodGet, "/admin/users/"+itoa(id), "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("account page = %d: %s", resp.StatusCode, body)
	}
	return string(body)
}

func (h *harness) storedDiscordColumns(t *testing.T, id int64) (sql.NullString, sql.NullString, sql.NullString) {
	t.Helper()
	var discordID, userName, linkedAt sql.NullString
	if err := h.store.DB().QueryRow(
		`SELECT DiscordUserID, DiscordUserName, DiscordLinkedAt FROM Users WHERE UserID = ?`,
		id).Scan(&discordID, &userName, &linkedAt); err != nil {
		t.Fatalf("read discord columns: %v", err)
	}
	return discordID, userName, linkedAt
}

func TestAdminAccountPageShowsDiscordStatus(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	id := h.createAccount(t, "Keeper", "Member", "a temporary password")

	body := h.accountPage(t, id)
	for _, want := range []string{"Discord Status", "Status: <strong>Not Linked</strong>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("unlinked account page missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "/admin/users/"+itoa(id)+"/discord/unlink") {
		t.Fatalf("unlinked account page rendered an unlink form: %s", body)
	}

	h.linkDiscordDirect(t, "Keeper", adminDiscordID)
	body = h.accountPage(t, id)
	for _, want := range []string{
		"Status: <strong>Linked</strong>", "Discord Username", "Keldor",
		"Discord User ID", adminDiscordID,
		`action="/admin/users/` + itoa(id) + `/discord/unlink"`,
		"Unlink Discord Account",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("linked account page missing %q: %s", want, body)
		}
	}
}

func TestAdministratorUnlinksDiscordWithoutChangingAccount(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	id := h.createAccount(t, "Keeper", "Member", "a temporary password")
	h.linkDiscordDirect(t, "Keeper", adminDiscordID)

	var beforeHash, beforeLevel, beforeStatus string
	var beforeDisabled, beforeHasPassword int
	if err := h.store.DB().QueryRow(`
		SELECT PasswordHash, AccessLevel, AccountStatus, DisabledFg, HasPassword
		FROM Users WHERE UserID = ?`, id).Scan(
		&beforeHash, &beforeLevel, &beforeStatus, &beforeDisabled, &beforeHasPassword); err != nil {
		t.Fatalf("read account before unlink: %v", err)
	}

	csrf := h.csrf()
	resp, formBody := h.requestForm(http.MethodPost, "/admin/users/"+itoa(id)+"/discord/unlink",
		csrf, url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/users/"+itoa(id)+"?notice=discord-unlinked" {
		t.Fatalf("unlink form = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), formBody)
	}
	discordID, userName, linkedAt := h.storedDiscordColumns(t, id)
	if discordID.Valid || userName.Valid || linkedAt.Valid {
		t.Fatalf("unlink left discord columns: %v %v %v", discordID, userName, linkedAt)
	}

	var afterHash, afterLevel, afterStatus string
	var afterDisabled, afterHasPassword int
	if err := h.store.DB().QueryRow(`
		SELECT PasswordHash, AccessLevel, AccountStatus, DisabledFg, HasPassword
		FROM Users WHERE UserID = ?`, id).Scan(
		&afterHash, &afterLevel, &afterStatus, &afterDisabled, &afterHasPassword); err != nil {
		t.Fatalf("read account after unlink: %v", err)
	}
	if afterHash != beforeHash || afterLevel != beforeLevel || afterStatus != beforeStatus ||
		afterDisabled != beforeDisabled || afterHasPassword != beforeHasPassword {
		t.Fatalf("unlink changed non-Discord account state: before=%d/%s/%s/%d after=%d/%s/%s/%d",
			beforeDisabled, beforeLevel, beforeStatus, beforeHasPassword,
			afterDisabled, afterLevel, afterStatus, afterHasPassword)
	}

	resp, pageBodyBytes := h.request(http.MethodGet,
		"/admin/users/"+itoa(id)+"?notice=discord-unlinked", "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-unlink page = %d: %s", resp.StatusCode, pageBodyBytes)
	}
	pageBody := string(pageBodyBytes)
	if !strings.Contains(pageBody, "The Discord account was unlinked.") ||
		!strings.Contains(pageBody, "Status: <strong>Not Linked</strong>") {
		t.Fatalf("post-unlink page = %s", pageBody)
	}

	// The JSON adapter shares the service, so a second link can be removed with
	// DELETE and returns no body.
	h.linkDiscordDirect(t, "Keeper", adminDiscordID)
	csrf = h.csrf()
	resp, apiBody := h.request(http.MethodDelete, "/api/v1/users/"+itoa(id)+"/discord",
		csrf, nil, "application/json")
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unlink API = %d: %s", resp.StatusCode, apiBody)
	}
	if discordID, userName, linkedAt = h.storedDiscordColumns(t, id); discordID.Valid || userName.Valid || linkedAt.Valid {
		t.Fatalf("API unlink left discord columns: %v %v %v", discordID, userName, linkedAt)
	}
}

func TestAdminUnlinkBlocksPasswordlessAccount(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	id := h.createAccount(t, "Keldor", "Member", "a temporary password")
	h.linkDiscordDirect(t, "Keldor", adminDiscordID)
	if _, err := h.store.DB().Exec(`UPDATE Users SET HasPassword = 0 WHERE UserID = ?`, id); err != nil {
		t.Fatalf("make account passwordless: %v", err)
	}

	pageBody := h.accountPage(t, id)
	if !strings.Contains(pageBody, "Status: <strong>Linked</strong>") ||
		!strings.Contains(pageBody, "This account has no password, so Discord is its only way to sign in.") {
		t.Fatalf("passwordless account page does not explain the lockout risk: %s", pageBody)
	}
	if strings.Contains(pageBody, "/admin/users/"+itoa(id)+"/discord/unlink") {
		t.Fatalf("passwordless account page rendered an unlink form: %s", pageBody)
	}

	csrf := h.csrf()
	resp, formBody := h.requestForm(http.MethodPost, "/admin/users/"+itoa(id)+"/discord/unlink",
		csrf, url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("passwordless unlink form = %d, want 409: %s", resp.StatusCode, formBody)
	}
	if !strings.Contains(string(formBody), "set a password before unlinking Discord") {
		t.Fatalf("passwordless refusal is not explained: %s", formBody)
	}
	if discordID, _, _ := h.storedDiscordColumns(t, id); !discordID.Valid {
		t.Fatal("a refused passwordless unlink cleared the identity")
	}

	csrf = h.csrf()
	resp, apiBody := h.request(http.MethodDelete, "/api/v1/users/"+itoa(id)+"/discord",
		csrf, nil, "application/json")
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(apiBody), "password_required") {
		t.Fatalf("passwordless unlink API = %d: %s", resp.StatusCode, apiBody)
	}
}

func TestAdminUnlinkRespectsRankCeiling(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	h.seedUser(t, "officer1", domain.RoleOfficer, false)
	adminID := h.userID(t, "admin")
	h.linkDiscordDirect(t, "admin", adminDiscordID)

	h.loginAs(t, "officer1")
	pageBody := h.accountPage(t, adminID)
	if !strings.Contains(pageBody, "Status: <strong>Linked</strong>") ||
		!strings.Contains(pageBody, "Only an Administrator can unlink Discord from an account that outranks them.") {
		t.Fatalf("officer page for a linked administrator = %s", pageBody)
	}
	if strings.Contains(pageBody, "/admin/users/"+itoa(adminID)+"/discord/unlink") {
		t.Fatalf("officer page rendered an out-of-reach unlink form: %s", pageBody)
	}

	csrf := h.csrf()
	resp, formBody := h.requestForm(http.MethodPost, "/admin/users/"+itoa(adminID)+"/discord/unlink",
		csrf, url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("officer unlink of an administrator = %d, want 403: %s", resp.StatusCode, formBody)
	}
	if discordID, _, _ := h.storedDiscordColumns(t, adminID); !discordID.Valid {
		t.Fatal("the refused rank-ceiling unlink cleared the administrator identity")
	}
}
