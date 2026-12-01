package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

func manualFixture(t *testing.T) (*NotificationService, *fakeNotificationStore, *fakeNotificationIdentity, *notificationTestClock) {
	t.Helper()
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	identities := newFakeNotificationIdentity()
	identities.users[7] = notificationTestUser(7, domain.RoleMember, false)
	identities.identities[7] = notificationTestLink(7, "123456789012345678", notificationBaseTime.Add(-time.Hour))
	return newNotificationTestService(store, identities, &fakeBotScript{}, nil, clock), store, identities, clock
}

func TestManualMessageValidationAndPreconditions(t *testing.T) {
	svc, store, identities, _ := manualFixture(t)
	base := ManualMessageInput{TargetUserID: 7, Message: "hello", Nonce: "abcdefghijklmnop", Actor: testActor()}

	disabled := newNotificationTestService(store, identities, &fakeBotScript{},
		notificationTestSettings(map[string]string{"DiscordNotificationsEnabled": "false"}),
		&notificationTestClock{at: notificationBaseTime})
	if _, err := disabled.SendManual(context.Background(), base); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("disabled send = %v, want ErrUnavailable", err)
	}

	member := base
	member.Actor = domain.Actor{UserID: 9, UserName: "member1", Role: domain.RoleMember}
	if _, err := svc.SendManual(context.Background(), member); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("member send = %v, want ErrForbidden", err)
	}

	missing := base
	missing.TargetUserID = 99
	if _, err := svc.SendManual(context.Background(), missing); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("missing target = %v, want ErrNotFound", err)
	}

	identities.identities[7] = domain.DiscordIdentity{UserID: 7}
	if _, err := svc.SendManual(context.Background(), base); err == nil {
		t.Fatal("an unlinked target was messaged")
	}

	identities.identities[7] = notificationTestLink(7, "123456789012345678", notificationBaseTime.Add(-time.Hour))
	empty := base
	empty.Message = "   "
	if _, err := svc.SendManual(context.Background(), empty); err == nil {
		t.Fatal("an empty message was accepted")
	}
	badNonce := base
	badNonce.Nonce = "short"
	if _, err := svc.SendManual(context.Background(), badNonce); err == nil {
		t.Fatal("a short nonce was accepted")
	}
	if len(store.rows) != 0 {
		t.Fatalf("rejected manual messages wrote %d rows", len(store.rows))
	}
}

func TestManualMessageLimiterRefusesTheSixthMessageInAnHour(t *testing.T) {
	svc, store, _, clock := manualFixture(t)
	for i := 0; i < notificationManualLimit; i++ {
		input := ManualMessageInput{
			TargetUserID: 7, Message: "hello", Nonce: fmt.Sprintf("nonce%011d", i),
			Actor: testActor(), CorrelationID: "c", SourceIP: "203.0.113.9",
		}
		if _, err := svc.SendManual(context.Background(), input); err != nil {
			t.Fatalf("message %d = %v", i+1, err)
		}
		clock.at = clock.at.Add(time.Minute)
	}
	sixth := ManualMessageInput{
		TargetUserID: 7, Message: "hello", Nonce: "nonce99999999999",
		Actor: testActor(), CorrelationID: "c", SourceIP: "203.0.113.9",
	}
	_, err := svc.SendManual(context.Background(), sixth)
	var rate *domain.RateLimitError
	if !errors.As(err, &rate) {
		t.Fatalf("sixth message = %v, want a RateLimitError", err)
	}
	if rate.RetryAfter <= 0 {
		t.Fatalf("RetryAfter = %s", rate.RetryAfter)
	}
	if len(store.rows) != notificationManualLimit {
		t.Fatalf("rows = %d, want %d", len(store.rows), notificationManualLimit)
	}
}

func TestManualEnqueueFailureReturnsBoundedErrorAndNothingIsQueued(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	store.failInsert = true
	identities := newFakeNotificationIdentity()
	identities.users[7] = notificationTestUser(7, domain.RoleMember, false)
	identities.identities[7] = notificationTestLink(7, "123456789012345678", notificationBaseTime.Add(-time.Hour))
	audit := &fakeAdmin{}
	svc := NewNotificationService(notificationTestSettings(nil), store, identities, &fakeBotScript{}, audit, nil)
	svc.now = clock.now

	_, err := svc.SendManual(context.Background(), ManualMessageInput{
		TargetUserID: 7, Message: "hello", Nonce: "abcdefghijklmnop",
		Actor: testActor(), CorrelationID: "corr-m", SourceIP: "203.0.113.9",
	})
	if !errors.Is(err, domain.ErrNotificationQueueFailed) {
		t.Fatalf("manual enqueue failure = %v, want ErrNotificationQueueFailed", err)
	}
	if len(store.rows) != 0 {
		t.Fatalf("rows = %d", len(store.rows))
	}
	if len(audit.audits) != 1 || audit.audits[0].EventType != "NOTIFICATION_ENQUEUE_FAILED" {
		t.Fatalf("audits = %+v", audit.audits)
	}
}

func TestRetryRequeuesOnlyFailedRowsBeforeExpiry(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	identities := newFakeNotificationIdentity()
	identities.users[7] = notificationTestUser(7, domain.RoleMember, false)
	svc := newNotificationTestService(store, identities, &fakeBotScript{}, nil, clock)

	failed := seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationRequestApproved,
		RecipientUserID:  7, SubjectType: domain.NotificationSubjectRequest, SubjectID: "7",
		DedupeKey: "request:7:approved", MessageText: "hello", Status: domain.NotificationFailed,
		AttemptCount: 6, NextAttemptAt: notificationBaseTime, LastErrorCode: domain.NotificationCodeRetryExhausted,
		ExpiresAt: notificationBaseTime.Add(time.Hour), EventAt: notificationBaseTime,
		CreatedAt: notificationBaseTime, CorrelationID: "corr-7",
	})
	requeued, err := svc.Retry(context.Background(), failed.NotificationID, testActor(), "corr-r", "203.0.113.9")
	if err != nil {
		t.Fatalf("Retry: %v", err)
	}
	if requeued.Status != domain.NotificationPending || requeued.AttemptCount != 0 {
		t.Fatalf("requeued = %+v", requeued)
	}
	stored, _ := store.NotificationByID(context.Background(), failed.NotificationID)
	if stored.Status != domain.NotificationPending || stored.AttemptCount != 0 || stored.LastErrorCode != "" {
		t.Fatalf("stored after retry = %+v", stored)
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_REQUEUED" {
		t.Fatalf("audits = %+v", store.audits)
	}
	payload := string(store.audits[0].NewValues)
	if !strings.Contains(payload, `"attemptsReset":true`) || !strings.Contains(payload, `"previousErrorCode":"retry_exhausted"`) {
		t.Fatalf("requeue audit payload = %s", payload)
	}

	sent := seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationManualMessage, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectUser, SubjectID: "7",
		DedupeKey: "manual:1:7:sent", MessageText: "hi", Status: domain.NotificationSent,
		ExpiresAt: notificationBaseTime.Add(time.Hour), EventAt: notificationBaseTime,
		CreatedAt: notificationBaseTime,
	})
	if _, err := svc.Retry(context.Background(), sent.NotificationID, testActor(), "c", ""); err == nil {
		t.Fatal("a Sent row was requeued")
	}

	expired := seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationManualMessage, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectUser, SubjectID: "7",
		DedupeKey: "manual:1:7:expired", MessageText: "hi", Status: domain.NotificationFailed,
		ExpiresAt: notificationBaseTime.Add(-time.Second), EventAt: notificationBaseTime,
		CreatedAt: notificationBaseTime,
	})
	if _, err := svc.Retry(context.Background(), expired.NotificationID, testActor(), "c", ""); err == nil {
		t.Fatal("an expired row was requeued")
	}

	// A manual row addressed to an Administrator is out of an Officer's reach.
	identities.users[8] = notificationTestUser(8, domain.RoleAdmin, false)
	adminTarget := seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationManualMessage, RecipientUserID: 8,
		SubjectType: domain.NotificationSubjectUser, SubjectID: "8",
		DedupeKey: "manual:2:8:x", MessageText: "hi", Status: domain.NotificationFailed,
		ExpiresAt: notificationBaseTime.Add(time.Hour), EventAt: notificationBaseTime,
		CreatedAt: notificationBaseTime,
	})
	officer := domain.Actor{UserID: 2, UserName: "officer1", Role: domain.RoleOfficer}
	if _, err := svc.Retry(context.Background(), adminTarget.NotificationID, officer, "c", ""); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("officer retry of an administrator message = %v, want forbidden", err)
	}
}

func TestNotificationReadsAndUnavailableService(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)
	seedNotification(store, domain.DiscordNotification{
		NotificationType: domain.NotificationRequestDenied, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectRequest, SubjectID: "12", DedupeKey: "request:12:denied",
		MessageText: "hi", Status: domain.NotificationSkipped, NextAttemptAt: notificationBaseTime,
		ExpiresAt: notificationBaseTime.Add(time.Hour), EventAt: notificationBaseTime,
		CreatedAt: notificationBaseTime,
	})
	recent, err := svc.RecentForAccount(context.Background(), 7)
	if err != nil || len(recent) != 1 {
		t.Fatalf("RecentForAccount = %d, %v", len(recent), err)
	}
	row, found, err := svc.LatestForRequest(context.Background(), 12)
	if err != nil || !found || row.SubjectID != "12" {
		t.Fatalf("LatestForRequest = %+v, %v, %v", row, found, err)
	}
	if _, found, err := svc.LatestForRequest(context.Background(), 99); err != nil || found {
		t.Fatalf("missing request row = found %v, %v", found, err)
	}

	var nilService *NotificationService
	if _, err := nilService.RecentForAccount(context.Background(), 7); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("nil service read = %v, want ErrUnavailable", err)
	}
}
