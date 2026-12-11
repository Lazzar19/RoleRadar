package pipeline

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/match"
	"github.com/Lazzar19/RoleRadar/internal/source"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func TestGreenhouseSnapshotStoresAndCloses(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := domain.CandidateProfile{Name: "candidate-" + domain.NewID(), Version: 1, Active: true}
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	src := domain.JobSource{
		Name:    "greenhouse-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}

	body := board(
		jobJSON("1", "Systems Software Intern", "Build systems. &lt;p&gt;Go and Linux&lt;/p&gt;"),
		jobJSON("2", "Systems Software Intern", "Backend intern. &lt;p&gt;Rust&lt;/p&gt;"),
	)
	status := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.RawQuery, "content=true") {
			t.Errorf("query = %s, want content=true", r.URL.RawQuery)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	boards := source.Greenhouse{BaseURL: server.URL, Client: server.Client()}
	handle := Handler(pool, boards, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, Scoring{Rules: match.DefaultRules()}, "candidate", slog.New(slog.DiscardHandler))
	task := domain.Task{Type: domain.TaskPoll, SourceID: &src.ID}

	if err := handle(ctx, task); err != nil {
		t.Fatalf("first poll error = %v", err)
	}
	first := requireJob(t, ctx, pool, src.ID, "1")
	second := requireJob(t, ctx, pool, src.ID, "2")
	if first.ID == second.ID {
		t.Fatal("two postings with the same title were stored as one job")
	}
	if first.Completeness != domain.CompletenessFull || !strings.Contains(first.Description, "Go and Linux") || strings.Contains(first.Description, "<p>") {
		t.Fatalf("description = %q", first.Description)
	}
	if first.Locations == nil || !first.Locations[0].Remote {
		t.Fatalf("locations = %+v", first.Locations)
	}
	if _, err := pool.FindActiveMatch(ctx, first.ID, first.ContentHash, profile.Version); err != nil {
		t.Fatalf("FindActiveMatch() error = %v", err)
	}

	if err := handle(ctx, task); err != nil {
		t.Fatalf("second poll error = %v", err)
	}
	again := requireJob(t, ctx, pool, src.ID, "1")
	if again.ID != first.ID {
		t.Fatalf("job id = %s, want the original %s", again.ID, first.ID)
	}

	body = board(jobJSON("1", "Systems Software Intern", "Build systems. &lt;p&gt;Go and Linux&lt;/p&gt;"))
	if err := handle(ctx, task); err != nil {
		t.Fatalf("narrow poll error = %v", err)
	}
	closed := requireJob(t, ctx, pool, src.ID, "2")
	if closed.Status != domain.JobClosed {
		t.Fatalf("missing job status = %s, want closed", closed.Status)
	}
	if requireJob(t, ctx, pool, src.ID, "1").Status != domain.JobOpen {
		t.Fatal("the job still on the board was closed")
	}

	status = http.StatusBadGateway
	if err := handle(ctx, task); err == nil {
		t.Fatal("failed poll error = nil")
	}
	if requireJob(t, ctx, pool, src.ID, "1").Status != domain.JobOpen {
		t.Fatal("a failed fetch closed an open job")
	}

	status = http.StatusOK
	body = board(
		jobJSON("3", "Platform Intern", "Kubernetes. &lt;p&gt;Linux&lt;/p&gt;"),
		`{"id":9,"title":"","absolute_url":"https://boards.example/jobs/9","content":"missing title"}`,
	)
	if err := handle(ctx, task); err != nil {
		t.Fatalf("partial poll error = %v", err)
	}
	kept := requireJob(t, ctx, pool, src.ID, "1")
	if kept.Status != domain.JobOpen {
		t.Fatal("a bad posting caused an open job to close")
	}
	added := requireJob(t, ctx, pool, src.ID, "3")
	if added.Completeness != domain.CompletenessFull || !strings.Contains(added.Description, "Linux") {
		t.Fatalf("kept posting = %+v", added)
	}
	if _, err := pool.FindReferenceByExternalID(ctx, src.ID, "9"); err == nil {
		t.Fatal("the empty title was stored")
	}
}

func TestCanonicalURLDedupesWhenExternalIDIsMissing(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	src := domain.JobSource{
		Name:    "url-only-" + domain.NewID(),
		Type:    domain.SourceEmail,
		Enabled: true,
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	posting := source.DiscoveredPosting{
		Title:        "Backend Intern",
		OriginalURL:  "https://boards.example/jobs/abc?utm_source=alert",
		CanonicalURL: "https://boards.example/jobs/abc?utm_source=alert",
		Kind:         domain.KindPost,
		Completeness: domain.CompletenessPreview,
		Description:  "preview text",
	}
	snapshot := source.Snapshot{Postings: []source.DiscoveredPosting{posting}}
	if _, err := Apply(ctx, pool, src, snapshot, time.Now().UTC()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	posting.Description = "updated preview"
	snapshot.Postings[0] = posting
	if _, err := Apply(ctx, pool, src, snapshot, time.Now().UTC()); err != nil {
		t.Fatalf("second Apply() error = %v", err)
	}
	ref, err := pool.FindReferenceByCanonicalURL(ctx, src.ID, "https://boards.example/jobs/abc")
	if err != nil {
		t.Fatalf("FindReferenceByCanonicalURL() error = %v", err)
	}
	job, err := pool.GetJob(ctx, ref.JobID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	if job.URL != "https://boards.example/jobs/abc" || job.Description != "updated preview" {
		t.Fatalf("job = %s %q", job.URL, job.Description)
	}
}

func TestPreviewDoesNotErasePastedText(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	src := domain.JobSource{
		Name:    "mail-" + domain.NewID(),
		Type:    domain.SourceEmail,
		Enabled: true,
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	externalID := "3988776655"
	company := "Example"
	posting := source.DiscoveredPosting{
		ExternalID:   &externalID,
		Title:        "Backend Intern",
		Company:      &company,
		OriginalURL:  "https://www.linkedin.com/jobs/view/3988776655",
		CanonicalURL: "https://www.linkedin.com/jobs/view/3988776655",
		Completeness: domain.CompletenessPreview,
		Locations:    []domain.Location{{Raw: "Belgrade"}},
	}
	if _, err := Apply(ctx, pool, src, source.Snapshot{Postings: []source.DiscoveredPosting{posting}}, time.Now().UTC()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	stored := requireJob(t, ctx, pool, src.ID, externalID)
	pasted := "The team builds services in Go."
	full := stored
	full.Description = pasted
	full.Completeness = domain.CompletenessFull
	hash, err := ContentHash(full)
	if err != nil {
		t.Fatalf("ContentHash() error = %v", err)
	}
	if err := pool.UpgradeJobText(ctx, stored.ID, pasted, hash); err != nil {
		t.Fatalf("UpgradeJobText() error = %v", err)
	}
	posting.Title = "Backend Intern, Platform"
	if _, err := Apply(ctx, pool, src, source.Snapshot{Postings: []source.DiscoveredPosting{posting}}, time.Now().UTC()); err != nil {
		t.Fatalf("second Apply() error = %v", err)
	}
	kept := requireJob(t, ctx, pool, src.ID, externalID)
	if kept.Title != "Backend Intern, Platform" || kept.Description != pasted || kept.Completeness != domain.CompletenessFull {
		t.Fatalf("job = %+v", kept)
	}
	want, err := ContentHash(kept)
	if err != nil {
		t.Fatalf("ContentHash() error = %v", err)
	}
	if kept.ContentHash != want {
		t.Fatalf("content hash = %s, want %s", kept.ContentHash, want)
	}
}

func TestEmptyCompleteSnapshotLeavesJobsOpen(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	src := domain.JobSource{
		Name:    "empty-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	externalID := "1"
	if _, err := Apply(ctx, pool, src, source.Snapshot{
		Complete: true,
		Postings: []source.DiscoveredPosting{{
			ExternalID:   &externalID,
			Title:        "Backend Intern",
			OriginalURL:  "https://boards.example/jobs/1",
			CanonicalURL: "https://boards.example/jobs/1",
			Completeness: domain.CompletenessFull,
			Description:  "Build services in Go.",
		}},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	result, err := Apply(ctx, pool, src, source.Snapshot{Complete: true}, time.Now().UTC())
	if err != nil {
		t.Fatalf("empty Apply() error = %v", err)
	}
	if result.Closed != 0 {
		t.Fatalf("closed = %d", result.Closed)
	}
	if got := requireJob(t, ctx, pool, src.ID, externalID); got.Status != domain.JobOpen {
		t.Fatalf("status = %s", got.Status)
	}
}

func TestRepeatSnapshotEnqueuesOneMatch(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := domain.CandidateProfile{Name: "candidate-" + domain.NewID(), Version: 3, Active: true}
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	src := domain.JobSource{
		Name:    "repeat-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	snapshot := source.Snapshot{
		Complete: true,
		Postings: []source.DiscoveredPosting{
			repeatPosting("1", "Backend Intern"),
			repeatPosting("2", "Platform Engineering Intern"),
		},
	}
	if _, err := Apply(ctx, pool, src, snapshot, time.Now().UTC()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	handle := matchHandler(pool, match.DefaultRules())
	for _, id := range []string{"1", "2"} {
		job := requireJob(t, ctx, pool, src.ID, id)
		task, err := pool.FindActiveMatch(ctx, job.ID, job.ContentHash, profile.Version)
		if err != nil {
			t.Fatalf("FindActiveMatch(%s) error = %v", id, err)
		}
		if err := handle(ctx, task); err != nil {
			t.Fatalf("match %s error = %v", id, err)
		}
		finishMatchTask(t, task.ID)
	}
	if _, err := Apply(ctx, pool, src, snapshot, time.Now().UTC()); err != nil {
		t.Fatalf("second Apply() error = %v", err)
	}
	for _, id := range []string{"1", "2"} {
		job := requireJob(t, ctx, pool, src.ID, id)
		_, err := pool.FindActiveMatch(ctx, job.ID, job.ContentHash, profile.Version)
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("job %s was enqueued again: %v", id, err)
		}
	}
}

func repeatPosting(id, title string) source.DiscoveredPosting {
	return source.DiscoveredPosting{
		ExternalID:   &id,
		Title:        title,
		OriginalURL:  "https://boards.example/jobs/" + id,
		CanonicalURL: "https://boards.example/jobs/" + id,
		Completeness: domain.CompletenessFull,
		Description:  "Build services in Go.",
	}
}

func finishMatchTask(t *testing.T, taskID string) {
	t.Helper()
	db, err := sql.Open("pgx", os.Getenv("DATABASE_URL"))
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()
	result, err := db.Exec(`UPDATE processing_jobs SET status = 'completed' WHERE id = $1::uuid AND status = 'pending'`, taskID)
	if err != nil {
		t.Fatalf("finish task: %v", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		t.Fatalf("finish task rows: %v", err)
	}
	if rows != 1 {
		t.Fatalf("finished %d tasks", rows)
	}
}

func board(jobs ...string) string {
	return `{"jobs":[` + strings.Join(jobs, ",") + `]}`
}

func jobJSON(id, title, content string) string {
	return fmt.Sprintf(
		`{"id":%s,"title":%q,"absolute_url":"https://boards.example/jobs/%s?utm_source=alert","language":"en","content":%q,"location":{"name":"Remote, Europe"}}`,
		id, title, id, content,
	)
}

func requireJob(t *testing.T, ctx context.Context, pool *store.Pool, sourceID, externalID string) domain.Job {
	t.Helper()
	ref, err := pool.FindReferenceByExternalID(ctx, sourceID, externalID)
	if err != nil {
		t.Fatalf("FindReferenceByExternalID(%s) error = %v", externalID, err)
	}
	job, err := pool.GetJob(ctx, ref.JobID)
	if err != nil {
		t.Fatalf("GetJob() error = %v", err)
	}
	return job
}

func openPool(t *testing.T) *store.Pool {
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
