package mariadb

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// TestNotificationRepositoryShape pins the properties the design depends on: an
// explicit projection, a due-ordered claim guarded by SKIP LOCKED, a terminal
// purge, and no SELECT *.
func TestNotificationRepositoryShape(t *testing.T) {
	body, err := os.ReadFile("notifications.go")
	if err != nil {
		t.Fatalf("read notifications.go: %v", err)
	}
	source := string(body)
	if strings.Contains(source, "SELECT * FROM") {
		t.Fatal("notifications repository uses SELECT *")
	}
	if got := strings.Count(source, "FOR UPDATE SKIP LOCKED"); got != 2 {
		t.Fatalf("SKIP LOCKED guards = %d, want the claim and expiry queries", got)
	}
	for _, required := range []string{
		"WHERE Status = 'Pending' AND NextAttemptAt <= ? AND ExpiresAt > ?",
		"ORDER BY NextAttemptAt, NotificationID",
		"UPDATE DiscordNotification SET Status = 'Sending'",
		"WHERE Status = 'Sending'",
		"WHERE Status IN ('Sent','Failed','Skipped','Expired') AND CreatedAt < ?",
		"WHERE DedupeKey = ?",
		"ORDER BY CreatedAt DESC, NotificationID DESC",
	} {
		if !strings.Contains(source, required) {
			t.Fatalf("notifications repository is missing %q", required)
		}
	}
	for _, forbidden := range []string{"MessageText = ?", "SET MessageText", "SET DedupeKey"} {
		if strings.Contains(source, forbidden) {
			t.Fatalf("notifications repository treats the rendered body or key as mutable: %q", forbidden)
		}
	}
}

func TestNotificationProjectionMatchesScanner(t *testing.T) {
	columns := strings.Split(strings.ReplaceAll(notificationColumns, "\n", " "), ",")
	if len(columns) != 23 {
		t.Fatalf("notificationColumns has %d columns, want 23", len(columns))
	}
	for _, name := range []string{"NotificationID", "DedupeKey", "MessageText", "EventAt",
		"CreatedAt", "CorrelationID", "CreatedByUserID"} {
		if !strings.Contains(notificationColumns, name) {
			t.Fatalf("projection is missing %s", name)
		}
	}
}

func TestValidateNotificationRow(t *testing.T) {
	valid := domain.DiscordNotification{
		NotificationType: domain.NotificationRequestApproved, RecipientUserID: 7,
		SubjectType: domain.NotificationSubjectRequest, SubjectID: "7",
		DedupeKey: "request:7:approved", MessageText: "hello",
		EventAt: time.Now().UTC(), CreatedAt: time.Now().UTC(),
	}
	if err := validateNotificationRow(valid); err != nil {
		t.Fatalf("valid row rejected: %v", err)
	}

	cases := map[string]func(domain.DiscordNotification) domain.DiscordNotification{
		"unknown type": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.NotificationType = "APPROVED"
			return n
		},
		"unknown subject": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.SubjectType = "Items"
			return n
		},
		"missing recipient": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.RecipientUserID = 0
			return n
		},
		"missing dedupe": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.DedupeKey = ""
			return n
		},
		"empty message": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.MessageText = ""
			return n
		},
		"oversized message": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.MessageText = strings.Repeat("a", domain.NotificationMaxMessageChars+1)
			return n
		},
		"missing times": func(n domain.DiscordNotification) domain.DiscordNotification {
			n.EventAt = time.Time{}
			return n
		},
	}
	for name, mutate := range cases {
		if err := validateNotificationRow(mutate(valid)); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
}
