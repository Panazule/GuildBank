package api

import (
	"bytes"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/web"
)

// notificationSettingsPayload turns the notification feature on with a complete
// ready predicate.
func notificationSettingsPayload() map[string]string {
	return map[string]string{
		"DiscordNotificationsEnabled": "true",
		"DiscordBotClientId":          "123456789012345678",
		"DiscordBotToken":             "bot-token",
		"DiscordGuildId":              "876543210987654321",
	}
}

var noncePattern = regexp.MustCompile(`name="nonce" value="([A-Za-z0-9_-]+)"`)

// messageNonce reads the hidden per-form nonce from a rendered account page.
func (h *harness) messageNonce(t *testing.T) string {
	t.Helper()
	body := h.accountPage(t, h.userID(t, "Keeper"))
	match := noncePattern.FindStringSubmatch(body)
	if len(match) != 2 {
		t.Fatalf("account page carried no message nonce: %s", body)
	}
	return match[1]
}

func (h *harness) queueMessage(t *testing.T, id int64, nonce, message string) (*http.Response, []byte) {
	t.Helper()
	csrf := h.csrf()
	return h.requestForm(http.MethodPost, "/admin/users/"+itoa(id)+"/discord/message", csrf,
		url.Values{"csrf_token": {csrf}, "nonce": {nonce}, "message": {message}}, "text/html")
}

func notificationFixture(t *testing.T) (*harness, int64) {
	t.Helper()
	h := newHarness(t, false)
	h.completeSetup()
	id := h.createAccount(t, "Keeper", "Member", "a temporary password")
	h.linkDiscordDirect(t, "Keeper", "123456789012345678")
	return h, id
}

func TestManualMessageFormRequiresReadyConfiguration(t *testing.T) {
	h, id := notificationFixture(t)

	body := h.accountPage(t, id)
	if !strings.Contains(body, "Discord notifications are not configured") {
		t.Fatalf("unconfigured page missing the explanation: %s", body)
	}
	if strings.Contains(body, "/discord/message") {
		t.Fatalf("unconfigured page rendered the message form: %s", body)
	}

	h.saveSettings(t, notificationSettingsPayload())
	body = h.accountPage(t, id)
	for _, want := range []string{
		"Send Discord message", `action="/admin/users/` + itoa(id) + `/discord/message"`,
		`name="nonce"`, `name="message"`, `maxlength="1500"`,
		"No Discord notifications have been queued for this account.",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("configured page missing %q: %s", want, body)
		}
	}
}

func TestManualMessageQueuesAndReplayIsIdempotent(t *testing.T) {
	h, id := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())
	nonce := h.messageNonce(t)

	resp, body := h.queueMessage(t, id, nonce, "raid starts at eight")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/users/"+itoa(id)+"?notice=discord-message-queued" {
		t.Fatalf("queue = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if len(h.notifications.rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(h.notifications.rows))
	}
	row := h.notifications.rows[0]
	if row.NotificationType != domain.NotificationManualMessage || row.RecipientUserID != id {
		t.Fatalf("row = %+v", row)
	}
	if row.MessageText != "Message from Aeternus:\n\nraid starts at eight" {
		t.Fatalf("message = %q", row.MessageText)
	}

	resp, body = h.queueMessage(t, id, nonce, "raid starts at eight")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/users/"+itoa(id)+"?notice=discord-message-already-queued" {
		t.Fatalf("replay = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if len(h.notifications.rows) != 1 {
		t.Fatalf("a replay wrote a second row: %d", len(h.notifications.rows))
	}

	resp, body = h.queueMessage(t, id, nonce, "different text")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("conflicting replay = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "already submitted with different text") {
		t.Fatalf("conflicting replay message = %s", body)
	}
	if len(h.notifications.rows) != 1 {
		t.Fatalf("rows after the conflicting replay = %d", len(h.notifications.rows))
	}
}

func TestManualMessageAuthorizationBoundsAndRateLimit(t *testing.T) {
	h, id := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())
	nonce := h.messageNonce(t)

	// CSRF is required.
	resp, _ := h.requestForm(http.MethodPost, "/admin/users/"+itoa(id)+"/discord/message", "",
		url.Values{"nonce": {nonce}, "message": {"hi"}}, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("no-CSRF message = %d, want 403", resp.StatusCode)
	}

	// A member cannot reach the route at all.
	h.seedUser(t, "member1", domain.RoleMember, false)
	h.loginAs(t, "member1")
	resp, _ = h.queueMessage(t, id, nonce, "hi")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("member message = %d, want 403", resp.StatusCode)
	}

	// An officer cannot message an account above their rank.
	h.seedUser(t, "officer1", domain.RoleOfficer, false)
	h.loginAs(t, "officer1")
	adminID := h.userID(t, "admin")
	h.linkDiscordDirect(t, "admin", "223456789012345678")
	resp, body := h.queueMessage(t, adminID, nonce, "hi")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("officer message to an administrator = %d: %s", resp.StatusCode, body)
	}

	// Bounds are validated server-side and nothing is queued.
	h.loginAs(t, "admin")
	resp, body = h.queueMessage(t, id, nonce, strings.Repeat("a", domain.NotificationManualMaxRunes+1))
	if resp.StatusCode != http.StatusUnprocessableEntity ||
		!strings.Contains(string(body), "at most 1500 characters") {
		t.Fatalf("oversized message = %d: %s", resp.StatusCode, body)
	}
	resp, body = h.queueMessage(t, id, nonce, "   ")
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("blank message = %d: %s", resp.StatusCode, body)
	}
	if len(h.notifications.rows) != 0 {
		t.Fatalf("rejected messages queued %d rows", len(h.notifications.rows))
	}

	// Five messages fit; the seventh submission is refused with 429.
	for i := 0; i < 5; i++ {
		nonce := "nonce" + strings.Repeat("a", i) + strings.Repeat("b", 15-i)
		resp, body = h.queueMessage(t, id, nonce, "hello")
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("message %d = %d: %s", i+1, resp.StatusCode, body)
		}
	}
	resp, body = h.queueMessage(t, id, "noncezzzzzzzzzzzzzz", "hello")
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("sixth message = %d: %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 response carried no Retry-After")
	}
	if len(h.notifications.rows) != 5 {
		t.Fatalf("rows = %d, want 5", len(h.notifications.rows))
	}
}

func TestManualMessageEnqueueFailureIsBoundedAndPreservesText(t *testing.T) {
	h, id := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())
	nonce := h.messageNonce(t)
	h.notifications.failInsert = true

	resp, body := h.queueMessage(t, id, nonce, "please read this note")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("failed enqueue = %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "The message could not be queued. Nothing was sent.") {
		t.Fatalf("failed enqueue did not explain the outcome: %s", body)
	}
	if !strings.Contains(string(body), "please read this note") {
		t.Fatalf("failed enqueue lost the typed message: %s", body)
	}
	if strings.Contains(string(body), "notice=discord-message-queued") {
		t.Fatal("failed enqueue reported a success notice")
	}
	if len(h.notifications.rows) != 0 {
		t.Fatalf("failed enqueue wrote %d rows", len(h.notifications.rows))
	}
}

func TestAccountPageShowsNotificationStatusWithoutBody(t *testing.T) {
	h, id := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())
	now := time.Now().UTC()
	sent := now
	h.notifications.rows = append(h.notifications.rows, domain.DiscordNotification{
		NotificationID: 9, NotificationType: domain.NotificationManualMessage, RecipientUserID: id,
		SubjectType: domain.NotificationSubjectUser, SubjectID: itoa(id),
		DedupeKey: "manual:1:" + itoa(id) + ":x", MessageText: "TOPSECRETBODY",
		Status: domain.NotificationSent, NextAttemptAt: now, ExpiresAt: now.Add(time.Hour),
		EventAt: now, CreatedAt: now, SentAt: &sent,
	})

	body := h.accountPage(t, id)
	if !strings.Contains(body, "MANUAL_MESSAGE") || !strings.Contains(body, "Delivered") {
		t.Fatalf("recent notification missing: %s", body)
	}
	if strings.Contains(body, "TOPSECRETBODY") {
		t.Fatalf("the account page rendered the message body: %s", body)
	}
}

func TestUnlinkedAccountStillShowsNotificationHistory(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	id := h.createAccount(t, "Keeper", "Member", "a temporary password")
	now := time.Now().UTC()
	h.notifications.rows = append(h.notifications.rows, domain.DiscordNotification{
		NotificationID: 11, NotificationType: domain.NotificationRequestApproved,
		RecipientUserID: id, SubjectType: domain.NotificationSubjectRequest, SubjectID: "3",
		DedupeKey: "request:3:approved", MessageText: "TOPSECRET",
		Status: domain.NotificationSkipped, NextAttemptAt: now, ExpiresAt: now.Add(time.Hour),
		EventAt: now, CreatedAt: now, LastErrorCode: domain.NotificationCodeDiscordNotLinked,
	})

	body := h.accountPage(t, id)
	if !strings.Contains(body, "Recent Discord notifications") ||
		!strings.Contains(body, "Discord not linked at the time of this decision") {
		t.Fatalf("unlinked page did not show the skipped history: %s", body)
	}
	if strings.Contains(body, "TOPSECRET") || strings.Contains(body, "/discord/message") {
		t.Fatalf("unlinked page leaked content or offered a message form: %s", body)
	}
}

func TestNotificationRetryFollowsTheSubjectScreenAuthority(t *testing.T) {
	h, id := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())
	now := time.Now().UTC()
	h.notifications.rows = append(h.notifications.rows, domain.DiscordNotification{
		NotificationID: 1, NotificationType: domain.NotificationRequestApproved, RecipientUserID: id,
		SubjectType: domain.NotificationSubjectRequest, SubjectID: "5",
		DedupeKey: "request:5:approved", MessageText: "hello", Status: domain.NotificationFailed,
		AttemptCount: 6, NextAttemptAt: now, LastErrorCode: domain.NotificationCodeRetryExhausted,
		ExpiresAt: now.Add(time.Hour), EventAt: now, CreatedAt: now,
	})
	h.notifications.rows = append(h.notifications.rows, domain.DiscordNotification{
		NotificationID: 2, NotificationType: domain.NotificationManualMessage, RecipientUserID: id,
		SubjectType: domain.NotificationSubjectUser, SubjectID: itoa(id),
		DedupeKey: "manual:1:" + itoa(id) + ":x", MessageText: "hello", Status: domain.NotificationFailed,
		AttemptCount: 6, NextAttemptAt: now, LastErrorCode: domain.NotificationCodeRecipientUnreachable,
		ExpiresAt: now.Add(time.Hour), EventAt: now, CreatedAt: now,
	})

	csrf := h.csrf()
	resp, body := h.requestForm(http.MethodPost, "/admin/notifications/1/retry", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/requests/5?notice=notification-requeued" {
		t.Fatalf("request retry = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}
	if h.notifications.rows[0].Status != domain.NotificationPending {
		t.Fatalf("row after retry = %+v", h.notifications.rows[0])
	}

	csrf = h.csrf()
	resp, body = h.requestForm(http.MethodPost, "/admin/notifications/2/retry", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/users/"+itoa(id)+"?notice=discord-message-requeued" {
		t.Fatalf("manual retry = %d %q: %s", resp.StatusCode, resp.Header.Get("Location"), body)
	}

	// A Sent row is not retryable, and the page says so without a 500.
	sent := now
	h.notifications.rows = append(h.notifications.rows, domain.DiscordNotification{
		NotificationID: 3, NotificationType: domain.NotificationManualMessage, RecipientUserID: id,
		SubjectType: domain.NotificationSubjectUser, SubjectID: itoa(id),
		DedupeKey: "manual:1:" + itoa(id) + ":y", MessageText: "hello", Status: domain.NotificationSent,
		NextAttemptAt: now, ExpiresAt: now.Add(time.Hour), EventAt: now, CreatedAt: now, SentAt: &sent,
	})
	csrf = h.csrf()
	resp, body = h.requestForm(http.MethodPost, "/admin/notifications/3/retry", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("Sent retry = %d: %s", resp.StatusCode, body)
	}

	// An Officer cannot retry a manual message addressed to an Administrator.
	h.seedUser(t, "officer1", domain.RoleOfficer, false)
	adminID := h.userID(t, "admin")
	h.notifications.rows = append(h.notifications.rows, domain.DiscordNotification{
		NotificationID: 4, NotificationType: domain.NotificationManualMessage, RecipientUserID: adminID,
		SubjectType: domain.NotificationSubjectUser, SubjectID: itoa(adminID),
		DedupeKey: "manual:2:" + itoa(adminID) + ":z", MessageText: "hello", Status: domain.NotificationFailed,
		NextAttemptAt: now, ExpiresAt: now.Add(time.Hour), EventAt: now, CreatedAt: now,
	})
	h.loginAs(t, "officer1")
	csrf = h.csrf()
	resp, _ = h.requestForm(http.MethodPost, "/admin/notifications/4/retry", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("officer retry of an administrator message = %d, want 403", resp.StatusCode)
	}
}

func TestManualMessageIgnoresBrowserDiscordIdentifiers(t *testing.T) {
	h, id := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())
	nonce := h.messageNonce(t)

	csrf := h.csrf()
	resp, body := h.requestForm(http.MethodPost, "/admin/users/"+itoa(id)+"/discord/message", csrf,
		url.Values{
			"csrf_token":    {csrf},
			"nonce":         {nonce},
			"message":       {"hello"},
			"discordUserId": {"999999999999999999"},
			"channelId":     {"888888888888888888"},
			"webhookUrl":    {"https://discord.com/api/webhooks/x"},
		}, "text/html")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("queue = %d: %s", resp.StatusCode, body)
	}
	if len(h.notifications.rows) != 1 {
		t.Fatalf("rows = %d", len(h.notifications.rows))
	}
	row := h.notifications.rows[0]
	if row.RecipientUserID != id || row.DiscordUserID != "" || row.DiscordChannelID != "" {
		t.Fatalf("browser identifiers influenced the row: %+v", row)
	}
	if row.DedupeKey != "manual:1:"+itoa(id)+":"+nonce {
		t.Fatalf("dedupe key = %q", row.DedupeKey)
	}
}

func TestNotificationSettingsRedactAndCheckBot(t *testing.T) {
	h, _ := notificationFixture(t)
	h.saveSettings(t, notificationSettingsPayload())

	_, body := h.request(http.MethodGet, "/api/v1/settings", "", nil, "application/json")
	if strings.Contains(string(body), "bot-token") {
		t.Fatalf("settings API leaked the bot token: %s", body)
	}
	if !strings.Contains(string(body), `"key":"DiscordBotToken"`) ||
		!strings.Contains(string(body), `"isSecret":true`) {
		t.Fatalf("bot token is not returned as a redacted secret: %s", body)
	}

	_, page := h.request(http.MethodGet, "/admin/settings", "", nil, "text/html")
	if strings.Contains(string(page), "bot-token") {
		t.Fatalf("settings page leaked the bot token: %s", page)
	}
	for _, want := range []string{"Discord notifications", "Status: <strong>Ready</strong>", "Check bot"} {
		if !strings.Contains(string(page), want) {
			t.Fatalf("settings page missing %q: %s", want, page)
		}
	}

	csrf := h.csrf()
	resp, _ := h.requestForm(http.MethodPost, "/admin/settings/discord/check", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/settings?discord=ready" {
		t.Fatalf("check bot = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}

	h.bot.guildErr = &domain.DiscordBotError{StatusCode: 404, Code: domain.NotificationCodeGuildNotFound}
	csrf = h.csrf()
	resp, _ = h.requestForm(http.MethodPost, "/admin/settings/discord/check", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	if resp.StatusCode != http.StatusSeeOther ||
		resp.Header.Get("Location") != "/admin/settings?discord=guild_not_found" {
		t.Fatalf("guild-not-found check = %d %q", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestPhase1ExposesNoNotificationJSONRoute(t *testing.T) {
	h := newHarness(t, false)
	for _, route := range h.router.Routes() {
		if strings.HasPrefix(route.Path, "/api/") &&
			strings.Contains(strings.ToLower(route.Path), "notification") {
			t.Fatalf("unexpected notification JSON route %s %s", route.Method, route.Path)
		}
	}
}

func TestRequestDetailTemplateRendersNotificationStates(t *testing.T) {
	// Parse through newViews so the shared header's guildName/guildLogoURL
	// functions exist, exactly as the router registers them.
	viewSet, err := newViews(web.Templates, nil)
	if err != nil {
		t.Fatalf("parse templates: %v", err)
	}
	render := func(data adminRequestDetailPageData) string {
		t.Helper()
		var buf bytes.Buffer
		if err := viewSet.templates.ExecuteTemplate(&buf, "admin_request_detail.html", data); err != nil {
			t.Fatalf("render: %v", err)
		}
		return buf.String()
	}
	base := adminRequestDetailPageData{pageData: pageData{Title: "Request", CSRF: "token"}}

	base.Notification = notificationPanelView{Show: true, Unavailable: true}
	if body := render(base); !strings.Contains(body, "Notification status is temporarily unavailable") {
		t.Fatalf("unavailable panel missing: %s", body)
	}

	base.Notification = notificationPanelView{Show: true, Public: true}
	if body := render(base); !strings.Contains(body, "a public request has no linked account") {
		t.Fatalf("public panel missing: %s", body)
	}

	base.Notification = notificationPanelView{Show: true, Pending: true, PendingReady: true}
	if body := render(base); !strings.Contains(body, "will be queued when this request is decided") {
		t.Fatalf("pending panel missing: %s", body)
	}

	base.Notification = notificationPanelView{Show: true, EnqueueFailed: true}
	if body := render(base); !strings.Contains(body, "could not be queued for this decision") {
		t.Fatalf("enqueue-failed panel missing: %s", body)
	}

	base.Notification = notificationPanelView{Show: true, HasRow: true, Row: notificationRowView{
		ID: 5, Status: "Failed", Type: "REQUEST_APPROVED", When: "2026-11-30 18:04 UTC",
		Detail: "Discord would not deliver to this recipient (HTTP 403)", Attempts: 6,
		CanRetry: true, RetryAction: "/admin/notifications/5/retry",
	}}
	body := render(base)
	for _, want := range []string{"Retry delivery", "/admin/notifications/5/retry", "recipient"} {
		if !strings.Contains(body, want) {
			t.Fatalf("failed panel missing %q: %s", want, body)
		}
	}
	base.Notification = notificationPanelView{Show: true}
	if body := render(base); !strings.Contains(body, "No Discord notification was created") {
		t.Fatalf("no-intent panel missing: %s", body)
	}
}
