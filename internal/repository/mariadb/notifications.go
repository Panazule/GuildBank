package mariadb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

// notificationColumns is the explicit projection. SELECT * is never used: a
// column added by a later migration must be scanned deliberately.
const notificationColumns = `NotificationID, NotificationType, RecipientUserID,
	SubjectType, SubjectID, DedupeKey, MessageText,
	Status, AttemptCount, NextAttemptAt, ExpiresAt, LastAttemptAt, LastErrorCode,
	LastHTTPStatus, SentAt, DiscordUserID, DiscordChannelID, DiscordMessageID,
	CorrelationID, CreatedByUserID, CreatedByName, EventAt, CreatedAt`

// InsertNotification writes one queued intent. When audit is non-nil it is built
// with the generated NotificationID and inserted in the same transaction, so the
// queue row and NOTIFICATION_QUEUED never disagree after commit. A duplicate
// DedupeKey is reported as domain.ErrConflict; the caller treats that as an
// idempotent success.
func (s *Store) InsertNotification(ctx context.Context, n domain.DiscordNotification,
	audit func(notificationID int64) domain.AuditEntry) (int64, error) {
	if err := validateNotificationRow(n); err != nil {
		return 0, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, mapStoreError("begin notification insert", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx, `INSERT INTO DiscordNotification
		(NotificationType, RecipientUserID, SubjectType, SubjectID, DedupeKey, MessageText,
		 Status, AttemptCount, NextAttemptAt, ExpiresAt, LastErrorCode, LastHTTPStatus,
		 CorrelationID, CreatedByUserID, CreatedByName, EventAt, CreatedAt)
		VALUES (?,?,?,?,?,?,'Pending',0,?,?,NULL,NULL,?,?,?,?,?)`,
		string(n.NotificationType), n.RecipientUserID, string(n.SubjectType), n.SubjectID,
		n.DedupeKey, n.MessageText, n.NextAttemptAt.UTC(), n.ExpiresAt.UTC(),
		nullableString(n.CorrelationID), nullableInt64(n.CreatedByUserID),
		strings.TrimSpace(n.CreatedByName), n.EventAt.UTC(), n.CreatedAt.UTC())
	if err != nil {
		return 0, mapStoreError("insert notification", err)
	}
	notificationID, err := result.LastInsertId()
	if err != nil {
		return 0, mapStoreError("read notification id", err)
	}
	if audit != nil {
		if err := insertAudit(ctx, tx, []domain.AuditEntry{audit(notificationID)}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, mapStoreError("commit notification insert", err)
	}
	return notificationID, nil
}

// NotificationByID reads one row for the retry action.
func (s *Store) NotificationByID(ctx context.Context, id int64) (domain.DiscordNotification, error) {
	if id <= 0 {
		return domain.DiscordNotification{}, domain.ErrNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+notificationColumns+` FROM DiscordNotification WHERE NotificationID = ?`, id)
	return scanNotification(row)
}

// NotificationByDedupeKey resolves a replayed enqueue to the row the first
// attempt wrote.
func (s *Store) NotificationByDedupeKey(ctx context.Context, key string) (domain.DiscordNotification, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return domain.DiscordNotification{}, domain.ErrNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+notificationColumns+` FROM DiscordNotification WHERE DedupeKey = ?`, key)
	return scanNotification(row)
}

// LatestNotificationForSubject returns the newest row for one subject. Phase 1
// creates at most one decision notification per request.
func (s *Store) LatestNotificationForSubject(ctx context.Context,
	subjectType domain.NotificationSubjectType, subjectID string) (domain.DiscordNotification, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+notificationColumns+`
		FROM DiscordNotification
		WHERE SubjectType = ? AND SubjectID = ?
		ORDER BY CreatedAt DESC, NotificationID DESC LIMIT 1`, string(subjectType), subjectID)
	return scanNotification(row)
}

// RecentNotificationsForRecipient feeds the account panel. The limit is bounded
// so the read stays small.
func (s *Store) RecentNotificationsForRecipient(ctx context.Context,
	recipientUserID int64, limit int) ([]domain.DiscordNotification, error) {
	if recipientUserID <= 0 {
		return []domain.DiscordNotification{}, nil
	}
	if limit <= 0 || limit > 20 {
		limit = 5
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+notificationColumns+`
		FROM DiscordNotification WHERE RecipientUserID = ?
		ORDER BY CreatedAt DESC, NotificationID DESC LIMIT ?`, recipientUserID, limit)
	if err != nil {
		return nil, mapStoreError("list recipient notifications", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]domain.DiscordNotification, 0, limit)
	for rows.Next() {
		notification, err := scanNotification(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, notification)
	}
	if err := rows.Err(); err != nil {
		return nil, mapStoreError("read recipient notifications", err)
	}
	return out, nil
}

// NotificationQueueStats is the settings-page snapshot. It is informational only
// and never participates in /readyz.
func (s *Store) NotificationQueueStats(ctx context.Context) (domain.NotificationQueueStats, error) {
	var stats domain.NotificationQueueStats
	var pending, retrying, failed sql.NullInt64
	var lastSent sql.NullTime
	err := s.db.QueryRowContext(ctx, `SELECT
			COALESCE(SUM(Status = 'Pending' AND AttemptCount = 0), 0),
			COALESCE(SUM(Status = 'Pending' AND AttemptCount > 0), 0),
			COALESCE(SUM(Status = 'Failed'), 0),
			MAX(SentAt)
		FROM DiscordNotification`).Scan(&pending, &retrying, &failed, &lastSent)
	if err != nil {
		return domain.NotificationQueueStats{}, mapStoreError("read notification stats", err)
	}
	stats.Pending = int(pending.Int64)
	stats.Retrying = int(retrying.Int64)
	stats.Failed = int(failed.Int64)
	if lastSent.Valid {
		at := lastSent.Time.UTC()
		stats.LastSentAt = &at
	}
	return stats, nil
}

// ClaimNotification claims at most one due row and marks it Sending. The update
// commits before any Discord call, so a slow provider never holds a row lock.
// SKIP LOCKED is a cheap guard against an accidental second worker, not a
// multi-instance design.
func (s *Store) ClaimNotification(ctx context.Context, now time.Time) (domain.DiscordNotification, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.DiscordNotification{}, mapStoreError("begin notification claim", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `SELECT `+notificationColumns+`
		FROM DiscordNotification
		WHERE Status = 'Pending' AND NextAttemptAt <= ? AND ExpiresAt > ?
		ORDER BY NextAttemptAt, NotificationID
		LIMIT 1 FOR UPDATE SKIP LOCKED`, now.UTC(), now.UTC())
	notification, err := scanNotification(row)
	if err != nil {
		return domain.DiscordNotification{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE DiscordNotification SET Status = 'Sending' WHERE NotificationID = ?`,
		notification.NotificationID); err != nil {
		return domain.DiscordNotification{}, mapStoreError("mark notification sending", err)
	}
	if err := tx.Commit(); err != nil {
		return domain.DiscordNotification{}, mapStoreError("commit notification claim", err)
	}
	notification.Status = domain.NotificationSending
	return notification, nil
}

// ResetSendingNotifications returns every Sending row to Pending. Only a process
// restart can leave one behind, because there is no lease.
func (s *Store) ResetSendingNotifications(ctx context.Context) (int, error) {
	result, err := s.db.ExecContext(ctx,
		`UPDATE DiscordNotification SET Status = 'Pending' WHERE Status = 'Sending'`)
	if err != nil {
		return 0, mapStoreError("reset sending notifications", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, mapStoreError("read reset notification rows", err)
	}
	return int(affected), nil
}

// ExpireNotifications moves overdue Pending rows to Expired and returns them so
// one NOTIFICATION_SKIPPED (reason=expired) can be audited per row. It never
// calls Discord and runs even when the feature is disabled or paused.
func (s *Store) ExpireNotifications(ctx context.Context, now time.Time,
	audit func(domain.DiscordNotification) domain.AuditEntry) ([]domain.DiscordNotification, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, mapStoreError("begin notification expiry", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `SELECT `+notificationColumns+`
		FROM DiscordNotification
		WHERE Status = 'Pending' AND ExpiresAt <= ?
		ORDER BY NotificationID LIMIT 200 FOR UPDATE SKIP LOCKED`, now.UTC())
	if err != nil {
		return nil, mapStoreError("list expiring notifications", err)
	}
	expired := make([]domain.DiscordNotification, 0, 8)
	ids := make([]any, 0, 8)
	for rows.Next() {
		notification, err := scanNotification(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		expired = append(expired, notification)
		ids = append(ids, notification.NotificationID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, mapStoreError("read expiring notifications", err)
	}
	if err := rows.Close(); err != nil {
		return nil, mapStoreError("close expiring notifications", err)
	}
	if len(ids) == 0 {
		if err := tx.Commit(); err != nil {
			return nil, mapStoreError("commit notification expiry", err)
		}
		return expired, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := append([]any{domain.NotificationCodeExpired}, ids...)
	if _, err := tx.ExecContext(ctx, `UPDATE DiscordNotification
		SET Status = 'Expired', LastErrorCode = ?
		WHERE NotificationID IN (`+placeholders+`)`, args...); err != nil {
		return nil, mapStoreError("expire notifications", err)
	}
	if audit != nil {
		entries := make([]domain.AuditEntry, 0, len(expired))
		for _, row := range expired {
			row.Status = domain.NotificationExpired
			row.LastErrorCode = domain.NotificationCodeExpired
			entries = append(entries, audit(row))
		}
		if err := insertAudit(ctx, tx, entries); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, mapStoreError("commit notification expiry", err)
	}
	for i := range expired {
		expired[i].Status = domain.NotificationExpired
		expired[i].LastErrorCode = domain.NotificationCodeExpired
	}
	return expired, nil
}

// UpdateNotification applies one delivery transition and, when supplied, its
// audit row in the same transaction. ExpectedStatus guards a concurrent officer
// retry: the update affects no row and reports ErrConflict instead.
func (s *Store) UpdateNotification(ctx context.Context, update service.NotificationUpdate) error {
	if update.NotificationID <= 0 {
		return domain.ErrNotFound
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return mapStoreError("begin notification update", err)
	}
	defer func() { _ = tx.Rollback() }()

	query := `UPDATE DiscordNotification SET
			Status = ?, AttemptCount = ?, NextAttemptAt = ?, LastAttemptAt = ?,
			LastErrorCode = ?, LastHTTPStatus = ?, SentAt = ?,
			DiscordUserID = ?, DiscordChannelID = ?, DiscordMessageID = ?
		WHERE NotificationID = ?`
	args := []any{string(update.Status), update.AttemptCount, update.NextAttemptAt.UTC(),
		nullableNotificationTime(update.LastAttemptAt), nullableString(update.LastErrorCode),
		nullableHTTPStatus(update.LastHTTPStatus), nullableNotificationTime(update.SentAt),
		nullableString(update.DiscordUserID), nullableString(update.DiscordChannelID),
		nullableString(update.DiscordMessageID), update.NotificationID}
	if update.ExpectedStatus != "" {
		query += ` AND Status = ?`
		args = append(args, string(update.ExpectedStatus))
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return mapStoreError("update notification", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return mapStoreError("read updated notification rows", err)
	}
	if affected != 1 {
		return fmt.Errorf("%w: the notification changed since it was read", domain.ErrConflict)
	}
	if update.Audit != nil {
		if err := insertAudit(ctx, tx, []domain.AuditEntry{*update.Audit}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return mapStoreError("commit notification update", err)
	}
	return nil
}

// PurgeNotifications deletes one bounded batch of terminal rows older than the
// cutoff. Retention is a code constant and Pending/Sending rows are never
// purged, however old.
func (s *Store) PurgeNotifications(ctx context.Context, terminalBefore time.Time, limit int) (int, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	result, err := s.db.ExecContext(ctx, `DELETE FROM DiscordNotification
		WHERE Status IN ('Sent','Failed','Skipped','Expired') AND CreatedAt < ?
		LIMIT ?`, terminalBefore.UTC(), limit)
	if err != nil {
		return 0, mapStoreError("purge notifications", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, mapStoreError("read purged notification rows", err)
	}
	return int(affected), nil
}

// validateNotificationRow checks the structural invariants the schema also
// enforces, so a programming error surfaces before a round trip.
func validateNotificationRow(n domain.DiscordNotification) error {
	fields := make(map[string]string)
	if !n.NotificationType.Valid() {
		fields["notificationType"] = "notificationType must be one of the approved values"
	}
	if !n.SubjectType.Valid() {
		fields["subjectType"] = "subjectType must be one of the approved values"
	}
	if n.RecipientUserID <= 0 {
		fields["recipientUserId"] = "recipientUserId must be a positive integer"
	}
	if strings.TrimSpace(n.SubjectID) == "" || len(n.SubjectID) > 64 {
		fields["subjectId"] = "subjectId is required and must be at most 64 characters"
	}
	if strings.TrimSpace(n.DedupeKey) == "" || len(n.DedupeKey) > domain.NotificationMaxDedupeKeyLen {
		fields["dedupeKey"] = "dedupeKey is required and must be at most 128 characters"
	}
	length := len([]rune(n.MessageText))
	if length < 1 || length > domain.NotificationMaxMessageChars {
		fields["messageText"] = "messageText must be between 1 and 2000 characters"
	}
	if n.EventAt.IsZero() || n.CreatedAt.IsZero() {
		fields["eventAt"] = "eventAt and createdAt are required"
	}
	if len(fields) > 0 {
		return &domain.ValidationError{Fields: fields}
	}
	return nil
}

func scanNotification(scanner interface{ Scan(...any) error }) (domain.DiscordNotification, error) {
	var (
		notification domain.DiscordNotification
		kind         string
		subjectType  string
		status       string
		lastAttempt  sql.NullTime
		lastError    sql.NullString
		lastHTTP     sql.NullInt64
		sentAt       sql.NullTime
		discordUser  sql.NullString
		channelID    sql.NullString
		messageID    sql.NullString
		correlation  sql.NullString
		createdBy    sql.NullInt64
	)
	if err := scanner.Scan(&notification.NotificationID, &kind, &notification.RecipientUserID,
		&subjectType, &notification.SubjectID, &notification.DedupeKey, &notification.MessageText,
		&status, &notification.AttemptCount, &notification.NextAttemptAt, &notification.ExpiresAt,
		&lastAttempt, &lastError, &lastHTTP, &sentAt, &discordUser, &channelID, &messageID,
		&correlation, &createdBy, &notification.CreatedByName, &notification.EventAt,
		&notification.CreatedAt); err != nil {
		return domain.DiscordNotification{}, mapStoreError("scan notification row", err)
	}
	notification.NotificationType = domain.NotificationType(kind)
	notification.SubjectType = domain.NotificationSubjectType(subjectType)
	notification.Status = domain.NotificationStatus(status)
	if !notification.NotificationType.Valid() || !notification.SubjectType.Valid() ||
		!notification.Status.Valid() {
		return domain.DiscordNotification{}, fmt.Errorf(
			"mariadb: notification row %d has an invalid type, subject or status", notification.NotificationID)
	}
	if lastAttempt.Valid {
		value := lastAttempt.Time.UTC()
		notification.LastAttemptAt = &value
	}
	if sentAt.Valid {
		value := sentAt.Time.UTC()
		notification.SentAt = &value
	}
	notification.LastErrorCode = lastError.String
	if lastHTTP.Valid {
		notification.LastHTTPStatus = int(lastHTTP.Int64)
	}
	notification.DiscordUserID = discordUser.String
	notification.DiscordChannelID = channelID.String
	notification.DiscordMessageID = messageID.String
	notification.CorrelationID = correlation.String
	if createdBy.Valid {
		notification.CreatedByUserID = createdBy.Int64
	}
	notification.NextAttemptAt = notification.NextAttemptAt.UTC()
	notification.ExpiresAt = notification.ExpiresAt.UTC()
	notification.EventAt = notification.EventAt.UTC()
	notification.CreatedAt = notification.CreatedAt.UTC()
	return notification, nil
}

func nullableNotificationTime(value *time.Time) any {
	if value == nil || value.IsZero() {
		return nil
	}
	return value.UTC()
}

func nullableHTTPStatus(value int) any {
	if value <= 0 {
		return nil
	}
	return value
}
