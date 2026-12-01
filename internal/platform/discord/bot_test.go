package discord

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

func newBotTestClient(t *testing.T, handler http.HandlerFunc) (*BotClient, *int32) {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client := NewBotClient(server.Client())
	client.APIBaseURL = server.URL
	return client, &calls
}

func TestBotOpenDirectMessageAndSend(t *testing.T) {
	var sent map[string]any
	client, calls := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bot secret-token" {
			t.Errorf("authorization = %q", got)
		}
		switch r.URL.Path {
		case "/users/@me/channels":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode dm body: %v", err)
			}
			if body["recipient_id"] != "123456789012345678" {
				t.Errorf("recipient_id = %q", body["recipient_id"])
			}
			_, _ = io.WriteString(w, `{"id":"555"}`)
		case "/channels/555/messages":
			if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
				t.Errorf("decode message body: %v", err)
			}
			_, _ = io.WriteString(w, `{"id":"999"}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ctx := context.Background()
	channelID, err := client.OpenDirectMessage(ctx, "secret-token", "123456789012345678")
	if err != nil || channelID != "555" {
		t.Fatalf("OpenDirectMessage = %q, %v", channelID, err)
	}
	messageID, err := client.SendDirectMessage(ctx, "secret-token", channelID, "hello")
	if err != nil || messageID != "999" {
		t.Fatalf("SendDirectMessage = %q, %v", messageID, err)
	}
	mentions, _ := sent["allowed_mentions"].(map[string]any)
	parse, _ := mentions["parse"].([]any)
	if len(parse) != 0 {
		t.Fatalf("allowed_mentions.parse = %#v, want an empty list", mentions)
	}
	if sent["content"] != "hello" {
		t.Fatalf("content = %#v", sent["content"])
	}
	if atomic.LoadInt32(calls) != 2 {
		t.Fatalf("calls = %d", atomic.LoadInt32(calls))
	}
}

func TestBotClientNeverRetries(t *testing.T) {
	client, calls := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	if _, err := client.SendDirectMessage(context.Background(), "t", "1", "x"); err == nil {
		t.Fatal("a 502 was reported as success")
	}
	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("calls = %d, want exactly 1 (the worker owns retry)", got)
	}
}

func TestBotErrorMapping(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		code   string
	}{
		{"unauthorized", http.StatusUnauthorized, `{}`, domain.NotificationCodeBotUnauthorized},
		{"forbidden", http.StatusForbidden, `{}`, domain.NotificationCodeRecipientUnreachable},
		{"not found", http.StatusNotFound, `{}`, domain.NotificationCodeRecipientUnreachable},
		{"bad request", http.StatusBadRequest, `{}`, domain.NotificationCodeInvalidRequest},
		{"server error", http.StatusInternalServerError, `{}`, domain.NotificationCodeTransient},
		{"unavailable", http.StatusServiceUnavailable, `{}`, domain.NotificationCodeTransient},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			_, err := client.SendDirectMessage(context.Background(), "t", "1", "x")
			botErr, ok := domain.AsDiscordBotError(err)
			if !ok || botErr.Code != tc.code || botErr.StatusCode != tc.status {
				t.Fatalf("error = %#v, want code %q status %d", err, tc.code, tc.status)
			}
		})
	}
}

func TestBotGuildCheckCodes(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{http.StatusNotFound, domain.NotificationCodeGuildNotFound},
		{http.StatusForbidden, domain.NotificationCodeGuildForbidden},
		{http.StatusUnauthorized, domain.NotificationCodeBotUnauthorized},
	} {
		client, _ := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
		})
		err := client.GuildExists(context.Background(), "t", "123")
		botErr, ok := domain.AsDiscordBotError(err)
		if !ok || botErr.Code != tc.code {
			t.Fatalf("status %d code = %#v, want %q", tc.status, err, tc.code)
		}
	}
	client, _ := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"id":"123"}`)
	})
	if err := client.GuildExists(context.Background(), "t", "123"); err != nil {
		t.Fatalf("a member guild was rejected: %v", err)
	}
}

func TestBotIdentityReadsTheBotUser(t *testing.T) {
	client, _ := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/@me" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"id":"42","username":"guildbank","global_name":"GuildBank"}`)
	})
	profile, err := client.BotIdentity(context.Background(), "t")
	if err != nil || profile.ID != "42" || profile.DisplayName() != "GuildBank" {
		t.Fatalf("profile = %+v, %v", profile, err)
	}
}

func TestBotNetworkFailureIsTransient(t *testing.T) {
	client := NewBotClient(&http.Client{Timeout: 100 * time.Millisecond})
	client.APIBaseURL = "http://127.0.0.1:1"
	_, err := client.BotIdentity(context.Background(), "t")
	botErr, ok := domain.AsDiscordBotError(err)
	if !ok || botErr.Code != domain.NotificationCodeTransient {
		t.Fatalf("network error = %#v", err)
	}
	if strings.Contains(err.Error(), "Bot t") {
		t.Fatal("the token leaked into the error")
	}
}

func TestBotRateLimitHonoursRetryAfter(t *testing.T) {
	client, _ := newBotTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"message":"limited","retry_after":1.5,"global":false}`)
	})
	_, err := client.OpenDirectMessage(context.Background(), "t", "1")
	botErr, ok := domain.AsDiscordBotError(err)
	if !ok || botErr.Code != domain.NotificationCodeRateLimited {
		t.Fatalf("error = %#v", err)
	}
	if botErr.RetryAfter != 1500*time.Millisecond {
		t.Fatalf("retry_after = %s", botErr.RetryAfter)
	}
}
