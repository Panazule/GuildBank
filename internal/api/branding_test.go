package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Panazule/guildbank/internal/service"
)

// Minimal image headers. The upload validation sniffs the content type, so a
// test never needs a decodable image.
var (
	brandingPNG  = append([]byte("\x89PNG\r\n\x1a\n"), []byte("\x00\x00\x00\rIHDR")...)
	brandingJPEG = append([]byte("\xff\xd8\xff\xe0"), []byte("\x00\x10JFIF\x00")...)
	brandingGIF  = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
)

// uploadBrandingLogo posts a multipart upload through the harness client. A nil
// data slice sends no file part at all, which exercises the "choose a file"
// validation.
func (h *harness) uploadBrandingLogo(csrf string, data []byte) (*http.Response, []byte) {
	h.t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if csrf != "" {
		if err := writer.WriteField("csrf_token", csrf); err != nil {
			h.t.Fatalf("write csrf field: %v", err)
		}
	}
	if data != nil {
		part, err := writer.CreateFormFile(service.BrandingLogoField, "guild.png")
		if err != nil {
			h.t.Fatalf("create file part: %v", err)
		}
		if _, err := part.Write(data); err != nil {
			h.t.Fatalf("write file part: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		h.t.Fatalf("close multipart writer: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.server.URL+"/admin/settings/branding/logo", &body)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "text/html")
	resp, err := h.client.Do(req)
	if err != nil {
		h.t.Fatalf("POST logo upload: %v", err)
	}
	response, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, response
}

func (h *harness) brandingFiles() []string {
	h.t.Helper()
	entries, err := os.ReadDir(h.brandingDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		h.t.Fatalf("read branding dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func (h *harness) expectRedirect(t *testing.T, resp *http.Response, body []byte, location string) {
	t.Helper()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST %s = %d: %s", location, resp.StatusCode, body)
	}
	if got := resp.Header.Get("Location"); got != location {
		t.Fatalf("redirect = %q, want %q", got, location)
	}
}

// TestGuildBrandingUploadReplaceAndRemove walks the whole feature through the
// router: the settings section, the upload, the header on every page, the
// public image route, a replacement that orphans nothing, and the removal that
// returns the header to text only.
func TestGuildBrandingUploadReplaceAndRemove(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()

	page := h.fetch(t, "/admin/settings")
	for _, want := range []string{
		"<h2>Guild branding</h2>", `name="GuildName"`, `action="/admin/settings/branding/logo"`,
		`enctype="multipart/form-data"`, `name="logo"`, `accept="image/png,image/jpeg,image/webp"`,
		"No logo uploaded.",
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("settings page is missing %q\n%s", want, page)
		}
	}
	// Text-only header: the guild name and the product suffix, no image.
	if !strings.Contains(page, `class="brand-suffix">Guild Bank</span>`) {
		t.Fatalf("header lost the guild name\n%s", page)
	}
	if strings.Contains(page, `class="brand-logo"`) {
		t.Fatalf("header renders a logo before one was uploaded\n%s", page)
	}
	// The header marks the logo state so the stylesheet can tighten its spacing
	// around a banner; the text brand keeps the default padding.
	if !strings.Contains(page, `class="site-header">`) || strings.Contains(page, "has-logo") {
		t.Fatalf("the text-only header does not use the default spacing\n%s", page)
	}
	if strings.Contains(page, "Remove logo") {
		t.Fatalf("the Remove logo action is offered with no logo stored\n%s", page)
	}

	csrf := h.csrf()
	resp, body := h.uploadBrandingLogo(csrf, brandingPNG)
	h.expectRedirect(t, resp, body, "/admin/settings?branding=uploaded")

	if files := h.brandingFiles(); len(files) != 1 || files[0] != "guild-logo.png" {
		t.Fatalf("branding dir = %v, want guild-logo.png", files)
	}

	page = h.fetch(t, "/admin/settings?branding=uploaded")
	for _, want := range []string{
		"Guild logo saved.", `class="brand-logo"`, "/branding/logo?v=",
		"Remove logo", `src="/branding/logo?v=`, `alt="Aeternus Guild Bank"`,
		`class="site-header has-logo"`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("settings page after upload is missing %q\n%s", want, page)
		}
	}
	// A configured logo replaces the name text rather than sitting beside it.
	if strings.Contains(page, `class="brand-suffix"`) {
		t.Fatalf("the name is still rendered as text beside the logo\n%s", page)
	}
	if strings.Contains(page, "No logo uploaded.") {
		t.Fatalf("the settings preview still reports the empty state\n%s", page)
	}

	// The image route is public and serves the stored bytes with the sniffed
	// content type and a cacheable response.
	logoResp, err := http.Get(h.server.URL + "/branding/logo")
	if err != nil {
		t.Fatalf("GET /branding/logo: %v", err)
	}
	logoBody, _ := io.ReadAll(logoResp.Body)
	_ = logoResp.Body.Close()
	if logoResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /branding/logo = %d", logoResp.StatusCode)
	}
	if got := logoResp.Header.Get("Content-Type"); got != "image/png" {
		t.Fatalf("logo Content-Type = %q, want image/png", got)
	}
	if got := logoResp.Header.Get("Cache-Control"); !strings.Contains(got, "max-age") {
		t.Fatalf("logo Cache-Control = %q, want a cacheable response", got)
	}
	if !bytes.Equal(logoBody, brandingPNG) {
		t.Fatalf("logo body = %d bytes, want the uploaded %d bytes", len(logoBody), len(brandingPNG))
	}

	// The login page shares the header, so the logo must be reachable without a
	// session and must be the whole brand there too.
	loginResp, err := http.Get(h.server.URL + "/login")
	if err != nil {
		t.Fatalf("GET /login: %v", err)
	}
	loginBody, _ := io.ReadAll(loginResp.Body)
	_ = loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /login = %d", loginResp.StatusCode)
	}
	if !strings.Contains(string(loginBody), `class="brand-logo"`) {
		t.Fatalf("the login page header lost the logo\n%s", loginBody)
	}
	if strings.Contains(string(loginBody), `class="brand-suffix"`) {
		t.Fatalf("the login page header still renders the name text beside the logo\n%s", loginBody)
	}

	// A second upload replaces the first and leaves no orphan.
	resp, body = h.uploadBrandingLogo(csrf, brandingJPEG)
	h.expectRedirect(t, resp, body, "/admin/settings?branding=uploaded")
	if files := h.brandingFiles(); len(files) != 1 || files[0] != "guild-logo.jpg" {
		t.Fatalf("branding dir after replacement = %v, want guild-logo.jpg", files)
	}

	// Removal deletes the file and restores the text-only header.
	resp, body = h.requestForm(http.MethodPost, "/admin/settings/branding/logo/remove", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	h.expectRedirect(t, resp, body, "/admin/settings?branding=removed")
	if files := h.brandingFiles(); len(files) != 0 {
		t.Fatalf("branding dir after removal = %v, want nothing", files)
	}
	page = h.fetch(t, "/admin/settings?branding=removed")
	if !strings.Contains(page, "Guild logo removed. The header shows the guild name only.") {
		t.Fatalf("removal notice is missing\n%s", page)
	}
	if strings.Contains(page, `class="brand-logo"`) || strings.Contains(page, "Remove logo") {
		t.Fatalf("the header still shows a logo after removal\n%s", page)
	}
	if strings.Contains(page, "has-logo") {
		t.Fatalf("the header still uses the compact logo spacing after removal\n%s", page)
	}
	if !strings.Contains(page, "No logo uploaded.") {
		t.Fatalf("the settings preview does not report the empty state\n%s", page)
	}
	logoResp, err = http.Get(h.server.URL + "/branding/logo")
	if err != nil {
		t.Fatalf("GET /branding/logo after removal: %v", err)
	}
	_ = logoResp.Body.Close()
	if logoResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /branding/logo after removal = %d, want 404", logoResp.StatusCode)
	}
}

// TestGuildBrandingNameDrivesTheHeader proves the guild name is configurable and
// that it reaches the page title and the logo's accessible name, and that it
// returns as visible text once the logo is removed.
func TestGuildBrandingNameDrivesTheHeader(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	csrf := h.csrf()
	if resp, body := h.uploadBrandingLogo(csrf, brandingPNG); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logo upload = %d: %s", resp.StatusCode, body)
	}

	form := url.Values{
		"csrf_token": {csrf},
		"GuildName":  {"Aeternus Reborn"},
	}
	resp, body := h.requestForm(http.MethodPost, "/api/v1/settings", csrf, form, "text/html")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("save guild name = %d: %s", resp.StatusCode, body)
	}

	page := h.fetch(t, "/account/profile")
	if !strings.Contains(page, `<img class="brand-logo" src="/branding/logo?v=`) {
		t.Fatalf("header lost the logo while the name changed\n%s", page)
	}
	if !strings.Contains(page, `alt="Aeternus Reborn Guild Bank"`) {
		t.Fatalf("the logo does not carry the configured guild name\n%s", page)
	}
	if strings.Contains(page, `class="brand-suffix"`) {
		t.Fatalf("the header still renders the name text beside the logo\n%s", page)
	}
	if !strings.Contains(page, `class="site-header has-logo"`) {
		t.Fatalf("the header does not mark itself as carrying a logo\n%s", page)
	}
	if !strings.Contains(h.fetch(t, "/admin/settings"), "<title>Settings · Aeternus Reborn Guild Bank</title>") {
		t.Fatal("page title does not carry the configured guild name")
	}

	// Removing the logo returns the header to the text brand.
	resp, body = h.requestForm(http.MethodPost, "/admin/settings/branding/logo/remove", csrf,
		url.Values{"csrf_token": {csrf}}, "text/html")
	h.expectRedirect(t, resp, body, "/admin/settings?branding=removed")
	page = h.fetch(t, "/account/profile")
	if !strings.Contains(page, "Aeternus Reborn <span class=\"brand-suffix\">Guild Bank</span>") {
		t.Fatalf("the header did not fall back to the text brand\n%s", page)
	}
	if strings.Contains(page, `class="brand-logo"`) {
		t.Fatalf("the header still shows a logo after removal\n%s", page)
	}
}

// TestGuildBrandingRejectsInvalidUploads pins the friendly validation messages
// and proves each rejection leaves the stored logo untouched.
func TestGuildBrandingRejectsInvalidUploads(t *testing.T) {
	h := newHarness(t, false)
	h.completeSetup()
	csrf := h.csrf()
	if resp, body := h.uploadBrandingLogo(csrf, brandingPNG); resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("logo upload = %d: %s", resp.StatusCode, body)
	}

	oversized := append(append([]byte{}, brandingPNG...), make([]byte, service.BrandingLogoMaxBytes)...)
	cases := []struct {
		name         string
		data         []byte
		wantLocation string
		wantMessage  string
	}{
		{"unsupported", brandingGIF, "/admin/settings?branding=unsupported",
			"The logo must be a PNG, JPEG or WebP image."},
		{"oversized", oversized, "/admin/settings?branding=too_large",
			"The logo must be 8 MB or smaller."},
		{"missing", nil, "/admin/settings?branding=missing",
			"Choose a logo file before uploading."},
	}
	for _, tc := range cases {
		resp, body := h.uploadBrandingLogo(csrf, tc.data)
		if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != tc.wantLocation {
			t.Fatalf("%s upload = %d %q: %s", tc.name, resp.StatusCode,
				resp.Header.Get("Location"), body)
		}
		page := h.fetch(t, tc.wantLocation)
		if !strings.Contains(page, tc.wantMessage) {
			t.Fatalf("%s upload does not show %q\n%s", tc.name, tc.wantMessage, page)
		}
		if files := h.brandingFiles(); len(files) != 1 || files[0] != "guild-logo.png" {
			t.Fatalf("%s upload disturbed the stored logo: %v", tc.name, files)
		}
	}

	// The upload is an administrator action with the same CSRF rule as every
	// other form.
	resp, body := h.uploadBrandingLogo("", brandingPNG)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("upload without CSRF = %d: %s", resp.StatusCode, body)
	}
}

func (h *harness) fetch(t *testing.T, path string) string {
	t.Helper()
	resp, body := h.request(http.MethodGet, path, "", nil, "text/html")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, resp.StatusCode, body)
	}
	return string(body)
}
