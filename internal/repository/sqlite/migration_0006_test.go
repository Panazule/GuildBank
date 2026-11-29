package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// TestOpenDkpRosterMigration applies 0006 to a populated database. The migration
// is additive: the cache starts empty with one "never refreshed" sync row, the
// three settings are seeded, and every pre-existing account, character and
// session row survives.
func TestOpenDkpRosterMigration(t *testing.T) {
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "guildbank.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	for version, name := range []string{
		"migrations/0001_phase1.sql",
		"migrations/0002_user_roles.sql",
		"migrations/0003_user_profiles.sql",
		"migrations/0004_self_registration.sql",
		"migrations/0005_password_capability.sql",
	} {
		body, err := migrationFiles.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if err := store.applyMigration(ctx, version+1, string(body)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}

	now := formatTime(time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC))
	userID := insertUserForTest(t, store, "Keeper", domain.RoleAdmin, false)
	for _, character := range []struct{ name, created string }{
		{"Aragorn", now},
		{"Bilbo", now},
	} {
		if _, err := store.DB().Exec(`
			INSERT INTO UserCharacters (UserID, CharacterName, CreatedAt, CreatedBy)
			VALUES (?, ?, ?, 'test')`, userID, character.name, character.created); err != nil {
			t.Fatalf("insert character %s: %v", character.name, err)
		}
	}
	if _, err := store.DB().Exec(`
		INSERT INTO Sessions (SessionID, TokenHash, UserID, CreatedAt, LastAccessed,
		                      ExpiresAt, AbsoluteExpiresAt)
		VALUES ('s1', 'h1', ?, ?, ?, ?, ?)`,
		userID, now, now, now, now); err != nil {
		t.Fatalf("insert session: %v", err)
	}

	version, err := store.Migrate(ctx)
	if err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if want := latestSchemaVersion(t); version != want {
		t.Fatalf("version = %d, want %d", version, want)
	}

	for _, table := range []string{"OpenDkpRoster", "OpenDkpRosterSync"} {
		var n int
		if err := store.DB().QueryRowContext(ctx,
			`SELECT COUNT(1) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&n); err != nil {
			t.Fatalf("inspect %s: %v", table, err)
		}
		if n != 1 {
			t.Fatalf("table %s missing", table)
		}
	}

	var rosterRows int
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(1) FROM OpenDkpRoster`).Scan(&rosterRows); err != nil {
		t.Fatalf("count roster: %v", err)
	}
	if rosterRows != 0 {
		t.Fatalf("roster rows = %d, want 0 on a fresh migration", rosterRows)
	}

	var (
		syncRows    int
		characterCt int
		lastError   *string
	)
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(1), MAX(CharacterCount), MAX(LastErrorCode) FROM OpenDkpRosterSync`).
		Scan(&syncRows, &characterCt, &lastError); err != nil {
		t.Fatalf("read sync row: %v", err)
	}
	if syncRows != 1 || characterCt != 0 || lastError != nil {
		t.Fatalf("sync row = rows %d, count %d, error %v", syncRows, characterCt, lastError)
	}

	settings, err := store.ListSettings(ctx)
	if err != nil {
		t.Fatalf("ListSettings: %v", err)
	}
	values := map[string]string{}
	for _, row := range settings {
		values[row.Key] = row.Value
	}
	if values["OpenDkpEnabled"] != "false" {
		t.Fatalf("OpenDkpEnabled = %q", values["OpenDkpEnabled"])
	}
	if values["OpenDkpRosterUrl"] != "https://api.opendkp.com/clients/aeternus/characters" {
		t.Fatalf("OpenDkpRosterUrl = %q", values["OpenDkpRosterUrl"])
	}
	if values["OpenDkpRosterRefreshHours"] != "24" {
		t.Fatalf("OpenDkpRosterRefreshHours = %q", values["OpenDkpRosterRefreshHours"])
	}

	// Nothing cascaded: the account, both names and the session are intact.
	var characters, sessions int
	if err := store.DB().QueryRowContext(ctx,
		`SELECT COUNT(1) FROM UserCharacters WHERE UserID = ?`, userID).Scan(&characters); err != nil {
		t.Fatalf("count characters: %v", err)
	}
	if err := store.DB().QueryRowContext(ctx, `SELECT COUNT(1) FROM Sessions`).Scan(&sessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if characters != 2 || sessions != 1 {
		t.Fatalf("after migration characters = %d, sessions = %d; want 2 and 1", characters, sessions)
	}
	if _, err := store.GetUserByID(ctx, userID); err != nil {
		t.Fatalf("user lost: %v", err)
	}

	// The primary key is case-insensitive, and the singleton CHECK holds.
	if _, err := store.DB().Exec(
		`INSERT INTO OpenDkpRoster (CharacterName) VALUES ('Geezeer')`); err != nil {
		t.Fatalf("insert Geezeer: %v", err)
	}
	if _, err := store.DB().Exec(
		`INSERT INTO OpenDkpRoster (CharacterName) VALUES ('geezeer')`); err == nil {
		t.Fatal("the NOCASE primary key accepted a case-duplicate")
	}
	if _, err := store.DB().Exec(
		`INSERT INTO OpenDkpRosterSync (SingletonId) VALUES (2)`); err == nil {
		t.Fatal("the singleton CHECK accepted a second sync row")
	}
	// Level is display-only and has no invented game-cap constraint.
	if _, err := store.DB().Exec(
		`UPDATE OpenDkpRoster SET Level = 250 WHERE CharacterName = 'Geezeer'`); err != nil {
		t.Fatalf("Level = 250 rejected: %v", err)
	}

	version, err = store.Migrate(ctx)
	if err != nil || version != latestSchemaVersion(t) {
		t.Fatalf("second Migrate = %d, %v", version, err)
	}
}
