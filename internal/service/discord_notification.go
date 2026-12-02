package service

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// Notification worker policy. These are code constants, not settings: nobody
// should tune them during an incident (design §5.3, §6.3).
const (
	notificationPollInterval    = 30 * time.Second
	notificationPurgeInterval   = 24 * time.Hour
	notificationIdentityBackoff = 2 * time.Minute
	notificationPauseRecheck    = 60 * time.Second
	notificationPurgeBatch      = 500
	// discordNotificationRetention is the operational retention for terminal
	// rows. Message bodies live only this long; audit metadata persists.
	discordNotificationRetention = 90 * 24 * time.Hour
	// notificationManualLimit is the actor-scoped throttle for manual messages.
	notificationManualLimit  = 5
	notificationManualWindow = time.Hour
)

// notificationRetryDelays maps a completed attempt count to the delay before the
// next attempt. Attempt 6 is the last.
var notificationRetryDelays = []time.Duration{
	0, time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 6 * time.Hour,
}

// NotificationSettings supplies the current settings snapshot.
type NotificationSettings interface {
	Values(ctx context.Context) (map[string]string, error)
}

// NotificationStore is the MariaDB queue surface used by the service. Every
// method is bounded and none of them ever runs inside the decision transaction.
type NotificationStore interface {
	InsertNotification(ctx context.Context, n domain.DiscordNotification,
		audit func(notificationID int64) domain.AuditEntry) (int64, error)
	NotificationByID(ctx context.Context, id int64) (domain.DiscordNotification, error)
	NotificationByDedupeKey(ctx context.Context, key string) (domain.DiscordNotification, error)
	LatestNotificationForSubject(ctx context.Context, subjectType domain.NotificationSubjectType,
		subjectID string) (domain.DiscordNotification, error)
	RecentNotificationsForRecipient(ctx context.Context, recipientUserID int64, limit int) ([]domain.DiscordNotification, error)
	NotificationQueueStats(ctx context.Context) (domain.NotificationQueueStats, error)
	ClaimNotification(ctx context.Context, now time.Time) (domain.DiscordNotification, error)
	ResetSendingNotifications(ctx context.Context) (int, error)
	// ExpireNotifications updates overdue rows and inserts one audit row per
	// expired notification in the same transaction, so expiry state and its
	// NOTIFICATION_SKIPPED event never disagree after commit.
	ExpireNotifications(ctx context.Context, now time.Time,
		audit func(domain.DiscordNotification) domain.AuditEntry) ([]domain.DiscordNotification, error)
	UpdateNotification(ctx context.Context, update NotificationUpdate) error
	PurgeNotifications(ctx context.Context, terminalBefore time.Time, limit int) (int, error)
}

// NotificationUpdate is one delivery transition plus an optional audit row. The
// repository writes both in a single transaction.
type NotificationUpdate struct {
	NotificationID   int64
	Status           domain.NotificationStatus
	AttemptCount     uint32
	NextAttemptAt    time.Time
	LastAttemptAt    *time.Time
	LastErrorCode    string
	LastHTTPStatus   int
	SentAt           *time.Time
	DiscordUserID    string
	DiscordChannelID string
	DiscordMessageID string
	// ExpectedStatus guards the transition; empty means no guard.
	ExpectedStatus domain.NotificationStatus
	Audit          *domain.AuditEntry
}

// NotificationIdentityStore is the read-only SQLite surface used at delivery.
// It returns domain.ErrNotFound for a missing account; any other error is a
// transient identity failure, never "unlinked" (design §6.8).
type NotificationIdentityStore interface {
	GetUserByID(ctx context.Context, userID int64) (domain.User, error)
	DiscordIdentity(ctx context.Context, userID int64) (domain.DiscordIdentity, error)
}

// DiscordBotAPI is the bot REST surface. The worker owns all retry policy; the
// client never retries.
type DiscordBotAPI interface {
	BotIdentity(ctx context.Context, token string) (domain.DiscordProfile, error)
	GuildExists(ctx context.Context, token, guildID string) error
	OpenDirectMessage(ctx context.Context, token, discordUserID string) (string, error)
	SendDirectMessage(ctx context.Context, token, channelID, content string) (string, error)
}

// NotificationConfig is the validated Discord notification subset of Settings.
type NotificationConfig struct {
	Enabled     bool
	BotClientID string
	BotToken    string
	GuildID     string
}

// Ready is the single readiness predicate. It gates enqueue, worker claims, the
// manual form and the settings status display, so they cannot disagree.
func (c NotificationConfig) Ready() bool {
	return c.Enabled && c.BotClientID != "" && c.BotToken != "" && c.GuildID != ""
}

// InviteURL is the bot invite link shown to an administrator. It carries the
// client ID and nothing else, which makes it the same link Discord's own
// Installation page provides: the scopes and permissions Discord asks for are
// whatever the Developer Portal configures for this application.
//
// The scope and permissions parameters are deliberately NOT set here. An
// administrator who changes the install settings in the portal expects the
// link on this page to follow, and a value hard-coded in GuildBank would
// silently override the portal instead — the failure mode is a bot invited
// with fewer permissions than the portal claims, or one that never receives
// applications.commands because a constant from an old release says so.
// GuildBank still exercises no guild permission of its own: DMs need a shared
// guild, not a channel permission (DN-001 §4.1).
func (c NotificationConfig) InviteURL() string {
	if c.BotClientID == "" {
		return ""
	}
	query := url.Values{}
	query.Set("client_id", c.BotClientID)
	return DiscordAuthorizeURL + "?" + query.Encode()
}

// ParseNotificationConfig reads the notification keys out of a settings snapshot.
func ParseNotificationConfig(values map[string]string) NotificationConfig {
	enabled, err := strconv.ParseBool(strings.TrimSpace(values["DiscordNotificationsEnabled"]))
	if err != nil {
		enabled = false
	}
	return NotificationConfig{
		Enabled:     enabled,
		BotClientID: strings.TrimSpace(values["DiscordBotClientId"]),
		BotToken:    values["DiscordBotToken"],
		GuildID:     strings.TrimSpace(values["DiscordGuildId"]),
	}
}

// NotificationStatusView is the Administrator settings block and the account
// page's bounded pause reason. It carries no token.
type NotificationStatusView struct {
	Enabled        bool
	Ready          bool
	BotClientID    string
	GuildID        string
	InviteURL      string
	Paused         bool
	PauseReason    string
	QueueAvailable bool
	Queue          domain.NotificationQueueStats
	LastSentText   string
	RetentionDays  int
}

// RequestDecisionNotification is the post-commit enqueue command for an
// approval or denial. Request is the snapshot read under the decision lock.
type RequestDecisionNotification struct {
	Request        domain.InventoryRequest
	Approved       bool
	IssuedQuantity uint32
	OfficerNote    string
	Actor          domain.Actor
	CorrelationID  string
	SourceIP       string
}

// ManualMessageInput is one officer-initiated DM.
type ManualMessageInput struct {
	TargetUserID  int64
	Message       string
	Nonce         string
	Actor         domain.Actor
	CorrelationID string
	SourceIP      string
}

// ManualMessageResult reports whether a new row was written.
type ManualMessageResult struct {
	NotificationID int64
	AlreadyQueued  bool
}

// NotificationService owns enqueueing, the manual path, reads, retry and the
// in-process worker.
type NotificationService struct {
	settings   NotificationSettings
	store      NotificationStore
	identities NotificationIdentityStore
	bot        DiscordBotAPI
	audit      AuditSink
	logger     *slog.Logger
	now        func() time.Time
	limiter    *manualMessageLimiter
	wake       chan struct{}

	mu           sync.Mutex
	pausedReason string
	pausedAt     time.Time
	// rateLimitedUntil is the global 429 pause. It is process-local like the
	// 401 pause and never persisted.
	rateLimitedUntil time.Time
}

// NewNotificationService wires the notification service. Missing dependencies
// leave the feature unavailable rather than panicking, matching the other
// services; the request path treats that as "notifications unavailable".
func NewNotificationService(settings NotificationSettings, store NotificationStore,
	identities NotificationIdentityStore, bot DiscordBotAPI, audit AuditSink,
	logger *slog.Logger) *NotificationService {
	if logger == nil {
		logger = slog.Default()
	}
	return &NotificationService{
		settings: settings, store: store, identities: identities, bot: bot,
		audit: audit, logger: logger, now: time.Now,
		limiter: newManualMessageLimiter(notificationManualLimit, notificationManualWindow),
		wake:    make(chan struct{}, 1),
	}
}

// Configured reports whether every dependency needed to enqueue and deliver is
// present. It deliberately does not read Settings.
func (s *NotificationService) Configured() bool {
	return s != nil && s.settings != nil && s.store != nil && s.identities != nil && s.bot != nil
}

// Config reads and parses the current settings snapshot. A read failure is
// reported as an error and treated as "notifications unavailable".
func (s *NotificationService) Config(ctx context.Context) (NotificationConfig, error) {
	if s == nil || s.settings == nil {
		return NotificationConfig{}, nil
	}
	values, err := s.settings.Values(ctx)
	if err != nil {
		return NotificationConfig{}, err
	}
	return ParseNotificationConfig(values), nil
}

// Ready reports whether notifications may enqueue and deliver right now. A
// settings read failure is a closed gate, never an error on the decision path.
func (s *NotificationService) Ready(ctx context.Context) bool {
	cfg, err := s.Config(ctx)
	return err == nil && cfg.Ready() && s.Configured()
}

// Status builds the settings-page block. Every part is best effort: an
// unavailable queue shows "unavailable" without failing the settings form.
func (s *NotificationService) Status(ctx context.Context) NotificationStatusView {
	view := NotificationStatusView{RetentionDays: int(discordNotificationRetention / (24 * time.Hour))}
	if s == nil {
		return view
	}
	cfg, err := s.Config(ctx)
	if err == nil {
		view.Enabled = cfg.Enabled
		view.Ready = cfg.Ready() && s.Configured()
		view.BotClientID = cfg.BotClientID
		view.GuildID = cfg.GuildID
		view.InviteURL = cfg.InviteURL()
	}
	view.Paused, view.PauseReason = s.WorkerPaused()
	if s.store != nil {
		stats, statsErr := s.store.NotificationQueueStats(ctx)
		if statsErr == nil {
			view.QueueAvailable = true
			view.Queue = stats
			if stats.LastSentAt != nil {
				view.LastSentText = stats.LastSentAt.UTC().Format("2006-01-02 15:04 UTC")
			}
		}
	}
	return view
}

// CheckBot validates the token and the configured guild membership with two
// read-only calls. It never sends a message and never persists anything.
func (s *NotificationService) CheckBot(ctx context.Context) (domain.BotCheckResult, error) {
	if !s.Configured() {
		return domain.BotCheckResult{Code: domain.NotificationCodeNotificationsUnavailable}, nil
	}
	cfg, err := s.Config(ctx)
	if err != nil {
		return domain.BotCheckResult{}, err
	}
	if !cfg.Ready() {
		return domain.BotCheckResult{Code: domain.NotificationCodeNotificationsUnavailable}, nil
	}
	profile, err := s.bot.BotIdentity(ctx, cfg.BotToken)
	if err != nil {
		return domain.BotCheckResult{Code: botErrorCode(err)}, nil
	}
	if err := s.bot.GuildExists(ctx, cfg.BotToken, cfg.GuildID); err != nil {
		return domain.BotCheckResult{Code: botErrorCode(err), BotUserName: profile.DisplayName()}, nil
	}
	return domain.BotCheckResult{OK: true, BotUserName: profile.DisplayName()}, nil
}

// WorkerPaused reports the process-local 401 pause. It is deliberately not
// persisted: a restart simply re-tests the token.
func (s *NotificationService) WorkerPaused() (bool, string) {
	if s == nil {
		return false, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausedReason != "", s.pausedReason
}

func (s *NotificationService) setPaused(reason string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pausedReason = reason
	s.pausedAt = at
}

func (s *NotificationService) clearPaused() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pausedReason = ""
	s.pausedAt = time.Time{}
}

func (s *NotificationService) pausedSince() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pausedAt
}

// Wake is a non-blocking worker wake-up. A missed wake-up is harmless because
// the poll loop re-scans.
func (s *NotificationService) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// newManualNonce generates the per-form idempotency value (128 random bits,
// base64url). It is not a security token.
func newManualNonce() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

// NewManualMessageNonce generates the hidden form value for one rendered manual
// message form. An empty value means the random source failed and the form must
// not be submitted.
func NewManualMessageNonce() string { return newManualNonce() }

// manualMessageLimiter is the process-local actor throttle: 5 messages per
// rolling hour. Multi-instance deployments would need a shared limiter; that is
// an explicit limitation, not a hidden guarantee.
type manualMessageLimiter struct {
	mu      sync.Mutex
	entries map[int64][]time.Time
	max     int
	window  time.Duration
}

func newManualMessageLimiter(max int, window time.Duration) *manualMessageLimiter {
	return &manualMessageLimiter{entries: map[int64][]time.Time{}, max: max, window: window}
}

// allow reports whether one more message fits, and the remaining wait when not.
func (l *manualMessageLimiter) allow(userID int64, now time.Time) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cutoff := now.Add(-l.window)
	kept := l.entries[userID][:0]
	for _, at := range l.entries[userID] {
		if at.After(cutoff) {
			kept = append(kept, at)
		}
	}
	l.entries[userID] = kept
	if len(kept) < l.max {
		return 0, true
	}
	return kept[0].Add(l.window).Sub(now), false
}

// record counts one accepted manual message.
func (l *manualMessageLimiter) record(userID int64, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries[userID] = append(l.entries[userID], now)
}

// botErrorCode maps a bot failure onto the closed audit code set.
func botErrorCode(err error) string {
	if botErr, ok := domain.AsDiscordBotError(err); ok && botErr.Code != "" {
		return botErr.Code
	}
	return domain.NotificationCodeTransient
}

func botStatusCode(err error) int {
	if botErr, ok := domain.AsDiscordBotError(err); ok {
		return botErr.StatusCode
	}
	return 0
}

// botRetryAfter returns the provider-requested wait, capped by the client.
func botRetryAfter(err error) time.Duration {
	if botErr, ok := domain.AsDiscordBotError(err); ok {
		return botErr.RetryAfter
	}
	return 0
}

// notificationAuditJSON encodes a bounded JSON object. An encoding failure
// degrades to {} so an audit write can never fail on its payload.
func notificationAuditJSON(values map[string]any) json.RawMessage {
	if len(values) == 0 {
		return json.RawMessage("{}")
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return json.RawMessage("{}")
	}
	return encoded
}

// notificationAudit builds one audit row for a notification transition.
func notificationAudit(at time.Time, eventType string, subject domain.DiscordNotification,
	actor domain.Actor, payload map[string]any, correlationID, sourceIP string) domain.AuditEntry {
	return domain.AuditEntry{
		EventDate: at.UTC(), UserID: actor.UserID, UserName: actor.UserName,
		EventType: eventType, TableName: subject.SubjectType.String(),
		RecordID: subject.SubjectID, OldValues: json.RawMessage("{}"),
		NewValues: notificationAuditJSON(payload), CorrelationID: correlationID,
		SourceIP: sourceIP,
	}
}

// notificationAuditPtr is the pointer form used by NotificationUpdate, whose
// Audit field is optional.
func notificationAuditPtr(at time.Time, eventType string, subject domain.DiscordNotification,
	actor domain.Actor, payload map[string]any, correlationID, sourceIP string) *domain.AuditEntry {
	entry := notificationAudit(at, eventType, subject, actor, payload, correlationID, sourceIP)
	return &entry
}

// notificationSystemActor is the audit actor for automated delivery outcomes.
// The human decision-maker is already recorded by NOTIFICATION_QUEUED.
func notificationSystemActor() domain.Actor {
	return domain.Actor{UserName: "system"}
}

// enqueueAuditPayload is the shared NOTIFICATION_QUEUED shape.
func enqueueAuditPayload(n domain.DiscordNotification, method string) map[string]any {
	payload := map[string]any{
		"notificationId":   n.NotificationID,
		"notificationType": n.NotificationType.String(),
		"recipientUserId":  n.RecipientUserID,
		"subjectType":      n.SubjectType.String(),
		"subjectId":        n.SubjectID,
		"method":           method,
		"eventAt":          n.EventAt.UTC().Format(time.RFC3339),
		"messageLength":    len([]rune(n.MessageText)),
	}
	if n.SubjectType == domain.NotificationSubjectRequest {
		payload["requestId"] = n.SubjectID
	}
	return payload
}

// enqueueFailurePayload is the NOTIFICATION_ENQUEUE_FAILED shape. It carries no
// notificationId (no row exists), no body and no length.
func enqueueFailurePayload(notificationType domain.NotificationType,
	subjectType domain.NotificationSubjectType, subjectID string) map[string]any {
	payload := map[string]any{
		"notificationType": notificationType.String(),
		"subjectType":      subjectType.String(),
		"subjectId":        subjectID,
		"reason":           domain.NotificationCodeQueueInsertFailed,
	}
	if subjectType == domain.NotificationSubjectRequest {
		payload["requestId"] = subjectID
	}
	return payload
}

// writeNotificationAudit is the best-effort audit writer used where the audit
// row cannot share the queue transaction (expiry, enqueue failure). A failure is
// logged and never surfaces.
func (s *NotificationService) writeNotificationAudit(ctx context.Context, entry domain.AuditEntry) {
	if s == nil || s.audit == nil {
		return
	}
	if err := s.audit.InsertAudit(ctx, entry); err != nil {
		s.logger.Warn("notification audit write failed",
			"event", entry.EventType, "record_id", entry.RecordID,
			"request_id", entry.CorrelationID, "error", err)
	}
}
