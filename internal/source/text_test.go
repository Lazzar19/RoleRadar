package source

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestStatusErrorReadsRetryAfter(t *testing.T) {
	limited := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Status:     "429 Too Many Requests",
		Header:     http.Header{"Retry-After": []string{"30"}},
	}
	err := statusError("greenhouse: board", limited)
	var rate *RateLimitError
	if !errors.As(err, &rate) || rate.After != 30*time.Second {
		t.Fatalf("error = %v", err)
	}

	other := statusError("greenhouse: board", &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found"})
	if errors.As(other, &rate) || other.Error() != "greenhouse: board returned 404 Not Found" {
		t.Fatalf("error = %v", other)
	}
}
