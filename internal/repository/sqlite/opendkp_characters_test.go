package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

func rosterEntry(name string) domain.RosterEntry {
	return domain.RosterEntry{Name: name}
}

func rosterSync(at time.Time, source, etag string, skipped int) domain.RosterSyncState {
	return domain.RosterSyncState{
		LastAttemptAt: &at, LastSuccessAt: &at, SourceURL: source, ETag: etag, SkippedCount: skipped,
	}
}

func TestReplaceRosterSwapsSnapshot(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	first := []domain.RosterEntry{rosterEntry("Aragorn"), rosterEntry("Bilbo")}
	if err := store.ReplaceRoster(ctx, first, rosterSync(now, "https://one.example/roster", `"v1"`, 1)); err != nil {
		t.Fatalf("first ReplaceRoster: %v", err)
	}
	second := []domain.RosterEntry{rosterEntry("Celeborn")}
	if err := store.ReplaceRoster(ctx, second, rosterSync(now.Add(time.Hour), "https://two.example/roster", `"v2"`, 3)); err != nil {
		t.Fatalf("second ReplaceRoster: %v", err)
	}

	names, err := store.ListRosterNames(ctx, 10)
	if err != nil {
		t.Fatalf("ListRosterNames: %v", err)
	}
	if len(names) != 1 || names[0] != "Celeborn" {
		t.Fatalf("names = %v, want [Celeborn]", names)
	}
	state, err := store.RosterSyncStatus(ctx)
	if err != nil {
		t.Fatalf("RosterSyncStatus: %v", err)
	}
	if state.CharacterCount != 1 || state.DuplicateCount != 0 || state.SkippedCount != 3 {
		t.Fatalf("counts = %+v", state)
	}
	if state.ETag != `"v2"` || state.SourceURL != "https://two.example/roster" {
		t.Fatalf("sync attribution = %+v", state)
	}
	if state.LastSuccessAt == nil || !state.LastSuccessAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("LastSuccessAt = %v", state.LastSuccessAt)
	}
}

// TestReplaceRosterRollsBack forces the late sync upsert to fail and asserts the
// previous snapshot and sync row are intact. A duplicate name is deliberately
// not used: INSERT OR IGNORE counts it instead of failing, which is the
// behaviour TestRosterCaseDuplicatesCollapse pins.
func TestReplaceRosterRollsBack(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	previous := []domain.RosterEntry{rosterEntry("Aragorn"), rosterEntry("Bilbo")}
	if err := store.ReplaceRoster(ctx, previous, rosterSync(now, "https://one.example/roster", `"v1"`, 0)); err != nil {
		t.Fatalf("seed ReplaceRoster: %v", err)
	}
	if _, err := store.DB().Exec(`
		CREATE TRIGGER fail_roster_sync BEFORE INSERT ON OpenDkpRosterSync
		BEGIN SELECT RAISE(ABORT, 'forced failure'); END`); err != nil {
		t.Fatalf("create trigger: %v", err)
	}

	next := []domain.RosterEntry{rosterEntry("Celeborn")}
	err := store.ReplaceRoster(ctx, next, rosterSync(now.Add(time.Hour), "https://two.example/roster", `"v2"`, 0))
	if err == nil {
		t.Fatal("ReplaceRoster succeeded despite the forced sync failure")
	}

	names, err := store.ListRosterNames(ctx, 10)
	if err != nil {
		t.Fatalf("ListRosterNames: %v", err)
	}
	if len(names) != 2 || names[0] != "Aragorn" || names[1] != "Bilbo" {
		t.Fatalf("snapshot after rollback = %v", names)
	}
	state, err := store.RosterSyncStatus(ctx)
	if err != nil {
		t.Fatalf("RosterSyncStatus: %v", err)
	}
	if state.CharacterCount != 2 || state.ETag != `"v1"` || state.SourceURL != "https://one.example/roster" {
		t.Fatalf("sync row after rollback = %+v", state)
	}
}

func TestRosterCaseDuplicatesCollapse(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	entries := []domain.RosterEntry{rosterEntry("Aragorn"), rosterEntry("ARAGORN"), rosterEntry("aragorn")}
	if err := store.ReplaceRoster(ctx, entries, rosterSync(now, "https://one.example/roster", "", 0)); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}
	names, err := store.ListRosterNames(ctx, 10)
	if err != nil {
		t.Fatalf("ListRosterNames: %v", err)
	}
	if len(names) != 1 || names[0] != "Aragorn" {
		t.Fatalf("names = %v, want the first spelling only", names)
	}
	state, err := store.RosterSyncStatus(ctx)
	if err != nil {
		t.Fatalf("RosterSyncStatus: %v", err)
	}
	if state.CharacterCount != 1 || state.DuplicateCount != 2 {
		t.Fatalf("counts = %+v, want count 1 and duplicates 2", state)
	}
}

func TestListRosterNamesRespectsLimit(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	entries := []domain.RosterEntry{rosterEntry("Celeborn"), rosterEntry("Aragorn"), rosterEntry("Bilbo")}
	if err := store.ReplaceRoster(ctx, entries, rosterSync(now, "https://one.example/roster", "", 0)); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}
	names, err := store.ListRosterNames(ctx, 2)
	if err != nil {
		t.Fatalf("ListRosterNames(2): %v", err)
	}
	if len(names) != 2 || names[0] != "Aragorn" || names[1] != "Bilbo" {
		t.Fatalf("limit 2 = %v", names)
	}
	// A non-positive limit is clamped, not treated as unlimited.
	all, err := store.ListRosterNames(ctx, 0)
	if err != nil {
		t.Fatalf("ListRosterNames(0): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("clamped limit returned %d names, want 3", len(all))
	}
}

func TestListRosterNamesExcludesRegistered(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	userID := insertUserForTest(t, store, "member1", domain.RoleMember, false)
	if _, err := store.AddCharacter(ctx, userID, "Aragorn", now, "member1"); err != nil {
		t.Fatalf("AddCharacter: %v", err)
	}
	entries := []domain.RosterEntry{rosterEntry("Aragorn"), rosterEntry("Bilbo")}
	if err := store.ReplaceRoster(ctx, entries, rosterSync(now, "https://one.example/roster", "", 0)); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}
	names, err := store.ListRosterNames(ctx, 10)
	if err != nil {
		t.Fatalf("ListRosterNames: %v", err)
	}
	if len(names) != 1 || names[0] != "Bilbo" {
		t.Fatalf("names = %v, want only the unclaimed Bilbo", names)
	}
}

func TestListRosterCharactersJoinsClaimsAndDiscord(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	linkedID := insertUserForTest(t, store, "member1", domain.RoleMember, false)
	plainID := insertUserForTest(t, store, "member2", domain.RoleMember, false)
	if _, err := store.DB().Exec(`
		UPDATE Users SET DiscordUserID = ?, DiscordUserName = ? WHERE UserID = ?`,
		"123456789012345678", "keldor", linkedID); err != nil {
		t.Fatalf("seed discord identity: %v", err)
	}
	if _, err := store.AddCharacter(ctx, linkedID, "Aragorn", now, "member1"); err != nil {
		t.Fatalf("AddCharacter(Aragorn): %v", err)
	}
	if _, err := store.AddCharacter(ctx, plainID, "Bilbo", now, "member2"); err != nil {
		t.Fatalf("AddCharacter(Bilbo): %v", err)
	}

	className, rank := "Ranger", "Raider"
	level := 60
	entries := []domain.RosterEntry{
		{Name: "Celeborn", ClassName: &className, Level: &level, RankLabel: &rank},
		rosterEntry("Bilbo"),
		rosterEntry("Aragorn"),
	}
	if err := store.ReplaceRoster(ctx, entries, rosterSync(now, "https://one.example/roster", "", 0)); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}

	characters, err := store.ListRosterCharacters(ctx)
	if err != nil {
		t.Fatalf("ListRosterCharacters: %v", err)
	}
	if len(characters) != 3 {
		t.Fatalf("characters = %+v, want 3 rows", characters)
	}
	byName := make(map[string]domain.RosterCharacter, len(characters))
	for _, character := range characters {
		byName[character.Name] = character
	}
	aragorn := byName["Aragorn"]
	if aragorn.AccountName != "member1" || !aragorn.DiscordLinked || aragorn.DiscordUserName != "keldor" {
		t.Fatalf("Aragorn = %+v", aragorn)
	}
	bilbo := byName["Bilbo"]
	if bilbo.AccountName != "member2" || bilbo.DiscordLinked || bilbo.DiscordUserName != "" {
		t.Fatalf("Bilbo = %+v", bilbo)
	}
	celeborn := byName["Celeborn"]
	if celeborn.AccountName != "" || celeborn.DiscordLinked || celeborn.DiscordUserName != "" {
		t.Fatalf("Celeborn = %+v", celeborn)
	}
	if celeborn.ClassName == nil || *celeborn.ClassName != "Ranger" ||
		celeborn.Level == nil || *celeborn.Level != 60 ||
		celeborn.RankLabel == nil || *celeborn.RankLabel != "Raider" {
		t.Fatalf("Celeborn cache fields = %+v", celeborn)
	}
	// Names are case-insensitive for the claim join.
	if _, err := store.DB().Exec(`UPDATE UserCharacters SET CharacterName = 'ARAGORN' WHERE CharacterName = 'Aragorn'`); err != nil {
		t.Fatalf("uppercase claim: %v", err)
	}
	characters, err = store.ListRosterCharacters(ctx)
	if err != nil {
		t.Fatalf("ListRosterCharacters after uppercase: %v", err)
	}
	for _, character := range characters {
		if character.Name == "Aragorn" && character.AccountName != "member1" {
			t.Fatalf("uppercase claim did not join: %+v", character)
		}
	}
}

func TestMarkRosterAttemptKeepsCounts(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	entries := []domain.RosterEntry{rosterEntry("Aragorn"), rosterEntry("Bilbo")}
	if err := store.ReplaceRoster(ctx, entries, rosterSync(now, "https://one.example/roster", `"v1"`, 0)); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}

	failedAt := now.Add(time.Hour)
	if err := store.MarkRosterAttempt(ctx, failedAt, domain.RosterErrorUnreachable, "https://one.example/roster"); err != nil {
		t.Fatalf("MarkRosterAttempt(failure): %v", err)
	}
	state, err := store.RosterSyncStatus(ctx)
	if err != nil {
		t.Fatalf("RosterSyncStatus: %v", err)
	}
	if state.CharacterCount != 2 || state.ETag != `"v1"` {
		t.Fatalf("failure changed the snapshot metadata: %+v", state)
	}
	if state.LastErrorCode != domain.RosterErrorUnreachable || state.LastErrorAt == nil ||
		!state.LastErrorAt.Equal(failedAt) {
		t.Fatalf("failure was not recorded: %+v", state)
	}

	notModifiedAt := now.Add(2 * time.Hour)
	if err := store.MarkRosterAttempt(ctx, notModifiedAt, "", "https://one.example/roster"); err != nil {
		t.Fatalf("MarkRosterAttempt(304): %v", err)
	}
	state, err = store.RosterSyncStatus(ctx)
	if err != nil {
		t.Fatalf("RosterSyncStatus: %v", err)
	}
	if state.LastErrorCode != "" || state.LastErrorAt != nil {
		t.Fatalf("304 did not clear the failure: %+v", state)
	}
	if state.LastSuccessAt == nil || !state.LastSuccessAt.Equal(notModifiedAt) {
		t.Fatalf("LastSuccessAt = %v", state.LastSuccessAt)
	}
	if state.CharacterCount != 2 || state.ETag != `"v1"` {
		t.Fatalf("304 changed the snapshot metadata: %+v", state)
	}
}

func TestRosterRowsSurviveUserLifecycle(t *testing.T) {
	store := migratedStore(t)
	ctx := context.Background()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	userID := insertUserForTest(t, store, "member1", domain.RoleMember, false)
	entries := []domain.RosterEntry{rosterEntry("Aragorn")}
	if err := store.ReplaceRoster(ctx, entries, rosterSync(now, "https://one.example/roster", "", 0)); err != nil {
		t.Fatalf("ReplaceRoster: %v", err)
	}
	if err := store.DeleteUser(ctx, userID, adminActorForTest()); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	names, err := store.ListRosterNames(ctx, 10)
	if err != nil {
		t.Fatalf("ListRosterNames: %v", err)
	}
	if len(names) != 1 || !strings.EqualFold(names[0], "Aragorn") {
		t.Fatalf("roster after user deletion = %v", names)
	}
}
