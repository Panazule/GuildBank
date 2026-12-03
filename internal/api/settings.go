package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

type settingsHandler struct {
	settings      *service.SettingsService
	roster        *service.RosterService
	notifications *service.NotificationService
	branding      *service.BrandingService
	views         *views
	logger        *slog.Logger
}

type settingResponse struct {
	Key      string             `json:"key"`
	Value    string             `json:"value"`
	Type     domain.SettingType `json:"type"`
	IsSecret bool               `json:"isSecret"`
}

type settingsPayload struct {
	Settings map[string]string `json:"settings"`
}

func (h *settingsHandler) page(c *gin.Context) {
	rows, err := h.settings.List(c.Request.Context())
	if err != nil {
		respondError(c, h.logger, err)
		return
	}
	notice := ""
	switch c.Query("opendkp") {
	case "refreshed":
		notice = "OpenDKP roster refreshed."
	case "failed":
		notice = "OpenDKP roster refresh failed. See the roster status below for the code."
	case "busy":
		notice = "A refresh is already running or just ran. Try again in a minute."
	default:
		if c.Query("saved") == "1" {
			notice = "Settings saved."
		}
	}
	if code := strings.TrimSpace(c.Query("discord")); code != "" {
		notice = discordCheckNotice(code)
	}
	message := ""
	if code := strings.TrimSpace(c.Query("branding")); code != "" {
		switch code {
		case "uploaded":
			notice = "Guild logo saved."
		case "removed":
			notice = "Guild logo removed. The header shows the guild name only."
		default:
			message = brandingErrorMessage(code)
		}
	}
	h.render(c, http.StatusOK, rows, nil, message, notice, formValues(rows))
}

// refreshRoster runs the Administrator's manual refresh. It is a POST with a
// CSRF token registered on the admin group, and it writes no audit row: the
// roster is a cache, not guild data. The Officer character list reuses the same
// implementation through refreshRosterOutcome below.
func (h *settingsHandler) refreshRoster(c *gin.Context) {
	outcome := refreshRosterOutcome(c, h.roster, h.logger)
	if outcome == "" {
		return
	}
	c.Redirect(http.StatusSeeOther, "/admin/settings?opendkp="+outcome)
}

// checkBot validates the bot token and the configured guild membership with two
// read-only Discord calls. It sends no message and persists nothing.
func (h *settingsHandler) checkBot(c *gin.Context) {
	if h.notifications == nil {
		c.Redirect(http.StatusSeeOther, "/admin/settings?discord=notifications_unavailable")
		return
	}
	result, err := h.notifications.CheckBot(c.Request.Context())
	code := result.Code
	switch {
	case result.OK:
		code = "ready"
	case err != nil:
		h.logger.Warn("discord bot check failed", "request_id", GetRequestID(c), "error", err)
		code = "transient"
	case code == "":
		code = "transient"
	}
	c.Redirect(http.StatusSeeOther, "/admin/settings?discord="+code)
}

// discordCheckNotice maps a machine-written code to fixed text.
func discordCheckNotice(code string) string {
	switch code {
	case "ready":
		return "The bot token is valid and the bot is a member of the configured guild."
	case "bot_unauthorized":
		return "Discord rejected the bot token. Replace it below and check again."
	case "guild_not_found":
		return "The bot is not a member of the configured guild. Invite it and check again."
	case "guild_forbidden":
		return "Discord refused the guild check. Confirm the guild ID and the bot's access."
	case "notifications_unavailable", "transient":
		return "The Discord check did not complete. Confirm the settings and try again."
	default:
		return "The Discord check did not complete. Confirm the settings and try again."
	}
}

// uploadLogo stores the uploaded guild logo in the branding directory that
// lives in the /config volume. Only the file system changes: no setting row is
// written, so the logo is not image data in SQLite. The action redirects back
// to the settings page with one bounded outcome code, which keeps the page's
// existing notice pattern and never renders a filesystem error.
func (h *settingsHandler) uploadLogo(c *gin.Context) {
	if h.branding == nil {
		c.Redirect(http.StatusSeeOther, "/admin/settings?branding=failed")
		return
	}
	defer func() {
		if c.Request.MultipartForm != nil {
			_ = c.Request.MultipartForm.RemoveAll()
		}
	}()
	// The request body limit is raised for this route in requestBodyLimit; the
	// service enforces the real BrandingLogoMaxBytes image limit.
	if err := c.Request.ParseMultipartForm(service.BrandingLogoMaxBytes + (64 << 10)); err != nil {
		var maxBytes *http.MaxBytesError
		if errors.As(err, &maxBytes) {
			c.Redirect(http.StatusSeeOther, "/admin/settings?branding=too_large")
			return
		}
		c.Redirect(http.StatusSeeOther, "/admin/settings?branding=missing")
		return
	}
	files := c.Request.MultipartForm.File[service.BrandingLogoField]
	if len(files) != 1 || files[0].Size == 0 {
		c.Redirect(http.StatusSeeOther, "/admin/settings?branding=missing")
		return
	}
	file, err := files[0].Open()
	if err != nil {
		h.logger.Warn("guild logo upload could not be read",
			"request_id", GetRequestID(c), "error", err)
		c.Redirect(http.StatusSeeOther, "/admin/settings?branding=failed")
		return
	}
	defer file.Close()
	if err := h.branding.SaveLogo(file); err != nil {
		switch {
		case errors.Is(err, service.ErrLogoUnsupported):
			c.Redirect(http.StatusSeeOther, "/admin/settings?branding=unsupported")
		case errors.Is(err, service.ErrLogoTooLarge):
			c.Redirect(http.StatusSeeOther, "/admin/settings?branding=too_large")
		case errors.Is(err, service.ErrLogoEmpty):
			c.Redirect(http.StatusSeeOther, "/admin/settings?branding=missing")
		default:
			h.logger.Error("guild logo save failed",
				"request_id", GetRequestID(c), "error", err)
			c.Redirect(http.StatusSeeOther, "/admin/settings?branding=failed")
		}
		return
	}
	if principal, ok := CurrentSession(c); ok {
		h.logger.Info("guild logo saved", "user_id", principal.User.ID,
			"request_id", GetRequestID(c))
	}
	c.Redirect(http.StatusSeeOther, "/admin/settings?branding=uploaded")
}

// removeLogo deletes the stored logo and returns the header to text only. It is
// idempotent, so removing an already absent logo still reports success.
func (h *settingsHandler) removeLogo(c *gin.Context) {
	if h.branding == nil {
		c.Redirect(http.StatusSeeOther, "/admin/settings?branding=failed")
		return
	}
	if err := h.branding.RemoveLogo(); err != nil {
		h.logger.Error("guild logo removal failed",
			"request_id", GetRequestID(c), "error", err)
		c.Redirect(http.StatusSeeOther, "/admin/settings?branding=failed")
		return
	}
	if principal, ok := CurrentSession(c); ok {
		h.logger.Info("guild logo removed", "user_id", principal.User.ID,
			"request_id", GetRequestID(c))
	}
	c.Redirect(http.StatusSeeOther, "/admin/settings?branding=removed")
}

// brandingErrorMessage maps a branding outcome code to fixed text. The page
// never renders a filesystem or provider message.
func brandingErrorMessage(code string) string {
	switch code {
	case "unsupported":
		return "The logo must be a PNG, JPEG or WebP image."
	case "too_large":
		return "The logo must be 8 MB or smaller."
	case "missing":
		return "Choose a logo file before uploading."
	default:
		return "The logo could not be saved. Check that the /config volume is writable and try again."
	}
}

// brandingView reports the guild name and the current logo for the settings
// page. A nil service keeps the seeded default name and shows no logo.
func (h *settingsHandler) brandingView(c *gin.Context) brandingView {
	if h.branding == nil {
		return brandingView{Name: service.DefaultGuildName}
	}
	view := brandingView{
		Name:    h.branding.GuildName(c.Request.Context()),
		LogoURL: h.branding.LogoURL(),
	}
	view.HasLogo = view.LogoURL != ""
	return view
}

// notificationStatus reads the settings block. Diagnostics must never break the
// page an administrator uses to fix them.
func (h *settingsHandler) notificationStatus(c *gin.Context) service.NotificationStatusView {
	if h.notifications == nil {
		return service.NotificationStatusView{}
	}
	return h.notifications.Status(c.Request.Context())
}

// refreshRosterOutcome performs one manual refresh and returns the bounded
// outcome code the settings page and the character list both redirect with.
// Authorization and CSRF are the route group's responsibility; this function
// only records the actor's name in the refresh log line.
func refreshRosterOutcome(c *gin.Context, roster *service.RosterService, logger *slog.Logger) string {
	actor, ok := adminActor(c)
	if !ok {
		return ""
	}
	err := roster.Refresh(c.Request.Context(), actor.UserName)
	switch {
	case err == nil:
		return "refreshed"
	case errors.Is(err, service.ErrRefreshThrottled), errors.Is(err, service.ErrRefreshBusy):
		return "busy"
	default:
		logger.Warn("opendkp manual refresh failed",
			"request_id", GetRequestID(c), "error", err)
		return "failed"
	}
}

// rosterStatus reads the diagnostics block. A failure is logged and rendered as
// the zero view: diagnostics must never break the page an administrator uses to
// fix them.
func (h *settingsHandler) rosterStatus(c *gin.Context) rosterStatusView {
	if h.roster == nil {
		return rosterStatusView{}
	}
	status, err := h.roster.Status(c.Request.Context())
	if err != nil {
		h.logger.Error("opendkp roster status read failed",
			"request_id", GetRequestID(c), "error", err)
		return rosterStatusView{}
	}
	return rosterStatusViewOf(status)
}

func (h *settingsHandler) get(c *gin.Context) {
	rows, err := h.settings.List(c.Request.Context())
	if err != nil {
		respondError(c, h.logger, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": redactedSettings(rows)})
}

func (h *settingsHandler) update(c *gin.Context) {
	updates, ok := h.bindUpdates(c)
	if !ok {
		return
	}
	principal, _ := CurrentSession(c)
	rows, err := h.settings.Update(c.Request.Context(), updates, principal.User.UserName)
	if err != nil {
		var validation *domain.ValidationError
		if errors.As(err, &validation) {
			if wantsHTML(c) {
				form := formValues(rowsOrCurrent(c, h.settings, updates))
				h.render(c, http.StatusUnprocessableEntity, rows, validation.Fields, "Check the highlighted settings.", "", form)
				return
			}
			respondError(c, h.logger, err)
			return
		}
		respondError(c, h.logger, err)
		return
	}
	h.logger.Info("settings updated", "user_id", principal.User.ID, "request_id", GetRequestID(c))
	if h.notifications != nil {
		// A bot-setting change may clear a 401 pause immediately instead of
		// waiting for the next 60-second re-check.
		h.notifications.Wake()
	}
	if wantsHTML(c) {
		c.Redirect(http.StatusSeeOther, "/admin/settings?saved=1")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": redactedSettings(rows)})
}

func (h *settingsHandler) bindUpdates(c *gin.Context) (map[string]string, bool) {
	contentType := c.GetHeader("Content-Type")
	if strings.HasPrefix(contentType, "application/json") {
		var payload settingsPayload
		if err := c.ShouldBindJSON(&payload); err != nil || payload.Settings == nil {
			writeError(c, http.StatusBadRequest, "invalid_request", "settings object is required")
			return nil, false
		}
		return payload.Settings, true
	}
	if err := c.Request.ParseForm(); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "the settings form could not be read")
		return nil, false
	}
	updates := make(map[string]string, len(service.SettingDefinitions))
	for _, def := range service.SettingDefinitions {
		if def.Hidden {
			// A retired setting that the page no longer renders is not
			// writable through the form; its stored value stays untouched.
			continue
		}
		if values, ok := c.Request.PostForm[def.Key]; ok {
			updates[def.Key] = values[0]
		}
	}
	return updates, true
}

func (h *settingsHandler) render(c *gin.Context, status int, rows []domain.Setting, fields map[string]string, message, notice string, form map[string]string) {
	h.views.settings(c, status, settingsPageData{
		pageData: pageData{
			Title:       "Settings",
			CSRF:        CSRF(c),
			User:        currentUserPointer(c),
			Error:       message,
			Notice:      notice,
			ErrorFields: fields,
		},
		Settings:      settingViews(rows),
		Form:          form,
		Roster:        h.rosterStatus(c),
		Notifications: h.notificationStatus(c),
		Branding:      h.brandingView(c),
	})
}

func settingViews(rows []domain.Setting) []settingView {
	out := make([]settingView, 0, len(service.SettingDefinitions))
	for _, def := range service.SettingDefinitions {
		if def.Hidden {
			// Retained definitions (for example the retired idle timeout) keep
			// validating and preserving their stored value without appearing
			// on the Settings page.
			continue
		}
		value := ""
		configured := false
		for _, row := range rows {
			if row.Key == def.Key {
				value = row.Value
				configured = value != ""
				break
			}
		}
		if def.Secret {
			value = ""
		}
		out = append(out, settingView{
			Key: def.Key, Label: def.Label, Value: value, Type: def.Type,
			Secret: def.Secret, Configured: configured, Help: def.Help,
		})
	}
	return out
}

func redactedSettings(rows []domain.Setting) []settingResponse {
	out := make([]settingResponse, 0, len(rows))
	for _, row := range rows {
		value := row.Value
		if row.IsSecret {
			value = ""
		}
		out = append(out, settingResponse{Key: row.Key, Value: value, Type: row.Type, IsSecret: row.IsSecret})
	}
	return out
}

func formValues(rows []domain.Setting) map[string]string {
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		if !row.IsSecret {
			out[row.Key] = row.Value
		}
	}
	return out
}

func rowsOrCurrent(c *gin.Context, s *service.SettingsService, updates map[string]string) []domain.Setting {
	rows, err := s.List(c.Request.Context())
	if err != nil {
		return nil
	}
	for key, value := range updates {
		if def, ok := service.Definition(key); ok && def.Secret {
			continue
		}
		found := false
		for i := range rows {
			if rows[i].Key == key {
				rows[i].Value = value
				found = true
				break
			}
		}
		if !found {
			rows = append(rows, domain.Setting{Key: key, Value: value})
		}
	}
	return rows
}

func currentUserPointer(c *gin.Context) *domain.User {
	principal, ok := CurrentSession(c)
	if !ok {
		return nil
	}
	return &principal.User
}
