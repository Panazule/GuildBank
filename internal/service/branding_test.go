package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Minimal image headers. Nothing decodes these bytes: upload validation sniffs
// the content type, exactly as the service does in production.
var (
	testPNGBytes  = append([]byte("\x89PNG\r\n\x1a\n"), []byte("\x00\x00\x00\rIHDR")...)
	testJPGBytes  = append([]byte("\xff\xd8\xff\xe0"), []byte("\x00\x10JFIF\x00")...)
	testWEBPBytes = append(append([]byte("RIFF"), []byte("\x1a\x00\x00\x00")...),
		[]byte("WEBPVP8 ")...)
	testGIFBytes = []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
)

// brandingSettingsStub is the narrow settings reader the branding service
// needs, so a test can control the guild name without a database.
type brandingSettingsStub struct {
	values map[string]string
	err    error
}

func (s brandingSettingsStub) Values(context.Context) (map[string]string, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.values, nil
}

func newBrandingTestService(t *testing.T, dir string) *BrandingService {
	t.Helper()
	return NewBrandingService(brandingSettingsStub{values: map[string]string{"GuildName": "Aeternus"}}, dir)
}

func brandingDirContents(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatalf("read branding dir: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// TestBrandingServiceStoresReplacesAndRemovesLogo covers the whole file
// lifecycle: the stored name carries the sniffed extension, a replacement
// leaves exactly one file (so the previous logo is never orphaned), and a
// removal returns the header to text only.
func TestBrandingServiceStoresReplacesAndRemovesLogo(t *testing.T) {
	dir := filepath.Join(t.TempDir(), BrandingDirName)
	svc := newBrandingTestService(t, dir)

	if _, ok := svc.Logo(); ok {
		t.Fatal("Logo() reports a logo before anything was uploaded")
	}
	if url := svc.LogoURL(); url != "" {
		t.Fatalf("LogoURL() = %q before upload, want empty", url)
	}

	if err := svc.SaveLogo(bytes.NewReader(testPNGBytes)); err != nil {
		t.Fatalf("SaveLogo(png): %v", err)
	}
	logo, ok := svc.Logo()
	if !ok {
		t.Fatal("Logo() finds nothing after a PNG upload")
	}
	if filepath.Base(logo.Path) != "guild-logo.png" {
		t.Fatalf("stored file = %q, want guild-logo.png", filepath.Base(logo.Path))
	}
	if logo.Type != "image/png" {
		t.Fatalf("logo type = %q, want image/png", logo.Type)
	}
	firstVersion := logo.Version
	if got := svc.LogoURL(); !strings.HasPrefix(got, BrandingLogoPath+"?v=") {
		t.Fatalf("LogoURL() = %q, want the versioned logo path", got)
	}

	// A different format replaces the file and removes the old one.
	if err := svc.SaveLogo(bytes.NewReader(testJPGBytes)); err != nil {
		t.Fatalf("SaveLogo(jpeg): %v", err)
	}
	logo, ok = svc.Logo()
	if !ok {
		t.Fatal("Logo() finds nothing after the replacement upload")
	}
	if filepath.Base(logo.Path) != "guild-logo.jpg" {
		t.Fatalf("stored file = %q after replacement, want guild-logo.jpg", filepath.Base(logo.Path))
	}
	if logo.Type != "image/jpeg" {
		t.Fatalf("logo type after replacement = %q, want image/jpeg", logo.Type)
	}
	if contents := brandingDirContents(t, dir); len(contents) != 1 {
		t.Fatalf("branding dir holds %v, want exactly one logo file", contents)
	}
	if logo.Version == firstVersion {
		t.Fatal("the logo version did not change, so a cached image would stay stale")
	}

	if err := svc.RemoveLogo(); err != nil {
		t.Fatalf("RemoveLogo: %v", err)
	}
	if _, ok := svc.Logo(); ok {
		t.Fatal("Logo() still finds a logo after removal")
	}
	if contents := brandingDirContents(t, dir); len(contents) != 0 {
		t.Fatalf("branding dir holds %v after removal, want nothing", contents)
	}
	// Removal is idempotent, and a missing directory is the same state.
	if err := svc.RemoveLogo(); err != nil {
		t.Fatalf("second RemoveLogo: %v", err)
	}
}

// TestBrandingServiceRejectsInvalidLogoUploads pins every validation rule and
// proves a rejected upload never disturbs the current logo.
func TestBrandingServiceRejectsInvalidLogoUploads(t *testing.T) {
	dir := filepath.Join(t.TempDir(), BrandingDirName)
	svc := newBrandingTestService(t, dir)
	if err := svc.SaveLogo(bytes.NewReader(testPNGBytes)); err != nil {
		t.Fatalf("SaveLogo(png): %v", err)
	}

	oversized := append(append([]byte{}, testPNGBytes...), make([]byte, BrandingLogoMaxBytes)...)
	cases := []struct {
		name string
		data []byte
		want error
	}{
		{"gif", testGIFBytes, ErrLogoUnsupported},
		{"plain text", []byte("this is not an image"), ErrLogoUnsupported},
		{"empty", nil, ErrLogoEmpty},
		{"oversized", oversized, ErrLogoTooLarge},
	}
	for _, tc := range cases {
		err := svc.SaveLogo(bytes.NewReader(tc.data))
		if !errors.Is(err, tc.want) {
			t.Fatalf("%s upload = %v, want %v", tc.name, err, tc.want)
		}
	}

	logo, ok := svc.Logo()
	if !ok {
		t.Fatal("a rejected upload removed the stored logo")
	}
	if filepath.Base(logo.Path) != "guild-logo.png" {
		t.Fatalf("stored file = %q after rejected uploads, want the original guild-logo.png",
			filepath.Base(logo.Path))
	}
	if contents := brandingDirContents(t, dir); len(contents) != 1 {
		t.Fatalf("branding dir holds %v after rejected uploads, want one file", contents)
	}
}

// TestBrandingServiceAcceptsWebP pins the third supported format.
func TestBrandingServiceAcceptsWebP(t *testing.T) {
	svc := newBrandingTestService(t, filepath.Join(t.TempDir(), BrandingDirName))
	if err := svc.SaveLogo(bytes.NewReader(testWEBPBytes)); err != nil {
		t.Fatalf("SaveLogo(webp): %v", err)
	}
	logo, ok := svc.Logo()
	if !ok || logo.Type != "image/webp" || filepath.Base(logo.Path) != "guild-logo.webp" {
		t.Fatalf("logo = %+v (found %v), want the stored WebP", logo, ok)
	}
}

// TestBrandingServiceGuildNameFallsBackToTheDefault proves the header always has
// a name: a missing setting, a blank value, an unreadable store and an absent
// settings reader all return the seeded default.
func TestBrandingServiceGuildNameFallsBackToTheDefault(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		svc  *BrandingService
		want string
	}{
		{"nil service", nil, DefaultGuildName},
		{"no settings reader", NewBrandingService(nil, ""), DefaultGuildName},
		{"no value", NewBrandingService(brandingSettingsStub{}, ""), DefaultGuildName},
		{"blank value", NewBrandingService(brandingSettingsStub{
			values: map[string]string{"GuildName": "   "}}, ""), DefaultGuildName},
		{"read failure", NewBrandingService(brandingSettingsStub{
			err: errors.New("database unavailable")}, ""), DefaultGuildName},
		{"configured", NewBrandingService(brandingSettingsStub{
			values: map[string]string{"GuildName": "  Aeternus  "}}, ""), "Aeternus"},
	}
	for _, tc := range cases {
		if got := tc.svc.GuildName(ctx); got != tc.want {
			t.Fatalf("%s: GuildName() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestBrandingServiceWithoutStorageReportsUnavailable proves a deployment with
// no branding directory can never claim a logo and reports a save failure.
func TestBrandingServiceWithoutStorageReportsUnavailable(t *testing.T) {
	svc := NewBrandingService(brandingSettingsStub{}, "")
	if _, ok := svc.Logo(); ok {
		t.Fatal("a service without a directory reports a logo")
	}
	if err := svc.SaveLogo(bytes.NewReader(testPNGBytes)); !errors.Is(err, ErrBrandingUnavailable) {
		t.Fatalf("SaveLogo = %v, want ErrBrandingUnavailable", err)
	}
	if err := svc.RemoveLogo(); !errors.Is(err, ErrBrandingUnavailable) {
		t.Fatalf("RemoveLogo = %v, want ErrBrandingUnavailable", err)
	}
}
