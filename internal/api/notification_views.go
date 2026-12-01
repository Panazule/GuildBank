package api

import (
	"strconv"
	"strings"

	"github.com/Panazule/guildbank/internal/domain"
)

// notificationRowViewOf renders one queue row without its message body. Error
// codes and reasons are mapped to fixed text so provider output can never reach
// a page.
func notificationRowViewOf(n domain.DiscordNotification) notificationRowView {
	view := notificationRowView{
		ID: n.NotificationID, When: n.EventAt.UTC().Format("2006-01-02 15:04 UTC"),
		Type: n.NotificationType.String(), Status: n.Status.String(),
		StatusClass: strings.ToLower(n.Status.String()), Attempts: n.AttemptCount,
		Detail: notificationDetailText(n),
	}
	if n.Status == domain.NotificationFailed {
		view.CanRetry = true
		view.RetryAction = "/admin/notifications/" + strconv.FormatInt(n.NotificationID, 10) + "/retry"
	}
	return view
}

// notificationDetailText maps the closed code set onto fixed, bounded text.
func notificationDetailText(n domain.DiscordNotification) string {
	switch n.Status {
	case domain.NotificationSent:
		if n.SentAt != nil {
			return "Delivered " + n.SentAt.UTC().Format("2006-01-02 15:04 UTC")
		}
		return "Delivered"
	case domain.NotificationFailed:
		text := notificationReasonText(n.LastErrorCode)
		if text == "" {
			text = "Delivery failed"
		}
		if n.LastHTTPStatus > 0 {
			text += " (HTTP " + strconv.Itoa(n.LastHTTPStatus) + ")"
		}
		return text
	case domain.NotificationSkipped, domain.NotificationExpired:
		if text := notificationReasonText(n.LastErrorCode); text != "" {
			return text
		}
		return "Not sent"
	case domain.NotificationPending:
		if n.AttemptCount > 0 {
			return "Waiting to retry"
		}
		return "Queued"
	default:
		return "Sending"
	}
}

func notificationReasonText(code string) string {
	switch code {
	case domain.NotificationCodeDiscordNotLinked:
		return "Discord not linked at the time of this decision"
	case domain.NotificationCodeLinkedAfterEvent:
		return "Discord was linked after this decision"
	case domain.NotificationCodeLinkTimeUnknown:
		return "The Discord link time is unknown"
	case domain.NotificationCodeRecipientDisabled:
		return "The account is disabled or pending approval"
	case domain.NotificationCodeRecipientMissing:
		return "The account no longer exists"
	case domain.NotificationCodeRecipientUnreachable:
		return "Discord would not deliver to this recipient"
	case domain.NotificationCodeRetryExhausted:
		return "The retry limit was reached"
	case domain.NotificationCodeInvalidRequest:
		return "Discord rejected the message"
	case domain.NotificationCodeExpired:
		return "Expired before it could be delivered"
	case domain.NotificationCodeIdentityStoreUnavail:
		return "The identity store is unavailable"
	case domain.NotificationCodeRateLimited:
		return "Discord rate limited delivery"
	case domain.NotificationCodeBotUnauthorized:
		return "The bot token was rejected"
	default:
		return ""
	}
}

// requestNotificationPanelOf builds the request-detail panel. It cannot prove
// why a row is missing, so it states the facts it does have: public request,
// enqueue failure in the loaded audit history, or simply no intent.
func requestNotificationPanelOf(request domain.InventoryRequest, row domain.DiscordNotification,
	found bool, notificationsReady, enqueueFailed bool) notificationPanelView {
	panel := notificationPanelView{Show: true}
	if request.RequesterKind == domain.RequesterPublic {
		panel.Public = true
		return panel
	}
	if request.Status == domain.RequestPending {
		panel.Pending = true
		panel.PendingReady = notificationsReady
		return panel
	}
	if found {
		panel.HasRow = true
		panel.Row = notificationRowViewOf(row)
		return panel
	}
	panel.EnqueueFailed = enqueueFailed
	return panel
}
