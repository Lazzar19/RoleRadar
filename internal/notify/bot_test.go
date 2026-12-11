package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/match"
	"github.com/Lazzar19/RoleRadar/internal/pipeline"
	"github.com/Lazzar19/RoleRadar/internal/source"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func TestHealthReportsCountsAndSources(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, user := testUser(t)
	src := domain.JobSource{
		Name:    "health-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	waiting := insertNotifyJobOnSource(t, ctx, pool, src.ID, domain.Job{Title: "Backend Intern", Status: domain.JobOpen})
	lost := insertNotifyJobOnSource(t, ctx, pool, src.ID, domain.Job{Title: "Platform Intern", Status: domain.JobOpen})
	later := time.Now().UTC().Add(24 * time.Hour)
	if err := pool.InsertNotification(ctx, &domain.Notification{
		JobID:        waiting.ID,
		Recipient:    userID,
		Type:         domain.DecisionPreview,
		Channel:      domain.ChannelTelegram,
		Status:       domain.DeliveryPending,
		DeliverAfter: &later,
	}); err != nil {
		t.Fatalf("InsertNotification() error = %v", err)
	}
	if err := pool.InsertNotification(ctx, &domain.Notification{
		JobID:     lost.ID,
		Recipient: userID,
		Type:      domain.DecisionPreview,
		Channel:   domain.ChannelTelegram,
		Status:    domain.DeliveryFailed,
	}); err != nil {
		t.Fatalf("InsertNotification() failed error = %v", err)
	}
	sends, server := telegramServer(t, http.StatusOK)
	defer server.Close()
	bot := testBot(pool, userID, server)
	if err := bot.handle(ctx, command(user, "/health")); err != nil {
		t.Fatalf("handle() error = %v", err)
	}
	if len(*sends) != 1 {
		t.Fatalf("sends = %+v", *sends)
	}
	if _, ok := (*sends)[0]["parse_mode"]; ok {
		t.Fatal("parse_mode was set")
	}
	text := sentText(t, (*sends)[0])
	for _, want := range []string{"Pending: 1", "Overdue: 0", "Failed: 1", src.Name + " — greenhouse, enabled"} {
		if !strings.Contains(text, want) {
			t.Fatalf("reply = %q, missing %q", text, want)
		}
	}
	if err := bot.handle(ctx, command(user+1, "/health")); err != nil {
		t.Fatalf("stranger handle() error = %v", err)
	}
	if len(*sends) != 1 {
		t.Fatalf("stranger sends = %+v", *sends)
	}
}

func insertNotifyJobOnSource(t *testing.T, ctx context.Context, pool *store.Pool, sourceID string, job domain.Job) domain.Job {
	t.Helper()
	if job.Kind == "" {
		job.Kind = domain.KindListing
	}
	if job.ApplyMethod == "" {
		job.ApplyMethod = domain.ApplyURL
	}
	if job.URL == "" {
		job.URL = "https://boards.example/jobs/" + domain.NewID()
	}
	if job.DiscoveredAt.IsZero() {
		job.DiscoveredAt = time.Now().UTC()
	}
	if job.ContentHash == "" {
		job.ContentHash = domain.NewID()
	}
	if job.Completeness == "" {
		job.Completeness = domain.CompletenessPreview
	}
	ref := domain.SourceReference{
		SourceID:     sourceID,
		ExternalID:   strPtr(domain.NewID()),
		OriginalURL:  job.URL,
		CanonicalURL: job.URL,
		DiscoveredAt: job.DiscoveredAt,
	}
	if err := pool.InsertJobWithReference(ctx, &job, &ref); err != nil {
		t.Fatalf("InsertJobWithReference() error = %v", err)
	}
	return job
}

func TestRetryRequeuesAFailedPreview(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, user := testUser(t)
	src := domain.JobSource{
		Name:    "retry-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	previewJob := insertNotifyJobOnSource(t, ctx, pool, src.ID, domain.Job{Title: "Backend Intern", Status: domain.JobOpen})
	duplicateJob := insertNotifyJobOnSource(t, ctx, pool, src.ID, domain.Job{Title: "Platform Intern", Status: domain.JobOpen})
	later := time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC)
	preview := &domain.Notification{
		JobID:        previewJob.ID,
		Recipient:    userID,
		Type:         domain.DecisionPreview,
		Channel:      domain.ChannelTelegram,
		Status:       domain.DeliveryFailed,
		DeliverAfter: &later,
		Error:        strPtr("chat not found"),
	}
	if err := pool.InsertNotification(ctx, preview); err != nil {
		t.Fatalf("InsertNotification() error = %v", err)
	}
	duplicate := &domain.Notification{
		JobID:     duplicateJob.ID,
		Recipient: userID,
		Type:      domain.DecisionPreview,
		Channel:   domain.ChannelTelegram,
		Status:    domain.DeliveryFailed,
		Error:     strPtr("duplicate of a Serbia posting"),
	}
	if err := pool.InsertNotification(ctx, duplicate); err != nil {
		t.Fatalf("InsertNotification() duplicate error = %v", err)
	}
	sends, server := telegramServer(t, http.StatusOK)
	defer server.Close()
	bot := testBot(pool, userID, server)
	if err := bot.handle(ctx, command(user, "/retry")); err != nil {
		t.Fatalf("handle() error = %v", err)
	}
	if len(*sends) != 1 || !strings.Contains(sentText(t, (*sends)[0]), "Requeued 1.") {
		t.Fatalf("sends = %+v", *sends)
	}
	got, err := pool.GetNotification(ctx, preview.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if got.Status != domain.DeliveryPending || got.Error != nil || got.DeliverAfter == nil || !got.DeliverAfter.Equal(later) {
		t.Fatalf("requeued = %+v", got)
	}
	kept, err := pool.GetNotification(ctx, duplicate.ID)
	if err != nil {
		t.Fatalf("GetNotification() duplicate error = %v", err)
	}
	if kept.Status != domain.DeliveryFailed || kept.Error == nil || *kept.Error != "duplicate of a Serbia posting" {
		t.Fatalf("duplicate = %+v", kept)
	}
}

func TestAddStoresAPreviewAndScoresTheReply(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, user := testUser(t)
	profile := notifyProfile(userID)
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	transport := &rejectTransport{}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = previous })

	sends, server := telegramServer(t, http.StatusOK)
	defer server.Close()
	bot := testBot(pool, userID, server)
	rejected := "https://example.com/jobs/" + domain.NewID()
	if err := bot.handle(ctx, command(user, "/add "+rejected)); err != nil {
		t.Fatalf("rejected add error = %v", err)
	}
	if !hasText(*sends, "That host is not allowed") {
		t.Fatalf("sends = %+v", *sends)
	}

	original := "https://www.linkedin.com/posts/example-" + domain.NewID() + "?utm_source=alert"
	if err := bot.handle(ctx, command(user, "/add "+original)); err != nil {
		t.Fatalf("add error = %v", err)
	}
	if transport.calls != 0 {
		t.Fatalf("add made %d HTTP requests", transport.calls)
	}
	if !hasText(*sends, "PREVIEW — description not in the source") || !hasText(*sends, original) {
		t.Fatalf("sends = %+v", *sends)
	}
	sources, err := pool.ListSources(ctx)
	if err != nil {
		t.Fatalf("ListSources() error = %v", err)
	}
	manual, ok := findSource(sources, source.ManualSourceName)
	if !ok {
		t.Fatal("manual source was not stored")
	}
	canonical, err := pipeline.CanonicalURL(original)
	if err != nil {
		t.Fatalf("CanonicalURL() error = %v", err)
	}
	ref, err := pool.FindReferenceByCanonicalURL(ctx, manual.ID, canonical)
	if err != nil {
		t.Fatalf("FindReferenceByCanonicalURL() error = %v", err)
	}
	if ref.OriginalURL != original {
		t.Fatalf("original url = %s", ref.OriginalURL)
	}
	if _, err := pool.FindReferenceByCanonicalURL(ctx, manual.ID, rejected); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("rejected url was stored: %v", err)
	}
	job, err := pool.GetJob(ctx, ref.JobID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if job.Kind != domain.KindPost || job.Completeness != domain.CompletenessPreview || job.Description != "" {
		t.Fatalf("stored job = %+v", job)
	}
	if job.URL != canonical {
		t.Fatalf("url = %s, want %s", job.URL, canonical)
	}

	preview, err := pool.FindNotification(ctx, job.ID, userID, domain.DecisionPreview)
	if err != nil {
		t.Fatalf("FindNotification() error = %v", err)
	}
	replyID, err := strconv.ParseInt(*preview.ExternalMessageID, 10, 64)
	if err != nil {
		t.Fatalf("message id = %v", preview.ExternalMessageID)
	}
	const pasted = "Backend Intern. Build services in Go and Linux."
	if err := bot.handle(ctx, Update{Message: &Incoming{UserID: user, ChatID: user, Text: pasted, ReplyID: replyID}}); err != nil {
		t.Fatalf("reply error = %v", err)
	}
	upgraded, err := pool.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if upgraded.Completeness != domain.CompletenessFull || upgraded.Description != pasted || upgraded.URL != job.URL {
		t.Fatalf("upgraded job = %+v", upgraded)
	}
	ref, err = pool.FindReferenceByCanonicalURL(ctx, manual.ID, canonical)
	if err != nil {
		t.Fatalf("FindReferenceByCanonicalURL() error = %v", err)
	}
	if ref.OriginalURL != original {
		t.Fatalf("original url after text = %s", ref.OriginalURL)
	}

	handle := pipeline.Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, pipeline.Scoring{Rules: match.DefaultRules()}, userID, slog.New(slog.DiscardHandler))
	if err := handle(ctx, matchTask(upgraded, profile.Version)); err != nil {
		t.Fatalf("match error = %v", err)
	}
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("DeliverOnce() error = %v", err)
	}
	outcome := match.Decide(upgraded, profile, match.DefaultRules())
	if outcome.Overall == nil || !outcome.Notify {
		t.Fatalf("decision = %+v", outcome)
	}
	if !hasText(*sends, "MATCH "+strconv.Itoa(*outcome.Overall)+"/100") || !hasText(*sends, original) {
		t.Fatalf("sends = %+v", *sends)
	}
	if transport.calls != 0 {
		t.Fatalf("scoring made %d HTTP requests", transport.calls)
	}

	if err := bot.handle(ctx, command(user, "/add "+original)); err != nil {
		t.Fatalf("second add error = %v", err)
	}
	again, err := pool.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if again.ID != job.ID || again.Description != pasted || again.URL != job.URL {
		t.Fatalf("second add changed the job: %+v", again)
	}
}

func TestPreviewReplyBecomesAnEvaluatedMessage(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, user := testUser(t)
	profile := notifyProfile(userID)
	profile.PreferredLocations = append(profile.PreferredLocations, domain.Location{Raw: "Serbia"})
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	original := "https://boards.example/jobs/intern?utm_source=alert"
	job := insertNotifyJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Backend Intern",
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Belgrade, Serbia"}},
		Status:       domain.JobOpen,
		URL:          "https://boards.example/jobs/intern",
	}, original)

	sends, server := telegramServer(t, http.StatusOK)
	defer server.Close()
	bot := testBot(pool, userID, server)
	handle := pipeline.Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, pipeline.Scoring{Rules: match.DefaultRules()}, userID, slog.New(slog.DiscardHandler))
	if err := handle(ctx, matchTask(job, profile.Version)); err != nil {
		t.Fatalf("preview match error = %v", err)
	}
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("DeliverOnce() error = %v", err)
	}
	if len(*sends) != 1 || !strings.Contains(sentText(t, (*sends)[0]), "PREVIEW — description not in the source") || !strings.Contains(sentText(t, (*sends)[0]), "utm_source=alert") {
		t.Fatalf("sends = %+v", *sends)
	}
	if _, ok := (*sends)[0]["parse_mode"]; ok {
		t.Fatal("parse_mode was set")
	}
	preview, err := pool.FindNotification(ctx, job.ID, userID, domain.DecisionPreview)
	if err != nil {
		t.Fatalf("FindNotification() error = %v", err)
	}
	if preview.Status != domain.DeliverySent || preview.ExternalMessageID == nil {
		t.Fatalf("preview notification = %+v", preview)
	}
	again := preview
	again.ID = ""
	again.Status = domain.DeliveryPending
	again.ExternalMessageID = nil
	again.SentAt = nil
	if err := pool.InsertNotification(ctx, &again); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("second preview error = %v, want ErrConflict", err)
	}

	replyID, err := strconv.ParseInt(*preview.ExternalMessageID, 10, 64)
	if err != nil {
		t.Fatalf("message id = %s", *preview.ExternalMessageID)
	}
	if err := bot.handle(ctx, Update{Message: &Incoming{UserID: user, ChatID: user, Text: "Build services in Go.", ReplyID: replyID}}); err != nil {
		t.Fatalf("reply error = %v", err)
	}
	upgraded, err := pool.GetJob(ctx, job.ID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if upgraded.Completeness != domain.CompletenessFull || upgraded.Description != "Build services in Go." || upgraded.URL != job.URL {
		t.Fatalf("upgraded job = %+v", upgraded)
	}
	task, err := pool.FindActiveMatch(ctx, upgraded.ID, upgraded.ContentHash, profile.Version)
	if err != nil {
		t.Fatalf("FindActiveMatch() error = %v", err)
	}
	if err := handle(ctx, task); err != nil {
		t.Fatalf("evaluated match error = %v", err)
	}
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("second DeliverOnce() error = %v", err)
	}
	if !hasText(*sends, "MATCH 85/100") {
		t.Fatalf("sends = %+v", *sends)
	}
	evaluated, err := pool.FindNotification(ctx, job.ID, userID, domain.DecisionEvaluated)
	if err != nil {
		t.Fatalf("evaluated notification error = %v", err)
	}
	if evaluated.Status != domain.DeliverySent {
		t.Fatalf("evaluated notification = %+v", evaluated)
	}
	before := len(*sends)
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("third DeliverOnce() error = %v", err)
	}
	if len(*sends) != before {
		t.Fatalf("sent %d extra messages", len(*sends)-before)
	}
}

func TestFeedbackDoesNotChangeTheScore(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, user := testUser(t)
	profile := notifyProfile(userID)
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	job := insertNotifyJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Europe", Remote: true}},
		Description:  "Build services in Go.",
		Status:       domain.JobOpen,
	}, "https://boards.example/jobs/intern")
	before, err := pool.GetProfile(ctx, profile.ID)
	if err != nil {
		t.Fatalf("GetProfile() error = %v", err)
	}
	score := match.Decide(job, before, match.DefaultRules())
	note := domain.Notification{
		JobID:     job.ID,
		Recipient: userID,
		Type:      domain.DecisionEvaluated,
		Channel:   domain.ChannelTelegram,
		Status:    domain.DeliverySent,
	}
	if err := pool.InsertNotification(ctx, &note); err != nil {
		t.Fatalf("InsertNotification() error = %v", err)
	}
	sends, server := telegramServer(t, http.StatusOK)
	defer server.Close()
	bot := testBot(pool, userID, server)
	callback := Callback{ID: "cb-1", UserID: user, ChatID: user, Data: "fb:interesting:" + note.ID}
	if err := bot.handle(ctx, Update{Callback: &callback}); err != nil {
		t.Fatalf("callback error = %v", err)
	}
	if err := bot.handle(ctx, Update{Callback: &callback}); err != nil {
		t.Fatalf("second callback error = %v", err)
	}
	other := callback
	other.Data = "fb:not_relevant:" + note.ID
	if err := bot.handle(ctx, Update{Callback: &other}); err != nil {
		t.Fatalf("other callback error = %v", err)
	}
	choices, err := pool.ListFeedback(ctx, note.ID)
	if err != nil {
		t.Fatalf("ListFeedback() error = %v", err)
	}
	if len(choices) != 2 || choices[0].Type != domain.FeedbackInteresting || choices[1].Type != domain.FeedbackNotRelevant {
		t.Fatalf("feedback = %+v", choices)
	}
	after, err := pool.GetProfile(ctx, profile.ID)
	if err != nil {
		t.Fatalf("GetProfile() error = %v", err)
	}
	if after.Version != before.Version || len(after.PreferredSkills) != len(before.PreferredSkills) {
		t.Fatalf("profile changed from %+v to %+v", before, after)
	}
	again := match.Decide(job, after, match.DefaultRules())
	if again.Overall == nil || score.Overall == nil || *again.Overall != *score.Overall {
		t.Fatalf("score changed from %+v to %+v", score.Overall, again.Overall)
	}
	if len(*sends) != 0 {
		t.Fatalf("feedback sent a chat message: %+v", *sends)
	}

	if err := bot.handle(ctx, Update{Message: &Incoming{UserID: user + 1, ChatID: user + 1, Text: "/help"}}); err != nil {
		t.Fatalf("stranger error = %v", err)
	}
	if len(*sends) != 0 {
		t.Fatal("a stranger was answered")
	}
}

func TestTransientTelegramErrorStaysPending(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, _ := testUser(t)
	job := insertNotifyJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Backend Intern",
		Status:       domain.JobOpen,
	}, "https://boards.example/jobs/retry")
	note := domain.Notification{
		JobID:     job.ID,
		Recipient: userID,
		Type:      domain.DecisionPreview,
		Channel:   domain.ChannelTelegram,
		Status:    domain.DeliveryPending,
	}
	if err := pool.InsertNotification(ctx, &note); err != nil {
		t.Fatalf("InsertNotification() error = %v", err)
	}
	_, server := telegramServer(t, http.StatusBadGateway)
	defer server.Close()
	bot := testBot(pool, userID, server)
	bot.MaxAttempts = 2
	bot.HardLimit = time.Hour
	bot.RetryBase = time.Millisecond
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	now := start
	bot.Now = func() time.Time { return now }
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("first DeliverOnce() error = %v", err)
	}
	now = start.Add(time.Second)
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("second DeliverOnce() error = %v", err)
	}
	pending, err := pool.GetNotification(ctx, note.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if pending.Status != domain.DeliveryPending {
		t.Fatalf("notification = %+v", pending)
	}
	now = start.Add(bot.HardLimit + time.Second)
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("third DeliverOnce() error = %v", err)
	}
	failed, err := pool.GetNotification(ctx, note.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if failed.Status != domain.DeliveryFailed {
		t.Fatalf("notification = %+v", failed)
	}
}

func TestRateLimitPausesThenSends(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, _ := testUser(t)
	note := pendingPreview(t, ctx, pool, userID, "https://boards.example/jobs/rate")
	var sends int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends++
		if sends == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":2}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":81}}`))
	}))
	defer server.Close()
	bot := testBot(pool, userID, server)
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	now := start
	bot.Now = func() time.Time { return now }

	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("first DeliverOnce() error = %v", err)
	}
	if sends != 1 {
		t.Fatalf("sends = %d", sends)
	}
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("paused DeliverOnce() error = %v", err)
	}
	if sends != 1 {
		t.Fatalf("sends during pause = %d", sends)
	}
	held, err := pool.GetNotification(ctx, note.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if held.Status != domain.DeliveryPending {
		t.Fatalf("notification = %+v", held)
	}
	now = start.Add(2 * time.Second)
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("resumed DeliverOnce() error = %v", err)
	}
	if sends != 2 {
		t.Fatalf("sends after pause = %d", sends)
	}
	sent, err := pool.GetNotification(ctx, note.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if sent.Status != domain.DeliverySent {
		t.Fatalf("notification = %+v", sent)
	}
}

func TestBlockedBotPausesEveryPendingRow(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, _ := testUser(t)
	var notes []domain.Notification
	for i := 0; i < 3; i++ {
		notes = append(notes, pendingPreview(t, ctx, pool, userID, "https://boards.example/jobs/blocked-"+strconv.Itoa(i)))
	}
	var sends int
	blocked := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends++
		if blocked {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":403,"description":"Forbidden: bot was blocked by the user"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + strconv.Itoa(90+sends) + `}}`))
	}))
	defer server.Close()
	bot := testBot(pool, userID, server)
	start := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	now := start
	bot.Now = func() time.Time { return now }

	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("blocked DeliverOnce() error = %v", err)
	}
	if sends != 1 {
		t.Fatalf("sends = %d", sends)
	}
	for _, note := range notes {
		row, err := pool.GetNotification(ctx, note.ID)
		if err != nil {
			t.Fatalf("GetNotification() error = %v", err)
		}
		if row.Status != domain.DeliveryPending {
			t.Fatalf("notification = %+v", row)
		}
	}
	blocked = false
	now = start.Add(10 * time.Minute)
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("resumed DeliverOnce() error = %v", err)
	}
	if sends != 4 {
		t.Fatalf("sends after pause = %d", sends)
	}
	for _, note := range notes {
		row, err := pool.GetNotification(ctx, note.ID)
		if err != nil {
			t.Fatalf("GetNotification() error = %v", err)
		}
		if row.Status != domain.DeliverySent {
			t.Fatalf("notification = %+v", row)
		}
	}
}

func TestDeliveryPaceSpacesSends(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, _ := testUser(t)
	pendingPreview(t, ctx, pool, userID, "https://boards.example/jobs/pace-1")
	pendingPreview(t, ctx, pool, userID, "https://boards.example/jobs/pace-2")
	var mu sync.Mutex
	var stamps []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		stamps = append(stamps, time.Now())
		id := len(stamps)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + strconv.Itoa(100+id) + `}}`))
	}))
	defer server.Close()
	bot := testBot(pool, userID, server)
	bot.Pace = 50 * time.Millisecond
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("DeliverOnce() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(stamps) != 2 {
		t.Fatalf("sends = %d", len(stamps))
	}
	if stamps[1].Sub(stamps[0]) < 50*time.Millisecond {
		t.Fatalf("gap = %s", stamps[1].Sub(stamps[0]))
	}
}

func TestClosedJobIsNotDelivered(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, _ := testUser(t)
	job := insertNotifyJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Backend Intern",
		Status:       domain.JobClosed,
	}, "https://boards.example/jobs/closed")
	note := domain.Notification{
		JobID:     job.ID,
		Recipient: userID,
		Type:      domain.DecisionPreview,
		Channel:   domain.ChannelTelegram,
		Status:    domain.DeliveryPending,
	}
	if err := pool.InsertNotification(ctx, &note); err != nil {
		t.Fatalf("InsertNotification() error = %v", err)
	}
	sends, server := telegramServer(t, http.StatusOK)
	defer server.Close()
	bot := testBot(pool, userID, server)
	if err := bot.DeliverOnce(ctx); err != nil {
		t.Fatalf("DeliverOnce() error = %v", err)
	}
	if len(*sends) != 0 {
		t.Fatalf("sends = %+v", *sends)
	}
	row, err := pool.GetNotification(ctx, note.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if row.Status != domain.DeliveryFailed || row.Error == nil || *row.Error != "job closed before delivery" {
		t.Fatalf("notification = %+v", row)
	}
}

func TestDeliverOnceSendsARowOnce(t *testing.T) {
	pool := openNotifyPool(t)
	ctx := context.Background()
	userID, _ := testUser(t)
	note := pendingPreview(t, ctx, pool, userID, "https://boards.example/jobs/once")
	var mu sync.Mutex
	var sends int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		mu.Lock()
		sends++
		id := sends
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + strconv.Itoa(200+id) + `}}`))
	}))
	defer server.Close()
	bot := testBot(pool, userID, server)
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			errCh <- bot.DeliverOnce(ctx)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Fatalf("DeliverOnce() error = %v", err)
		}
	}
	mu.Lock()
	got := sends
	mu.Unlock()
	if got != 1 {
		t.Fatalf("sends = %d", got)
	}
	row, err := pool.GetNotification(ctx, note.ID)
	if err != nil {
		t.Fatalf("GetNotification() error = %v", err)
	}
	if row.Status != domain.DeliverySent {
		t.Fatalf("notification = %+v", row)
	}
}

func pendingPreview(t *testing.T, ctx context.Context, pool *store.Pool, userID, original string) domain.Notification {
	t.Helper()
	job := insertNotifyJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Backend Intern",
		Status:       domain.JobOpen,
	}, original)
	note := domain.Notification{
		JobID:     job.ID,
		Recipient: userID,
		Type:      domain.DecisionPreview,
		Channel:   domain.ChannelTelegram,
		Status:    domain.DeliveryPending,
	}
	if err := pool.InsertNotification(ctx, &note); err != nil {
		t.Fatalf("InsertNotification() error = %v", err)
	}
	return note
}

func telegramServer(t *testing.T, status int) (*[]map[string]any, *httptest.Server) {
	t.Helper()
	sends := &[]map[string]any{}
	nextID := time.Now().UnixNano() % 1_000_000_000_000
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if status != http.StatusOK {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":502,"description":"down"}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/answerCallbackQuery") {
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
			return
		}
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("body error = %v", err)
		}
		*sends = append(*sends, payload)
		nextID++
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":` + strconv.FormatInt(nextID, 10) + `}}`))
	}))
	return sends, server
}

func testBot(pool *store.Pool, userID string, server *httptest.Server) *Bot {
	return &Bot{
		Token:       "test-token",
		UserID:      userID,
		Store:       pool,
		Preview:     true,
		Evaluated:   true,
		RetryBase:   time.Nanosecond,
		MaxAttempts: 5,
		Pace:        -1,
		Logger:      slog.New(slog.DiscardHandler),
		Client:      Client{Token: "test-token", BaseURL: server.URL, HTTP: server.Client()},
	}
}

func testUser(t *testing.T) (string, int64) {
	t.Helper()
	id := time.Now().UnixNano()
	return strconv.FormatInt(id, 10), id
}

func notifyProfile(name string) domain.CandidateProfile {
	version := int(time.Now().UnixNano() % 1_000_000_000)
	if version < 2 {
		version = 2
	}
	return domain.CandidateProfile{
		Name:               "candidate-" + name,
		Version:            version,
		Active:             true,
		RoleSynonyms:       []string{"intern"},
		PreferredRoles:     []string{"backend engineer"},
		PreferredSkills:    []string{"Go", "Linux"},
		PreferredLocations: []domain.Location{{Raw: "Remote", Remote: true}, {Raw: "Europe"}},
		PreferredCompanies: []string{"Example"},
		ExperienceLevel:    "student",
	}
}

func insertNotifyJob(t *testing.T, ctx context.Context, pool *store.Pool, job domain.Job, original string) domain.Job {
	t.Helper()
	src := domain.JobSource{
		Name:    "Greenhouse-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	if job.Kind == "" {
		job.Kind = domain.KindListing
	}
	if job.ApplyMethod == "" {
		job.ApplyMethod = domain.ApplyURL
	}
	if job.URL == "" {
		job.URL = original
	}
	if job.DiscoveredAt.IsZero() {
		job.DiscoveredAt = time.Now().UTC()
	}
	if job.ContentHash == "" {
		job.ContentHash = domain.NewID()
	}
	ref := domain.SourceReference{
		SourceID:     src.ID,
		ExternalID:   strPtr(domain.NewID()),
		OriginalURL:  original,
		CanonicalURL: job.URL,
		DiscoveredAt: job.DiscoveredAt,
	}
	if err := pool.InsertJobWithReference(ctx, &job, &ref); err != nil {
		t.Fatalf("InsertJobWithReference() error = %v", err)
	}
	return job
}

func matchTask(job domain.Job, version int) domain.Task {
	hash := job.ContentHash
	return domain.Task{Type: domain.TaskMatch, JobID: &job.ID, ContentHash: &hash, ProfileVersion: &version}
}

func command(user int64, text string) Update {
	return Update{Message: &Incoming{UserID: user, ChatID: user, Text: text}}
}

func findSource(sources []domain.JobSource, name string) (domain.JobSource, bool) {
	for _, src := range sources {
		if src.Name == name {
			return src, true
		}
	}
	return domain.JobSource{}, false
}

type rejectTransport struct {
	calls int
}

func (t *rejectTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls++
	return nil, http.ErrNotSupported
}

func sentText(t *testing.T, payload map[string]any) string {
	t.Helper()
	text, _ := payload["text"].(string)
	if text == "" {
		t.Fatalf("payload = %+v", payload)
	}
	return text
}

func hasText(sends []map[string]any, want string) bool {
	for _, payload := range sends {
		text, _ := payload["text"].(string)
		if strings.Contains(text, want) {
			return true
		}
	}
	return false
}

func strPtr(value string) *string { return &value }

func openNotifyPool(t *testing.T) *store.Pool {
	t.Helper()
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := store.Migrate(ctx, databaseURL, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	pool, err := store.Open(ctx, databaseURL)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}
