package service

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Panazule/guildbank/internal/domain"
)

// TestNotificationAuditEventsAreOfficerScoped pins the deliberate allowlist
// change: exactly six NOTIFICATION_* events exist, Officers see them, the
// Administrator view is the derived union, and no duplicate entry crept in.
func TestNotificationAuditEventsAreOfficerScoped(t *testing.T) {
	want := []string{
		"NOTIFICATION_QUEUED", "NOTIFICATION_SENT", "NOTIFICATION_FAILED",
		"NOTIFICATION_SKIPPED", "NOTIFICATION_REQUEUED", "NOTIFICATION_ENQUEUE_FAILED",
	}
	for _, event := range want {
		if !auditEventIn(OfficerAuditEventTypes, event) {
			t.Fatalf("officer scope is missing %s", event)
		}
		if !auditEventIn(AdminAuditEventTypes, event) {
			t.Fatalf("administrator scope is missing %s", event)
		}
	}
	seen := map[string]bool{}
	notificationCount := 0
	for _, event := range AdminAuditEventTypes {
		if seen[event] {
			t.Fatalf("duplicate audit allowlist entry %s", event)
		}
		seen[event] = true
		if strings.HasPrefix(event, "NOTIFICATION_") {
			notificationCount++
		}
	}
	if notificationCount != len(want) {
		t.Fatalf("NOTIFICATION_* allowlist count = %d, want %d", notificationCount, len(want))
	}
	// The normalizer is what the viewer uses, so prove the new events pass it.
	if _, err := NormalizeAuditFilter(domain.AuditFilter{
		EventTypes: OfficerAuditEventTypes, EventType: "NOTIFICATION_QUEUED",
		Page: 1, PageSize: 50,
	}); err != nil {
		t.Fatalf("officer filter for NOTIFICATION_QUEUED = %v", err)
	}
	var nilService *NotificationService
	if _, err := nilService.RecentForAccount(context.Background(), 1); !errors.Is(err, domain.ErrUnavailable) {
		t.Fatalf("nil notification service = %v", err)
	}
}
