package api

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

// testNotificationStore implements service.NotificationStore in memory so the
// HTTP layer can be exercised without a live MariaDB.
type testNotificationStore struct {
	rows       []domain.DiscordNotification
	nextID     int64
	failInsert bool
}

func newTestNotificationStore() *testNotificationStore {
	return &testNotificationStore{nextID: 1}
}

func (f *testNotificationStore) InsertNotification(ctx context.Context, n domain.DiscordNotification,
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
	return id, nil
}

func (f *testNotificationStore) NotificationByID(ctx context.Context, id int64) (domain.DiscordNotification, error) {
	for _, row := range f.rows {
		if row.NotificationID == id {
			return row, nil
		}
	}
	return domain.DiscordNotification{}, domain.ErrNotFound
}

func (f *testNotificationStore) NotificationByDedupeKey(ctx context.Context, key string) (domain.DiscordNotification, error) {
	for _, row := range f.rows {
		if row.DedupeKey == key {
			return row, nil
		}
	}
	return domain.DiscordNotification{}, domain.ErrNotFound
}

func (f *testNotificationStore) LatestNotificationForSubject(ctx context.Context,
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

func (f *testNotificationStore) RecentNotificationsForRecipient(ctx context.Context,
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

func (f *testNotificationStore) NotificationQueueStats(ctx context.Context) (domain.NotificationQueueStats, error) {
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
	}
	return stats, nil
}

func (f *testNotificationStore) ClaimNotification(ctx context.Context, now time.Time) (domain.DiscordNotification, error) {
	return domain.DiscordNotification{}, domain.ErrNotFound
}

func (f *testNotificationStore) ResetSendingNotifications(ctx context.Context) (int, error) {
	return 0, nil
}

func (f *testNotificationStore) ExpireNotifications(ctx context.Context, now time.Time,
	audit func(domain.DiscordNotification) domain.AuditEntry) ([]domain.DiscordNotification, error) {
	return nil, nil
}

func (f *testNotificationStore) UpdateNotification(ctx context.Context, update service.NotificationUpdate) error {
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
		return nil
	}
	return domain.ErrNotFound
}

func (f *testNotificationStore) PurgeNotifications(ctx context.Context, terminalBefore time.Time, limit int) (int, error) {
	return 0, nil
}

// testBotClient is a scripted service.DiscordBotAPI.
type testBotClient struct {
	botErr    error
	guildErr  error
	openErr   error
	sendErr   error
	channelID string
	messageID string
	opens     int
	sends     int
}

func (b *testBotClient) BotIdentity(ctx context.Context, token string) (domain.DiscordProfile, error) {
	if b.botErr != nil {
		return domain.DiscordProfile{}, b.botErr
	}
	return domain.DiscordProfile{ID: "42", UserName: "guildbank", GlobalName: "GuildBank"}, nil
}

func (b *testBotClient) GuildExists(ctx context.Context, token, guildID string) error {
	return b.guildErr
}

func (b *testBotClient) OpenDirectMessage(ctx context.Context, token, discordUserID string) (string, error) {
	b.opens++
	if b.openErr != nil {
		return "", b.openErr
	}
	if b.channelID == "" {
		return "channel-1", nil
	}
	return b.channelID, nil
}

func (b *testBotClient) SendDirectMessage(ctx context.Context, token, channelID, content string) (string, error) {
	b.sends++
	if b.sendErr != nil {
		return "", b.sendErr
	}
	if b.messageID == "" {
		return "message-1", nil
	}
	return b.messageID, nil
}
