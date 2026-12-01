package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

var notificationBaseTime = time.Date(2026, 11, 30, 18, 4, 0, 0, time.UTC)

// failingSettings models an unreadable settings store.
type failingSettings struct{}

func (failingSettings) Values(ctx context.Context) (map[string]string, error) {
	return nil, errors.New("settings unavailable")
}

func testDecisionRequest(requesterID int64) domain.InventoryRequest {
	decidedAt := notificationBaseTime.Add(-time.Minute)
	return domain.InventoryRequest{
		RequestID: 7, GuildBankItemID: 3, ItemName: "Cloak of Flames",
		RequestedQuantity: 5, CharacterName: "Icefear",
		RequesterKind: domain.RequesterMember, RequesterUserID: &requesterID,
		RequesterUserName: "member", Status: domain.RequestPending,
		CorrelationID: "corr-7", CreatedAt: notificationBaseTime.Add(-time.Hour),
		DecidedAt: &decidedAt,
	}
}

func TestEnqueueRequestDecisionCreatesOneRowAndQueuedAudit(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)
	request := testDecisionRequest(7)

	svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
		Request: request, Approved: true, IssuedQuantity: 3, OfficerNote: "handled at raid",
		Actor: testActor(), CorrelationID: "corr-7", SourceIP: "203.0.113.9",
	})

	if len(store.rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(store.rows))
	}
	row := store.rows[0]
	if row.NotificationType != domain.NotificationRequestApproved ||
		row.SubjectType != domain.NotificationSubjectRequest || row.SubjectID != "7" {
		t.Fatalf("row identity = %+v", row)
	}
	if row.RecipientUserID != 7 || row.Status != domain.NotificationPending || row.AttemptCount != 0 {
		t.Fatalf("row state = %+v", row)
	}
	if !strings.Contains(row.MessageText, "3 of 5") ||
		!strings.Contains(row.MessageText, "handled at raid") ||
		!strings.Contains(row.MessageText, "Character:\nIcefear") {
		t.Fatalf("message = %q", row.MessageText)
	}
	if row.DedupeKey != "request:7:approved" {
		t.Fatalf("dedupe key = %q", row.DedupeKey)
	}
	if !row.EventAt.Equal(*request.DecidedAt) {
		t.Fatalf("EventAt = %s, want the request's DecidedAt %s", row.EventAt, *request.DecidedAt)
	}
	if !row.CreatedAt.Equal(notificationBaseTime) {
		t.Fatalf("CreatedAt = %s", row.CreatedAt)
	}
	if !row.ExpiresAt.Equal(notificationBaseTime.Add(24 * time.Hour)) {
		t.Fatalf("ExpiresAt = %s", row.ExpiresAt)
	}
	if len(store.audits) != 1 || store.audits[0].EventType != "NOTIFICATION_QUEUED" {
		t.Fatalf("audits = %+v", store.audits)
	}
	payload := string(store.audits[0].NewValues)
	for _, forbidden := range []string{"Cloak of Flames", "handled at raid", "Your request"} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("queued audit carried message content %q: %s", forbidden, payload)
		}
	}
	if !strings.Contains(payload, `"messageLength"`) || !strings.Contains(payload, `"method":"request"`) {
		t.Fatalf("queued audit payload = %s", payload)
	}
}

func TestRequestDecisionMessagesCarryTheCharacterSnapshot(t *testing.T) {
	t.Run("approval", func(t *testing.T) {
		clock := &notificationTestClock{at: notificationBaseTime}
		store := newFakeNotificationStore()
		svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)
		svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
			Request: testDecisionRequest(7), Approved: true, IssuedQuantity: 3,
			OfficerNote: "handled at raid", Actor: testActor(), CorrelationID: "corr-7",
		})
		want := "Your request for:\n\n" +
			"Cloak of Flames\n\n" +
			"Character:\nIcefear\n\n" +
			"Quantity:\n3 of 5\n\n" +
			"has been approved and sent to your parcel.\n\n" +
			"Officer Note:\nhandled at raid"
		if got := store.rows[0].MessageText; got != want {
			t.Fatalf("approval message = %q, want %q", got, want)
		}
	})

	t.Run("denial", func(t *testing.T) {
		clock := &notificationTestClock{at: notificationBaseTime}
		store := newFakeNotificationStore()
		svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)
		svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
			Request: testDecisionRequest(7), Approved: false,
			OfficerNote: "no stock", Actor: testActor(), CorrelationID: "corr-7",
		})
		want := "Your request for:\n\n" +
			"Cloak of Flames\n\n" +
			"Character:\nIcefear\n\n" +
			"Quantity:\n5\n\n" +
			"has been denied.\n\n" +
			"Officer Note:\nno stock"
		if got := store.rows[0].MessageText; got != want {
			t.Fatalf("denial message = %q, want %q", got, want)
		}
	})
}

func TestEnqueueDuplicateIsAnIdempotentSuccess(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)
	command := RequestDecisionNotification{
		Request: testDecisionRequest(7), Approved: false, OfficerNote: "no stock",
		Actor: testActor(), CorrelationID: "corr-7", SourceIP: "203.0.113.9",
	}
	svc.EnqueueRequestDecision(context.Background(), command)
	svc.EnqueueRequestDecision(context.Background(), command)
	if len(store.rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(store.rows))
	}
	if len(store.audits) != 1 {
		t.Fatalf("audits = %d, want 1 (a duplicate writes no second event)", len(store.audits))
	}
	if store.rows[0].NotificationType != domain.NotificationRequestDenied ||
		!strings.Contains(store.rows[0].MessageText, "no stock") ||
		!strings.Contains(store.rows[0].MessageText, "Character:\nIcefear") {
		t.Fatalf("denial row = %+v", store.rows[0])
	}
}

func TestEnqueueSkipsPublicDisabledAndUnreadableSettings(t *testing.T) {
	t.Run("public request", func(t *testing.T) {
		clock := &notificationTestClock{at: notificationBaseTime}
		store := newFakeNotificationStore()
		svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, nil, clock)
		request := testDecisionRequest(0)
		request.RequesterKind = domain.RequesterPublic
		request.RequesterUserID = nil
		svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
			Request: request, Approved: true, IssuedQuantity: 1, Actor: testActor(), CorrelationID: "c",
		})
		if len(store.rows) != 0 {
			t.Fatalf("a public request queued %d rows", len(store.rows))
		}
	})
	t.Run("feature disabled", func(t *testing.T) {
		clock := &notificationTestClock{at: notificationBaseTime}
		store := newFakeNotificationStore()
		settings := notificationTestSettings(map[string]string{"DiscordNotificationsEnabled": "false"})
		svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, settings, clock)
		svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
			Request: testDecisionRequest(7), Approved: true, IssuedQuantity: 5,
			Actor: testActor(), CorrelationID: "c",
		})
		if len(store.rows) != 0 {
			t.Fatalf("a disabled feature queued %d rows", len(store.rows))
		}
	})
	t.Run("settings unavailable", func(t *testing.T) {
		clock := &notificationTestClock{at: notificationBaseTime}
		store := newFakeNotificationStore()
		svc := newNotificationTestService(store, newFakeNotificationIdentity(), &fakeBotScript{}, failingSettings{}, clock)
		svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
			Request: testDecisionRequest(7), Approved: true, IssuedQuantity: 5,
			Actor: testActor(), CorrelationID: "c",
		})
		if len(store.rows) != 0 {
			t.Fatalf("an unreadable configuration queued %d rows", len(store.rows))
		}
	})
}

func TestEnqueueFailureIsLoggedAndAuditedWithoutBlocking(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	store.failInsert = true
	audit := &fakeAdmin{}
	svc := NewNotificationService(notificationTestSettings(nil), store, newFakeNotificationIdentity(),
		&fakeBotScript{}, audit, nil)
	svc.now = clock.now

	svc.EnqueueRequestDecision(context.Background(), RequestDecisionNotification{
		Request: testDecisionRequest(7), Approved: true, IssuedQuantity: 5,
		Actor: testActor(), CorrelationID: "corr-7", SourceIP: "203.0.113.9",
	})
	if len(store.rows) != 0 {
		t.Fatalf("rows = %d", len(store.rows))
	}
	if len(audit.audits) != 1 || audit.audits[0].EventType != "NOTIFICATION_ENQUEUE_FAILED" {
		t.Fatalf("audits = %+v", audit.audits)
	}
	entry := audit.audits[0]
	if entry.RecordID != "7" || entry.TableName != "InventoryRequest" || entry.CorrelationID != "corr-7" {
		t.Fatalf("enqueue-failed audit = %+v", entry)
	}
	payload := string(entry.NewValues)
	for _, forbidden := range []string{"notificationId", "messageLength", "Cloak", "Your request"} {
		if strings.Contains(payload, forbidden) {
			t.Fatalf("enqueue-failed payload carried %q: %s", forbidden, payload)
		}
	}
	if !strings.Contains(payload, `"reason":"queue_insert_failed"`) {
		t.Fatalf("enqueue-failed payload = %s", payload)
	}
}

func TestManualMessageQueuesWithNonceReplayAndRankRules(t *testing.T) {
	clock := &notificationTestClock{at: notificationBaseTime}
	store := newFakeNotificationStore()
	identities := newFakeNotificationIdentity()
	identities.users[7] = notificationTestUser(7, domain.RoleMember, false)
	identities.identities[7] = notificationTestLink(7, "123456789012345678", notificationBaseTime.Add(-time.Hour))
	svc := newNotificationTestService(store, identities, &fakeBotScript{}, nil, clock)
	input := ManualMessageInput{
		TargetUserID: 7, Message: "  raid starts at eight  ", Nonce: "abcdefghijklmnop",
		Actor: testActor(), CorrelationID: "corr-m", SourceIP: "203.0.113.9",
	}

	result, err := svc.SendManual(context.Background(), input)
	if err != nil || result.NotificationID == 0 || result.AlreadyQueued {
		t.Fatalf("SendManual = %+v, %v", result, err)
	}
	if len(store.rows) != 1 || len(store.audits) != 1 {
		t.Fatalf("rows/audits = %d/%d", len(store.rows), len(store.audits))
	}
	row := store.rows[0]
	if row.NotificationType != domain.NotificationManualMessage || row.SubjectType != domain.NotificationSubjectUser ||
		row.SubjectID != "7" || row.RecipientUserID != 7 {
		t.Fatalf("row = %+v", row)
	}
	if row.MessageText != "Message from Aeternus:\n\nraid starts at eight" {
		t.Fatalf("message = %q", row.MessageText)
	}
	if row.DedupeKey != "manual:1:7:abcdefghijklmnop" {
		t.Fatalf("dedupe key = %q", row.DedupeKey)
	}
	if !row.EventAt.Equal(notificationBaseTime) || !row.CreatedAt.Equal(notificationBaseTime) {
		t.Fatalf("manual event/created times = %s/%s", row.EventAt, row.CreatedAt)
	}
	payload := string(store.audits[0].NewValues)
	if !strings.Contains(payload, `"method":"manual"`) || strings.Contains(payload, "raid starts") {
		t.Fatalf("manual audit payload = %s", payload)
	}

	replay, err := svc.SendManual(context.Background(), input)
	if err != nil || !replay.AlreadyQueued || replay.NotificationID != result.NotificationID {
		t.Fatalf("replay = %+v, %v", replay, err)
	}
	if len(store.rows) != 1 || len(store.audits) != 1 {
		t.Fatalf("a replay wrote rows/audits = %d/%d", len(store.rows), len(store.audits))
	}

	input.Message = "different text"
	if _, err := svc.SendManual(context.Background(), input); err == nil {
		t.Fatal("a reused nonce with different text was accepted")
	}
	if len(store.rows) != 1 {
		t.Fatalf("rows after the conflicting replay = %d", len(store.rows))
	}

	reversed := input
	reversed.TargetUserID = 7
	reversed.Message = "hi"
	reversed.Actor = domain.Actor{UserID: 2, UserName: "officer1", Role: domain.RoleOfficer}
	identities.users[7] = notificationTestUser(7, domain.RoleAdmin, false)
	if _, err := svc.SendManual(context.Background(), reversed); !errors.Is(err, domain.ErrForbidden) {
		t.Fatalf("officer message to an administrator = %v, want forbidden", err)
	}
}
