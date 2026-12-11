package source

import (
	"fmt"
	"html"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// htmlText turns a Greenhouse description into plain text.
// The list endpoint encodes tags as entities, so the text is unescaped before the tags are removed.
func htmlText(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	decoded := html.UnescapeString(raw)
	var b strings.Builder
	inTag := false
	for _, r := range decoded {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			if inTag {
				inTag = false
				b.WriteByte(' ')
			}
		case !inTag:
			b.WriteRune(r)
		}
	}
	return collapseSpace(html.UnescapeString(b.String()))
}

// RateLimitError is a 429 from a job board. After is how long the worker should wait.
type RateLimitError struct {
	After time.Duration
}

func (e *RateLimitError) Error() string {
	if e == nil {
		return "rate limited"
	}
	return fmt.Sprintf("rate limited, retry after %s", e.After)
}

// statusError maps an HTTP status to a rate-limit delay or a plain error.
// Retry-After is read as a number of seconds and kept between 1s and 15m.
func statusError(prefix string, resp *http.Response) error {
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		after := time.Second
		if seconds, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && seconds > 0 {
			after = time.Duration(seconds) * time.Second
		}
		if after < time.Second {
			after = time.Second
		}
		if after > 15*time.Minute {
			after = 15 * time.Minute
		}
		return &RateLimitError{After: after}
	}
	status := ""
	if resp != nil {
		status = resp.Status
	}
	return fmt.Errorf("%s returned %s", prefix, status)
}

func collapseSpace(value string) string {
	fields := strings.FieldsFunc(value, unicode.IsSpace)
	return strings.Join(fields, " ")
}
