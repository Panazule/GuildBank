package service

import (
	"context"
	"errors"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// Run starts the single worker goroutine and blocks until ctx ends. Startup
// resets any Sending row (only a restart can leave one) and purges expired
// retention before the first poll.
func (s *NotificationService) Run(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	if reset, err := s.store.ResetSendingNotifications(ctx); err != nil {
		s.logger.Warn("notification startup recovery failed", "error", err)
	} else if reset > 0 {
		s.logger.Info("notification startup recovery reset sending rows", "count", reset)
	}
	s.purge(ctx)

	pollTicker := time.NewTicker(notificationPollInterval)
	defer pollTicker.Stop()
	purgeTicker := time.NewTicker(notificationPurgeInterval)
	defer purgeTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
			s.poll(ctx)
		case <-pollTicker.C:
			s.poll(ctx)
		case <-purgeTicker.C:
			s.purge(ctx)
		}
	}
}

// poll runs one worker cycle: expire overdue rows, honour a pause, then attempt
// at most one delivery. Expiry runs even while paused or disabled.
func (s *NotificationService) poll(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	now := s.now().UTC()
	s.expire(ctx, now)
	if s.shouldPause(ctx, now) {
		return
	}
	cfg, _, err := s.settingsSnapshot(ctx)
	if err != nil || !cfg.Ready() || !s.Configured() {
		return
	}
	s.deliverOne(ctx, cfg, now)
}

// shouldPause reports whether the worker must not claim rows. A 401 pause is
// re-tested with the current token every 60 seconds; a 429 pause simply waits
// out the provider's retry_after.
func (s *NotificationService) shouldPause(ctx context.Context, now time.Time) bool {
	s.mu.Lock()
	rateLimitedUntil := s.rateLimitedUntil
	s.mu.Unlock()
	if now.Before(rateLimitedUntil) {
		return true
	}
	paused, _ := s.WorkerPaused()
	if !paused {
		return false
	}
	if now.Sub(s.pausedSince()) < notificationPauseRecheck {
		return true
	}
	cfg, _, err := s.settingsSnapshot(ctx)
	if err != nil || cfg.BotToken == "" {
		return true
	}
	if _, err := s.bot.BotIdentity(ctx, cfg.BotToken); err != nil {
		s.setPaused(domain.NotificationCodeBotUnauthorized, now)
		return true
	}
	s.clearPaused()
	s.logger.Info("discord worker resumed")
	return false
}

// expire transitions overdue rows and audits one NOTIFICATION_SKIPPED per row.
func (s *NotificationService) expire(ctx context.Context, now time.Time) {
	expired, err := s.store.ExpireNotifications(ctx, now,
		func(row domain.DiscordNotification) domain.AuditEntry {
			return notificationAudit(now, "NOTIFICATION_SKIPPED", row, notificationSystemActor(),
				map[string]any{
					"notificationId":   row.NotificationID,
					"notificationType": row.NotificationType.String(),
					"reason":           domain.NotificationCodeExpired,
					"attempts":         row.AttemptCount,
				}, row.CorrelationID, "")
		})
	if err != nil {
		s.logger.Warn("discord notification expiry failed", "error", err)
		return
	}
	for _, row := range expired {
		s.logger.Info("discord notification skipped",
			"notification_id", row.NotificationID, "reason", domain.NotificationCodeExpired)
	}
}

// purge deletes bounded batches of terminal rows older than the retention
// constant. It never touches Pending or Sending rows.
func (s *NotificationService) purge(ctx context.Context) {
	cutoff := s.now().UTC().Add(-discordNotificationRetention)
	for {
		deleted, err := s.store.PurgeNotifications(ctx, cutoff, notificationPurgeBatch)
		if err != nil {
			s.logger.Warn("discord notification purge failed", "error", err)
			return
		}
		if deleted > 0 {
			s.logger.Info("discord notification purge deleted rows", "count", deleted)
		}
		if deleted < notificationPurgeBatch {
			return
		}
	}
}

// deliverOne claims at most one due row and attempts it.
func (s *NotificationService) deliverOne(ctx context.Context, cfg NotificationConfig, now time.Time) {
	row, err := s.store.ClaimNotification(ctx, now)
	if errors.Is(err, domain.ErrNotFound) {
		return
	}
	if err != nil {
		s.logger.Warn("discord notification claim failed", "error", err)
		return
	}
	s.deliver(ctx, cfg, row)
}

// deliver applies the eligibility algorithm and then calls Discord outside any
// database transaction.
func (s *NotificationService) deliver(ctx context.Context, cfg NotificationConfig, row domain.DiscordNotification) {
	now := s.now().UTC()
	user, err := s.identities.GetUserByID(ctx, row.RecipientUserID)
	if errors.Is(err, domain.ErrNotFound) {
		s.skip(ctx, row, now, domain.NotificationCodeRecipientMissing)
		return
	}
	if err != nil {
		s.deferIdentity(ctx, row, now, err)
		return
	}
	if !user.IsEnabled() {
		s.skip(ctx, row, now, domain.NotificationCodeRecipientDisabled)
		return
	}
	identity, err := s.identities.DiscordIdentity(ctx, row.RecipientUserID)
	if err != nil {
		s.deferIdentity(ctx, row, now, err)
		return
	}
	if !identity.Linked() {
		s.skip(ctx, row, now, domain.NotificationCodeDiscordNotLinked)
		return
	}
	if identity.LinkedAt == nil || identity.LinkedAt.IsZero() {
		s.skip(ctx, row, now, domain.NotificationCodeLinkTimeUnknown)
		return
	}
	if identity.LinkedAt.After(row.EventAt) {
		s.skip(ctx, row, now, domain.NotificationCodeLinkedAfterEvent)
		return
	}
	channelID, err := s.bot.OpenDirectMessage(ctx, cfg.BotToken, identity.DiscordUserID)
	if err != nil {
		s.handleBotFailure(ctx, row, now, err)
		return
	}
	messageID, err := s.bot.SendDirectMessage(ctx, cfg.BotToken, channelID, row.MessageText)
	if err != nil {
		s.handleBotFailure(ctx, row, now, err)
		return
	}
	attempts := row.AttemptCount + 1
	sentAt := now
	update := NotificationUpdate{
		NotificationID: row.NotificationID, Status: domain.NotificationSent,
		AttemptCount: attempts, NextAttemptAt: now, LastAttemptAt: &now, SentAt: &sentAt,
		DiscordUserID: identity.DiscordUserID, DiscordChannelID: channelID,
		DiscordMessageID: messageID,
		Audit: notificationAuditPtr(now, "NOTIFICATION_SENT", row, notificationSystemActor(),
			map[string]any{
				"notificationId":   row.NotificationID,
				"notificationType": row.NotificationType.String(),
				"discordUserId":    identity.DiscordUserID,
				"discordMessageId": messageID,
				"attempts":         attempts,
			}, row.CorrelationID, ""),
	}
	if err := s.store.UpdateNotification(ctx, update); err != nil {
		s.logger.Warn("discord notification sent-state write failed",
			"notification_id", row.NotificationID, "error", err)
		return
	}
	s.logger.Info("discord notification sent",
		"notification_id", row.NotificationID, "attempt", attempts, "discord_message_id", messageID)
}

// skip records a terminal local precondition. No Discord call is made and no
// delivery attempt is counted.
func (s *NotificationService) skip(ctx context.Context, row domain.DiscordNotification,
	now time.Time, reason string) {
	update := NotificationUpdate{
		NotificationID: row.NotificationID, Status: domain.NotificationSkipped,
		AttemptCount: row.AttemptCount, NextAttemptAt: now, LastErrorCode: reason,
		Audit: notificationAuditPtr(now, "NOTIFICATION_SKIPPED", row, notificationSystemActor(),
			map[string]any{
				"notificationId":   row.NotificationID,
				"notificationType": row.NotificationType.String(),
				"reason":           reason,
				"attempts":         row.AttemptCount,
			}, row.CorrelationID, ""),
	}
	if err := s.store.UpdateNotification(ctx, update); err != nil {
		s.logger.Warn("discord notification skip-state write failed",
			"notification_id", row.NotificationID, "error", err)
		return
	}
	s.logger.Info("discord notification skipped", "notification_id", row.NotificationID, "reason", reason)
}

// deferIdentity leaves the row Pending for a transient identity-store failure.
// Only a positive, readable answer from SQLite may terminate a row.
func (s *NotificationService) deferIdentity(ctx context.Context, row domain.DiscordNotification,
	now time.Time, cause error) {
	update := NotificationUpdate{
		NotificationID: row.NotificationID, Status: domain.NotificationPending,
		AttemptCount: row.AttemptCount, NextAttemptAt: now.Add(notificationIdentityBackoff),
		LastErrorCode: domain.NotificationCodeIdentityStoreUnavail,
	}
	if err := s.store.UpdateNotification(ctx, update); err != nil {
		s.logger.Warn("discord notification deferral write failed",
			"notification_id", row.NotificationID, "error", err)
		return
	}
	s.logger.Warn("discord notification deferred",
		"notification_id", row.NotificationID, "reason", domain.NotificationCodeIdentityStoreUnavail,
		"error", cause)
}

// handleBotFailure classifies one Discord failure and writes the matching row.
func (s *NotificationService) handleBotFailure(ctx context.Context, row domain.DiscordNotification,
	now time.Time, err error) {
	code := botErrorCode(err)
	status := botStatusCode(err)
	attempts := row.AttemptCount + 1
	switch code {
	case domain.NotificationCodeBotUnauthorized:
		// A 401 is a configuration failure: pause the worker, leave the row
		// Pending and consume no attempt.
		s.setPaused(domain.NotificationCodeBotUnauthorized, now)
		s.logger.Warn("discord worker paused", "reason", domain.NotificationCodeBotUnauthorized)
		s.apply(ctx, NotificationUpdate{
			NotificationID: row.NotificationID, Status: domain.NotificationPending,
			AttemptCount: row.AttemptCount, NextAttemptAt: now, LastAttemptAt: &now,
			LastErrorCode: code, LastHTTPStatus: status,
		})
		return
	case domain.NotificationCodeRateLimited:
		wait := botRetryAfter(err)
		if wait <= 0 {
			wait = time.Minute
		}
		s.mu.Lock()
		s.rateLimitedUntil = now.Add(wait)
		s.mu.Unlock()
		s.logger.Warn("discord worker rate limited", "retry_after", wait.String())
		s.apply(ctx, NotificationUpdate{
			NotificationID: row.NotificationID, Status: domain.NotificationPending,
			AttemptCount: row.AttemptCount, NextAttemptAt: now.Add(wait), LastAttemptAt: &now,
			LastErrorCode: code, LastHTTPStatus: status,
		})
		return
	case domain.NotificationCodeRecipientUnreachable, domain.NotificationCodeInvalidRequest,
		domain.NotificationCodeGuildNotFound, domain.NotificationCodeGuildForbidden:
		s.fail(ctx, row, now, attempts, code, status)
		return
	}
	// Network, DNS, TLS, timeout and 5xx responses are transient.
	if attempts >= uint32(len(notificationRetryDelays)) {
		s.fail(ctx, row, now, attempts, domain.NotificationCodeRetryExhausted, status)
		return
	}
	delay := notificationRetryDelays[attempts]
	s.logger.Info("discord notification retry",
		"notification_id", row.NotificationID, "attempt", attempts,
		"next_attempt_at", now.Add(delay).Format(time.RFC3339),
		"error_code", code, "http_status", status)
	s.apply(ctx, NotificationUpdate{
		NotificationID: row.NotificationID, Status: domain.NotificationPending,
		AttemptCount: attempts, NextAttemptAt: now.Add(delay), LastAttemptAt: &now,
		LastErrorCode: code, LastHTTPStatus: status,
	})
}

// fail writes a terminal failure with its audit row.
func (s *NotificationService) fail(ctx context.Context, row domain.DiscordNotification,
	now time.Time, attempts uint32, code string, status int) {
	update := NotificationUpdate{
		NotificationID: row.NotificationID, Status: domain.NotificationFailed,
		AttemptCount: attempts, NextAttemptAt: now, LastAttemptAt: &now,
		LastErrorCode: code, LastHTTPStatus: status,
		Audit: notificationAuditPtr(now, "NOTIFICATION_FAILED", row, notificationSystemActor(),
			map[string]any{
				"notificationId":   row.NotificationID,
				"notificationType": row.NotificationType.String(),
				"errorCode":        code,
				"httpStatus":       status,
				"attempts":         attempts,
			}, row.CorrelationID, ""),
	}
	if err := s.store.UpdateNotification(ctx, update); err != nil {
		s.logger.Warn("discord notification failed-state write failed",
			"notification_id", row.NotificationID, "error", err)
		return
	}
	s.logger.Info("discord notification failed",
		"notification_id", row.NotificationID, "attempt", attempts,
		"error_code", code, "http_status", status)
}

// apply writes one transition. A conflict means an officer requeued or another
// worker moved the row first; it is logged and otherwise ignored.
func (s *NotificationService) apply(ctx context.Context, update NotificationUpdate) {
	if err := s.store.UpdateNotification(ctx, update); err != nil {
		s.logger.Warn("discord notification update failed",
			"notification_id", update.NotificationID, "error", err)
	}
}
