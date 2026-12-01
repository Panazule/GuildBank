package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

// usersHandler serves administrator account management and the signed-in
// account owner's own password change. Every route is classified in
// authorization_matrix_test.go.
type usersHandler struct {
	users         *service.UserAdminService
	characters    *service.CharacterService
	discord       *service.DiscordService
	notifications *service.NotificationService
	views         *views
	logger        *slog.Logger
}

type userResponse struct {
	ID                 int64      `json:"id"`
	UserName           string     `json:"userName"`
	AccessLevel        string     `json:"accessLevel"`
	Disabled           bool       `json:"disabled"`
	AccountStatus      string     `json:"accountStatus"`
	Pending            bool       `json:"pending"`
	Origin             string     `json:"origin,omitempty"`
	GuildVerifiedAt    *time.Time `json:"guildVerifiedAt,omitempty"`
	MustChangePassword bool       `json:"mustChangePassword"`
	// HasPassword is the account's password capability (D-SR-16). It is a
	// read-only projection: no account route can set it directly.
	HasPassword bool       `json:"hasPassword"`
	LastLogin   *time.Time `json:"lastLogin,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	ModAt       time.Time  `json:"modAt"`
	ModBy       string     `json:"modBy,omitempty"`
}

func userResponseOf(u domain.User) userResponse {
	return userResponse{
		ID: u.ID, UserName: u.UserName, AccessLevel: u.AccessLevel,
		Disabled: u.Disabled, AccountStatus: string(u.Status()), Pending: u.IsPending(),
		Origin: u.Origin, GuildVerifiedAt: u.GuildVerifiedAt,
		MustChangePassword: u.MustChangePassword,
		HasPassword:        u.HasPassword,
		LastLogin:          u.LastLogin, CreatedAt: u.CreatedAt.UTC(), ModAt: u.ModAt.UTC(),
		ModBy: u.ModBy,
	}
}

type createUserRequest struct {
	UserName        string `json:"userName" form:"userName"`
	AccessLevel     string `json:"accessLevel" form:"accessLevel"`
	Password        string `json:"password" form:"password"`
	ConfirmPassword string `json:"confirmPassword" form:"confirmPassword"`
}

func (r createUserRequest) input() domain.CreateUserInput {
	return domain.CreateUserInput{
		UserName: r.UserName, AccessLevel: r.AccessLevel,
		Password: r.Password, ConfirmPassword: r.ConfirmPassword,
	}
}

// updateUserRequest accepts a role and a status. JSON clients send `disabled`;
// the HTML form sends an explicit `status` value, because an unchecked checkbox
// cannot express "enable" unambiguously.
type updateUserRequest struct {
	AccessLevel *string `json:"accessLevel" form:"accessLevel"`
	Disabled    *bool   `json:"disabled" form:"disabled"`
	Status      string  `json:"-" form:"status"`
}

func (r updateUserRequest) desiredStatus() (bool, bool, *requestError) {
	if r.Disabled != nil {
		return *r.Disabled, true, nil
	}
	switch strings.TrimSpace(r.Status) {
	case "":
		return false, false, nil
	case "active":
		return false, true, nil
	case "disabled":
		return true, true, nil
	default:
		return false, false, validationRequestError(map[string]string{
			"status": "must be active or disabled"})
	}
}

type resetPasswordRequest struct {
	Password        string `json:"password" form:"password"`
	ConfirmPassword string `json:"confirmPassword" form:"confirmPassword"`
}

func (r resetPasswordRequest) input() domain.ResetPasswordInput {
	return domain.ResetPasswordInput{Password: r.Password, ConfirmPassword: r.ConfirmPassword}
}

type deleteUserRequest struct {
	ConfirmUserName string `json:"confirmUserName" form:"confirmUserName"`
}

// userResponse is the account API shape. AccountStatus, Pending, Origin and
// GuildVerifiedAt are additive, so existing clients keep working.
type changePasswordRequest struct {
	CurrentPassword string `json:"currentPassword" form:"currentPassword"`
	NewPassword     string `json:"newPassword" form:"newPassword"`
	ConfirmPassword string `json:"confirmPassword" form:"confirmPassword"`
}

func (r changePasswordRequest) input() domain.ChangePasswordInput {
	return domain.ChangePasswordInput{
		CurrentPassword: r.CurrentPassword, NewPassword: r.NewPassword,
		ConfirmPassword: r.ConfirmPassword,
	}
}

// setPasswordRequest carries a Discord-only account's first password. It has no
// currentPassword field on purpose: there is nothing to verify (D-SR-17).
type setPasswordRequest struct {
	NewPassword     string `json:"newPassword" form:"newPassword"`
	ConfirmPassword string `json:"confirmPassword" form:"confirmPassword"`
}

func (r setPasswordRequest) input() domain.SetPasswordInput {
	return domain.SetPasswordInput{NewPassword: r.NewPassword, ConfirmPassword: r.ConfirmPassword}
}

// bindUserWrite decodes an account request from JSON under the strict
// administrative contract, or from an HTML form, which cannot send JSON.
func bindUserWrite(c *gin.Context, dst any) *requestError {
	if strings.HasPrefix(strings.ToLower(c.GetHeader("Content-Type")), "application/json") {
		return decodeAdminJSON(c, dst)
	}
	if err := c.ShouldBind(dst); err != nil {
		return badRequest("the form could not be read")
	}
	return nil
}

// fail maps an account-administration error. A duplicate username is 409 with a
// field-level message so the create form can point at the name.
func (h *usersHandler) fail(c *gin.Context, err error) {
	if service.IsAlreadyExists(err) {
		writeErrorFields(c, http.StatusConflict, "conflict",
			"the request conflicts with current state",
			map[string]string{"userName": "that username is already in use"})
		return
	}
	var validation *domain.ValidationError
	if errors.As(err, &validation) {
		writeErrorFields(c, http.StatusUnprocessableEntity, "validation_failed",
			"one or more fields are invalid", validation.Fields)
		return
	}
	respondError(c, h.logger, err)
}

func (h *usersHandler) list(c *gin.Context) {
	users, err := h.users.ListStatus(c.Request.Context(), c.Query("q"), c.Query("status"))
	if err != nil {
		h.fail(c, err)
		return
	}
	out := make([]userResponse, 0, len(users))
	for _, user := range users {
		out = append(out, userResponseOf(user))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"users": out}})
}

func (h *usersHandler) create(c *gin.Context) {
	var req createUserRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		writeRequestError(c, rerr)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	created, err := h.users.Create(c.Request.Context(), req.input(), actor, GetRequestID(c), c.ClientIP())
	if err != nil {
		h.fail(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": gin.H{"user": userResponseOf(created)}})
}

func (h *usersHandler) update(c *gin.Context) {
	id, ok := parseAdminID(c, false)
	if !ok {
		return
	}
	var req updateUserRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		writeRequestError(c, rerr)
		return
	}
	disabled, hasStatus, rerr := req.desiredStatus()
	if rerr != nil {
		writeRequestError(c, rerr)
		return
	}
	if req.AccessLevel == nil && !hasStatus {
		writeErrorFields(c, http.StatusUnprocessableEntity, "validation_failed",
			"one or more fields are invalid",
			map[string]string{"accessLevel": "send accessLevel, disabled or status"})
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if req.AccessLevel != nil {
		if _, err := h.users.SetRole(ctx, id, *req.AccessLevel, actor, GetRequestID(c), c.ClientIP()); err != nil {
			h.fail(c, err)
			return
		}
	}
	if hasStatus {
		if _, err := h.users.SetDisabled(ctx, id, disabled, actor, GetRequestID(c), c.ClientIP()); err != nil {
			h.fail(c, err)
			return
		}
	}
	updated, err := h.users.Get(ctx, id)
	if err != nil {
		h.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"user": userResponseOf(updated)}})
}

func (h *usersHandler) resetPassword(c *gin.Context) {
	id, ok := parseAdminID(c, false)
	if !ok {
		return
	}
	var req resetPasswordRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		writeRequestError(c, rerr)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	updated, err := h.users.ResetPassword(c.Request.Context(), id, req.input(), actor, GetRequestID(c), c.ClientIP())
	if err != nil {
		h.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"user": userResponseOf(updated)}})
}

func (h *usersHandler) remove(c *gin.Context) {
	id, ok := parseAdminID(c, false)
	if !ok {
		return
	}
	var req deleteUserRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		writeRequestError(c, rerr)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if err := h.users.Delete(c.Request.Context(), id, domain.DeleteUserInput{ConfirmUserName: req.ConfirmUserName},
		actor, GetRequestID(c), c.ClientIP()); err != nil {
		h.fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *usersHandler) page(c *gin.Context) {
	filter := strings.TrimSpace(c.Query("q"))
	status := userStatusFilter(c.Query("status"))
	ctx := c.Request.Context()
	users, err := h.users.ListStatus(ctx, filter, status)
	if err != nil {
		h.pageError(c, err)
		return
	}
	enabledAdmins, err := h.users.EnabledAdmins(ctx)
	if err != nil {
		h.pageError(c, err)
		return
	}
	pending, err := h.users.PendingCount(ctx)
	if err != nil {
		h.pageError(c, err)
		return
	}
	actorID := int64(0)
	actorRole := domain.RoleMember
	if session, ok := CurrentSession(c); ok {
		actorID = session.User.ID
		actorRole = session.User.Role()
	}
	rows := make([]userRowView, 0, len(users))
	for _, user := range users {
		rows = append(rows, userRowViewOf(user, actorID, actorRole, enabledAdmins))
	}
	data := usersPageData{
		pageData: pageData{Title: "Accounts", CSRF: CSRF(c), User: currentUserPointer(c)},
		Users:    rows, Filter: filter, Status: status, Total: len(rows),
		EnabledAdmins: enabledAdmins, PendingCount: pending,
		StatusOptions: userStatusOptions(status),
	}
	data.Notice = userNotice(c.Query("notice"))
	h.views.adminUsers(c, http.StatusOK, data)
}

// userStatusFilter normalizes the accounts-page filter. An unknown value is
// "all": a hand-edited query string may only widen a read the caller is already
// authorized to perform.
func userStatusFilter(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "pending", "approved", "disabled":
		return strings.ToLower(strings.TrimSpace(value))
	}
	return "all"
}

func userStatusOptions(selected string) []inventorySelectOption {
	options := []inventorySelectOption{
		{Value: "all", Label: "All accounts"},
		{Value: "pending", Label: "Pending approval"},
		{Value: "approved", Label: "Approved"},
		{Value: "disabled", Label: "Disabled"},
	}
	for i := range options {
		options[i].Selected = options[i].Value == selected
	}
	return options
}

func (h *usersHandler) newPage(c *gin.Context) {
	h.renderCreate(c, http.StatusOK, userFormValues{AccessLevel: string(domain.RoleMember)}, nil, "")
}

func (h *usersHandler) createForm(c *gin.Context) {
	var req createUserRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		h.renderCreate(c, rerr.status, userFormValues{UserName: req.UserName, AccessLevel: req.AccessLevel},
			rerr.fields, rerr.message)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	form := userFormValues{UserName: req.UserName, AccessLevel: req.AccessLevel}
	created, err := h.users.Create(c.Request.Context(), req.input(), actor, GetRequestID(c), c.ClientIP())
	if err != nil {
		status, fields, message := userFormFailure(err)
		h.renderCreate(c, status, form, fields, message)
		return
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(created.ID, "created"))
}

// userFormFailure maps an account error onto a form re-render.
func userFormFailure(err error) (int, map[string]string, string) {
	if service.IsAlreadyExists(err) {
		return http.StatusConflict, map[string]string{"userName": "that username is already in use"},
			"Check the highlighted field."
	}
	var validation *domain.ValidationError
	if errors.As(err, &validation) {
		return http.StatusUnprocessableEntity, validation.Fields, "Check the highlighted fields."
	}
	if errors.Is(err, domain.ErrConflict) {
		return http.StatusConflict, nil, err.Error()
	}
	return http.StatusInternalServerError, nil, "The account could not be saved."
}

func (h *usersHandler) renderCreate(c *gin.Context, status int, form userFormValues,
	fields map[string]string, message string) {
	selected := domain.Role(form.AccessLevel)
	if !selected.Valid() {
		selected = domain.RoleMember
	}
	h.views.adminUserCreate(c, status, userCreatePageData{
		pageData: pageData{
			Title: "New account", CSRF: CSRF(c), User: currentUserPointer(c),
			Error: message, ErrorFields: fields,
		},
		Form:  form,
		Roles: userRoleOptions(selected, assignableRoles(c)),
	})
}

func (h *usersHandler) detailPage(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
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
	h.renderDetail(c, http.StatusOK, user, enabledAdmins, characters, "", nil)
}

// loadCharacters fetches an account's profile list for the administrator's
// detail page. It renders the failure and reports false so the caller stops.
func (h *usersHandler) loadCharacters(c *gin.Context, userID int64) ([]characterView, bool) {
	characters, err := h.characters.List(c.Request.Context(), userID)
	if err != nil {
		h.pageError(c, err)
		return nil, false
	}
	return characterViews(characters), true
}

func (h *usersHandler) renderDetail(c *gin.Context, status int, user domain.User,
	enabledAdmins int, characters []characterView, message string, fields map[string]string) {
	h.renderDetailForm(c, status, user, enabledAdmins, characters, message, fields,
		adminDiscordMessageForm{})
}

// adminDiscordMessageForm carries the re-posted manual-message form so a failure
// re-renders with the text preserved and a bounded error.
type adminDiscordMessageForm struct {
	Message string
	Nonce   string
	Error   string
}

func (h *usersHandler) renderDetailForm(c *gin.Context, status int, user domain.User,
	enabledAdmins int, characters []characterView, message string, fields map[string]string,
	discordForm adminDiscordMessageForm) {
	actorID := int64(0)
	actorRole := domain.RoleMember
	if session, ok := CurrentSession(c); ok {
		actorID = session.User.ID
		actorRole = session.User.Role()
	}
	row := userRowViewOf(user, actorID, actorRole, enabledAdmins)
	discord := h.discordAdminSection(c, user, row.OutOfReach, discordForm)
	row.DiscordUserName = discord.UserName
	data := userDetailPageData{
		pageData: pageData{
			Title: user.UserName, CSRF: CSRF(c), User: currentUserPointer(c),
			Error: message, ErrorFields: fields,
		},
		Row: row, Roles: userRoleOptions(row.Role, assignableRoles(c)), EnabledAdmins: enabledAdmins,
		Form:       userFormValues{UserName: user.UserName, AccessLevel: user.AccessLevel},
		Characters: characters,
		Discord:    discord,
	}
	data.Notice = userNotice(c.Query("notice"))
	h.views.adminUserDetail(c, status, data)
}

func (h *usersHandler) detailFailure(c *gin.Context, id int64, err error, fields map[string]string) {
	if errors.Is(err, domain.ErrNotFound) {
		h.views.errorPage(c, http.StatusNotFound, "That account does not exist.")
		return
	}
	user, getErr := h.users.Get(c.Request.Context(), id)
	if getErr != nil {
		h.pageError(c, getErr)
		return
	}
	enabledAdmins, getErr := h.users.EnabledAdmins(c.Request.Context())
	if getErr != nil {
		h.pageError(c, getErr)
		return
	}
	characters, ok := h.loadCharacters(c, id)
	if !ok {
		return
	}
	status, validationFields, message := userFormFailure(err)
	if len(fields) > 0 {
		status, validationFields = http.StatusUnprocessableEntity, fields
		message = "Check the highlighted fields."
	}
	h.renderDetail(c, status, user, enabledAdmins, characters, message, validationFields)
}

func (h *usersHandler) updateForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	var req updateUserRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		h.detailFailure(c, id, &domain.ValidationError{Fields: rerr.fields}, rerr.fields)
		return
	}
	disabled, hasStatus, rerr := req.desiredStatus()
	if rerr != nil {
		h.detailFailure(c, id, &domain.ValidationError{Fields: rerr.fields}, rerr.fields)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	if req.AccessLevel != nil {
		if _, err := h.users.SetRole(ctx, id, *req.AccessLevel, actor, GetRequestID(c), c.ClientIP()); err != nil {
			h.detailFailure(c, id, err, nil)
			return
		}
	}
	if hasStatus {
		if _, err := h.users.SetDisabled(ctx, id, disabled, actor, GetRequestID(c), c.ClientIP()); err != nil {
			h.detailFailure(c, id, err, nil)
			return
		}
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(id, "updated"))
}

func (h *usersHandler) resetForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	var req resetPasswordRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		h.detailFailure(c, id, &domain.ValidationError{Fields: rerr.fields}, rerr.fields)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if _, err := h.users.ResetPassword(c.Request.Context(), id, req.input(), actor,
		GetRequestID(c), c.ClientIP()); err != nil {
		h.detailFailure(c, id, err, nil)
		return
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(id, "password-reset"))
}

// unlinkDiscordForm is the HTML adapter for the administrator unlink. The
// service re-reads the target, applies the rank ceiling and refuses a
// passwordless account, so the withheld control on the page is advisory only.
func (h *usersHandler) unlinkDiscordForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if err := h.discord.AdminUnlink(c.Request.Context(), id, actor,
		GetRequestID(c), c.ClientIP()); err != nil {
		h.discordUnlinkFormFailure(c, id, err)
		return
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(id, "discord-unlinked"))
}

func (h *usersHandler) discordUnlinkFormFailure(c *gin.Context, id int64, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		c.Redirect(http.StatusSeeOther, accountDetailURL(id, "discord-not-linked"))
	case errors.Is(err, domain.ErrForbidden):
		h.views.errorPage(c, http.StatusForbidden,
			"You do not have permission to unlink Discord from that account.")
	case errors.Is(err, domain.ErrConflict):
		h.detailFailure(c, id, err, nil)
	case errors.Is(err, domain.ErrUnavailable):
		h.pageError(c, err)
	default:
		h.pageError(c, err)
	}
}

// unlinkDiscord is the JSON API adapter. It shares AdminUnlink with the form, so
// both transports enforce the same authorization and lockout rule.
func (h *usersHandler) unlinkDiscord(c *gin.Context) {
	id, ok := parseAdminID(c, false)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if err := h.discord.AdminUnlink(c.Request.Context(), id, actor,
		GetRequestID(c), c.ClientIP()); err != nil {
		switch {
		case errors.Is(err, domain.ErrNotFound):
			writeError(c, http.StatusNotFound, "not_found", "no Discord account is linked")
		case errors.Is(err, domain.ErrForbidden):
			writeError(c, http.StatusForbidden, "forbidden",
				"you cannot unlink Discord from that account")
		case errors.Is(err, domain.ErrConflict):
			writeError(c, http.StatusConflict, "password_required",
				"set a password before unlinking Discord")
		case errors.Is(err, domain.ErrUnavailable):
			writeError(c, http.StatusServiceUnavailable, "discord_unavailable",
				"Discord account data is unavailable")
		default:
			respondError(c, h.logger, err)
		}
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *usersHandler) deleteForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	var req deleteUserRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		h.detailFailure(c, id, &domain.ValidationError{Fields: rerr.fields}, rerr.fields)
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if err := h.users.Delete(c.Request.Context(), id,
		domain.DeleteUserInput{ConfirmUserName: req.ConfirmUserName}, actor,
		GetRequestID(c), c.ClientIP()); err != nil {
		h.detailFailure(c, id, err, nil)
		return
	}
	c.Redirect(http.StatusSeeOther, "/admin/users?notice=deleted")
}

func accountDetailURL(id int64, notice string) string {
	return "/admin/users/" + strconv.FormatInt(id, 10) + "?notice=" + notice
}

// approveForm is the HTML adapter for the explicit approval action.
func (h *usersHandler) approveForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if _, err := h.users.Approve(c.Request.Context(), id, actor, GetRequestID(c), c.ClientIP()); err != nil {
		h.detailFailure(c, id, err, nil)
		return
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(id, "approved"))
}

// withdrawApprovalForm is the HTML adapter for returning an account to pending.
func (h *usersHandler) withdrawApprovalForm(c *gin.Context) {
	id, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if _, err := h.users.WithdrawApproval(c.Request.Context(), id, actor, GetRequestID(c), c.ClientIP()); err != nil {
		h.detailFailure(c, id, err, nil)
		return
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(id, "approval-withdrawn"))
}

func (h *usersHandler) approveAPI(c *gin.Context) {
	h.respondApproval(c, true)
}

func (h *usersHandler) withdrawApprovalAPI(c *gin.Context) {
	h.respondApproval(c, false)
}

// respondApproval runs one approval change and answers with the updated row.
func (h *usersHandler) respondApproval(c *gin.Context, approve bool) {
	id, ok := parseAdminID(c, false)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	ctx := c.Request.Context()
	var (
		updated domain.User
		err     error
	)
	if approve {
		updated, err = h.users.Approve(ctx, id, actor, GetRequestID(c), c.ClientIP())
	} else {
		updated, err = h.users.WithdrawApproval(ctx, id, actor, GetRequestID(c), c.ClientIP())
	}
	if err != nil {
		h.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"user": userResponseOf(updated)}})
}

// discordAdminSection reads the stored Discord identity for the account detail
// page. The section is independent of whether Discord OAuth is currently
// enabled: an administrator can still see and remove an existing association.
// A read failure is logged and shown as unknown rather than falsely reported as
// "Not Linked". The notification history is best effort: a queue read failure
// leaves the identity and account controls untouched.
func (h *usersHandler) discordAdminSection(c *gin.Context, user domain.User,
	outOfReach bool, form adminDiscordMessageForm) adminDiscordView {
	identity, err := h.discord.Identity(c.Request.Context(), user.ID)
	if err != nil {
		h.logger.Error("discord identity read failed for admin account page",
			"request_id", GetRequestID(c), "user_id", user.ID, "error", err)
		return adminDiscordView{}
	}
	section := adminDiscordView{Readable: true, Linked: identity.Linked()}
	section.Nonce = form.Nonce
	if section.Nonce == "" {
		section.Nonce = service.NewManualMessageNonce()
	}
	section.MessageValue = form.Message
	section.MessageError = form.Error
	section.MessageAction = "/admin/users/" + strconv.FormatInt(user.ID, 10) + "/discord/message"
	if !section.Linked {
		h.notificationSection(c, &section, user, outOfReach)
		return section
	}
	section.UserName = identity.DiscordUserName
	section.UserID = identity.DiscordUserID
	if identity.LinkedAt != nil {
		section.LinkedText = identity.LinkedAt.UTC().Format("2006-01-02 15:04 UTC")
	}
	switch {
	case !user.HasPassword:
		section.BlockedReason = "This account has no password, so Discord is its only way to sign in. " +
			"Unlinking would lock the owner out. Reset the password first."
	case outOfReach:
		section.BlockedReason = "Only an Administrator can unlink Discord from an account that outranks them."
	default:
		section.CanUnlink = true
	}

	h.notificationSection(c, &section, user, outOfReach)
	return section
}

// notificationSection fills the manual-message availability and the recent
// history. Every read is bounded and best effort.
func (h *usersHandler) notificationSection(c *gin.Context, section *adminDiscordView,
	user domain.User, outOfReach bool) {
	ctx := c.Request.Context()
	if h.notifications != nil {
		section.NotificationPaused, section.NotificationPauseReason = h.notifications.WorkerPaused()
	}
	ready := false
	if h.notifications != nil {
		cfg, cfgErr := h.notifications.Config(ctx)
		if cfgErr == nil && cfg.Ready() && h.notifications.Configured() {
			ready = true
		}
	}
	switch {
	case !section.Linked:
		// The recent history still renders; there is no message form.
	case outOfReach:
		// The page already explains the rank ceiling; no form and no message.
	case !ready:
		section.MessageBlockedReason = "Discord notifications are not configured. An Administrator can enable them in Settings."
	case section.NotificationPaused:
		section.MessageBlockedReason = "Discord delivery is paused: the bot token was rejected. An Administrator can replace it in Settings."
	case section.Nonce == "":
		section.MessageBlockedReason = "The message form could not be prepared. Reload the page."
	default:
		section.CanMessage = true
	}
	section.Recent = []notificationRowView{}
	if h.notifications == nil {
		return
	}
	rows, err := h.notifications.RecentForAccount(ctx, user.ID)
	if err != nil {
		section.RecentAvailable = false
		return
	}
	section.RecentAvailable = true
	for _, row := range rows {
		view := notificationRowViewOf(row)
		if outOfReach {
			// The service would refuse the retry; do not offer the control.
			view.CanRetry = false
			view.RetryAction = ""
		}
		section.Recent = append(section.Recent, view)
	}
}

// pageError renders a page-level failure. A missing row is 404; an unavailable
// store keeps its documented 503.
func (h *usersHandler) pageError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, domain.ErrNotFound):
		h.views.errorPage(c, http.StatusNotFound, "That account does not exist.")
	case errors.Is(err, domain.ErrUnavailable):
		h.views.errorPage(c, http.StatusServiceUnavailable,
			"Account storage is unavailable. Please try again once the application database is ready.")
	default:
		h.logger.Error("account page failed", "request_id", GetRequestID(c), "error", err)
		h.views.errorPage(c, http.StatusInternalServerError, "The account page could not be loaded.")
	}
}

func (h *usersHandler) passwordPage(c *gin.Context) {
	session, ok := CurrentSession(c)
	if !ok {
		unauthorized(c)
		return
	}
	setting := !session.User.HasPassword
	notice := ""
	switch {
	// The notice describes what just happened, not the state the account is in
	// now: after a first password the page already reads as "Change", so the
	// query carries the flow that succeeded.
	case c.Query("set") == "1":
		notice = "Password set. You can now sign in with your password or with Discord."
	case c.Query("changed") == "1":
		notice = "Password updated. Other sessions for this account were signed out."
	}
	title := "Change password"
	if setting {
		title = "Set password"
	}
	h.views.accountPassword(c, http.StatusOK, accountPasswordPageData{
		pageData: pageData{
			Title: title, CSRF: CSRF(c), User: &session.User, Notice: notice,
		},
		UserName: session.User.UserName,
		Forced:   session.User.MustChangePassword,
		Setting:  setting,
		Action:   passwordAction(setting),
	})
}

// passwordAction returns the endpoint that matches the account state, so the
// page can never post a first password to the change route or the reverse
// (D-SR-19).
func passwordAction(setting bool) string {
	if setting {
		return "/api/v1/auth/password/set"
	}
	return "/api/v1/auth/password/change"
}

func (h *usersHandler) changePassword(c *gin.Context) {
	session, ok := CurrentSession(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	var req changePasswordRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		h.passwordFailure(c, session.User, false, rerr.fields, rerr.message)
		return
	}
	updated, err := h.users.ChangeOwnPassword(c.Request.Context(), session.User, session.Session.ID,
		req.input(), GetRequestID(c), c.ClientIP())
	if err != nil {
		h.passwordServiceFailure(c, session.User, false, err)
		return
	}
	h.passwordSucceeded(c, updated, false)
}

// setPassword establishes the first password for a signed-in account that has
// none (D-SR-15). Session ownership is the only proof required (D-SR-17), so the
// request deliberately has no currentPassword field.
func (h *usersHandler) setPassword(c *gin.Context) {
	session, ok := CurrentSession(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	var req setPasswordRequest
	if rerr := bindUserWrite(c, &req); rerr != nil {
		h.passwordFailure(c, session.User, true, rerr.fields, rerr.message)
		return
	}
	updated, err := h.users.SetOwnPassword(c.Request.Context(), session.User, session.Session.ID,
		req.input(), GetRequestID(c), c.ClientIP())
	if err != nil {
		h.passwordServiceFailure(c, session.User, true, err)
		return
	}
	h.passwordSucceeded(c, updated, true)
}

// passwordSucceeded answers a successful password write. The redirect carries the
// flow that ran because the account state alone cannot distinguish a first Set
// from a later Change once the capability is on.
func (h *usersHandler) passwordSucceeded(c *gin.Context, updated domain.User, setting bool) {
	if wantsHTML(c) {
		target := "/account/password?changed=1"
		if setting {
			target = "/account/password?set=1"
		}
		c.Redirect(http.StatusSeeOther, target)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"user": userResponseOf(updated)}})
}

// passwordServiceFailure maps a password error to the page or the API envelope.
// A missing password or an already established one is a conflict: the account
// state no longer matches the endpoint, so the page is re-rendered as the state
// actually is.
func (h *usersHandler) passwordServiceFailure(c *gin.Context, user domain.User, setting bool, err error) {
	var validation *domain.ValidationError
	if errors.As(err, &validation) {
		h.passwordFailure(c, user, setting, validation.Fields, "Check the highlighted fields.")
		return
	}
	if errors.Is(err, domain.ErrConflict) {
		h.passwordFailure(c, user, setting, nil,
			"The account state changed. Reload the page and try again.")
		return
	}
	respondError(c, h.logger, err)
}

func (h *usersHandler) passwordFailure(c *gin.Context, user domain.User, setting bool,
	fields map[string]string, message string) {
	if wantsHTML(c) {
		title := "Change password"
		if setting {
			title = "Set password"
		}
		h.views.accountPassword(c, http.StatusUnprocessableEntity, accountPasswordPageData{
			pageData: pageData{
				Title: title, CSRF: CSRF(c), User: &user,
				Error: message, ErrorFields: fields,
			},
			UserName: user.UserName, Forced: user.MustChangePassword,
			Setting: setting, Action: passwordAction(setting),
		})
		return
	}
	writeErrorFields(c, http.StatusUnprocessableEntity, "validation_failed",
		"one or more fields are invalid", fields)
}

// userRowViewOf builds the shared account presentation. locked marks the last
// enabled Administrator, whose role, status and delete controls must stay
// disabled in the UI as well as in the store. outOfReach marks an account above
// the actor's own rank: an Officer may read an Administrator's row but cannot
// change anything about it, because the service refuses the request.
func userRowViewOf(u domain.User, actorID int64, actorRole domain.Role, enabledAdmins int) userRowView {
	locked := u.Role() == domain.RoleAdmin && !u.Disabled && enabledAdmins <= 1
	outOfReach := u.Role().Rank() > actorRole.Rank()
	isSelf := u.ID == actorID
	row := userRowView{
		ID: u.ID, UserName: u.UserName, Role: u.Role(), RoleLabel: userRoleLabel(u.Role()),
		Disabled: u.Disabled, Pending: u.IsPending(), StatusLabel: userStatusLabel(u),
		Origin: u.Origin, GuildVerifiedText: userTimeText(u.GuildVerifiedAt),
		MustChangePassword: u.MustChangePassword,
		LastLoginText:      userTimeText(u.LastLogin),
		CreatedText:        u.CreatedAt.UTC().Format("2006-01-02"),
		ModBy:              u.ModBy, IsSelf: isSelf, Locked: locked, OutOfReach: outOfReach,
	}
	row.CanDisable = !row.IsSelf && !locked && !outOfReach
	row.CanDelete = !row.IsSelf && !locked && !outOfReach
	row.CanApprove = row.Pending && !locked && !outOfReach
	row.CanWithdrawApproval = !row.Pending && !row.IsSelf && !locked && !outOfReach
	row.CanManageCharacters = actorRole.Rank() >= domain.RoleAdmin.Rank()
	return row
}

// userStatusLabel derives the display status from the two independent axes. A
// pending account is never shown as "Active", and a disabled pending account is
// never shown as merely disabled.
func userStatusLabel(u domain.User) string {
	switch {
	case u.IsPending() && u.Disabled:
		return "Pending approval · disabled"
	case u.IsPending():
		return "Pending approval"
	case u.Disabled:
		return "Disabled"
	default:
		return "Active"
	}
}

func userRoleLabel(role domain.Role) string {
	switch role {
	case domain.RoleAdmin:
		return "Administrator"
	case domain.RoleOfficer:
		return "Officer"
	default:
		return "Member"
	}
}

// assignableRoles returns the roles the signed-in actor may grant. An actor
// never assigns a role above their own, so an Officer cannot create or promote an
// Administrator; the service enforces the same ceiling. A request without a
// session fails closed to Member.
func assignableRoles(c *gin.Context) []domain.Role {
	actorRole := domain.RoleMember
	if session, ok := CurrentSession(c); ok {
		actorRole = session.User.Role()
	}
	out := make([]domain.Role, 0, len(domain.Roles))
	for _, role := range domain.Roles {
		if actorRole.AtLeast(role) {
			out = append(out, role)
		}
	}
	return out
}

func userRoleOptions(selected domain.Role, allowed []domain.Role) []roleSelectOption {
	out := make([]roleSelectOption, 0, len(allowed))
	for _, role := range allowed {
		out = append(out, roleSelectOption{
			Value: string(role), Label: userRoleLabel(role), Selected: role == selected,
		})
	}
	return out
}

func userTimeText(value *time.Time) string {
	if value == nil || value.IsZero() {
		return "—"
	}
	return value.UTC().Format("2006-01-02 15:04 UTC")
}

// userNotice maps a machine-written query code onto fixed text. Nothing from the
// query string is reflected.
func userNotice(code string) string {
	switch code {
	case "created":
		return "The account was created. The user must change the temporary password at the next sign-in."
	case "updated":
		return "The account was updated."
	case "password-reset":
		return "The temporary password was set. Every session for that account was signed out."
	case "deleted":
		return "The account was deleted."
	case "character-removed":
		return "The character name was removed from that account."
	case "discord-unlinked":
		return "The Discord account was unlinked. The account, role, status, password and characters were unchanged."
	case "discord-not-linked":
		return "No Discord account is linked to that account."
	case "discord-message-queued":
		return "The message was queued for Discord delivery. Its status is shown below."
	case "discord-message-already-queued":
		return "That message was already queued. No second message was created."
	case "discord-message-requeued":
		return "The Discord notification was queued again."
	case "approved":
		return "The account was approved. The user can now sign in."
	case "approval-withdrawn":
		return "Approval was withdrawn. Every session for that account was signed out."
	}
	return ""
}

// removeCharacterForm lets an Administrator remove a name from another account
// (owner decision D4). Ownership itself can never be transferred.
func (h *usersHandler) removeCharacterForm(c *gin.Context) {
	userID, ok := parseAdminID(c, true)
	if !ok {
		return
	}
	characterID, ok := adminCharacterID(c)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if err := h.characters.RemoveForUser(c.Request.Context(), actor, userID, characterID,
		GetRequestID(c), c.ClientIP()); err != nil {
		h.detailFailure(c, userID, err, nil)
		return
	}
	c.Redirect(http.StatusSeeOther, accountDetailURL(userID, "character-removed"))
}

func (h *usersHandler) removeCharacter(c *gin.Context) {
	userID, ok := parseAdminID(c, false)
	if !ok {
		return
	}
	characterID, ok := adminCharacterID(c)
	if !ok {
		return
	}
	actor, ok := adminActor(c)
	if !ok {
		return
	}
	if err := h.characters.RemoveForUser(c.Request.Context(), actor, userID, characterID,
		GetRequestID(c), c.ClientIP()); err != nil {
		h.fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func adminCharacterID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("characterID"), 10, 64)
	if err != nil || id <= 0 {
		if wantsHTML(c) {
			c.AbortWithStatus(http.StatusNotFound)
			return 0, false
		}
		writeError(c, http.StatusNotFound, "not_found", "resource not found")
		return 0, false
	}
	return id, true
}
