package web

import (
	"strings"
	"testing"
)

// TestGuildBrandingHeaderMarkup pins the shared header contract: the brand
// renders the configurable guild name (never a hard-coded one), a configured
// logo replaces the name text instead of sitting beside it, the header marks
// that state so the stylesheet can tighten its spacing, and the stylesheet
// sizes the logo like the page title it stands in for.
func TestGuildBrandingHeaderMarkup(t *testing.T) {
	brand := `{{with guildLogoURL}}<img class="brand-logo" src="{{.}}" alt="{{guildName}} Guild Bank">{{else}}{{guildName}} <span class="brand-suffix">Guild Bank</span>{{end}}`
	header := `<header class="site-header{{if guildLogoURL}} has-logo{{end}}">`

	partials := readEmbedded(t, "templates/partials.html")
	for _, want := range []string{
		`<title>{{.Title}} · {{guildName}} Guild Bank</title>`,
		header,
		brand,
	} {
		if !strings.Contains(partials, want) {
			t.Fatalf("partials.html is missing %q", want)
		}
	}
	if strings.Contains(partials, "Aeternus") {
		t.Fatal("partials.html still hard-codes the guild name in the header")
	}

	setup := readEmbedded(t, "templates/setup.html")
	if !strings.Contains(setup, header) {
		t.Fatal("the setup page header does not follow the guild branding rule")
	}
	if !strings.Contains(setup, `<span class="brand">`+brand+`</span>`) {
		t.Fatal("the setup page header does not follow the guild branding rule")
	}

	body, err := Static.ReadFile("static/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	css := string(body)
	for _, want := range []string{
		".brand-logo", "height: clamp(3rem, 7.5vw, 8rem)", "width: auto",
		"max-width: min(52vw, 30rem)", "object-fit: contain",
		".site-header.has-logo { padding-block: 0.5rem; }",
		// The banner and the page content are one block: with a logo the gap
		// above the card collapses instead of growing with the viewport.
		".site-header.has-logo + main.card:not(.narrow) { margin-top: 1rem; }",
		// Stacked layouts give the logo the full width, so it grows again
		// instead of shrinking with the viewport.
		".brand-logo { height: clamp(3rem, 13vw, 6rem); }",
		".brand-suffix", ".branding-panel",
	} {
		if !strings.Contains(css, want) {
			t.Fatalf("app.css is missing %q", want)
		}
	}
	// A logo that replaced the title must never be clamped back to icon or
	// badge size, and a banner header must not keep the pre-banner gap.
	for _, old := range []string{
		"max-width: 5.5rem",
		"height: clamp(2.2rem, 7vw, 3.5rem)",
		"height: clamp(2.75rem, 6vw, 6rem)",
		"max-width: min(46vw, 22rem)",
		"height: clamp(2.75rem, 12vw, 4.5rem)",
	} {
		if strings.Contains(css, old) {
			t.Fatalf("app.css still sizes the header logo like a badge (%q)", old)
		}
	}
}
