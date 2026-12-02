package service

import (
	"context"
	"net/url"
	"testing"
)

// TestInviteURLIsTheDiscordProvidedInstallLink pins the bot invite link to the
// client ID alone. Discord's own Installation page hands out exactly this link
// and applies the scopes and permissions configured there, so GuildBank must
// not add its own: a constant in the binary would silently override the portal
// and let the two drift apart.
func TestInviteURLIsTheDiscordProvidedInstallLink(t *testing.T) {
	const clientID = "123456789012345678"
	cfg := NotificationConfig{BotClientID: clientID}

	got := cfg.InviteURL()
	want := "https://discord.com/oauth2/authorize?client_id=" + clientID
	if got != want {
		t.Fatalf("InviteURL = %q, want %q", got, want)
	}
	target, err := url.Parse(got)
	if err != nil {
		t.Fatalf("InviteURL does not parse: %v", err)
	}
	if target.Scheme != "https" || target.Host != "discord.com" || target.Path != "/oauth2/authorize" {
		t.Fatalf("InviteURL target = %s, want the Discord authorize endpoint", got)
	}
	query := target.Query()
	if query.Get("client_id") != clientID {
		t.Fatalf("client_id = %q, want %q", query.Get("client_id"), clientID)
	}
	for _, parameter := range []string{"scope", "permissions", "guild_id", "disable_guild_select"} {
		if query.Has(parameter) {
			t.Fatalf("InviteURL carries %s=%q; the portal's Installation page owns it", parameter, query.Get(parameter))
		}
	}
}

// TestInviteURLNeedsAConfiguredClientID keeps the settings page from rendering
// an authorize link that Discord would only reject.
func TestInviteURLNeedsAConfiguredClientID(t *testing.T) {
	if got := (NotificationConfig{}).InviteURL(); got != "" {
		t.Fatalf("InviteURL without a client ID = %q, want empty", got)
	}
}

// TestNotificationStatusShowsThePortalInviteLink proves the settings block
// carries the link unchanged, so the rendered page cannot show a different
// invite from the one the operator sees in the Developer Portal.
func TestNotificationStatusShowsThePortalInviteLink(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)

	view := svc.Status(context.Background())
	if view.BotClientID != "123456789012345678" {
		t.Fatalf("status BotClientID = %q", view.BotClientID)
	}
	if want := "https://discord.com/oauth2/authorize?client_id=123456789012345678"; view.InviteURL != want {
		t.Fatalf("status InviteURL = %q, want %q", view.InviteURL, want)
	}
}
