package service

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// fakeNotificationStore is an in-memory NotificationStore that mirrors the
// repository's transition rules closely enough to assert the service contract.
type fakeNotificationStore struct {
	ready      bool
	nextID     int64
	rows       []domain.DiscordNotification
	audits     []domain.AuditEntry
	failInsert bool
	failAudit  bool
	failUpdate bool
}

func newFakeNotificationStore() *fakeNotificationStore {
	return &fakeNotificationStore{ready: true, nextID: 1}
}

func (f *fakeNotificationStore) InsertNotification(ctx context.Context, n domain.DiscordNotification,
	audit func(notificationID int64) domain.AuditEntry) (int64, error) {
	if f.failInsert {
		return 0, errors.New("the notification table is unavailable")
	}
	for _, existing := range f.rows {
		if existing.DedupeKey == n.DedupeKey {
			return 0, domain.ErrConflict
		}
	}
	id := f.nextID
	f.nextID++
	n.NotificationID = id
	f.rows = append(f.rows, n)
	if audit != nil {
		if f.failAudit {
			f.rows = f.rows[:len(f.rows)-1]
			return 0, errors.New("the audit table is unavailable")
		}
		f.audits = append(f.audits, audit(id))
	}
	return id, nil
}

func (f *fakeNotificationStore) NotificationByID(ctx context.Context, id int64) (domain.DiscordNotification, error) {
	for _, row := range f.rows {
		if row.NotificationID == id {
			return row, nil
		}
	}
	return domain.DiscordNotification{}, domain.ErrNotFound
}

func (f *fakeNotificationStore) NotificationByDedupeKey(ctx context.Context, key string) (domain.DiscordNotification, error) {
	for _, row := range f.rows {
		if row.DedupeKey == key {
			return row, nil
		}
	}
	return domain.DiscordNotification{}, domain.ErrNotFound
}

func (f *fakeNotificationStore) LatestNotificationForSubject(ctx context.Context,
	subjectType domain.NotificationSubjectType, subjectID string) (domain.DiscordNotification, error) {
	var found *domain.DiscordNotification
	for i := range f.rows {
		row := &f.rows[i]
		if row.SubjectType != subjectType || row.SubjectID != subjectID {
			continue
		}
		if found == nil || row.CreatedAt.After(found.CreatedAt) ||
			(row.CreatedAt.Equal(found.CreatedAt) && row.NotificationID > found.NotificationID) {
			found = row
		}
	}
	if found == nil {
		return domain.DiscordNotification{}, domain.ErrNotFound
	}
	return *found, nil
}

func (f *fakeNotificationStore) RecentNotificationsForRecipient(ctx context.Context,
	recipientUserID int64, limit int) ([]domain.DiscordNotification, error) {
	out := make([]domain.DiscordNotification, 0, limit)
	for _, row := range f.rows {
		if row.RecipientUserID == recipientUserID {
			out = append(out, row)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.After(out[j].CreatedAt)
		}
		return out[i].NotificationID > out[j].NotificationID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeNotificationStore) NotificationQueueStats(ctx context.Context) (domain.NotificationQueueStats, error) {
	var stats domain.NotificationQueueStats
	for _, row := range f.rows {
		switch row.Status {
		case domain.NotificationPending:
			if row.AttemptCount == 0 {
				stats.Pending++
			} else {
				stats.Retrying++
			}
		case domain.NotificationFailed:
			stats.Failed++
		}
		if row.SentAt != nil && (stats.LastSentAt == nil || row.SentAt.After(*stats.LastSentAt)) {
			value := *row.SentAt
			stats.LastSentAt = &value
		}
	}
	return stats, nil
}

func (f *fakeNotificationStore) ClaimNotification(ctx context.Context, now time.Time) (domain.DiscordNotification, error) {
	for i := range f.rows {
		row := &f.rows[i]
		if row.Status != domain.NotificationPending || row.NextAttemptAt.After(now) || !row.ExpiresAt.After(now) {
			continue
		}
		row.Status = domain.NotificationSending
		return *row, nil
	}
	return domain.DiscordNotification{}, domain.ErrNotFound
}

func (f *fakeNotificationStore) ResetSendingNotifications(ctx context.Context) (int, error) {
	count := 0
	for i := range f.rows {
		if f.rows[i].Status == domain.NotificationSending {
			f.rows[i].Status = domain.NotificationPending
			count++
		}
	}
	return count, nil
}

func (f *fakeNotificationStore) ExpireNotifications(ctx context.Context, now time.Time,
	audit func(domain.DiscordNotification) domain.AuditEntry) ([]domain.DiscordNotification, error) {
	expired := make([]domain.DiscordNotification, 0, 2)
	for i := range f.rows {
		row := &f.rows[i]
		if row.Status == domain.NotificationPending && !row.ExpiresAt.After(now) {
			row.Status = domain.NotificationExpired
			row.LastErrorCode = domain.NotificationCodeExpired
			if audit != nil {
				f.audits = append(f.audits, audit(*row))
			}
			expired = append(expired, *row)
		}
	}
	return expired, nil
}

func (f *fakeNotificationStore) UpdateNotification(ctx context.Context, update NotificationUpdate) error {
	if f.failUpdate {
		return errors.New("the notification table is unavailable")
	}
	for i := range f.rows {
		row := &f.rows[i]
		if row.NotificationID != update.NotificationID {
			continue
		}
		if update.ExpectedStatus != "" && row.Status != update.ExpectedStatus {
			return domain.ErrConflict
		}
		row.Status = update.Status
		row.AttemptCount = update.AttemptCount
		row.NextAttemptAt = update.NextAttemptAt
		row.LastAttemptAt = update.LastAttemptAt
		row.LastErrorCode = update.LastErrorCode
		row.LastHTTPStatus = update.LastHTTPStatus
		row.SentAt = update.SentAt
		row.DiscordUserID = update.DiscordUserID
		row.DiscordChannelID = update.DiscordChannelID
		row.DiscordMessageID = update.DiscordMessageID
		if update.Audit != nil {
			f.audits = append(f.audits, *update.Audit)
		}
		return nil
	}
	return domain.ErrNotFound
}

func (f *fakeNotificationStore) PurgeNotifications(ctx context.Context, terminalBefore time.Time, limit int) (int, error) {
	kept := make([]domain.DiscordNotification, 0, len(f.rows))
	deleted := 0
	for _, row := range f.rows {
		if deleted < limit && row.Status.Terminal() && row.CreatedAt.Before(terminalBefore) {
			deleted++
			continue
		}
		kept = append(kept, row)
	}
	f.rows = kept
	return deleted, nil
}

// fakeNotificationIdentity is the SQLite identity surface with an injectable
// transient failure.
type fakeNotificationIdentity struct {
	users      map[int64]domain.User
	identities map[int64]domain.DiscordIdentity
	readErr    error
}

func newFakeNotificationIdentity() *fakeNotificationIdentity {
	return &fakeNotificationIdentity{
		users: map[int64]domain.User{}, identities: map[int64]domain.DiscordIdentity{},
	}
}

func (f *fakeNotificationIdentity) GetUserByID(ctx context.Context, userID int64) (domain.User, error) {
	if f.readErr != nil {
		return domain.User{}, f.readErr
	}
	user, ok := f.users[userID]
	if !ok {
		return domain.User{}, domain.ErrNotFound
	}
	return user, nil
}

func (f *fakeNotificationIdentity) DiscordIdentity(ctx context.Context, userID int64) (domain.DiscordIdentity, error) {
	if f.readErr != nil {
		return domain.DiscordIdentity{}, f.readErr
	}
	return f.identities[userID], nil
}

// fakeBotScript queues one outcome per OpenDirectMessage/SendDirectMessage call.
type fakeBotScript struct {
	botErr     error
	botProfile domain.DiscordProfile
	guildErr   error
	openErrs   []error
	sendErrs   []error
	channelID  string
	messageID  string
	opens      int
	sends      int
	lastUserID string
	lastText   string
}

func (f *fakeBotScript) BotIdentity(ctx context.Context, token string) (domain.DiscordProfile, error) {
	if f.botErr != nil {
		return domain.DiscordProfile{}, f.botErr
	}
	if f.botProfile.ID == "" {
		return domain.DiscordProfile{ID: "1", UserName: "guildbank", GlobalName: "GuildBank"}, nil
	}
	return f.botProfile, nil
}

func (f *fakeBotScript) GuildExists(ctx context.Context, token, guildID string) error {
	return f.guildErr
}

func (f *fakeBotScript) OpenDirectMessage(ctx context.Context, token, discordUserID string) (string, error) {
	f.opens++
	f.lastUserID = discordUserID
	var err error
	if len(f.openErrs) > 0 {
		err, f.openErrs = f.openErrs[0], f.openErrs[1:]
	}
	if err != nil {
		return "", err
	}
	if f.channelID == "" {
		return "channel-1", nil
	}
	return f.channelID, nil
}

func (f *fakeBotScript) SendDirectMessage(ctx context.Context, token, channelID, content string) (string, error) {
	f.sends++
	f.lastText = content
	var err error
	if len(f.sendErrs) > 0 {
		err, f.sendErrs = f.sendErrs[0], f.sendErrs[1:]
	}
	if err != nil {
		return "", err
	}
	if f.messageID == "" {
		return "message-1", nil
	}
	return f.messageID, nil
}

// notificationTestSettings builds a ready settings map. A nil override keeps the
// defaults.
func notificationTestSettings(overrides map[string]string) fakeSettings {
	values := fakeSettings{
		"GuildName":                   "Aeternus",
		"DiscordNotificationsEnabled": "true",
		"DiscordBotClientId":          "123456789012345678",
		"DiscordBotToken":             "bot-token",
		"DiscordGuildId":              "876543210987654321",
	}
	for key, value := range overrides {
		values[key] = value
	}
	return values
}

// notificationTestClock is a mutable clock shared by the service and the test.
type notificationTestClock struct{ at time.Time }

func (c *notificationTestClock) now() time.Time { return c.at }

func newNotificationTestService(store NotificationStore, identities NotificationIdentityStore,
	bot DiscordBotAPI, settings NotificationSettings, clock *notificationTestClock) *NotificationService {
	if settings == nil {
		settings = notificationTestSettings(nil)
	}
	service := NewNotificationService(settings, store, identities, bot, nil, nil)
	service.now = clock.now
	return service
}

// seedNotification stores one row directly, bypassing InsertNotification's
// dedupe check so a test can model any state.
func seedNotification(store *fakeNotificationStore, row domain.DiscordNotification) domain.DiscordNotification {
	if row.NotificationID == 0 {
		row.NotificationID = store.nextID
		store.nextID++
	}
	store.rows = append(store.rows, row)
	return row
}

func notificationTestUser(userID int64, role domain.Role, disabled bool) domain.User {
	return domain.User{ID: userID, UserName: "member", AccessLevel: string(role),
		Disabled: disabled, AccountStatus: string(domain.AccountStatusApproved)}
}

func notificationTestLink(userID int64, discordID string, linkedAt time.Time) domain.DiscordIdentity {
	value := linkedAt
	return domain.DiscordIdentity{UserID: userID, DiscordUserID: discordID,
		DiscordUserName: "keldor", LinkedAt: &value}
}
