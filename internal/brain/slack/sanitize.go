package slack

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	reSlackToken  = regexp.MustCompile(`(?i)xox[a-z]-[A-Za-z0-9._-]+`)
	reSlackCookie = regexp.MustCompile(`(?i)(^|[;\s])(d|dbd)=[^;\s]+`)
	reWSPathToken = regexp.MustCompile(`/websocket/[^/\s?]+`)
	reQueryToken  = regexp.MustCompile(`(?i)([?&]token=)[^&\s]+`)
	reANSIEscape  = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
)

// RedactSecrets strips Slack tokens, browser cookies, and WS URL tokens from log/error text.
func RedactSecrets(input string) string {
	if input == "" {
		return ""
	}
	s := reSlackToken.ReplaceAllString(input, "[REDACTED_TOKEN]")
	s = reSlackCookie.ReplaceAllString(s, "${1}${2}=[REDACTED_COOKIE]")
	s = reWSPathToken.ReplaceAllString(s, "/websocket/[REDACTED]")
	s = reQueryToken.ReplaceAllString(s, "${1}[REDACTED]")
	return s
}

// SanitizeWSURL formats a Slack WebSocket URL safely for diagnostic logs.
func SanitizeWSURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "[redacted-ws-url]"
	}
	safePath := reWSPathToken.ReplaceAllString(u.Path, "/websocket/[REDACTED]")
	return u.Scheme + "://" + u.Host + safePath
}

// StripANSI removes terminal spinner / ANSI escape codes from CLI stdout.
func StripANSI(raw string) string {
	clean := reANSIEscape.ReplaceAllString(raw, "")
	return strings.TrimSpace(strings.ReplaceAll(clean, "\r", ""))
}

// BuildSlackDeepLink constructs a native `slack://` URI targeting the right workspace,
// channel, and message/thread timestamp.
func BuildSlackDeepLink(workspaceID, channelID, threadTS, messageTS string) string {
	team := strings.TrimSpace(workspaceID)
	cid := strings.TrimSpace(channelID)
	tts := strings.TrimSpace(threadTS)
	mts := strings.TrimSpace(messageTS)

	if cid != "" {
		var b strings.Builder
		b.WriteString("slack://channel?")
		if team != "" {
			b.WriteString("team=")
			b.WriteString(url.QueryEscape(team))
			b.WriteByte('&')
		}
		b.WriteString("id=")
		b.WriteString(url.QueryEscape(cid))
		msg := mts
		if msg == "" {
			msg = tts
		}
		if msg != "" {
			b.WriteString("&message=")
			b.WriteString(url.QueryEscape(msg))
			if tts != "" && mts != "" && tts != mts {
				b.WriteString("&thread_ts=")
				b.WriteString(url.QueryEscape(tts))
			}
		}
		return b.String()
	}
	if team != "" {
		return "slack://open?team=" + url.QueryEscape(team)
	}
	return "slack://open"
}
