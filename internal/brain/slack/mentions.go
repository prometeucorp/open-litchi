package slack

import (
	"html"
	"regexp"
	"strings"
)

var (
	reUserMention    = regexp.MustCompile(`<@([UW][A-Z0-9_-]+)(?:\|([^>]+))?>`)
	reChannelMention = regexp.MustCompile(`<#([CG][A-Z0-9_-]+)(?:\|([^>]+))?>`)
	reSubteamMention = regexp.MustCompile(`<!subteam\^[A-Z0-9]+(?:\|([^>]+))?>`)
	reSpecialMention = regexp.MustCompile(`<!(here|channel|everyone)(?:\|[^>]+)?>`)
	reFormattedLink  = regexp.MustCompile(`<(https?://[^|>\s]+)(?:\|([^>]+))?>`)
)

// MentionsUser reports whether rawText explicitly tags userID (`<@U...>` or `<@U...|label>`).
func MentionsUser(rawText, userID string) bool {
	uid := strings.TrimSpace(userID)
	if uid == "" || rawText == "" {
		return false
	}
	return strings.Contains(rawText, "<@"+uid+">") || strings.Contains(rawText, "<@"+uid+"|")
}

// FormatSlackText resolves `<@U...>`, `<#C...|name>`, `<!here>`, Links, and HTML entities
// (`&amp;`, `&lt;`, `&gt;`) into clean human-readable text.
func FormatSlackText(raw string, resolveUser func(userID string) string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}

	s := reUserMention.ReplaceAllStringFunc(raw, func(full string) string {
		m := reUserMention.FindStringSubmatch(full)
		if len(m) < 2 {
			return full
		}
		uid := strings.TrimSpace(m[1])
		fallback := ""
		if len(m) >= 3 {
			fallback = strings.TrimSpace(m[2])
		}
		if resolveUser != nil {
			if name := strings.TrimSpace(resolveUser(uid)); name != "" && name != uid {
				return "@" + name
			}
		}
		if fallback != "" {
			return "@" + fallback
		}
		return "@" + uid
	})

	s = reChannelMention.ReplaceAllStringFunc(s, func(full string) string {
		m := reChannelMention.FindStringSubmatch(full)
		if len(m) >= 3 && strings.TrimSpace(m[2]) != "" {
			return "#" + strings.TrimSpace(m[2])
		}
		if len(m) >= 2 {
			return "#" + strings.TrimSpace(m[1])
		}
		return full
	})

	s = reSubteamMention.ReplaceAllStringFunc(s, func(full string) string {
		m := reSubteamMention.FindStringSubmatch(full)
		if len(m) >= 2 && strings.TrimSpace(m[1]) != "" {
			lbl := strings.TrimSpace(m[1])
			if strings.HasPrefix(lbl, "@") {
				return lbl
			}
			return "@" + lbl
		}
		return "@group"
	})

	s = reSpecialMention.ReplaceAllString(s, "@$1")

	s = reFormattedLink.ReplaceAllStringFunc(s, func(full string) string {
		m := reFormattedLink.FindStringSubmatch(full)
		if len(m) < 2 {
			return full
		}
		href := strings.TrimSpace(m[1])
		label := ""
		if len(m) >= 3 {
			label = strings.TrimSpace(m[2])
		}
		if label == "" || label == href || strings.TrimRight(label, "/") == strings.TrimRight(href, "/") {
			return href
		}
		return label + " (" + href + ")"
	})

	return html.UnescapeString(s)
}
