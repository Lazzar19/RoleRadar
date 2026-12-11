package notify

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/Lazzar19/RoleRadar/internal/domain"
)

func TestFailedUpdateDoesNotBlockTheNext(t *testing.T) {
	store := &flakySources{}
	client := &scriptUpdates{updates: []Update{
		{UpdateID: 7, Message: &Incoming{MessageID: 1, UserID: 42, ChatID: 42, Text: "/sources"}},
		{UpdateID: 8, Message: &Incoming{MessageID: 2, UserID: 42, ChatID: 42, Text: "/sources"}},
	}}
	bot := &Bot{
		Token:  "token",
		UserID: "42",
		Client: client,
		Store:  store,
		Logger: slog.New(slog.DiscardHandler),
	}
	next, err := bot.pollOnce(context.Background())
	if err != nil {
		t.Fatalf("pollOnce() error = %v", err)
	}
	if next != 9 {
		t.Fatalf("offset = %d, want 9", next)
	}
	if store.calls != 2 || client.sent != 1 {
		t.Fatalf("sources calls = %d sends = %d", store.calls, client.sent)
	}
}

type flakySources struct {
	Store
	calls int
}

func (s *flakySources) ListSources(context.Context) ([]domain.JobSource, error) {
	s.calls++
	if s.calls == 1 {
		return nil, errors.New("database is down")
	}
	return []domain.JobSource{{Name: "boards", Type: domain.SourceGreenhouse, Enabled: true}}, nil
}

type scriptUpdates struct {
	updates []Update
	sent    int
}

func (s *scriptUpdates) Updates(context.Context, int64) ([]Update, error) {
	return s.updates, nil
}

func (s *scriptUpdates) Send(context.Context, string, string, [][]Button, bool) (string, error) {
	s.sent++
	return "1", nil
}

func (s *scriptUpdates) Answer(context.Context, string, string) error { return nil }
