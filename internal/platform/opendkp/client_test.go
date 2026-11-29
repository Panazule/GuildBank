package opendkp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Panazule/guildbank/internal/domain"
)

func fetchFrom(t *testing.T, handler http.HandlerFunc) (Result, error) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return NewClient(server.Client(), "test").FetchRoster(context.Background(), server.URL+"/roster", "")
}

func fetchErrorCode(t *testing.T, err error) string {
	t.Helper()
	var clientErr *ClientError
	if !errors.As(err, &clientErr) {
		t.Fatalf("error = %v, want *ClientError", err)
	}
	return clientErr.Code
}

func TestFetchRosterParsesAndNormalises(t *testing.T) {
	result, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("User-Agent"); got != "GuildBank/test" {
			t.Errorf("User-Agent = %q", got)
		}
		if got := r.Header.Get("If-None-Match"); got != "" {
			t.Errorf("If-None-Match = %q on an unconditional fetch", got)
		}
		w.Header().Set("ETag", `"abc"`)
		_, _ = w.Write([]byte(`[
			{"Name":"Aragorn","CharacterId":41,"Class":"Warrior","Level":70,"Rank":"Main","User":"secret"},
			{"name":"Bilbo","character_id":"42","class":"  Rogue  ","level":1001,"rank":""},
			{"NAME":"Celeborn","level":"250"}
		]`))
	})
	if err != nil {
		t.Fatalf("FetchRoster: %v", err)
	}
	if result.NotModified || result.ETag != `"abc"` || result.SourceURL == "" {
		t.Fatalf("result metadata = %+v", result)
	}
	if result.Skipped != 0 || len(result.Entries) != 3 {
		t.Fatalf("entries = %+v, skipped = %d", result.Entries, result.Skipped)
	}
	first := result.Entries[0]
	if first.Name != "Aragorn" || first.OpenDkpCharacterID == nil || *first.OpenDkpCharacterID != 41 {
		t.Fatalf("first = %+v", first)
	}
	if first.ClassName == nil || *first.ClassName != "Warrior" || first.Level == nil || *first.Level != 70 ||
		first.RankLabel == nil || *first.RankLabel != "Main" {
		t.Fatalf("first display fields = %+v", first)
	}
	second := result.Entries[1]
	if second.ClassName == nil || *second.ClassName != "Rogue" {
		t.Fatalf("class was not trimmed: %+v", second.ClassName)
	}
	if second.Level != nil {
		t.Fatalf("implausible level was kept: %d", *second.Level)
	}
	if second.RankLabel != nil {
		t.Fatalf("blank rank was kept: %q", *second.RankLabel)
	}
	if result.Entries[2].Level == nil || *result.Entries[2].Level != 250 {
		t.Fatalf("numeric string level not parsed: %+v", result.Entries[2].Level)
	}
}

func TestFetchRosterNotModified(t *testing.T) {
	result, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotModified)
	})
	if err != nil {
		t.Fatalf("FetchRoster: %v", err)
	}
	if !result.NotModified || len(result.Entries) != 0 {
		t.Fatalf("result = %+v", result)
	}
}

func TestFetchRosterStatusCodeMapping(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		retryAfter string
		want       string
	}{
		{"not found", http.StatusNotFound, "", domain.RosterErrorNotFound},
		{"gone", http.StatusGone, "", domain.RosterErrorNotFound},
		{"rate limited", http.StatusTooManyRequests, "120", domain.RosterErrorRateLimited},
		{"server", http.StatusInternalServerError, "", domain.RosterErrorServer},
		{"unavailable", http.StatusServiceUnavailable, "", domain.RosterErrorServer},
		{"forbidden", http.StatusForbidden, "", domain.RosterErrorClient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte("provider body"))
			})
			if got := fetchErrorCode(t, err); got != tc.want {
				t.Fatalf("code = %q, want %q", got, tc.want)
			}
			var clientErr *ClientError
			if errors.As(err, &clientErr) {
				if clientErr.Status != tc.status {
					t.Fatalf("status = %d, want %d", clientErr.Status, tc.status)
				}
				if len(clientErr.Excerpt) > maxErrorBody {
					t.Fatalf("excerpt length = %d", len(clientErr.Excerpt))
				}
			}
			if tc.retryAfter != "" {
				if clientErr == nil || clientErr.RetryAfter.String() != "2m0s" {
					t.Fatalf("RetryAfter = %v", clientErr)
				}
			}
		})
	}
}

func TestFetchRosterRejectsBadPayloads(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"html", "<html><body>not json</body></html>", domain.RosterErrorInvalidJSON},
		{"object", `{"characters":[]}`, domain.RosterErrorInvalidJSON},
		{"empty array", `[]`, domain.RosterErrorEmptyRoster},
		{"renamed name", `[{"Nick":"Aragorn"},{"Nick":"Bilbo"}]`, domain.RosterErrorShapeMismatch},
		{"all invalid names", `[{"Name":"A1"},{"Name":"B2"}]`, domain.RosterErrorShapeMismatch},
		{"mostly missing names", `[{"Name":"Aragorn"},{"Name":""},{"Name":""},{"Name":""}]`, domain.RosterErrorShapeMismatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(tc.body))
			})
			if got := fetchErrorCode(t, err); got != tc.want {
				t.Fatalf("code = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFetchRosterBodyLimit(t *testing.T) {
	_, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", maxBodyBytes+1)))
	})
	if got := fetchErrorCode(t, err); got != domain.RosterErrorTooLarge {
		t.Fatalf("code = %q, want %q", got, domain.RosterErrorTooLarge)
	}
}

func TestFetchRosterRecordLimit(t *testing.T) {
	var body strings.Builder
	body.WriteString("[")
	for i := 0; i < maxRecords+1; i++ {
		if i > 0 {
			body.WriteString(",")
		}
		body.WriteString(`{"Name":"Abc"}`)
	}
	body.WriteString("]")
	_, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body.String()))
	})
	if got := fetchErrorCode(t, err); got != domain.RosterErrorTooLarge {
		t.Fatalf("code = %q, want %q", got, domain.RosterErrorTooLarge)
	}
}

func TestFetchRosterMixedKeyCasing(t *testing.T) {
	result, err := fetchFrom(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"Name":"Aragorn"},{"name":"Bilbo"},{"NAME":"Celeborn"}]`))
	})
	if err != nil {
		t.Fatalf("FetchRoster: %v", err)
	}
	if len(result.Entries) != 3 {
		t.Fatalf("entries = %+v", result.Entries)
	}
}

func TestFetchRosterSendsConditionalHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("If-None-Match"); got != `"stored"` {
			t.Errorf("If-None-Match = %q", got)
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(server.Close)
	result, err := NewClient(server.Client(), "test").FetchRoster(context.Background(), server.URL, `"stored"`)
	if err != nil {
		t.Fatalf("FetchRoster: %v", err)
	}
	if !result.NotModified || result.ETag != `"stored"` {
		t.Fatalf("result = %+v", result)
	}
}
