package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// rosterNameDefaultLimit mirrors service.RosterDatalistCap plus one, so a caller
// that supplies no limit cannot accidentally read the whole table. The repository
// does not import the service package.
const rosterNameDefaultLimit = 5001

// ListRosterNames returns the cached roster names that no account has claimed,
// ordered case-insensitively. Both comparisons use the NOCASE collation, so
// ux_user_characters_name serves the exclusion and no LOWER() call is needed.
func (s *Store) ListRosterNames(ctx context.Context, limit int) ([]string, error) {
	if limit <= 0 {
		limit = rosterNameDefaultLimit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.CharacterName
		FROM OpenDkpRoster r
		WHERE NOT EXISTS (SELECT 1 FROM UserCharacters uc
		                  WHERE uc.CharacterName = r.CharacterName)
		ORDER BY r.CharacterName COLLATE NOCASE
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list roster names: %w", err)
	}
	defer func() { _ = rows.Close() }()

	names := make([]string, 0, 64)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("sqlite: scan roster name: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list roster names: %w", err)
	}
	return names, nil
}

// ListRosterCharacters returns every cached roster row with its GuildBank claim,
// ordered case-insensitively by character name. The joins are read-only: an
// unclaimed name keeps its row with blank account columns, exactly as the
// suggestion list treats it. CharacterName comparisons are explicitly NOCASE
// because the UserCharacters column itself carries no collation.
func (s *Store) ListRosterCharacters(ctx context.Context) ([]domain.RosterCharacter, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT r.CharacterName, u.UserName, u.DiscordUserID, u.DiscordUserName,
		       r.ClassName, r.Level, r.RankLabel
		FROM OpenDkpRoster r
		LEFT JOIN UserCharacters uc
		       ON uc.CharacterName = r.CharacterName COLLATE NOCASE
		LEFT JOIN Users u ON u.UserID = uc.UserID
		ORDER BY r.CharacterName COLLATE NOCASE`)
	if err != nil {
		return nil, fmt.Errorf("sqlite: list roster characters: %w", err)
	}
	defer func() { _ = rows.Close() }()

	characters := make([]domain.RosterCharacter, 0, 64)
	for rows.Next() {
		var (
			character   domain.RosterCharacter
			account     sql.NullString
			discordID   sql.NullString
			discordName sql.NullString
			className   sql.NullString
			level       sql.NullInt64
			rankLabel   sql.NullString
		)
		if err := rows.Scan(&character.Name, &account, &discordID, &discordName,
			&className, &level, &rankLabel); err != nil {
			return nil, fmt.Errorf("sqlite: scan roster character: %w", err)
		}
		if account.Valid {
			character.AccountName = account.String
		}
		character.DiscordLinked = discordID.Valid && discordID.String != ""
		if character.DiscordLinked && discordName.Valid {
			character.DiscordUserName = discordName.String
		}
		if className.Valid {
			value := className.String
			character.ClassName = &value
		}
		if level.Valid {
			value := int(level.Int64)
			character.Level = &value
		}
		if rankLabel.Valid {
			value := rankLabel.String
			character.RankLabel = &value
		}
		characters = append(characters, character)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("sqlite: list roster characters: %w", err)
	}
	return characters, nil
}

// ReplaceRoster swaps the whole snapshot in one transaction and records the
// successful sync. Any failure before Commit leaves the previous snapshot and
// the previous sync row untouched.
func (s *Store) ReplaceRoster(ctx context.Context, entries []domain.RosterEntry,
	sync domain.RosterSyncState) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("sqlite: begin roster swap: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM OpenDkpRoster`); err != nil {
		return fmt.Errorf("sqlite: clear roster: %w", err)
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT OR IGNORE INTO OpenDkpRoster
		    (CharacterName, OpenDkpCharacterId, ClassName, Level, RankLabel)
		VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("sqlite: prepare roster insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	inserted := 0
	for _, entry := range entries {
		res, err := stmt.ExecContext(ctx, entry.Name, entry.OpenDkpCharacterID,
			entry.ClassName, entry.Level, entry.RankLabel)
		if err != nil {
			return fmt.Errorf("sqlite: insert roster row: %w", err)
		}
		n, affectedErr := res.RowsAffected()
		if affectedErr != nil {
			return fmt.Errorf("sqlite: roster rows affected: %w", affectedErr)
		}
		inserted += int(n)
	}
	duplicate := len(entries) - inserted
	return s.finishRosterSwap(ctx, tx, sync, inserted, duplicate)
}

// finishRosterSwap writes the successful sync row and commits the transaction.
// CharacterCount is the number of rows actually inserted, so a case-duplicate is
// not reported as something a member can be offered twice.
func (s *Store) finishRosterSwap(ctx context.Context, tx *sql.Tx, sync domain.RosterSyncState,
	inserted, duplicate int) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO OpenDkpRosterSync
		    (SingletonId, LastAttemptAt, LastSuccessAt, CharacterCount, SkippedCount,
		     DuplicateCount, LastErrorCode, LastErrorAt, SourceUrl, ETag)
		VALUES (1, ?, ?, ?, ?, ?, NULL, NULL, ?, ?)
		ON CONFLICT (SingletonId) DO UPDATE SET
		    LastAttemptAt  = excluded.LastAttemptAt,
		    LastSuccessAt  = excluded.LastSuccessAt,
		    CharacterCount = excluded.CharacterCount,
		    SkippedCount   = excluded.SkippedCount,
		    DuplicateCount = excluded.DuplicateCount,
		    LastErrorCode  = NULL,
		    LastErrorAt    = NULL,
		    SourceUrl      = excluded.SourceUrl,
		    ETag           = excluded.ETag`,
		nullableString(sync.LastAttemptAt), nullableString(sync.LastSuccessAt),
		inserted, sync.SkippedCount, duplicate, nullString(sync.SourceURL),
		nullString(sync.ETag)); err != nil {
		return fmt.Errorf("sqlite: record roster sync: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("sqlite: commit roster swap: %w", err)
	}
	return nil
}

// RosterSyncStatus reads the singleton diagnostics row. The seed row means
// ErrNoRows is only possible on a schema that was never migrated.
func (s *Store) RosterSyncStatus(ctx context.Context) (domain.RosterSyncState, error) {
	var (
		lastAttempt, lastSuccess, lastError sql.NullString
		lastErrorAt                         sql.NullString
		source, etag                        sql.NullString
		state                               domain.RosterSyncState
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT LastAttemptAt, LastSuccessAt, CharacterCount, SkippedCount,
		       DuplicateCount, LastErrorCode, LastErrorAt, SourceUrl, ETag
		FROM OpenDkpRosterSync WHERE SingletonId = 1`).Scan(
		&lastAttempt, &lastSuccess, &state.CharacterCount, &state.SkippedCount,
		&state.DuplicateCount, &lastError, &lastErrorAt, &source, &etag)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.RosterSyncState{}, fmt.Errorf("sqlite: roster sync row is missing")
		}
		return domain.RosterSyncState{}, fmt.Errorf("sqlite: read roster sync: %w", err)
	}
	if state.LastAttemptAt, err = nullableTime(lastAttempt); err != nil {
		return domain.RosterSyncState{}, err
	}
	if state.LastSuccessAt, err = nullableTime(lastSuccess); err != nil {
		return domain.RosterSyncState{}, err
	}
	if state.LastErrorAt, err = nullableTime(lastErrorAt); err != nil {
		return domain.RosterSyncState{}, err
	}
	if lastError.Valid {
		state.LastErrorCode = lastError.String
	}
	if source.Valid {
		state.SourceURL = source.String
	}
	if etag.Valid {
		state.ETag = etag.String
	}
	return state, nil
}

// MarkRosterAttempt records one attempt without touching the cached snapshot or
// its counts. An empty code means the attempt succeeded without new data (304):
// the error columns are cleared and LastSuccessAt moves.
func (s *Store) MarkRosterAttempt(ctx context.Context, at time.Time, code, sourceURL string) error {
	code = strings.TrimSpace(code)
	var err error
	if code == "" {
		_, err = s.db.ExecContext(ctx, `
			UPDATE OpenDkpRosterSync
			SET LastAttemptAt = ?, LastSuccessAt = ?,
			    LastErrorCode = NULL, LastErrorAt = NULL
			WHERE SingletonId = 1`, formatTime(at), formatTime(at))
	} else {
		_, err = s.db.ExecContext(ctx, `
			UPDATE OpenDkpRosterSync
			SET LastAttemptAt = ?, LastErrorCode = ?, LastErrorAt = ?
			WHERE SingletonId = 1`, formatTime(at), code, formatTime(at))
	}
	if err != nil {
		return fmt.Errorf("sqlite: record roster attempt: %w", err)
	}
	return nil
}
