package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

func workerFixture(t *testing.T) (*NotificationService, *fakeNotificationStore, *fakeNotificationIdentity,
	*fakeBotScript, *notificationTestClock) {
	t.Helper()
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	identities := newFakeNotificationIdentity()
	identities.users[7] = notificationTestUser(7, domain.RoleMember, false)
	identities.identities[7] = notificationTestLink(7, "123456789012345678", notificationBaseTime.Add(-time.Hour))
	bot := &fakeBotScript{channelID: "channel-1", messageID: "message-1"}
	return newNotificationTestService(store, identities, bot, nil, clock), store, identities, bot, clock
}

func seedDueNotification(store *fakeNotificationStore, at time.Time) domain.DiscordNotification {
	return seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationRequestApproved, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectRequest, SubjectID: "7",
		DedupeKey: "request:7:approved", MessageText: "Your request for:\n\nCloak",
		Status: domain.NotificationPending, NextAttemptAt: at, ExpiresAt: at.Add(24 * time.Hour),
		EventAt: at.Add(-time.Minute), CreatedAt: at, CorrelationID: "corr-7",
	})
}

func TestWorkerDeliversAndRecordsEvidence(t *testing.T) {
	svc, store, _, bot, clock := workerFixture(t)
	seedDueNotification(store, clock.at)

	svc.poll(context.Background())

	row := store.rows[0]
	if row.Status != domain.NotificationSent || row.AttemptCount != 1 {
		t.Fatalf("row = %+v", row)
	}
	if row.DiscordUserID != "123456789012345678" || row.DiscordChannelID != "channel-1" ||
		row.DiscordMessageID != "message-1" || row.SentAt == nil {
		t.Fatalf("delivery evidence = %+v", row)
	}
	if bot.opens != 1 || bot.sends != 1 {
		t.Fatalf("bot calls = open %d send %d", bot.opens, bot.sends)
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_SENT" {
		t.Fatalf("audits = %+v", store.audits)
	}
	if store.audits[0].UserName != "system" || store.audits[0].UserID != 0 {
		t.Fatalf("sent audit actor = %+v", store.audits[0])
	}
}

func TestWorkerSkipMatrix(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeNotificationIdentity)
		code  string
	}{
		{"missing account", func(f *fakeNotificationIdentity) {
			delete(f.users, 7)
		}, domain.NotificationCodeRecipientMissing},
		{"disabled account", func(f *fakeNotificationIdentity) {
			f.users[7] = notificationTestUser(7, domain.RoleMember, true)
		}, domain.NotificationCodeRecipientDisabled},
		{"not linked", func(f *fakeNotificationIdentity) {
			f.identities[7] = domain.DiscordIdentity{UserID: 7}
		}, domain.NotificationCodeDiscordNotLinked},
		{"link time unknown", func(f *fakeNotificationIdentity) {
			f.identities[7] = domain.DiscordIdentity{UserID: 7, DiscordUserID: "123", DiscordUserName: "k"}
		}, domain.NotificationCodeLinkTimeUnknown},
		{"linked after event", func(f *fakeNotificationIdentity) {
			f.identities[7] = notificationTestLink(7, "123", notificationBaseTime.Add(time.Minute))
		}, domain.NotificationCodeLinkedAfterEvent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, identities, bot, clock := workerFixture(t)
			tc.setup(identities)
			seedDueNotification(store, clock.at)
			svc.poll(context.Background())

			stored := store.rows[0]
			if stored.Status != domain.NotificationSkipped || stored.LastErrorCode != tc.code {
				t.Fatalf("row = %+v", stored)
			}
			if stored.AttemptCount != 0 {
				t.Fatalf("a precondition skip consumed attempts: %d", stored.AttemptCount)
			}
			if bot.opens != 0 || bot.sends != 0 {
				t.Fatal("a skipped row reached Discord")
			}
			if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_SKIPPED" {
				t.Fatalf("audits = %+v", store.audits)
			}
			if stored.DiscordUserID != "" || stored.DiscordMessageID != "" {
				t.Fatalf("a skipped row recorded identity evidence: %+v", stored)
			}
		})
	}
}

func TestWorkerDefersTransientIdentityFailureWithoutBurningAnAttempt(t *testing.T) {
	svc, store, identities, bot, clock := workerFixture(t)
	identities.readErr = errors.New("sqlite is locked")
	seedDueNotification(store, clock.at)

	svc.poll(context.Background())

	row := store.rows[0]
	if row.Status != domain.NotificationPending || row.AttemptCount != 0 {
		t.Fatalf("row = %+v", row)
	}
	if !row.NextAttemptAt.Equal(clock.at.Add(notificationIdentityBackoff)) {
		t.Fatalf("NextAttemptAt = %s, want a 2-minute backoff", row.NextAttemptAt)
	}
	if row.LastErrorCode != domain.NotificationCodeIdentityStoreUnavail {
		t.Fatalf("LastErrorCode = %q", row.LastErrorCode)
	}
	if len(store.audits) != 0 {
		t.Fatalf("a deferral wrote an audit row: %+v", store.audits)
	}
	if bot.opens != 0 {
		t.Fatal("a deferred row reached Discord")
	}
}

func TestWorkerTransientFailureRetriesExactlySixAttempts(t *testing.T) {
	svc, store, _, bot, clock := workerFixture(t)
	bot.openErrs = []error{
		&domain.DiscordBotError{StatusCode: 500, Code: domain.NotificationCodeTransient},
		&domain.DiscordBotError{StatusCode: 502, Code: domain.NotificationCodeTransient},
		&domain.DiscordBotError{StatusCode: 503, Code: domain.NotificationCodeTransient},
		&domain.DiscordBotError{StatusCode: 504, Code: domain.NotificationCodeTransient},
		&domain.DiscordBotError{StatusCode: 500, Code: domain.NotificationCodeTransient},
		&domain.DiscordBotError{StatusCode: 500, Code: domain.NotificationCodeTransient},
	}
	seedDueNotification(store, clock.at)

	for attempt := 1; attempt <= 6; attempt++ {
		clock.at = store.rows[0].NextAttemptAt
		svc.poll(context.Background())
		row := store.rows[0]
		if attempt < 6 {
			if row.Status != domain.NotificationPending || row.AttemptCount != uint32(attempt) {
				t.Fatalf("attempt %d row = %+v", attempt, row)
			}
			if !row.NextAttemptAt.After(clock.at) {
				t.Fatalf("attempt %d NextAttemptAt = %s", attempt, row.NextAttemptAt)
			}
			continue
		}
		if row.Status != domain.NotificationFailed || row.AttemptCount != 6 ||
			row.LastErrorCode != domain.NotificationCodeRetryExhausted {
			t.Fatalf("final row = %+v", row)
		}
	}
	if bot.opens != 6 {
		t.Fatalf("opens = %d, want exactly 6", bot.opens)
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_FAILED" {
		t.Fatalf("audits = %+v", store.audits)
	}
}

func TestWorkerPausesOn401WithoutBurningAttemptsAndResumes(t *testing.T) {
	svc, store, _, bot, clock := workerFixture(t)
	bot.openErrs = []error{
		&domain.DiscordBotError{StatusCode: 401, Code: domain.NotificationCodeBotUnauthorized},
	}
	seedDueNotification(store, clock.at)
	svc.poll(context.Background())

	row := store.rows[0]
	if row.Status != domain.NotificationPending || row.AttemptCount != 0 {
		t.Fatalf("row after 401 = %+v", row)
	}
	if paused, reason := svc.WorkerPaused(); !paused || reason != domain.NotificationCodeBotUnauthorized {
		t.Fatalf("paused = %v %q", paused, reason)
	}
	if len(store.audits) != 0 {
		t.Fatalf("a 401 wrote an audit row: %+v", store.audits)
	}

	// While paused and inside the re-check window nothing is claimed.
	svc.poll(context.Background())
	if bot.opens != 1 {
		t.Fatalf("opens while paused = %d", bot.opens)
	}

	// After the window the token is re-tested and a working token resumes.
	clock.at = clock.at.Add(notificationPauseRecheck)
	svc.poll(context.Background())
	if paused, _ := svc.WorkerPaused(); paused {
		t.Fatal("the worker stayed paused after a successful token check")
	}
	if store.rows[0].Status != domain.NotificationSent || store.rows[0].AttemptCount != 1 {
		t.Fatalf("row after resume = %+v", store.rows[0])
	}
}

func TestWorkerRateLimitSchedulesAndPausesAllSends(t *testing.T) {
	svc, store, _, bot, clock := workerFixture(t)
	bot.openErrs = []error{
		&domain.DiscordBotError{StatusCode: 429, Code: domain.NotificationCodeRateLimited,
			RetryAfter: 2 * time.Minute},
	}
	seedDueNotification(store, clock.at)
	seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationManualMessage, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectUser, SubjectID: "7",
		DedupeKey: "manual:1:7:a", MessageText: "hi", Status: domain.NotificationPending,
		NextAttemptAt: clock.at, ExpiresAt: clock.at.Add(24 * time.Hour),
		EventAt: clock.at, CreatedAt: clock.at,
	})

	svc.poll(context.Background())
	row := store.rows[0]
	if row.Status != domain.NotificationPending || row.AttemptCount != 0 ||
		row.LastErrorCode != domain.NotificationCodeRateLimited {
		t.Fatalf("rate-limited row = %+v", row)
	}
	if !row.NextAttemptAt.Equal(clock.at.Add(2 * time.Minute)) {
		t.Fatalf("NextAttemptAt = %s", row.NextAttemptAt)
	}
	if bot.opens != 1 || bot.sends != 0 {
		t.Fatalf("calls = open %d send %d", bot.opens, bot.sends)
	}
	// The global pause leaves the second row untouched.
	if store.rows[1].Status != domain.NotificationPending {
		t.Fatalf("second row = %+v", store.rows[1])
	}
}

func TestWorkerPermanentRecipientFailureFailsWithoutRetry(t *testing.T) {
	svc, store, _, bot, clock := workerFixture(t)
	bot.openErrs = []error{
		&domain.DiscordBotError{StatusCode: 403, Code: domain.NotificationCodeRecipientUnreachable},
	}
	seedDueNotification(store, clock.at)
	svc.poll(context.Background())

	row := store.rows[0]
	if row.Status != domain.NotificationFailed || row.AttemptCount != 1 ||
		row.LastErrorCode != domain.NotificationCodeRecipientUnreachable || row.LastHTTPStatus != 403 {
		t.Fatalf("row = %+v", row)
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_FAILED" {
		t.Fatalf("audits = %+v", store.audits)
	}
	// A second poll does not retry the Failed row.
	svc.poll(context.Background())
	if bot.opens != 1 {
		t.Fatalf("a Failed row was retried automatically: opens = %d", bot.opens)
	}
}

func TestWorkerExpiresWithoutCallingDiscord(t *testing.T) {
	svc, store, _, bot, clock := workerFixture(t)
	seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationRequestApproved, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectRequest, SubjectID: "7",
		DedupeKey: "request:7:approved", MessageText: "hello", Status: domain.NotificationPending,
		NextAttemptAt: clock.at.Add(-time.Hour), ExpiresAt: clock.at.Add(-time.Minute),
		EventAt: clock.at.Add(-time.Hour), CreatedAt: clock.at.Add(-time.Hour),
	})
	svc.poll(context.Background())

	if store.rows[0].Status != domain.NotificationExpired ||
		store.rows[0].LastErrorCode != domain.NotificationCodeExpired {
		t.Fatalf("row = %+v", store.rows[0])
	}
	if bot.opens != 0 || bot.sends != 0 {
		t.Fatal("an expired row reached Discord")
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_SKIPPED" ||
		!strings.Contains(string(store.audits[0].NewValues), `"reason":"expired"`) {
		t.Fatalf("audits = %+v", store.audits)
	}
}

func TestWorkerDoesNotClaimWhenNotificationsAreNotReady(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	bot := &fakeBotScript{}
	settings := notificationTestSettings(map[string]string{"DiscordNotificationsEnabled": "false"})
	svc := newNotificationTestService(store, newFakeNotificationIdentity(), bot, settings, clock)
	seedDueNotification(store, clock.at)

	svc.poll(context.Background())
	if store.rows[0].Status != domain.NotificationPending || bot.opens != 0 {
		t.Fatalf("row = %+v, opens = %d", store.rows[0], bot.opens)
	}
}

func TestWorkerStartupResetsSendingRows(t *testing.T) {
	svc, store, _, _, _ := workerFixture(t)
	store.rows = append(store.rows, domain.DiscordNotification{
		NotificationID: 1, NotificationType: domain.NotificationRequestApproved, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectRequest, SubjectID: "7",
		DedupeKey: "request:7:approved", MessageText: "hello", Status: domain.NotificationSending,
		NextAttemptAt: notificationBaseTime, ExpiresAt: notificationBaseTime.Add(time.Hour),
		EventAt: notificationBaseTime, CreatedAt: notificationBaseTime,
	})
	store.nextID = 2
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc.Run(ctx)
	if store.rows[0].Status != domain.NotificationPending {
		t.Fatalf("startup left a Sending row: %+v", store.rows[0])
	}
}

func TestWorkerPurgeDeletesOnlyOldTerminalRows(t *testing.T) {
	svc, store, _, _, clock := workerFixture(t)
	old := clock.at.Add(-discordNotificationRetention - time.Hour)
	store.rows = append(store.rows,
		domain.DiscordNotification{NotificationID: 1, Status: domain.NotificationSent, CreatedAt: old},
		domain.DiscordNotification{NotificationID: 2, Status: domain.NotificationSkipped, CreatedAt: old},
		domain.DiscordNotification{NotificationID: 3, Status: domain.NotificationPending, CreatedAt: old},
		domain.DiscordNotification{NotificationID: 4, Status: domain.NotificationSent, CreatedAt: clock.at},
	)
	store.nextID = 5
	svc.purge(context.Background())
	if len(store.rows) != 2 {
		t.Fatalf("rows after purge = %d: %+v", len(store.rows), store.rows)
	}
	for _, row := range store.rows {
		if row.NotificationID != 3 && row.NotificationID != 4 {
			t.Fatalf("purge kept an unexpected row %+v", row)
		}
	}
}
