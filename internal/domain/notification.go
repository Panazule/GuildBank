package domain

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// Notification workflow bounds. These mirror the DiscordNotification columns and
// the design's documented limits (Docs/DiscordNotificationsDesign.md §5.1, §6.9).
const (
	// NotificationMaxMessageChars is the stored MessageText CHECK bound.
	NotificationMaxMessageChars = 2000
	// NotificationManualMaxRunes bounds the officer's manual body. The assembled
	// message keeps 500 characters of headroom below Discord's 2000 limit.
	NotificationManualMaxRunes = 1500
	// NotificationMaxDedupeKeyLen mirrors DedupeKey VARCHAR(128).
	NotificationMaxDedupeKeyLen = 128
	// NotificationNonceMinLen and NotificationNonceMaxLen bound the opaque
	// per-form nonce. It is not a security token; it only makes one rendered
	// form idempotent.
	NotificationNonceMinLen = 16
	NotificationNonceMaxLen = 64
	// NotificationLifetime is the freshness window. A row that cannot be
	// delivered within it becomes Expired rather than arriving stale.
	NotificationLifetime = 24 * time.Hour
)

// NotificationType is the closed allowlist stored in NotificationType. A new
// type is a deliberate code and CHECK change, never an accidental string.
type NotificationType string

const (
	NotificationRequestApproved NotificationType = "REQUEST_APPROVED"
	NotificationRequestDenied   NotificationType = "REQUEST_DENIED"
	NotificationManualMessage   NotificationType = "MANUAL_MESSAGE"
)

// NotificationTypes is the canonical allowlist, in schema order.
var NotificationTypes = []NotificationType{
	NotificationRequestApproved, NotificationRequestDenied, NotificationManualMessage,
}

// Valid reports whether the type is one of the approved values.
func (t NotificationType) Valid() bool {
	for _, candidate := range NotificationTypes {
		if t == candidate {
			return true
		}
	}
	return false
}

// String returns the stored value.
func (t NotificationType) String() string { return string(t) }

// NotificationStatus is the mutable delivery state.
type NotificationStatus string

const (
	NotificationPending NotificationStatus = "Pending"
	NotificationSending NotificationStatus = "Sending"
	NotificationSent    NotificationStatus = "Sent"
	NotificationFailed  NotificationStatus = "Failed"
	NotificationSkipped NotificationStatus = "Skipped"
	NotificationExpired NotificationStatus = "Expired"
)

// NotificationStatuses is the canonical allowlist, in schema order.
var NotificationStatuses = []NotificationStatus{
	NotificationPending, NotificationSending, NotificationSent,
	NotificationFailed, NotificationSkipped, NotificationExpired,
}

// Valid reports whether the status is one of the approved values.
func (s NotificationStatus) Valid() bool {
	for _, candidate := range NotificationStatuses {
		if s == candidate {
			return true
		}
	}
	return false
}

// Terminal reports whether the status is final. Failed is terminal until an
// officer requeues it.
func (s NotificationStatus) Terminal() bool {
	switch s {
	case NotificationSent, NotificationFailed, NotificationSkipped, NotificationExpired:
		return true
	}
	return false
}

// String returns the stored value.
func (s NotificationStatus) String() string { return string(s) }

// NotificationSubjectType is the polymorphic subject discriminator.
type NotificationSubjectType string

const (
	NotificationSubjectRequest NotificationSubjectType = "InventoryRequest"
	NotificationSubjectUser    NotificationSubjectType = "Users"
)

// NotificationSubjectTypes is the canonical allowlist.
var NotificationSubjectTypes = []NotificationSubjectType{
	NotificationSubjectRequest, NotificationSubjectUser,
}

// Valid reports whether the subject type is one of the approved values.
func (t NotificationSubjectType) Valid() bool {
	for _, candidate := range NotificationSubjectTypes {
		if t == candidate {
			return true
		}
	}
	return false
}

// String returns the stored value.
func (t NotificationSubjectType) String() string { return string(t) }

// Bounded error and skip codes. Only these values may reach LastErrorCode or an
// audit payload; provider text is never stored.
const (
	NotificationCodeQueueInsertFailed        = "queue_insert_failed"
	NotificationCodeRecipientMissing         = "recipient_missing"
	NotificationCodeRecipientDisabled        = "recipient_disabled_or_pending"
	NotificationCodeDiscordNotLinked         = "discord_not_linked"
	NotificationCodeLinkTimeUnknown          = "link_time_unknown"
	NotificationCodeLinkedAfterEvent         = "linked_after_event"
	NotificationCodeIdentityStoreUnavail     = "identity_store_unavailable"
	NotificationCodeRecipientUnreachable     = "recipient_unreachable"
	NotificationCodeInvalidRequest           = "invalid_request"
	NotificationCodeRetryExhausted           = "retry_exhausted"
	NotificationCodeExpired                  = "expired"
	NotificationCodeBotUnauthorized          = "bot_unauthorized"
	NotificationCodeRateLimited              = "rate_limited"
	NotificationCodeTransient                = "transient"
	NotificationCodeGuildNotFound            = "guild_not_found"
	NotificationCodeGuildForbidden           = "guild_forbidden"
	NotificationCodeNotificationsUnavailable = "notifications_unavailable"
)

// DiscordNotification is one queued intent and its delivery state. MessageText
// is the exact rendered content approved for delivery; it is never re-rendered.
type DiscordNotification struct {
	NotificationID   int64
	NotificationType NotificationType
	RecipientUserID  int64
	SubjectType      NotificationSubjectType
	SubjectID        string
	DedupeKey        string
	MessageText      string
	Status           NotificationStatus
	AttemptCount     uint32
	NextAttemptAt    time.Time
	ExpiresAt        time.Time
	LastAttemptAt    *time.Time
	LastErrorCode    string
	LastHTTPStatus   int
	SentAt           *time.Time
	DiscordUserID    string
	DiscordChannelID string
	DiscordMessageID string
	CorrelationID    string
	CreatedByUserID  int64
	CreatedByName    string
	EventAt          time.Time
	CreatedAt        time.Time
}

// NotificationSubjectID formats a numeric subject ID the way it is stored.
func NotificationSubjectID(id int64) string { return strconv.FormatInt(id, 10) }

// RequestNotificationDedupeKey is the deterministic key for a request decision.
func RequestNotificationDedupeKey(requestID int64, approved bool) string {
	if approved {
		return "request:" + strconv.FormatInt(requestID, 10) + ":approved"
	}
	return "request:" + strconv.FormatInt(requestID, 10) + ":denied"
}

// ManualNotificationDedupeKey makes one rendered manual form idempotent.
func ManualNotificationDedupeKey(actorUserID, targetUserID int64, nonce string) string {
	return "manual:" + strconv.FormatInt(actorUserID, 10) + ":" +
		strconv.FormatInt(targetUserID, 10) + ":" + nonce
}

// ValidateNotificationNonce bounds and character-checks the per-form nonce. Only
// URL-safe base64 characters are accepted because the server generates it.
func ValidateNotificationNonce(nonce string) error {
	if len(nonce) < NotificationNonceMinLen || len(nonce) > NotificationNonceMaxLen {
		return fmt.Errorf("the form token is invalid; reload the page")
	}
	for _, r := range nonce {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			continue
		}
		return fmt.Errorf("the form token is invalid; reload the page")
	}
	return nil
}

// NormalizeManualMessage trims an officer's message, normalizes CRLF to LF and
// rejects empty, oversized or control-character content instead of truncating.
func NormalizeManualMessage(body string) (string, error) {
	text := strings.ReplaceAll(body, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return "", NewValidationError("message", "message is required")
	}
	if len([]rune(text)) > NotificationManualMaxRunes {
		return "", NewValidationError("message",
			fmt.Sprintf("message must be at most %d characters", NotificationManualMaxRunes))
	}
	for _, r := range text {
		if unicode.IsControl(r) && r != '\n' {
			return "", NewValidationError("message", "message must not contain control characters")
		}
	}
	return text, nil
}

// RenderApprovalMessage builds the approval template from immutable request
// snapshots. The request's character snapshot follows the item so a member with
// several characters can tell which of their requests this is. A short issue
// renders "<issued> of <requested>". The officer-note block is omitted when the
// note is empty; an empty character snapshot omits the character block rather
// than printing a dangling label.
func RenderApprovalMessage(itemName, characterName string, issued, requested uint32, officerNote string) string {
	quantity := strconv.FormatUint(uint64(issued), 10)
	if issued < requested {
		quantity += " of " + strconv.FormatUint(uint64(requested), 10)
	}
	var b strings.Builder
	b.WriteString("Your request for:\n\n")
	b.WriteString(strings.TrimSpace(itemName))
	if character := strings.TrimSpace(characterName); character != "" {
		b.WriteString("\n\nCharacter:\n")
		b.WriteString(character)
	}
	b.WriteString("\n\nQuantity:\n")
	b.WriteString(quantity)
	b.WriteString("\n\nhas been approved and sent to your parcel.")
	if note := strings.TrimSpace(officerNote); note != "" {
		b.WriteString("\n\nOfficer Note:\n")
		b.WriteString(note)
	}
	return b.String()
}

// RenderDenialMessage builds the denial template. The request's character
// snapshot follows the item, as in the approval. The denial reason is mandatory,
// so the officer-note block is always present.
func RenderDenialMessage(itemName, characterName string, requested uint32, reason string) string {
	var b strings.Builder
	b.WriteString("Your request for:\n\n")
	b.WriteString(strings.TrimSpace(itemName))
	if character := strings.TrimSpace(characterName); character != "" {
		b.WriteString("\n\nCharacter:\n")
		b.WriteString(character)
	}
	b.WriteString("\n\nQuantity:\n")
	b.WriteString(strconv.FormatUint(uint64(requested), 10))
	b.WriteString("\n\nhas been denied.\n\nOfficer Note:\n")
	b.WriteString(strings.TrimSpace(reason))
	return b.String()
}

// RenderManualMessage prefixes the officer's body with the guild name so the
// recipient knows where the message came from.
func RenderManualMessage(guildName, body string) string {
	guild := strings.TrimSpace(guildName)
	if guild == "" {
		guild = "GuildBank"
	}
	return "Message from " + guild + ":\n\n" + strings.TrimSpace(body)
}

// NotificationQueueStats is the bounded queue snapshot for the settings page. A
// read failure is reported as unavailable rather than failing the form.
type NotificationQueueStats struct {
	Pending    int
	Retrying   int
	Failed     int
	LastSentAt *time.Time
}

// BotCheckResult is the bounded outcome of the read-only "Check bot" action.
type BotCheckResult struct {
	OK          bool
	Code        string
	BotUserName string
}

// ErrNotificationQueueFailed reports that the notification intent could not be
// persisted. The manual-message form maps it to a bounded error; the request
// decision path never sees it (Revision 3).
var ErrNotificationQueueFailed = errors.New("notification could not be queued")

// ErrNotificationFormExpired reports a reused manual-message nonce with different
// text. The form nonce makes one rendered form idempotent; reusing it for new
// content is refused rather than silently sending the earlier text.
var ErrNotificationFormExpired = errors.New("notification form nonce was reused with different text")
