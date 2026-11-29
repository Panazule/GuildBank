// Package opendkp fetches the public OpenDKP character roster. It performs
// exactly one provider call per invocation and never retries: retry policy,
// caching and the decision to call at all belong to the service layer.
//
// The endpoint publishes no contract, so the decoder is forgiving about shape
// (case-insensitive keys, unknown fields ignored) and strict about meaning (a
// payload whose names mostly fail the character rule is rejected). Nothing from
// the response body is persisted or rendered; an excerpt exists in memory for a
// DEBUG log line only.
package opendkp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Panazule/guildbank/internal/domain"
)

const (
	// requestTimeout bounds one provider call, matching the Discord client.
	requestTimeout = 10 * time.Second
	// maxErrorBody bounds how much of a failure response is retained.
	maxErrorBody = 512
	// maxBodyBytes bounds a successful response before parsing.
	maxBodyBytes = 8 << 20
	// maxRecords bounds the number of records in one payload.
	maxRecords = 20000
	// maxRetryAfter is the largest Retry-After the client reports. The service
	// applies its own backoff cap on top.
	maxRetryAfter = 60 * time.Minute
	// maxClassBytes and maxRankBytes bound display-only text.
	maxClassBytes = 64
	maxRankBytes  = 32
)

// defaultHTTPClient is shared by every client built without one, mirroring the
// Discord client's bounded package-level default.
var defaultHTTPClient = &http.Client{Timeout: requestTimeout}

// Client is the live OpenDKP roster implementation of service.RosterFetcher.
type Client struct {
	http    *http.Client
	version string
	now     func() time.Time
}

// NewClient builds a roster client. A nil http.Client gets the bounded default.
func NewClient(httpClient *http.Client, version string) *Client {
	if httpClient == nil {
		httpClient = defaultHTTPClient
	}
	return &Client{http: httpClient, version: version, now: time.Now}
}

// Result is one successful fetch. Entries are normalised and may still contain
// case-duplicates; the swap transaction resolves those and counts them.
type Result struct {
	Entries     []domain.RosterEntry
	Skipped     int
	NotModified bool
	ETag        string
	SourceURL   string
}

// ClientError is the only error FetchRoster returns. Code is one of the
// domain.RosterError* constants.
type ClientError struct {
	Code       string
	Status     int
	RetryAfter time.Duration
	// Excerpt is at most 512 bytes of the response body. It is for a DEBUG log
	// line only: never persisted, rendered or passed to a view model.
	Excerpt string
}

func (e *ClientError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("opendkp: roster fetch failed: %s (status %d)", e.Code, e.Status)
	}
	return "opendkp: roster fetch failed: " + e.Code
}

// FetchRoster performs exactly one GET. It never returns a partial Result
// alongside an error.
func (c *Client) FetchRoster(ctx context.Context, rawURL, etag string) (Result, error) {
	if c == nil {
		return Result{}, &ClientError{Code: domain.RosterErrorUnreachable}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Result{}, &ClientError{Code: domain.RosterErrorUnreachable}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent(c.version))
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}

	client := c.http
	if client == nil {
		client = defaultHTTPClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{}, clientErrorOf(err)
	}
	defer func() { _ = resp.Body.Close() }()

	result := Result{SourceURL: rawURL, ETag: strings.TrimSpace(resp.Header.Get("ETag"))}
	if resp.StatusCode == http.StatusNotModified {
		result.NotModified = true
		if result.ETag == "" {
			result.ETag = etag
		}
		return result, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return Result{}, &ClientError{
			Code:       statusCode(resp.StatusCode),
			Status:     resp.StatusCode,
			RetryAfter: retryAfter(resp.Header.Get("Retry-After")),
			Excerpt:    strings.TrimSpace(string(excerpt)),
		}
	}

	body, tooLarge, err := readLimited(resp.Body, maxBodyBytes)
	if err != nil {
		return Result{}, clientErrorOf(err)
	}
	if tooLarge {
		return Result{}, &ClientError{Code: domain.RosterErrorTooLarge, Status: resp.StatusCode}
	}
	entries, skipped, err := parseRoster(body)
	if err != nil {
		return Result{}, err
	}
	result.Entries = entries
	result.Skipped = skipped
	return result, nil
}

func userAgent(version string) string {
	version = strings.TrimSpace(version)
	if version == "" {
		return "GuildBank"
	}
	return "GuildBank/" + version
}

func clientErrorOf(err error) *ClientError {
	code := domain.RosterErrorUnreachable
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		code = domain.RosterErrorTimeout
	}
	return &ClientError{Code: code}
}

func statusCode(status int) string {
	switch {
	case status == http.StatusNotFound || status == http.StatusGone:
		return domain.RosterErrorNotFound
	case status == http.StatusTooManyRequests:
		return domain.RosterErrorRateLimited
	case status >= 500:
		return domain.RosterErrorServer
	default:
		return domain.RosterErrorClient
	}
}

// retryAfter reads the delta-seconds or HTTP-date form of Retry-After.
func retryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		wait := time.Duration(seconds) * time.Second
		if wait > maxRetryAfter {
			wait = maxRetryAfter
		}
		return wait
	}
	if at, err := http.ParseTime(value); err == nil {
		wait := time.Until(at)
		if wait <= 0 {
			return 0
		}
		if wait > maxRetryAfter {
			wait = maxRetryAfter
		}
		return wait
	}
	return 0
}

// readLimited reads at most limit bytes and reports an overflow instead of
// decoding a truncated buffer.
func readLimited(body io.Reader, limit int64) ([]byte, bool, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(data)) > limit {
		return nil, true, nil
	}
	return data, false, nil
}

// rosterRecord holds the five known fields. UnmarshalJSON matches keys
// case-insensitively and without underscores (Name/name/NAME, CharacterId/
// character_id/characterid) so a naming-convention change upstream does not
// produce a permanent shape_mismatch.
type rosterRecord struct {
	name        string
	nameSeen    bool
	characterID *int64
	className   *string
	level       *int
	rankLabel   *string
}

func (r *rosterRecord) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	for key, value := range raw {
		switch normaliseKey(key) {
		case "name":
			r.nameSeen = true
			var name string
			if err := json.Unmarshal(value, &name); err == nil {
				r.name = name
			}
		case "characterid":
			if id, ok := decodeInt64(value); ok && id > 0 {
				r.characterID = &id
			}
		case "class":
			r.className = truncateText(value, maxClassBytes)
		case "level":
			if n, ok := decodeInt64(value); ok && n >= 1 && n <= 1000 {
				level := int(n)
				r.level = &level
			}
		case "rank":
			r.rankLabel = truncateText(value, maxRankBytes)
		}
	}
	return nil
}

func normaliseKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(key))
	return strings.ReplaceAll(key, "_", "")
}

func decodeInt64(raw json.RawMessage) (int64, bool) {
	var number int64
	if err := json.Unmarshal(raw, &number); err == nil {
		return number, true
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func truncateText(raw json.RawMessage, limit int) *string {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	for len(text) > limit {
		text = text[:len(text)-1]
	}
	for !utf8.ValidString(text) && text != "" {
		text = text[:len(text)-1]
	}
	if text == "" {
		return nil
	}
	return &text
}

// parseRoster applies the name rule, then the shape check, in that order.
func parseRoster(body []byte) ([]domain.RosterEntry, int, error) {
	var raw []json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, 0, &ClientError{Code: domain.RosterErrorInvalidJSON}
	}
	if len(raw) == 0 {
		return nil, 0, &ClientError{Code: domain.RosterErrorEmptyRoster}
	}
	if len(raw) > maxRecords {
		return nil, 0, &ClientError{Code: domain.RosterErrorTooLarge}
	}

	records := make([]rosterRecord, 0, len(raw))
	for _, item := range raw {
		var record rosterRecord
		if err := json.Unmarshal(item, &record); err != nil {
			return nil, 0, &ClientError{Code: domain.RosterErrorInvalidJSON}
		}
		records = append(records, record)
	}

	seen, missing := 0, 0
	for _, record := range records {
		if record.nameSeen {
			seen++
		}
		if strings.TrimSpace(record.name) == "" {
			missing++
		}
	}
	// Rule 1: the name key moved away entirely.
	if seen == 0 {
		return nil, 0, &ClientError{Code: domain.RosterErrorShapeMismatch}
	}
	// Rule 2: more than 10% of records lack a name.
	if missing*10 > len(records) {
		return nil, 0, &ClientError{Code: domain.RosterErrorShapeMismatch}
	}

	entries := make([]domain.RosterEntry, 0, len(records))
	skipped := 0
	for _, record := range records {
		name := domain.NormalizeCharacterName(record.name)
		if err := domain.ValidateCharacterName(name); err != nil {
			skipped++
			continue
		}
		entries = append(entries, domain.RosterEntry{
			Name:               name,
			OpenDkpCharacterID: record.characterID,
			ClassName:          record.className,
			Level:              record.level,
			RankLabel:          record.rankLabel,
		})
	}
	// Rule 3: nothing usable survived.
	if len(entries) == 0 {
		return nil, 0, &ClientError{Code: domain.RosterErrorShapeMismatch}
	}
	// Rule 4: more than 25% rejected, but only for a payload large enough that
	// the ratio means something (PD-5).
	if len(records) >= 20 && skipped*4 > len(records) {
		return nil, 0, &ClientError{Code: domain.RosterErrorShapeMismatch}
	}
	return entries, skipped, nil
}
