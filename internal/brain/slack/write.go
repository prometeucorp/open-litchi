package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
)

var unicodeEmojiMap = map[string]string{
	"👀":  "eyes",
	"👍":  "+1",
	"👍🏻": "+1",
	"👍🏼": "+1",
	"👍🏽": "+1",
	"👍🏾": "+1",
	"👍🏿": "+1",
	"👎":  "-1",
	"✅":  "white_check_mark",
	"☑️": "ballot_box_with_check",
	"☑":  "ballot_box_with_check",
	"🙌":  "raised_hands",
	"🛠️": "hammer_and_wrench",
	"🛠":  "hammer_and_wrench",
	"🔥":  "fire",
	"❤️": "heart",
	"❤":  "heart",
	"🎉":  "tada",
	"🚀":  "rocket",
	"🙏":  "pray",
	"💡":  "bulb",
	"⚠️": "warning",
	"⚠":  "warning",
	"🚨":  "rotating_light",
	"⏳":  "hourglass_flowing_sand",
	"📌":  "pushpin",
	"🧠":  "brain",
	"🤖":  "robot_face",
	"💬":  "speech_balloon",
	"✕":  "x",
	"❌":  "x",
}

// NormalizeEmoji converts common Unicode emojis (e.g. "👀", "👍", "✅", "🙌", "🛠️")
// or colon-wrapped shortcodes (":eyes:") into Slack reaction names ("eyes", "+1", etc.).
func NormalizeEmoji(emoji string) string {
	trimmed := strings.TrimSpace(emoji)
	if trimmed == "" {
		return ""
	}
	if mapped, ok := unicodeEmojiMap[trimmed]; ok {
		return mapped
	}
	// Retry without Unicode Variation Selector-16 (\uFE0F).
	withoutVS := strings.ReplaceAll(trimmed, "\uFE0F", "")
	if mapped, ok := unicodeEmojiMap[withoutVS]; ok {
		return mapped
	}
	return strings.Trim(trimmed, ":")
}

// PostMessage sends a message (or thread reply when threadTS is non-empty) to channelID
// under the specified Slack workspace profile.
// It uses browser session credentials (`chat.postMessage` via BrowserAPIPost) when xoxc/xoxd
// tokens are configured for profile, falling back to `slackcli messages send` (or direct
// Bearer token API if slackcli is absent) for standard app-token profiles.
func (c *Client) PostMessage(ctx context.Context, profile, channelID, threadTS, text string) (string, error) {
	profile = strings.TrimSpace(profile)
	channelID = strings.TrimSpace(channelID)
	threadTS = strings.TrimSpace(threadTS)
	trimmedText := strings.TrimSpace(text)

	if profile == "" {
		return "", ErrProfileNotFound
	}
	if channelID == "" {
		return "", errors.New("slack channel_id is required")
	}
	if trimmedText == "" {
		return "", errors.New("slack message text is required")
	}

	creds, err := c.LoadBrowserCreds(profile)
	if err == nil {
		params := url.Values{
			"channel": {channelID},
			"text":    {text},
		}
		if threadTS != "" {
			params.Set("thread_ts", threadTS)
		}
		body, postErr := c.browserAPIPost(ctx, creds, "chat.postMessage", params, true)
		if postErr != nil {
			return "", postErr
		}
		return parsePostMessageTS(body), nil
	}

	if !errors.Is(err, ErrBrowserAuthRequired) && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}

	return c.postMessageViaStandardAuth(ctx, profile, channelID, threadTS, text)
}

func (c *Client) postMessageViaStandardAuth(ctx context.Context, profile, channelID, threadTS, text string) (string, error) {
	args := []string{
		"messages", "send",
		"--recipient-id", channelID,
		"--message-file", "-",
		"--workspace", profile,
		"--json",
	}
	if threadTS != "" {
		args = append(args, "--thread-ts", threadTS)
	}

	out, cliErr := c.execCLI(ctx, args, text, true)
	if cliErr == nil {
		var parsed struct {
			TS        string `json:"ts"`
			MessageTS string `json:"message_ts"`
			Message   struct {
				TS string `json:"ts"`
			} `json:"message"`
		}
		if out != "" && parseJSONFlexible(out, &parsed) == nil {
			return firstNonEmpty(parsed.TS, parsed.MessageTS, parsed.Message.TS), nil
		}
		return "", nil
	}

	if errors.Is(cliErr, ErrSlackCLINotInstalled) {
		if tok, tokErr := c.loadStandardToken(profile); tokErr == nil && tok != "" {
			params := url.Values{
				"channel": {channelID},
				"text":    {text},
			}
			if threadTS != "" {
				params.Set("thread_ts", threadTS)
			}
			body, apiErr := c.standardAPIPost(ctx, tok, "chat.postMessage", params)
			if apiErr != nil {
				return "", apiErr
			}
			return parsePostMessageTS(body), nil
		}
	}

	return "", cliErr
}

func parsePostMessageTS(body []byte) string {
	var resp struct {
		TS      string `json:"ts"`
		Message struct {
			TS string `json:"ts"`
		} `json:"message"`
	}
	if json.Unmarshal(body, &resp) == nil {
		return firstNonEmpty(resp.TS, resp.Message.TS)
	}
	return ""
}

// AddReaction adds an emoji reaction to (channelID, timestamp) under profile.
// Unicode emojis and `:shortcode:` colons are normalized automatically, and Slack's
// `already_reacted` response is ignored gracefully.
func (c *Client) AddReaction(ctx context.Context, profile, channelID, timestamp, emoji string) error {
	profile = strings.TrimSpace(profile)
	channelID = strings.TrimSpace(channelID)
	timestamp = strings.TrimSpace(timestamp)
	normalized := NormalizeEmoji(emoji)

	if profile == "" {
		return ErrProfileNotFound
	}
	if channelID == "" {
		return errors.New("slack channel_id is required")
	}
	if timestamp == "" {
		return errors.New("slack message timestamp is required")
	}
	if normalized == "" {
		return errors.New("slack reaction emoji is required")
	}

	creds, err := c.LoadBrowserCreds(profile)
	if err == nil {
		params := url.Values{
			"channel":   {channelID},
			"timestamp": {timestamp},
			"name":      {normalized},
		}
		_, reactErr := c.browserAPIPost(ctx, creds, "reactions.add", params, true)
		if reactErr != nil && isAlreadyReactedError(reactErr) {
			return nil
		}
		return reactErr
	}

	if !errors.Is(err, ErrBrowserAuthRequired) && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return c.addReactionViaStandardAuth(ctx, profile, channelID, timestamp, normalized)
}

func (c *Client) addReactionViaStandardAuth(ctx context.Context, profile, channelID, timestamp, normalizedEmoji string) error {
	args := []string{
		"messages", "react",
		"--channel-id", channelID,
		"--timestamp", timestamp,
		"--emoji", normalizedEmoji,
		"--workspace", profile,
		"--json",
	}

	_, cliErr := c.execCLI(ctx, args, "", true)
	if cliErr == nil || isAlreadyReactedError(cliErr) {
		return nil
	}

	if errors.Is(cliErr, ErrSlackCLINotInstalled) {
		if tok, tokErr := c.loadStandardToken(profile); tokErr == nil && tok != "" {
			params := url.Values{
				"channel":   {channelID},
				"timestamp": {timestamp},
				"name":      {normalizedEmoji},
			}
			_, apiErr := c.standardAPIPost(ctx, tok, "reactions.add", params)
			if apiErr != nil && isAlreadyReactedError(apiErr) {
				return nil
			}
			return apiErr
		}
	}

	return cliErr
}

func isAlreadyReactedError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "already_reacted")
}

func (c *Client) loadStandardToken(profile string) (string, error) {
	wsPath := c.resolveWorkspacesPath()
	if wsPath == "" {
		return "", os.ErrNotExist
	}
	raw, err := os.ReadFile(wsPath)
	if err != nil {
		return "", err
	}
	var doc struct {
		Workspaces map[string]struct {
			WorkspaceID string `json:"workspace_id"`
			Token       string `json:"token"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	rec, ok := doc.Workspaces[profile]
	if !ok {
		matches := 0
		for _, candidate := range doc.Workspaces {
			if strings.EqualFold(strings.TrimSpace(candidate.WorkspaceID), profile) {
				rec = candidate
				matches++
			}
		}
		if matches != 1 {
			return "", ErrProfileNotFound
		}
	}
	tok := strings.TrimSpace(rec.Token)
	if tok == "" {
		return "", ErrBrowserAuthRequired
	}
	return tok, nil
}

func (c *Client) standardAPIPost(ctx context.Context, token, method string, params url.Values) ([]byte, error) {
	endpoint := c.slackAPIBase() + "/api/" + strings.TrimLeft(method, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(params.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("slack api %s: %w", method, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	var envelope struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("slack api %s returned non-JSON (HTTP %d)", method, resp.StatusCode)
	}
	if !envelope.OK {
		if isAuthErrorCode(envelope.Error) {
			return nil, fmt.Errorf("%w: %s", ErrAuthExpired, envelope.Error)
		}
		return nil, fmt.Errorf("slack api %s failed: %s", method, firstNonEmpty(envelope.Error, "unknown_error"))
	}
	return body, nil
}
