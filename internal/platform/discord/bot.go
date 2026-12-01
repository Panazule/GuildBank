package discord

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Panazule/guildbank/internal/domain"
)

// DefaultBotAPIBaseURL is the versioned bot REST prefix. The worker never uses a
// gateway connection, so this is the only Discord surface it needs.
const DefaultBotAPIBaseURL = "https://discord.com/api/v10"

// maxBotRetryAfter caps a provider retry_after at fifteen minutes.
const maxBotRetryAfter = 15 * time.Minute

// BotClient is the bounded REST client for DM delivery. It performs no retries:
// the worker owns the retry policy.
type BotClient struct {
	HTTP       *http.Client
	APIBaseURL string
}

// NewBotClient builds a client with Discord's API prefix. A nil http.Client gets
// a bounded one.
func NewBotClient(httpClient *http.Client) *BotClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: requestTimeout}
	}
	return &BotClient{HTTP: httpClient, APIBaseURL: DefaultBotAPIBaseURL}
}

// BotIdentity reads GET /users/@me with the bot token. It proves the token works
// and returns the bot identity; it sends no message.
func (c *BotClient) BotIdentity(ctx context.Context, token string) (domain.DiscordProfile, error) {
	var payload struct {
		ID         string `json:"id"`
		Username   string `json:"username"`
		GlobalName string `json:"global_name"`
	}
	if err := c.do(ctx, http.MethodGet, "/users/@me", token, nil, &payload); err != nil {
		return domain.DiscordProfile{}, err
	}
	if strings.TrimSpace(payload.ID) == "" {
		return domain.DiscordProfile{}, &domain.DiscordBotError{Code: domain.NotificationCodeTransient}
	}
	return domain.DiscordProfile{ID: payload.ID, UserName: payload.Username,
		GlobalName: payload.GlobalName}, nil
}

// GuildExists reads GET /guilds/{guildId} to prove the bot is a member of the
// configured guild. A 404 or 403 is reported as the specific guild code.
func (c *BotClient) GuildExists(ctx context.Context, token, guildID string) error {
	if strings.TrimSpace(guildID) == "" {
		return &domain.DiscordBotError{Code: domain.NotificationCodeGuildNotFound}
	}
	err := c.do(ctx, http.MethodGet, "/guilds/"+guildID, token, nil, &struct{}{})
	if err == nil {
		return nil
	}
	botErr, ok := domain.AsDiscordBotError(err)
	if !ok {
		return err
	}
	switch botErr.StatusCode {
	case http.StatusNotFound:
		return &domain.DiscordBotError{StatusCode: botErr.StatusCode, Code: domain.NotificationCodeGuildNotFound}
	case http.StatusForbidden:
		return &domain.DiscordBotError{StatusCode: botErr.StatusCode, Code: domain.NotificationCodeGuildForbidden}
	}
	return err
}

// OpenDirectMessage creates (or returns) the DM channel with one user.
func (c *BotClient) OpenDirectMessage(ctx context.Context, token, discordUserID string) (string, error) {
	if strings.TrimSpace(discordUserID) == "" {
		return "", &domain.DiscordBotError{Code: domain.NotificationCodeRecipientUnreachable}
	}
	var payload struct {
		ID string `json:"id"`
	}
	body := map[string]string{"recipient_id": discordUserID}
	if err := c.do(ctx, http.MethodPost, "/users/@me/channels", token, body, &payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.ID) == "" {
		return "", &domain.DiscordBotError{Code: domain.NotificationCodeTransient}
	}
	return payload.ID, nil
}

// SendDirectMessage posts the rendered text. allowed_mentions.parse=[] prevents
// item names or officer notes from pinging anyone.
func (c *BotClient) SendDirectMessage(ctx context.Context, token, channelID, content string) (string, error) {
	if strings.TrimSpace(channelID) == "" {
		return "", &domain.DiscordBotError{Code: domain.NotificationCodeRecipientUnreachable}
	}
	body := map[string]any{
		"content":          content,
		"allowed_mentions": map[string]any{"parse": []string{}},
	}
	var payload struct {
		ID string `json:"id"`
	}
	if err := c.do(ctx, http.MethodPost, "/channels/"+channelID+"/messages", token, body, &payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.ID) == "" {
		return "", &domain.DiscordBotError{Code: domain.NotificationCodeTransient}
	}
	return payload.ID, nil
}

// do executes one bot request and decodes a 2xx JSON body. Failures become a
// bounded domain.DiscordBotError; the provider's text is never returned.
func (c *BotClient) do(ctx context.Context, method, path, token string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("discord: encode bot request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.APIBaseURL, "/")+path, reader)
	if err != nil {
		return fmt.Errorf("discord: build bot request: %w", err)
	}
	req.Header.Set("Authorization", "Bot "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return &domain.DiscordBotError{Code: domain.NotificationCodeTransient}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		excerpt, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return botError(resp.StatusCode, excerpt)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out); err != nil {
		return &domain.DiscordBotError{StatusCode: resp.StatusCode, Code: domain.NotificationCodeTransient}
	}
	return nil
}

// botError maps a non-2xx status onto the closed code set. The excerpt is read
// only to extract a retry_after; it is never logged or stored.
func botError(status int, excerpt []byte) *domain.DiscordBotError {
	botErr := &domain.DiscordBotError{StatusCode: status}
	switch {
	case status == http.StatusUnauthorized:
		botErr.Code = domain.NotificationCodeBotUnauthorized
	case status == http.StatusTooManyRequests:
		botErr.Code = domain.NotificationCodeRateLimited
		var payload struct {
			RetryAfter float64 `json:"retry_after"`
		}
		if err := json.Unmarshal(excerpt, &payload); err == nil && payload.RetryAfter > 0 {
			wait := time.Duration(payload.RetryAfter * float64(time.Second))
			if wait > maxBotRetryAfter {
				wait = maxBotRetryAfter
			}
			botErr.RetryAfter = wait
		}
	case status == http.StatusBadRequest:
		botErr.Code = domain.NotificationCodeInvalidRequest
	case status == http.StatusForbidden, status == http.StatusNotFound:
		botErr.Code = domain.NotificationCodeRecipientUnreachable
	default:
		botErr.Code = domain.NotificationCodeTransient
	}
	return botErr
}
