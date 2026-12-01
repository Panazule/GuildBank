package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Panazule/guildbank/internal/domain"
)

// Enqueue outcome reasons. They are bounded codes, never provider or SQL text.
const (
	enqueueReasonDuplicate         = "duplicate"
	enqueueReasonDuplicateConflict = "duplicate_conflict"
	enqueueReasonInsertFailed      = "insert_failed"
)

// enqueueOutcome is the bounded result of one best-effort insert.
type enqueueOutcome struct {
	NotificationID int64
	Duplicate      bool
	Failed         bool
	Reason         string
}

// settingsSnapshot reads Settings once and derives the notification config plus
// the guild display name used in a manual message.
func (s *NotificationService) settingsSnapshot(ctx context.Context) (NotificationConfig, string, error) {
	if s == nil || s.settings == nil {
		return NotificationConfig{}, "", domain.ErrUnavailable
	}
	values, err := s.settings.Values(ctx)
	if err != nil {
		return NotificationConfig{}, "", err
	}
	return ParseNotificationConfig(values), strings.TrimSpace(values["GuildName"]), nil
}

// enqueue writes one intent and its NOTIFICATION_QUEUED audit row in a single
// short transaction. A duplicate DedupeKey is an idempotent success and writes
// no second audit row. A failure is logged, audited best-effort and reported to
// the caller only as a bounded outcome; it never returns an error to a decision.
func (s *NotificationService) enqueue(ctx context.Context, n domain.DiscordNotification,
	method, sourceIP string) enqueueOutcome {
	if s == nil || s.store == nil {
		return enqueueOutcome{Failed: true, Reason: enqueueReasonInsertFailed}
	}
	actor := notificationCreatorActor(n)
	notificationID, err := s.store.InsertNotification(ctx, n, func(id int64) domain.AuditEntry {
		stored := n
		stored.NotificationID = id
		return notificationAudit(stored.CreatedAt, "NOTIFICATION_QUEUED", stored, actor,
			enqueueAuditPayload(stored, method), stored.CorrelationID, sourceIP)
	})
	if err == nil {
		s.logger.Info("discord notification queued",
			"notification_id", notificationID, "type", n.NotificationType.String(),
			"subject", n.SubjectType.String()+"/"+n.SubjectID,
			"recipient_user_id", n.RecipientUserID, "correlation_id", n.CorrelationID)
		s.Wake()
		return enqueueOutcome{NotificationID: notificationID}
	}

	// A duplicate is not a failure: the intent already exists after a replayed
	// form or a retried handler.
	if errors.Is(err, domain.ErrConflict) {
		existing, readErr := s.store.NotificationByDedupeKey(ctx, n.DedupeKey)
		if readErr == nil {
			if existing.MessageText == n.MessageText {
				s.logger.Info("discord notification already queued",
					"notification_id", existing.NotificationID, "type", n.NotificationType.String())
				return enqueueOutcome{NotificationID: existing.NotificationID, Duplicate: true,
					Reason: enqueueReasonDuplicate}
			}
			return enqueueOutcome{Failed: true, Reason: enqueueReasonDuplicateConflict}
		}
	}
	s.recordEnqueueFailure(ctx, n, sourceIP, err)
	return enqueueOutcome{Failed: true, Reason: enqueueReasonInsertFailed}
}

// notificationCreatorActor rebuilds the acting officer snapshot for an audit
// row. The notification carries the ID and name, not a domain.Actor.
func notificationCreatorActor(n domain.DiscordNotification) domain.Actor {
	return domain.Actor{UserID: n.CreatedByUserID, UserName: n.CreatedByName}
}

// recordEnqueueFailure logs the bounded failure and attempts the
// NOTIFICATION_ENQUEUE_FAILED audit row in its own transaction. If that insert
// also fails, the process log is the only evidence (design §6.1).
func (s *NotificationService) recordEnqueueFailure(ctx context.Context,
	n domain.DiscordNotification, sourceIP string, cause error) {
	s.logger.Warn("discord notification enqueue failed",
		"correlation_id", n.CorrelationID,
		"subject", n.SubjectType.String()+"/"+n.SubjectID,
		"type", n.NotificationType.String(),
		"reason", domain.NotificationCodeQueueInsertFailed, "error", cause)
	s.writeNotificationAudit(ctx, notificationAudit(n.CreatedAt, "NOTIFICATION_ENQUEUE_FAILED",
		n, notificationCreatorActor(n),
		enqueueFailurePayload(n.NotificationType, n.SubjectType, n.SubjectID),
		n.CorrelationID, sourceIP))
}

// EnqueueRequestDecision attempts the post-commit notification for an approval
// or denial. It never returns an error and never touches the decision.
func (s *NotificationService) EnqueueRequestDecision(ctx context.Context, in RequestDecisionNotification) {
	if s == nil || !s.Configured() {
		return
	}
	cfg, _, err := s.settingsSnapshot(ctx)
	if err != nil {
		s.logger.Warn("discord notification settings read failed; skipping enqueue",
			"correlation_id", in.CorrelationID, "error", err)
		return
	}
	if !cfg.Ready() {
		return
	}
	request := in.Request
	if request.RequesterUserID == nil || *request.RequesterUserID <= 0 {
		// A public request has no linked account; ContactDiscord is never an
		// addressable Discord user (design §6.8).
		return
	}
	now := s.now().UTC()
	eventAt := now
	if request.DecidedAt != nil && !request.DecidedAt.IsZero() {
		eventAt = request.DecidedAt.UTC()
	}
	notificationType := domain.NotificationRequestDenied
	text := domain.RenderDenialMessage(request.ItemName, request.CharacterName,
		request.RequestedQuantity, in.OfficerNote)
	if in.Approved {
		notificationType = domain.NotificationRequestApproved
		text = domain.RenderApprovalMessage(request.ItemName, request.CharacterName,
			in.IssuedQuantity, request.RequestedQuantity, in.OfficerNote)
	}
	n := domain.DiscordNotification{
		NotificationType: notificationType,
		RecipientUserID:  *request.RequesterUserID,
		SubjectType:      domain.NotificationSubjectRequest,
		SubjectID:        domain.NotificationSubjectID(request.RequestID),
		DedupeKey:        domain.RequestNotificationDedupeKey(request.RequestID, in.Approved),
		MessageText:      text,
		Status:           domain.NotificationPending,
		NextAttemptAt:    now,
		ExpiresAt:        now.Add(domain.NotificationLifetime),
		CorrelationID:    in.CorrelationID,
		CreatedByUserID:  in.Actor.UserID,
		CreatedByName:    in.Actor.UserName,
		EventAt:          eventAt,
		CreatedAt:        now,
	}
	s.enqueue(ctx, n, "request", in.SourceIP)
}

// SendManual queues one officer-initiated DM. Unlike a request decision the
// insert is the operation, so a failure is returned to the officer as a bounded
// form error and nothing is committed (design §4.6).
func (s *NotificationService) SendManual(ctx context.Context, in ManualMessageInput) (ManualMessageResult, error) {
	if !s.Configured() {
		return ManualMessageResult{}, domain.ErrUnavailable
	}
	if !in.Actor.CanManageUsers() {
		return ManualMessageResult{}, domain.ErrForbidden
	}
	if in.TargetUserID <= 0 {
		return ManualMessageResult{}, domain.ErrNotFound
	}
	body, err := domain.NormalizeManualMessage(in.Message)
	if err != nil {
		return ManualMessageResult{}, err
	}
	if err := domain.ValidateNotificationNonce(in.Nonce); err != nil {
		return ManualMessageResult{}, domain.NewValidationError("nonce", "the form expired; reload the page")
	}
	cfg, guildName, err := s.settingsSnapshot(ctx)
	if err != nil {
		return ManualMessageResult{}, domain.ErrUnavailable
	}
	if !cfg.Ready() {
		return ManualMessageResult{}, domain.ErrUnavailable
	}
	target, err := s.identities.GetUserByID(ctx, in.TargetUserID)
	if errors.Is(err, domain.ErrNotFound) {
		return ManualMessageResult{}, domain.ErrNotFound
	}
	if err != nil {
		return ManualMessageResult{}, domain.ErrUnavailable
	}
	if !in.Actor.CanManageRole(target.Role()) {
		return ManualMessageResult{}, domain.ErrForbidden
	}
	identity, err := s.identities.DiscordIdentity(ctx, in.TargetUserID)
	if err != nil {
		return ManualMessageResult{}, domain.ErrUnavailable
	}
	if !identity.Linked() {
		return ManualMessageResult{}, fmt.Errorf("%w: that account has no linked Discord identity", domain.ErrConflict)
	}
	now := s.now().UTC()
	if retryAfter, allowed := s.limiter.allow(in.Actor.UserID, now); !allowed {
		return ManualMessageResult{}, &domain.RateLimitError{RetryAfter: retryAfter}
	}
	n := domain.DiscordNotification{
		NotificationType: domain.NotificationManualMessage,
		RecipientUserID:  in.TargetUserID,
		SubjectType:      domain.NotificationSubjectUser,
		SubjectID:        domain.NotificationSubjectID(in.TargetUserID),
		DedupeKey:        domain.ManualNotificationDedupeKey(in.Actor.UserID, in.TargetUserID, in.Nonce),
		MessageText:      domain.RenderManualMessage(guildName, body),
		Status:           domain.NotificationPending,
		NextAttemptAt:    now,
		ExpiresAt:        now.Add(domain.NotificationLifetime),
		CorrelationID:    in.CorrelationID,
		CreatedByUserID:  in.Actor.UserID,
		CreatedByName:    in.Actor.UserName,
		EventAt:          now,
		CreatedAt:        now,
	}
	outcome := s.enqueue(ctx, n, "manual", in.SourceIP)
	switch {
	case outcome.Duplicate:
		return ManualMessageResult{NotificationID: outcome.NotificationID, AlreadyQueued: true}, nil
	case outcome.Reason == enqueueReasonDuplicateConflict:
		return ManualMessageResult{}, domain.ErrNotificationFormExpired
	case outcome.Failed:
		return ManualMessageResult{}, domain.ErrNotificationQueueFailed
	}
	s.limiter.record(in.Actor.UserID, now)
	return ManualMessageResult{NotificationID: outcome.NotificationID}, nil
}

// RecentForAccount returns the account panel's bounded history without message
// bodies.
func (s *NotificationService) RecentForAccount(ctx context.Context, userID int64) ([]domain.DiscordNotification, error) {
	if s == nil || s.store == nil {
		return nil, domain.ErrUnavailable
	}
	return s.store.RecentNotificationsForRecipient(ctx, userID, 5)
}

// LatestForRequest returns the decision notification for the request panel. A
// missing row is reported as found=false, not an error.
func (s *NotificationService) LatestForRequest(ctx context.Context, requestID int64) (domain.DiscordNotification, bool, error) {
	if s == nil || s.store == nil {
		return domain.DiscordNotification{}, false, domain.ErrUnavailable
	}
	n, err := s.store.LatestNotificationForSubject(ctx, domain.NotificationSubjectRequest,
		domain.NotificationSubjectID(requestID))
	if errors.Is(err, domain.ErrNotFound) {
		return domain.DiscordNotification{}, false, nil
	}
	if err != nil {
		return domain.DiscordNotification{}, false, err
	}
	return n, true, nil
}

// Retry requeues one Failed row before its ExpiresAt. Authorization follows the
// subject's screen: request notifications are Officer work, manual messages obey
// the account rank ceiling. Requeue never extends ExpiresAt or EventAt.
func (s *NotificationService) Retry(ctx context.Context, notificationID int64,
	actor domain.Actor, correlationID, sourceIP string) (domain.DiscordNotification, error) {
	if !s.Configured() {
		return domain.DiscordNotification{}, domain.ErrUnavailable
	}
	if !actor.CanManageUsers() {
		return domain.DiscordNotification{}, domain.ErrForbidden
	}
	row, err := s.store.NotificationByID(ctx, notificationID)
	if err != nil {
		return domain.DiscordNotification{}, err
	}
	if row.SubjectType == domain.NotificationSubjectUser {
		target, err := s.identities.GetUserByID(ctx, row.RecipientUserID)
		if err != nil {
			return domain.DiscordNotification{}, err
		}
		if !actor.CanManageRole(target.Role()) {
			return domain.DiscordNotification{}, domain.ErrForbidden
		}
	}
	if row.Status != domain.NotificationFailed {
		return domain.DiscordNotification{}, errors.New("only a failed notification can be retried")
	}
	now := s.now().UTC()
	if !now.Before(row.ExpiresAt) {
		return domain.DiscordNotification{}, errors.New("this notification has expired and cannot be retried")
	}
	audit := notificationAudit(now, "NOTIFICATION_REQUEUED", row, actor, map[string]any{
		"notificationId":    row.NotificationID,
		"notificationType":  row.NotificationType.String(),
		"previousStatus":    row.Status.String(),
		"previousErrorCode": row.LastErrorCode,
		"attemptsReset":     true,
	}, correlationID, sourceIP)
	err = s.store.UpdateNotification(ctx, NotificationUpdate{
		NotificationID: row.NotificationID, Status: domain.NotificationPending,
		AttemptCount: 0, NextAttemptAt: now, ExpectedStatus: domain.NotificationFailed,
		Audit: &audit,
	})
	if err != nil {
		return domain.DiscordNotification{}, err
	}
	row.Status = domain.NotificationPending
	row.AttemptCount = 0
	row.NextAttemptAt = now
	row.LastErrorCode = ""
	row.LastHTTPStatus = 0
	s.Wake()
	return row, nil
}
