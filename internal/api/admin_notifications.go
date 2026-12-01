package api

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

// discordMessageForm queues one officer-initiated DM from the account page. The
// manual insert is the operation, so a failure re-renders the form with a
// bounded error and commits nothing (design §4.6).
func (h *usersHandler) discordMessageForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	message := c.PostForm("message")
	nonce := strings.TrimSpace(c.PostForm("nonce"))
	if h.notifications == nil {
		h.views.errorPage(c, http.StatusServiceUnavailable,
			"Discord notifications are unavailable.")
		return
	}
	result, err := h.notifications.SendManual(c.Request.Context(), service.ManualMessageInput{
		TargetUserID: id, Message: message, Nonce: nonce, Actor: actor,
		CorrelationID: GetRequestID(c), SourceIP: c.ClientIP(),
	})
	if err != nil {
		h.discordMessageFailure(c, id, message, nonce, err)
		return
	}
	notice := "discord-message-queued"
	if result.AlreadyQueued {
		notice = "discord-message-already-queued"
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(id, notice))
}

// discordMessageFailure maps a manual-message error onto the account page. Every
// branch preserves the typed text; none of them reports a success.
func (h *usersHandler) discordMessageFailure(c *gin.Context, id int64,
	message, nonce string, err error) {
	var validation *domain.ValidationError
	var rate *domain.RateLimitError
	switch {
	case errors.As(err, &validation):
		h.renderMessageFailure(c, id, message, nonce, http.StatusUnprocessableEntity,
			validationMessage(validation.Fields, "message"))
	case errors.As(err, &rate):
		seconds := int(math.Ceil(rate.RetryAfter.Seconds()))
		if seconds < 1 {
			seconds = 1
		}
		c.Header("Retry-After", strconv.Itoa(seconds))
		h.renderMessageFailure(c, id, message, nonce, http.StatusTooManyRequests,
			"Too many manual messages. Try again later.")
	case errors.Is(err, domain.ErrNotificationQueueFailed):
		h.renderMessageFailure(c, id, message, nonce, http.StatusServiceUnavailable,
			"The message could not be queued. Nothing was sent.")
	case errors.Is(err, domain.ErrNotificationFormExpired):
		h.renderMessageFailure(c, id, message, nonce, http.StatusConflict,
			"The form was already submitted with different text. Reload the page and try again.")
	case errors.Is(err, domain.ErrConflict):
		h.renderMessageFailure(c, id, message, nonce, http.StatusConflict,
			"That account has no linked Discord identity. Nothing was sent.")
	case errors.Is(err, domain.ErrForbidden):
		h.views.errorPage(c, http.StatusForbidden,
			"You do not have permission to message that account.")
	case errors.Is(err, domain.ErrNotFound):
		h.views.errorPage(c, http.StatusNotFound, "That account does not exist.")
	case errors.Is(err, domain.ErrUnavailable):
		h.views.errorPage(c, http.StatusServiceUnavailable,
			"Discord notifications are unavailable. Nothing was sent.")
	default:
		h.renderMessageFailure(c, id, message, nonce, http.StatusConflict,
			"The message could not be queued. Nothing was sent.")
	}
}

// validationMessage prefers the message-field text, then the nonce text, then a
// generic bounded fallback. Provider text never reaches the page.
func validationMessage(fields map[string]string, field string) string {
	if text := fields[field]; text != "" {
		return text
	}
	if text := fields["nonce"]; text != "" {
		return text
	}
	return "Check the highlighted fields."
}

// renderMessageFailure reloads the account and re-renders its detail page with
// the submitted text and a bounded error.
func (h *usersHandler) renderMessageFailure(c *gin.Context, id int64,
	message, nonce string, status int, formError string) {
	ctx := c.Request.Context()
	user, err := h.users.Get(ctx, id)
	if err != nil {
		h.pageError(c, err)
		return
	}
	enabledAdmins, err := h.users.EnabledAdmins(ctx)
	if err != nil {
		h.pageError(c, err)
		return
	}
	characters, ok := h.loadCharacters(c, id)
	if !ok {
		return
	}
	h.renderDetailForm(c, status, user, enabledAdmins, characters, "", nil,
		adminDiscordMessageForm{Message: message, Nonce: nonce, Error: formError})
}

// retryNotificationForm requeues one Failed notification. The service re-reads
// the row and applies the subject screen's authority; this handler only routes
// the result back to that screen.
func (h *usersHandler) retryNotificationForm(c *gin.Context) {
	notificationID, err := strconv.ParseInt(strings.TrimSpace(c.Param("id")), 10, 64)
	if err != nil || notificationID <= 0 {
		c.AbortWithStatus(http.StatusNotFound)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if h.notifications == nil {
		h.views.errorPage(c, http.StatusServiceUnavailable,
			"Discord notifications are unavailable.")
		return
	}
	row, err := h.notifications.Retry(c.Request.Context(), notificationID, actor,
		GetRequestID(c), c.ClientIP())
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrForbidden):
			h.views.errorPage(c, http.StatusForbidden,
				"You do not have permission to retry that notification.")
		case errors.Is(err, domain.ErrNotFound):
			h.views.errorPage(c, http.StatusNotFound, "That notification does not exist.")
		case errors.Is(err, domain.ErrUnavailable):
			h.views.errorPage(c, http.StatusServiceUnavailable,
				"Discord notifications are unavailable.")
		default:
			h.views.errorPage(c, http.StatusConflict,
				"That notification cannot be retried. Only a failed notification before its expiry can be requeued.")
		}
		return
	}
	switch row.SubjectType {
	case domain.NotificationSubjectRequest:
		c.Redirect(http.StatusSeeOther,
			"/admin/requests/"+row.SubjectID+"?notice=notification-requeued")
	case domain.NotificationSubjectUser:
		c.Redirect(http.StatusSeeOther,
			accountDetailURL(row.RecipientUserID, "discord-message-requeued"))
	default:
		c.Redirect(http.StatusSeeOther, "/admin/requests")
	}
}
