package sanitize

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestSanitizeString(t *testing.T) {
	t.Run("short string unchanged", func(t *testing.T) {
		in := "hello open litchi"
		if got := SanitizeString(in); got != in {
			t.Fatalf("got %q, want %q", got, in)
		}
	})

	t.Run("inline data image truncated", func(t *testing.T) {
		payload := strings.Repeat("A", MaxBase64Bytes+128)
		in := "prefix data:image/png;base64," + payload
		got := SanitizeString(in)
		if !strings.HasPrefix(got, "prefix data:image/png;base64,[truncated base64 image:") {
			t.Fatalf("unexpected truncated output: %q", got[:min(80, len(got))])
		}
	})

	t.Run("raw base64 blob truncated", func(t *testing.T) {
		in := strings.Repeat("QUJDRA==", (MaxBase64Bytes/8)+16)
		got := SanitizeString(in)
		if !strings.HasPrefix(got, "[truncated base64 data:") {
			t.Fatalf("expected raw base64 truncation, got %q", got[:min(80, len(got))])
		}
	})

	t.Run("oversized plain text truncated", func(t *testing.T) {
		in := strings.Repeat("hello world! ", (MaxTextEventBytes/13)+100)
		got := SanitizeString(in)
		if !strings.Contains(got, "... [truncated:") {
			t.Fatalf("expected text truncation suffix, got len=%d", len(got))
		}
		if len(got) >= len(in) {
			t.Fatalf("expected output shorter than input (%d >= %d)", len(got), len(in))
		}
	})
}

func TestSanitizeValue(t *testing.T) {
	big := strings.Repeat("B", MaxBase64Bytes+32)
	in := map[string]any{
		"type": "base64",
		"data": big,
		"nested": []any{
			"ok",
			map[string]any{"msg": "data:image/jpeg;base64," + big},
		},
		"num": 42,
	}
	got, ok := SanitizeValue(in).(map[string]any)
	if !ok {
		t.Fatalf("expected map[string]any, got %T", got)
	}
	if data, _ := got["data"].(string); !strings.HasPrefix(data, "[truncated base64 image:") {
		t.Fatalf("expected base64 source data truncated, got %q", data)
	}
	nested, _ := got["nested"].([]any)
	if len(nested) != 2 {
		t.Fatalf("expected 2 nested items, got %d", len(nested))
	}
	inner, _ := nested[1].(map[string]any)
	if msg, _ := inner["msg"].(string); !strings.HasPrefix(msg, "data:image/jpeg;base64,[truncated base64 image:") {
		t.Fatalf("expected nested image truncated, got %q", msg)
	}
	if got["num"] != 42 {
		t.Fatalf("expected num preserved, got %v", got["num"])
	}
}

func TestRedactTokenAndError(t *testing.T) {
	tok := "ghp_secret+token/123="
	encoded := url.QueryEscape(tok)
	line := "clone failed for https://x-access-token:" + tok + "@github.com and query=" + encoded
	got := RedactToken(line, tok)
	if strings.Contains(got, tok) || strings.Contains(got, encoded) {
		t.Fatalf("token leaked after RedactToken: %q", got)
	}
	if strings.Count(got, "[REDACTED]") != 2 {
		t.Fatalf("expected 2 redactions, got %q", got)
	}

	multi := RedactTokens("a=tok1 b=tok2", "tok1", "", "tok2")
	if multi != "a=[REDACTED] b=[REDACTED]" {
		t.Fatalf("unexpected RedactTokens output: %q", multi)
	}

	if RedactError(nil, tok) != nil {
		t.Fatal("expected nil error to stay nil")
	}
	origErr := errors.New("plain error")
	if RedactError(origErr, tok) != origErr {
		t.Fatal("expected unmodified error to preserve pointer identity")
	}
	leakyErr := errors.New("auth failed: " + tok)
	redactedErr := RedactError(leakyErr, tok)
	if redactedErr == nil || strings.Contains(redactedErr.Error(), tok) || !strings.Contains(redactedErr.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted error, got %v", redactedErr)
	}
}
