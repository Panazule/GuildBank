package service

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
	"github.com/Panazule/guildbank/internal/platform/opendkp"
)

const (
	// RosterDatalistCap is the largest roster rendered as a datalist. Above it
	// the page renders exactly as it did before the feature existed and the
	// settings block explains why (OQ-5).
	RosterDatalistCap = 5000
	// rosterRefreshTimeout bounds one refresh attempt: long enough for a 10 s
	// GET plus a 5,000-row insert, short enough to bound a hung body.
	rosterRefreshTimeout = 30 * time.Second
	// rosterManualInterval is the minimum time between two manual refreshes.
	rosterManualInterval = 60 * time.Second
	// rosterDefaultRefreshHours is used when the setting cannot be parsed.
	rosterDefaultRefreshHours = 24
	// rosterMaxRefreshHours keeps an operator from configuring a week-plus gap.
	rosterMaxRefreshHours = 168
)

var (
	// ErrRefreshThrottled means a manual refresh ran too recently.
	ErrRefreshThrottled = errors.New("opendkp: a refresh ran recently; try again in a minute")
	// ErrRefreshBusy means a refresh is already in flight.
	ErrRefreshBusy = errors.New("opendkp: a refresh is already running")
)

// RosterStore is the narrow persistence surface, declared here so api and web
// never see a repository type.
type RosterStore interface {
	ListRosterNames(ctx context.Context, limit int) ([]string, error)
	ListRosterCharacters(ctx context.Context) ([]domain.RosterCharacter, error)
	ReplaceRoster(ctx context.Context, entries []domain.RosterEntry, sync domain.RosterSyncState) error
	RosterSyncStatus(ctx context.Context) (domain.RosterSyncState, error)
	MarkRosterAttempt(ctx context.Context, at time.Time, code, sourceURL string) error
}

// RosterFetcher is the client seam; *opendkp.Client satisfies it, tests fake it.
type RosterFetcher interface {
	FetchRoster(ctx context.Context, url, etag string) (opendkp.Result, error)
}

// RosterStatus is the diagnostics view composed from settings and the sync row.
type RosterStatus struct {
	Enabled        bool
	Configured     bool
	SourceURL      string
	RefreshHours   int
	LastAttempt    *time.Time
	LastSuccess    *time.Time
	CharacterCount int
	SkippedCount   int
	DuplicateCount int
	LastErrorCode  string
	LastErrorAt    *time.Time
	DatalistCapped bool
	Refreshing     bool
}

// RosterService owns the cached roster: the suggestion list, the lazy refresh
// decision, the in-memory backoff and the manual refresh action. No goroutine is
// started until a request asks for a refresh (OQ-7).
type RosterService struct {
	settings *SettingsService
	store    RosterStore
	client   RosterFetcher
	log      *slog.Logger
	base     context.Context
	now      func() time.Time

	mu         sync.Mutex
	refreshing bool
	failures   int
	retryAfter time.Time
	lastManual time.Time
}

// NewRosterService builds the roster service. Every dependency may be nil, in
// which case the feature behaves as disabled (PD-7).
func NewRosterService(base context.Context, settings *SettingsService, store RosterStore,
	client RosterFetcher, log *slog.Logger) *RosterService {
	if base == nil {
		base = context.Background()
	}
	return &RosterService{settings: settings, store: store, client: client, log: log,
		base: base, now: time.Now}
}

func (s *RosterService) ready() bool {
	return s != nil && s.settings != nil && s.store != nil && s.client != nil
}

func (s *RosterService) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

func (s *RosterService) warn(message string, args ...any) {
	if s != nil && s.log != nil {
		s.log.Warn(message, args...)
	}
}

func (s *RosterService) info(message string, args ...any) {
	if s != nil && s.log != nil {
		s.log.Info(message, args...)
	}
}

// rosterSettings is the validated subset of Settings the service acts on.
type rosterSettings struct {
	Enabled   bool
	SourceURL string // the URL as configured
	Host      string // host only, for logs
	Hours     int
}

func (s *RosterService) readSettings(ctx context.Context) (rosterSettings, error) {
	if s == nil || s.settings == nil {
		return rosterSettings{}, nil
	}
	values, err := s.settings.Values(ctx)
	if err != nil {
		return rosterSettings{}, err
	}
	return parseRosterSettings(values), nil
}

// parseRosterSettings is deliberately total: an unreadable interval falls back
// to 24 hours and a non-https URL is reported as unconfigured, so a bad row can
// never prevent the page from rendering.
func parseRosterSettings(values map[string]string) rosterSettings {
	enabled, err := strconv.ParseBool(strings.TrimSpace(values["OpenDkpEnabled"]))
	if err != nil {
		enabled = false
	}
	hours := rosterDefaultRefreshHours
	if n, err := strconv.Atoi(strings.TrimSpace(values["OpenDkpRosterRefreshHours"])); err == nil &&
		n >= 1 && n <= rosterMaxRefreshHours {
		hours = n
	}
	settings := rosterSettings{Enabled: enabled, Hours: hours}
	raw := strings.TrimSpace(values["OpenDkpRosterUrl"])
	if raw == "" {
		return settings
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return settings
	}
	settings.SourceURL = raw
	settings.Host = parsed.Host
	return settings
}

// Suggestions returns the cached roster names a member may be offered, capped at
// limit. It returns (nil, nil) on every failure: disabled, unconfigured, a store
// error or a cancelled request. The handler therefore has no error branch and
// the page stays byte-identical when the feature is off.
func (s *RosterService) Suggestions(ctx context.Context, limit int) ([]string, error) {
	if !s.ready() {
		return nil, nil
	}
	if limit <= 0 {
		limit = RosterDatalistCap
	}
	settings, err := s.readSettings(ctx)
	if err != nil || !settings.Enabled || settings.SourceURL == "" {
		return nil, nil
	}
	names, err := s.store.ListRosterNames(ctx, limit+1)
	if err != nil {
		return nil, nil
	}
	if len(names) > limit {
		// A partial list would look like a complete roster. Render none.
		return nil, nil
	}
	// Stale-while-revalidate: the caller gets the snapshot already in the cache
	// and never waits for a new one.
	s.MaybeRefresh(ctx)
	if len(names) == 0 {
		return nil, nil
	}
	return names, nil
}

// Characters returns the cached roster joined to GuildBank claims for the
// Officer character list. It reads only the cache; it never calls OpenDKP and
// never triggers a refresh. The page is useful even while suggestions are
// disabled, so this method does not consult the feature switch.
func (s *RosterService) Characters(ctx context.Context) ([]domain.RosterCharacter, error) {
	if s == nil || s.store == nil {
		return nil, domain.ErrUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return s.store.ListRosterCharacters(ctx)
}

// MaybeRefresh is the lazy trigger called from the profile read path. It never
// blocks and never surfaces an error.
func (s *RosterService) MaybeRefresh(ctx context.Context) {
	if !s.ready() {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	settings, err := s.readSettings(ctx)
	if err != nil {
		s.fail(domain.RosterErrorStore, "", 0, 0, "", time.Now())
		return
	}
	if !settings.Enabled || settings.SourceURL == "" {
		return
	}
	now := s.clock().UTC()
	ttl := time.Duration(settings.Hours) * time.Hour

	s.mu.Lock()
	busy := s.refreshing
	backingOff := !s.retryAfter.IsZero() && now.Before(s.retryAfter)
	s.mu.Unlock()
	if busy || backingOff {
		return
	}
	state, err := s.store.RosterSyncStatus(ctx)
	if err == nil && state.LastSuccessAt != nil && now.Sub(*state.LastSuccessAt) < ttl {
		return
	}
	s.mu.Lock()
	if s.refreshing || (!s.retryAfter.IsZero() && now.Before(s.retryAfter)) {
		s.mu.Unlock()
		return
	}
	s.refreshing = true
	s.mu.Unlock()
	go func() { _ = s.runRefresh(settings) }()
}

// Refresh is the Administrator action. It bypasses the TTL and the backoff but
// not single flight, and is rate-limited to one attempt per minute.
func (s *RosterService) Refresh(ctx context.Context, actor string) error {
	if !s.ready() {
		return errors.New("opendkp: roster suggestions are not configured")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	settings, err := s.readSettings(ctx)
	if err != nil {
		return err
	}
	if !settings.Enabled || settings.SourceURL == "" {
		return errors.New("opendkp: roster suggestions are not enabled")
	}
	now := s.clock().UTC()
	s.mu.Lock()
	if s.refreshing {
		s.mu.Unlock()
		return ErrRefreshBusy
	}
	if !s.lastManual.IsZero() && now.Sub(s.lastManual) < rosterManualInterval {
		s.mu.Unlock()
		return ErrRefreshThrottled
	}
	s.lastManual = now
	s.refreshing = true
	s.mu.Unlock()

	s.info("opendkp manual refresh requested", "actor", actor)
	return s.runRefresh(settings)
}

// runRefresh performs exactly one fetch and then either the swap or the failure
// upsert. The caller has already set the in-flight flag; this method clears it.
func (s *RosterService) runRefresh(settings rosterSettings) error {
	defer func() {
		s.mu.Lock()
		s.refreshing = false
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(s.base, rosterRefreshTimeout)
	defer cancel()

	start := time.Now()
	now := s.clock().UTC()
	state, err := s.store.RosterSyncStatus(ctx)
	if err != nil {
		s.fail(domain.RosterErrorStore, settings.Host, 0, 0, settings.SourceURL, start)
		return err
	}
	result, fetchErr := s.client.FetchRoster(ctx, settings.SourceURL, state.ETag)
	if fetchErr != nil {
		code, status, wait := domain.RosterErrorUnreachable, 0, time.Duration(0)
		var clientErr *opendkp.ClientError
		if errors.As(fetchErr, &clientErr) {
			code, status, wait = clientErr.Code, clientErr.Status, clientErr.RetryAfter
			if clientErr.Excerpt != "" && s.log != nil {
				s.log.Debug("opendkp response excerpt", "excerpt", clientErr.Excerpt)
			}
		}
		s.fail(code, settings.Host, status, wait, settings.SourceURL, start)
		return fetchErr
	}
	if result.NotModified {
		if err := s.store.MarkRosterAttempt(ctx, now, "", result.SourceURL); err != nil {
			s.fail(domain.RosterErrorStore, settings.Host, 0, 0, settings.SourceURL, start)
			return err
		}
		s.succeeded()
		s.info("opendkp roster unchanged",
			"source_host", settings.Host, "duration_ms", time.Since(start).Milliseconds())
		return nil
	}

	seen := make(map[string]struct{}, len(result.Entries))
	for _, entry := range result.Entries {
		seen[strings.ToLower(entry.Name)] = struct{}{}
	}
	duplicates := len(result.Entries) - len(seen)
	sync := domain.RosterSyncState{
		LastAttemptAt: &now, LastSuccessAt: &now,
		SkippedCount: result.Skipped, SourceURL: result.SourceURL, ETag: result.ETag,
	}
	if err := s.store.ReplaceRoster(ctx, result.Entries, sync); err != nil {
		s.fail(domain.RosterErrorStore, settings.Host, 0, 0, settings.SourceURL, start)
		return err
	}
	s.succeeded()
	current := len(seen)
	if state.CharacterCount >= 10 && current*2 < state.CharacterCount {
		s.warn("opendkp roster shrank",
			"previous", state.CharacterCount, "current", current, "source_host", settings.Host)
	}
	s.info("opendkp roster refreshed",
		"characters", current, "skipped", result.Skipped, "duplicates", duplicates,
		"duration_ms", time.Since(start).Milliseconds(), "source_host", settings.Host)
	return nil
}

// succeeded clears the automatic backoff. A manual refresh that proved the
// configuration works must not leave the lazy path quiet for an hour (PD-6).
func (s *RosterService) succeeded() {
	s.mu.Lock()
	s.failures = 0
	s.retryAfter = time.Time{}
	s.mu.Unlock()
}

// fail records the normalised code and moves the next automatic attempt out by
// the backoff schedule. Retry-After may push it later, never earlier.
func (s *RosterService) fail(code, host string, status int, wait time.Duration, sourceURL string, start time.Time) {
	now := s.clock().UTC()
	s.mu.Lock()
	s.failures++
	delay := rosterBackoff(s.failures)
	if wait > delay {
		delay = wait
	}
	if delay > 60*time.Minute {
		delay = 60 * time.Minute
	}
	s.retryAfter = now.Add(delay)
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(s.base, rosterRefreshTimeout)
	defer cancel()
	if err := s.store.MarkRosterAttempt(ctx, now, code, sourceURL); err != nil {
		s.warn("opendkp roster attempt could not be recorded", "code", code, "error", err)
	}
	s.warn("opendkp roster refresh failed", "code", code, "status", status,
		"duration_ms", time.Since(start).Milliseconds(), "source_host", host)
}

func rosterBackoff(failures int) time.Duration {
	switch {
	case failures <= 1:
		return 5 * time.Minute
	case failures == 2:
		return 15 * time.Minute
	default:
		return 60 * time.Minute
	}
}

// Status composes settings with the persisted sync row. It is the only method
// that returns real errors, because only the Administrator page reads it.
func (s *RosterService) Status(ctx context.Context) (RosterStatus, error) {
	status := RosterStatus{RefreshHours: rosterDefaultRefreshHours}
	if s == nil || s.settings == nil {
		return status, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	settings, err := s.readSettings(ctx)
	if err != nil {
		return status, err
	}
	status.Enabled = settings.Enabled
	status.Configured = settings.SourceURL != ""
	status.RefreshHours = settings.Hours
	status.SourceURL = displayRosterURL(settings.SourceURL)
	if s.store == nil {
		return status, nil
	}
	state, err := s.store.RosterSyncStatus(ctx)
	if err != nil {
		return status, err
	}
	status.LastAttempt = state.LastAttemptAt
	status.LastSuccess = state.LastSuccessAt
	status.CharacterCount = state.CharacterCount
	status.SkippedCount = state.SkippedCount
	status.DuplicateCount = state.DuplicateCount
	status.LastErrorCode = state.LastErrorCode
	status.LastErrorAt = state.LastErrorAt
	status.DatalistCapped = state.CharacterCount > RosterDatalistCap
	s.mu.Lock()
	status.Refreshing = s.refreshing
	s.mu.Unlock()
	return status, nil
}

// Enabled reports whether suggestions could be offered. Any error means no.
func (s *RosterService) Enabled(ctx context.Context) bool {
	if !s.ready() {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	settings, err := s.readSettings(ctx)
	return err == nil && settings.Enabled && settings.SourceURL != ""
}

// displayRosterURL removes any query and fragment so diagnostics show the
// endpoint without echoing operator-supplied secrets.
func displayRosterURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Scheme + "://" + parsed.Host + parsed.Path
}
