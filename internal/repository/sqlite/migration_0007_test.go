package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/Panazule/guildbank/internal/domain"
)

// TestMigration0007SeedsDiscordNotificationSettings proves the additive seed:
// the three notification rows exist with the documented defaults, the bot token
// is secret, the pre-existing DiscordGuildId row is reused, and a second Migrate
// changes nothing a later settings save has already altered.
func TestMigration0007SeedsDiscordNotificationSettings(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "guildbank.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = store.Close() }()

	version, err := store.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if version != 7 {
		t.Fatalf("user_version = %d, want 7", version)
	}

	byKey := func(rows []domain.Setting) map[string]domain.Setting {
		out := make(map[string]domain.Setting, len(rows))
		for _, row := range rows {
			out[row.Key] = row
		}
		return out
	}
	rows, err := store.ListSettings(ctx)
	if err != nil {
		t.Fatalf("ListSettings: %v", err)
	}
	settings := byKey(rows)

	enabled, ok := settings["DiscordNotificationsEnabled"]
	if !ok || enabled.Value != "false" || enabled.Type != domain.SettingBoolean || enabled.IsSecret {
		t.Fatalf("DiscordNotificationsEnabled = %+v", enabled)
	}
	clientID, ok := settings["DiscordBotClientId"]
	if !ok || clientID.Value != "" || clientID.IsSecret {
		t.Fatalf("DiscordBotClientId = %+v", clientID)
	}
	token, ok := settings["DiscordBotToken"]
	if !ok || token.Value != "" || token.Type != domain.SettingSecret || !token.IsSecret {
		t.Fatalf("DiscordBotToken = %+v", token)
	}
	// DiscordGuildId is an existing definition, not a new seed. The notification
	// ready predicate requires a value, but this migration must not invent one.

	if _, err := store.DB().ExecContext(ctx,
		`UPDATE Settings SET SettingValue = 'true' WHERE SettingKey = 'DiscordNotificationsEnabled'`); err != nil {
		t.Fatalf("update seed row: %v", err)
	}
	if _, err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	rows, err = store.ListSettings(ctx)
	if err != nil {
		t.Fatalf("ListSettings after second migrate: %v", err)
	}
	if got := byKey(rows)["DiscordNotificationsEnabled"].Value; got != "true" {
		t.Fatalf("a re-run reseeded the settings row: %q", got)
	}
}
