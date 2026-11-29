package domain

import "time"

// RosterEntry is one cached roster row. ClassName, Level and RankLabel are
// display-only (OQ-1) and nullable; User is deliberately absent (D-ODK-3).
type RosterEntry struct {
	Name               string
	OpenDkpCharacterID *int64
	ClassName          *string
	Level              *int
	RankLabel          *string
}

// RosterCharacter is one cached roster row joined to its GuildBank claim. The
// account and Discord columns are blank when the name is unclaimed or the owning
// account has not linked Discord. It is a read-only projection for the Officer
// character list; no ownership rule is derived from it.
type RosterCharacter struct {
	Name            string
	AccountName     string
	DiscordLinked   bool
	DiscordUserName string
	ClassName       *string
	Level           *int
	RankLabel       *string
}

// RosterSyncState is the single diagnostics row.
type RosterSyncState struct {
	LastAttemptAt  *time.Time
	LastSuccessAt  *time.Time
	CharacterCount int
	SkippedCount   int
	DuplicateCount int
	LastErrorCode  string
	LastErrorAt    *time.Time
	SourceURL      string
	ETag           string
}

// Normalised roster failure codes. They are the only representation of a failed
// refresh that leaves the synchronisation path: the provider body, a status line
// and any response excerpt stay in memory for a DEBUG log line at most.
const (
	RosterErrorDisabled      = "disabled"
	RosterErrorUnreachable   = "unreachable"
	RosterErrorTimeout       = "timeout"
	RosterErrorNotFound      = "http_404"
	RosterErrorRateLimited   = "http_429"
	RosterErrorServer        = "http_5xx"
	RosterErrorClient        = "http_4xx"
	RosterErrorInvalidJSON   = "invalid_json"
	RosterErrorTooLarge      = "too_large"
	RosterErrorEmptyRoster   = "empty_roster"
	RosterErrorShapeMismatch = "shape_mismatch"
	RosterErrorStore         = "store_error"
	RosterErrorSkippedCap    = "datalist_capped"
)
