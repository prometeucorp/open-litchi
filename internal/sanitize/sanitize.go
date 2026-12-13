package sanitize

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

const (
	// MaxBase64Bytes is the maximum length allowed for inline base64 strings
	// before they are truncated/filtered out of logs and timeline events.
	MaxBase64Bytes = 256 * 1024

	// MaxTextEventBytes caps non-base64 oversized payloads so event storage stays bounded.
	MaxTextEventBytes = 512 * 1024
)

// SanitizeValue recursively walks parsed JSON values and truncates/filters
// oversized base64 image payloads (>256 KiB) and excessively large text blobs.
func SanitizeValue(v any) any {
	switch val := v.(type) {
	case string:
		return SanitizeString(val)
	case []any:
		out := make([]any, len(val))
		for i, elem := range val {
			out[i] = SanitizeValue(elem)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(val))
		isBase64Source := stringField(val, "type") == "base64"
		for k, elem := range val {
			if isBase64Source && k == "data" {
				if s, ok := elem.(string); ok && len(s) > MaxBase64Bytes {
					out[k] = fmt.Sprintf("[truncated base64 image: %d bytes]", len(s))
					continue
				}
			}
			out[k] = SanitizeValue(elem)
		}
		return out
	default:
		return v
	}
}

// SanitizeString truncates inline base64 images (>256 KiB), raw base64 blobs (>256 KiB),
// and overly large strings so logs and timeline events remain fast and bounded.
func SanitizeString(s string) string {
	if len(s) <= MaxBase64Bytes {
		return s
	}

	// Detect inline data:image/...;base64,... payloads (either full string or embedded).
	if idx := strings.Index(s, "data:image/"); idx >= 0 {
		if b64Idx := strings.Index(s[idx:], ";base64,"); b64Idx >= 0 {
			prefixEnd := idx + b64Idx + len(";base64,")
			rem := len(s) - prefixEnd
			if rem > MaxBase64Bytes {
				return s[:prefixEnd] + fmt.Sprintf("[truncated base64 image: %d bytes]", rem)
			}
		}
	}

	if looksLikeBase64(s) {
		return fmt.Sprintf("[truncated base64 data: %d bytes]", len(s))
	}

	if len(s) > MaxTextEventBytes {
		return s[:MaxBase64Bytes] + fmt.Sprintf("... [truncated: %d bytes total]", len(s))
	}
	return s
}

// RedactToken replaces raw and URL-escaped occurrences of token in s with "[REDACTED]".
func RedactToken(s, token string) string {
	if token == "" || s == "" {
		return s
	}
	s = strings.ReplaceAll(s, token, "[REDACTED]")
	if escaped := url.QueryEscape(token); escaped != "" && escaped != token {
		s = strings.ReplaceAll(s, escaped, "[REDACTED]")
	}
	return s
}

// RedactTokens redacts all non-empty tokens from s.
func RedactTokens(s string, tokens ...string) string {
	if s == "" || len(tokens) == 0 {
		return s
	}
	for _, tok := range tokens {
		if tok != "" {
			s = RedactToken(s, tok)
		}
	}
	return s
}

// RedactError returns err unchanged if nil or if none of tokens appear in err.Error(),
// otherwise returns a new error with all token occurrences replaced by "[REDACTED]".
func RedactError(err error, tokens ...string) error {
	if err == nil || len(tokens) == 0 {
		return err
	}
	orig := err.Error()
	redacted := RedactTokens(orig, tokens...)
	if redacted == orig {
		return err
	}
	return errors.New(redacted)
}

func looksLikeBase64(s string) bool {
	if len(s) <= MaxBase64Bytes {
		return false
	}
	// Sample prefix and middle slices to classify large blobs in O(1) time.
	sample := func(chunk string) bool {
		if len(chunk) == 0 {
			return false
		}
		valid := 0
		for i := 0; i < len(chunk); i++ {
			c := chunk[i]
			if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
				c == '+' || c == '/' || c == '=' || c == '-' || c == '_' || c == '\n' || c == '\r' {
				valid++
			}
		}
		return valid*100 >= len(chunk)*98
	}
	n := len(s)
	head := s[:min(4096, n)]
	midStart := n / 2
	mid := s[midStart:min(midStart+4096, n)]
	return sample(head) && sample(mid)
}

func stringField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}
