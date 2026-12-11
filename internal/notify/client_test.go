package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSendUsesPlainTextAndButtons(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/sendMessage") {
			t.Errorf("path = %s", r.URL.Path)
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Errorf("body error = %v", err)
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77}}`))
	}))
	defer server.Close()

	id, err := (Client{Token: "test-token", BaseURL: server.URL, HTTP: server.Client()}).Send(
		context.Background(),
		"42",
		"Go_Intern *_*[v1]*",
		FeedbackButtons("note-1"),
		false,
	)
	if err != nil {
		t.Fatalf("Send() error = %v", err)
	}
	if id != "77" {
		t.Fatalf("message id = %s", id)
	}
	if _, ok := got["parse_mode"]; ok {
		t.Fatalf("parse_mode was set: %+v", got["parse_mode"])
	}
	if got["text"] != "Go_Intern *_*[v1]*" || got["chat_id"] != "42" {
		t.Fatalf("payload = %+v", got)
	}
	markup, _ := got["reply_markup"].(map[string]any)
	keyboard, _ := markup["inline_keyboard"].([]any)
	if len(keyboard) != 2 {
		t.Fatalf("keyboard = %+v", markup)
	}

	_, err = (Client{Token: "test-token", BaseURL: server.URL, HTTP: server.Client()}).Send(
		context.Background(),
		"42",
		`<a href="https://boards.example/jobs/1">Open posting</a>`,
		nil,
		true,
	)
	if err != nil {
		t.Fatalf("Send() html error = %v", err)
	}
	if got["parse_mode"] != "HTML" || got["disable_web_page_preview"] != true {
		t.Fatalf("html payload = %+v", got)
	}
}

func TestCallReadsRetryAfter(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":2}}`))
	}))
	defer server.Close()

	_, err := (Client{Token: "test-token", BaseURL: server.URL, HTTP: server.Client()}).Send(
		context.Background(),
		"42",
		"hello",
		nil,
		false,
	)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("Send() error = %v", err)
	}
	if !apiErr.Temporary || apiErr.RetryAfter != 2*time.Second {
		t.Fatalf("api error = %+v", apiErr)
	}
}
