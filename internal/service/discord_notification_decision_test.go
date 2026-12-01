package service

import (
	"context"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// decisionNotificationFixture wires an AdminInventoryService to a ready
// notification service backed by in-memory fakes.
func decisionNotificationFixture(store *fakeAdmin) (*AdminInventoryService, *fakeNotificationStore) {
	notifStore := newFakeNotificationStore()
	svc := testAdminService(store, nil, requestTestNow)
	notifications := NewNotificationService(notificationTestSettings(nil), notifStore,
		newFakeNotificationIdentity(), &fakeBotScript{}, store, nil)
	notifications.now = func() time.Time { return requestTestNow }
	svc.AttachNotifications(notifications)
	return svc, notifStore
}

func auditsOf(store *fakeAdmin, eventType string) []domain.AuditEntry {
	matches := make([]domain.AuditEntry, 0, 2)
	for _, entry := range store.audits {
		if entry.EventType == eventType {
			matches = append(matches, entry)
		}
	}
	return matches
}

func TestApprovalEnqueuesAfterCommit(t *testing.T) {
	ctx := context.Background()
	store := newFakeAdmin()
	lot := requestTestLot(store, 5)
	request := seedAdminRequest(store, 99, 5, requestTestNow)
	svc, notifStore := decisionNotificationFixture(store)

	updated, err := svc.ApproveRequest(ctx, domain.ApproveRequestInput{
		RequestID: request.RequestID, ExpectedModAt: lot.ModAt,
		Note: "handled at raid", Actor: officerActor(), CorrelationID: "corr-approve",
		SourceIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("ApproveRequest: %v", err)
	}
	if updated.Status != domain.RequestCompleted {
		t.Fatalf("request = %+v", updated)
	}
	if len(notifStore.rows) != 1 {
		t.Fatalf("notification rows = %d, want 1", len(notifStore.rows))
	}
	row := notifStore.rows[0]
	if row.NotificationType != domain.NotificationRequestApproved || row.RecipientUserID != 7 ||
		row.SubjectID != "99" || row.CorrelationID != "corr-approve" {
		t.Fatalf("notification row = %+v", row)
	}
	if row.EventAt.IsZero() || !row.EventAt.Equal(*updated.DecidedAt) {
		t.Fatalf("EventAt = %s, want the committed DecidedAt %v", row.EventAt, updated.DecidedAt)
	}
	if len(notifStore.audits) != 1 || notifStore.audits[0].EventType != "NOTIFICATION_QUEUED" {
		t.Fatalf("queued audits = %+v", notifStore.audits)
	}
	if len(auditsOf(store, "REQUEST_COMPLETED")) != 1 {
		t.Fatalf("authoritative audit missing: %+v", store.audits)
	}
}

func TestApprovalEnqueueFailureNeverBlocksIssuance(t *testing.T) {
	ctx := context.Background()
	store := newFakeAdmin()
	lot := requestTestLot(store, 5)
	request := seedAdminRequest(store, 100, 5, requestTestNow)
	svc, notifStore := decisionNotificationFixture(store)
	notifStore.failInsert = true

	updated, err := svc.ApproveRequest(ctx, domain.ApproveRequestInput{
		RequestID: request.RequestID, ExpectedModAt: lot.ModAt,
		Actor: officerActor(), CorrelationID: "corr-approve", SourceIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("a failed notification insert failed the approval: %v", err)
	}
	if updated.Status != domain.RequestCompleted || updated.IssuedQuantity == nil || *updated.IssuedQuantity != 5 {
		t.Fatalf("request = %+v", updated)
	}
	if len(store.movements) != 1 || len(auditsOf(store, "REQUEST_COMPLETED")) != 1 {
		t.Fatalf("the decision was not fully committed: movements=%d audits=%+v",
			len(store.movements), store.audits)
	}
	if len(notifStore.rows) != 0 {
		t.Fatalf("notification rows = %d", len(notifStore.rows))
	}
	failed := auditsOf(store, "NOTIFICATION_ENQUEUE_FAILED")
	if len(failed) != 1 || failed[0].RecordID != "100" || failed[0].CorrelationID != "corr-approve" {
		t.Fatalf("enqueue-failed audit = %+v", failed)
	}
}

func TestDenialEnqueueFailureNeverBlocksTheDenial(t *testing.T) {
	ctx := context.Background()
	store := newFakeAdmin()
	requestTestLot(store, 5)
	request := seedAdminRequest(store, 101, 5, requestTestNow)
	svc, notifStore := decisionNotificationFixture(store)
	notifStore.failInsert = true

	denied, err := svc.DenyRequest(ctx, domain.DenyRequestInput{
		RequestID: request.RequestID, Reason: "no stock this lockout",
		Actor: officerActor(), CorrelationID: "corr-deny", SourceIP: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("a failed notification insert failed the denial: %v", err)
	}
	if denied.Status != domain.RequestDenied {
		t.Fatalf("request = %+v", denied)
	}
	if len(store.movements) != 0 {
		t.Fatalf("denial wrote %d movements", len(store.movements))
	}
	if len(auditsOf(store, "REQUEST_DENIED")) != 1 {
		t.Fatalf("authoritative denial audit missing: %+v", store.audits)
	}
	if len(auditsOf(store, "NOTIFICATION_ENQUEUE_FAILED")) != 1 {
		t.Fatalf("enqueue-failed audit missing: %+v", store.audits)
	}
}

func TestDecisionAuditFailureStillRollsTheDecisionBack(t *testing.T) {
	ctx := context.Background()
	store := newFakeAdmin()
	lot := requestTestLot(store, 5)
	request := seedAdminRequest(store, 102, 5, requestTestNow)
	svc, notifStore := decisionNotificationFixture(store)
	store.failAudit = true

	if _, err := svc.ApproveRequest(ctx, domain.ApproveRequestInput{
		RequestID: request.RequestID, ExpectedModAt: lot.ModAt,
		Actor: officerActor(), CorrelationID: "corr-approve",
	}); err == nil {
		t.Fatal("an audit failure committed the approval")
	}
	if store.requests[0].Status != domain.RequestPending {
		t.Fatalf("request after rollback = %+v", store.requests[0])
	}
	if len(store.movements) != 0 || len(store.audits) != 0 {
		t.Fatalf("rollback left movements=%d audits=%d", len(store.movements), len(store.audits))
	}
	if len(notifStore.rows) != 0 {
		t.Fatal("a rolled-back decision still queued a notification")
	}
	if _, err := svc.DenyRequest(ctx, domain.DenyRequestInput{
		RequestID: request.RequestID, Reason: "nope", Actor: officerActor(), CorrelationID: "corr-deny",
	}); err == nil {
		t.Fatal("a denial committed while its audit insert fails")
	}
}
