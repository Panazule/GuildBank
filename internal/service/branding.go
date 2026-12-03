package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// Guild branding is the guild's display name plus one optional logo image.
//
// The name is the existing GuildName setting. The logo is a single file kept
// beside the SQLite database, inside the persistent /config volume (see
// BrandingDirName). Image bytes are never stored in SQLite or MariaDB, and the
// file survives container rebuilds, replacement and application upgrades
// because /config is the mounted volume.
//
// Exactly one logo file exists at a time. Its extension comes from the sniffed
// content type, never from the uploaded file name, and a save removes any other
// guild-logo.* file, so a replacement can never orphan the previous image.
const (
	// DefaultGuildName is the header name used when the GuildName setting is
	// blank, unreadable or not wired. It matches the seeded default.
	DefaultGuildName = "Aeternus"

	// BrandingDirName is the directory, inside the data directory that holds
	// the SQLite database, where the guild logo is stored.
	BrandingDirName = "branding"

	// BrandingLogoMaxBytes bounds the stored logo. A configured logo replaces
	// the header title and is rendered at that title's size, so a detailed
	// wordmark is expected; 8 MiB leaves room for it without letting an
	// accidental upload become an unbounded body.
	BrandingLogoMaxBytes = 8 << 20

	// BrandingLogoPath is the public path the header and the settings preview
	// use. It is served by the API layer and needs no session: the login page
	// carries the same header.
	BrandingLogoPath = "/branding/logo"

	// BrandingLogoField is the multipart form field name of the logo upload.
	BrandingLogoField = "logo"

	// brandingLogoStem is the stored file's base name.
	brandingLogoStem = "guild-logo"
)

// Branding errors. The API layer maps each to fixed, friendly text; no
// filesystem detail reaches a page.
var (
	// ErrBrandingUnavailable reports a deployment without a branding directory,
	// for example a router built without the application wiring.
	ErrBrandingUnavailable = errors.New("branding storage is not configured")
	// ErrLogoUnsupported reports an uploaded file that is not a PNG, JPEG or
	// WebP image.
	ErrLogoUnsupported = errors.New("the logo must be a PNG, JPEG or WebP image")
	// ErrLogoTooLarge reports an upload above BrandingLogoMaxBytes.
	ErrLogoTooLarge = errors.New("the logo must be 8 MB or smaller")
	// ErrLogoEmpty reports an upload with no bytes.
	ErrLogoEmpty = errors.New("choose a PNG, JPEG or WebP image to upload")
)

// BrandingSettings is the narrow settings reader the branding service needs.
type BrandingSettings interface {
	Values(ctx context.Context) (map[string]string, error)
}

// BrandingLogo describes the stored logo file. Type is the mapped Content-Type
// and Version changes whenever the file changes, so a cached copy is never
// stale.
type BrandingLogo struct {
	Path    string
	Type    string
	Version string
}

// BrandingService owns the guild display name and the optional logo file.
type BrandingService struct {
	settings BrandingSettings
	dir      string
}

// NewBrandingService builds the service. An empty dir disables logo storage
// while keeping the guild name available; app.Run derives the real directory
// from the SQLite path so the logo lives in the same persistent volume.
func NewBrandingService(settings BrandingSettings, dir string) *BrandingService {
	return &BrandingService{settings: settings, dir: dir}
}

// GuildName returns the configured guild name. Every fallback returns the
// seeded default, because a header that cannot render the name would leave the
// page without the guild's identity.
func (s *BrandingService) GuildName(ctx context.Context) string {
	if s == nil || s.settings == nil {
		return DefaultGuildName
	}
	values, err := s.settings.Values(ctx)
	if err != nil {
		return DefaultGuildName
	}
	if name := strings.TrimSpace(values["GuildName"]); name != "" {
		return name
	}
	return DefaultGuildName
}

// Logo returns the stored logo. ok is false when none is stored, including a
// deployment without branding storage and any filesystem error: a missing logo
// is the ordinary text-only state, not a failure.
func (s *BrandingService) Logo() (BrandingLogo, bool) {
	if s == nil || s.dir == "" {
		return BrandingLogo{}, false
	}
	name, ok := s.logoFileName()
	if !ok {
		return BrandingLogo{}, false
	}
	path := filepath.Join(s.dir, name)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return BrandingLogo{}, false
	}
	contentType, ok := brandingContentType(filepath.Ext(name))
	if !ok {
		return BrandingLogo{}, false
	}
	return BrandingLogo{
		Path: path, Type: contentType,
		Version: fmt.Sprintf("%d-%d", info.ModTime().UTC().UnixNano(), info.Size()),
	}, true
}

// LogoURL is the versioned public URL for the logo, or "" when none is stored.
// The version query keeps a replaced logo from being served from a cache.
func (s *BrandingService) LogoURL() string {
	logo, ok := s.Logo()
	if !ok {
		return ""
	}
	return BrandingLogoPath + "?v=" + logo.Version
}

// SaveLogo validates the uploaded image, stores it and removes any previous
// logo. The write is atomic (temporary file plus rename), so a failed upload
// leaves the current logo in place.
func (s *BrandingService) SaveLogo(r io.Reader) error {
	if s == nil || s.dir == "" {
		return ErrBrandingUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(r, BrandingLogoMaxBytes+1))
	if err != nil {
		return err
	}
	switch {
	case len(data) == 0:
		return ErrLogoEmpty
	case len(data) > BrandingLogoMaxBytes:
		return ErrLogoTooLarge
	}
	ext, ok := brandingExtension(http.DetectContentType(data))
	if !ok {
		return ErrLogoUnsupported
	}
	if err := os.MkdirAll(s.dir, 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(s.dir, ".guild-logo-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	// A successful rename moves the data out of the temporary name, so this
	// cleanup is a no-op then and removes the partial file on every failure.
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o640); err != nil {
		return err
	}
	target := brandingLogoStem + ext
	if err := os.Rename(tmpName, filepath.Join(s.dir, target)); err != nil {
		return err
	}
	return s.removeLogosExcept(target)
}

// RemoveLogo deletes the stored logo and returns the header to text only. It is
// idempotent: removing a logo that is not stored is not an error.
func (s *BrandingService) RemoveLogo() error {
	if s == nil || s.dir == "" {
		return ErrBrandingUnavailable
	}
	return s.removeLogosExcept("")
}

// logoFileName finds the single stored logo file: a guild-logo.<supported ext>
// entry in the branding directory.
func (s *BrandingService) logoFileName() (string, bool) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return "", false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, brandingLogoStem+".") {
			continue
		}
		if _, ok := brandingContentType(filepath.Ext(name)); ok {
			return name, true
		}
	}
	return "", false
}

// removeLogosExcept deletes every stored logo whose name is not keep. A missing
// branding directory means there is nothing to remove.
func (s *BrandingService) removeLogosExcept(keep string) error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == keep || !strings.HasPrefix(name, brandingLogoStem+".") {
			continue
		}
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// brandingExtension maps a sniffed content type to the stored file's extension.
// The uploaded file's own name is never trusted or used.
func brandingExtension(contentType string) (string, bool) {
	switch contentType {
	case "image/png":
		return ".png", true
	case "image/jpeg":
		return ".jpg", true
	case "image/webp":
		return ".webp", true
	}
	return "", false
}

// brandingContentType maps a stored extension back to its Content-Type.
func brandingContentType(ext string) (string, bool) {
	switch strings.ToLower(ext) {
	case ".png":
		return "image/png", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".webp":
		return "image/webp", true
	}
	return "", false
}
