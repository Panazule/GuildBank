package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/service"
)

type authHandler struct {
	auth         *service.AuthService
	discord      *service.DiscordService
	registration *service.RegistrationService
	views        *views
	logger       *slog.Logger
	secure       bool
	csrfMgr      *csrfManager
}

type loginRequest struct {
	UserName string `json:"userName" form:"UserName"`
	Password string `json:"password" form:"Password"`
	Next     string `json:"next" form:"next"`
}

type publicUser struct {
	ID                 int64      `json:"id"`
	UserName           string     `json:"userName"`
	AccessLevel        string     `json:"accessLevel"`
	LastLogin          *time.Time `json:"lastLogin,omitempty"`
	Disabled           bool       `json:"disabled"`
	MustChangePassword bool       `json:"mustChangePassword"`
	// HasPassword tells a client whether to offer Set Password or Change
	// Password. It never replaces the password itself as a credential.
	HasPassword bool `json:"hasPassword"`
}

func toPublicUser(u domain.User) publicUser {
	return publicUser{
		ID:                 u.ID,
		UserName:           u.UserName,
		AccessLevel:        u.AccessLevel,
		LastLogin:          u.LastLogin,
		Disabled:           u.Disabled,
		MustChangePassword: u.MustChangePassword,
		HasPassword:        u.HasPassword,
	}
}

type sessionResponse struct {
	User              publicUser `json:"user"`
	ExpiresAt         time.Time  `json:"expiresAt"`
	AbsoluteExpiresAt time.Time  `json:"absoluteExpiresAt"`
}

// csrf issues a token for API clients. The browser can also use it as the
// first request before any form is loaded.
func (h *authHandler) csrf(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"csrfToken": CSRF(c)}})
}

func (h *authHandler) loginPage(c *gin.Context) {
	if h.redirectSignedIn(c) {
		return
	}
	notice, discordNotice := loginNotices(c.Query("notice"))
	h.views.login(c, http.StatusOK, loginPageData{
		pageData:         pageData{Title: "Sign in", CSRF: CSRF(c), Notice: notice},
		Next:             safeNext(c.Query("next")),
		Discord:          h.discordSignInAvailable(c),
		SelfRegistration: h.selfRegistrationAvailable(c),
		DiscordNotice:    discordNotice,
	})
}

// passwordLoginPage is the alternate credential form. It is separate from
// /login so Discord is the only primary action, while the same POST endpoint and
// authentication service remain the single password path for HTML and JSON.
func (h *authHandler) passwordLoginPage(c *gin.Context) {
	if h.redirectSignedIn(c) {
		return
	}
	h.views.loginPassword(c, http.StatusOK, loginPageData{
		pageData: pageData{Title: "Sign in with password", CSRF: CSRF(c)},
		Next:     safeNext(c.Query("next")),
	})
}

// redirectSignedIn keeps the login pages from showing credentials to a visitor
// who already has a valid session. It returns false after clearing a stale
// cookie so the page can render normally.
func (h *authHandler) redirectSignedIn(c *gin.Context) bool {
	token := sessionToken(c)
	if token == "" {
		return false
	}
	session, err := h.auth.Authenticate(c.Request.Context(), token)
	if err != nil {
		clearSessionCookie(c, h.secure)
		return false
	}
	if session.User.MustChangePassword {
		c.Redirect(http.StatusSeeOther, "/account/password")
		return true
	}
	redirectAfterLogin(c, session.User, c.Query("next"))
	return true
}

// selfRegistrationAvailable asks the registration service whether the switch is
// on and Discord is configured. Any error hides the link: the password form
// always works.
func (h *authHandler) selfRegistrationAvailable(c *gin.Context) bool {
	if h.registration == nil {
		return false
	}
	available, err := h.registration.Available(c.Request.Context())
	if err != nil {
		return false
	}
	return available
}

// loginNotices maps a notice code onto fixed text. Registration notices split
// into informational outcomes (a pending account was created) and failures, so
// the page can style them differently. Nothing from the query string is
// reflected.
func loginNotices(code string) (notice, discordNotice string) {
	switch code {
	case "registration-pending":
		return "Your account was created and is waiting for an administrator to approve it. Sign in once it has been approved.", ""
	case "registration-exists":
		return "", "An account already exists for that Discord account. Sign in instead. If it is not your account, contact an officer."
	case "registration-cancelled":
		return "", "Discord registration was cancelled."
	case "registration-state":
		return "", "The Discord registration expired or did not belong to this browser. Start again."
	case "registration-provider":
		return "", "Discord could not be reached. Try again shortly."
	case "registration-unavailable":
		return "", "Self-registration is not enabled."
	case "registration-rate":
		return "", "Too many registration attempts. Wait a few minutes before trying again."
	case "registration-error":
		return "", "The registration could not be completed."
	}
	return "", discordLoginNotice(code)
}

// discordSignInAvailable asks the Discord service whether sign-in is fully
// configured. Any error hides the button: the password form always works.
func (h *authHandler) discordSignInAvailable(c *gin.Context) bool {
	if h.discord == nil {
		return false
	}
	cfg, err := h.discord.Config(c.Request.Context())
	if err != nil {
		return false
	}
	return cfg.Ready()
}

func (h *authHandler) login(c *gin.Context) {
	var req loginRequest
	if err := c.ShouldBind(&req); err != nil {
		writeError(c, http.StatusBadRequest, "invalid_request", "username and password are required")
		return
	}
	result, err := h.auth.Login(c.Request.Context(), service.LoginInput{
		UserName:  req.UserName,
		Password:  req.Password,
		ClientIP:  c.ClientIP(),
		UserAgent: c.Request.UserAgent(),
	})
	if err != nil {
		h.loginFailure(c, req, err)
		return
	}
	h.establish(c, result, req.Next)
}

func (h *authHandler) establish(c *gin.Context, result service.LoginResult, next string) {
	maxAge := int(time.Until(result.AbsoluteExpiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	setSessionCookie(c, result.Token, maxAge, h.secure)
	rotateCSRF(c, h.csrfMgr)

	if wantsHTML(c) {
		// A temporary password must be replaced before anything else is
		// reachable, so the flag overrides both next and the admin default.
		if result.User.MustChangePassword {
			c.Redirect(http.StatusSeeOther, "/account/password")
			return
		}
		redirectAfterLogin(c, result.User, next)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": sessionResponse{
		User:              toPublicUser(result.User),
		ExpiresAt:         result.ExpiresAt,
		AbsoluteExpiresAt: result.AbsoluteExpiresAt,
	}})
}

func (h *authHandler) loginFailure(c *gin.Context, req loginRequest, err error) {
	var rate *domain.RateLimitError
	if errors.As(err, &rate) {
		h.logger.Warn("login rate limited", "username", req.UserName, "client_ip", c.ClientIP())
		if wantsHTML(c) {
			seconds := int(rate.RetryAfter.Seconds())
			if seconds < 1 {
				seconds = 1
			}
			c.Header("Retry-After", strconv.Itoa(seconds))
			h.renderLoginError(c, http.StatusTooManyRequests, req.Next, "Too many failed attempts. Wait 15 minutes before trying again.")
			return
		}
		respondError(c, h.logger, err)
		return
	}
	if errors.Is(err, domain.ErrUnauthorized) {
		h.logger.Warn("login rejected", "username", req.UserName, "client_ip", c.ClientIP())
		if wantsHTML(c) {
			h.renderLoginError(c, http.StatusUnauthorized, req.Next, "Invalid username or password.")
			return
		}
		writeError(c, http.StatusUnauthorized, "invalid_credentials", "invalid username or password")
		return
	}
	respondError(c, h.logger, err)
}

func (h *authHandler) renderLoginError(c *gin.Context, status int, next, message string) {
	h.views.loginPassword(c, status, loginPageData{
		pageData: pageData{Title: "Sign in with password", CSRF: CSRF(c), Error: message},
		Next:     safeNext(next),
	})
}

func (h *authHandler) logout(c *gin.Context) {
	token := sessionToken(c)
	if err := h.auth.Logout(c.Request.Context(), token); err != nil {
		h.logger.Error("logout failed", "request_id", GetRequestID(c), "error", err)
	}
	clearSessionCookie(c, h.secure)
	rotateCSRF(c, h.csrfMgr)
	if wantsHTML(c) {
		c.Redirect(http.StatusSeeOther, "/login")
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *authHandler) session(c *gin.Context) {
	principal, ok := CurrentSession(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "unauthenticated", "authentication required")
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": sessionResponse{
		User:              toPublicUser(principal.User),
		ExpiresAt:         principal.ExpiresAt,
		AbsoluteExpiresAt: principal.AbsoluteExpiresAt,
	}})
}
