package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/Panazule/guildbank/internal/service"
)

// brandingHandler serves the stored guild logo. The route is registered before
// the application middleware chain (like the embedded static assets) so the
// image can be cached by the browser; its URL carries a version token that
// changes whenever the file changes.
type brandingHandler struct {
	branding *service.BrandingService
}

// logo serves the stored image, or a 404 when no logo is configured. A 404 is
// the ordinary text-only state: the header always renders the guild name, so a
// missing or deleted file falls back to text instead of breaking the page.
func (h *brandingHandler) logo(c *gin.Context) {
	if h.branding == nil {
		writeError(c, http.StatusNotFound, "not_found", "no guild logo is configured")
		return
	}
	logo, ok := h.branding.Logo()
	if !ok {
		writeError(c, http.StatusNotFound, "not_found", "no guild logo is configured")
		return
	}
	// The stored extension is derived from the sniffed type at upload time, so
	// this header is always the actual image type.
	c.Header("Content-Type", logo.Type)
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "public, max-age=86400")
	c.File(logo.Path)
}
