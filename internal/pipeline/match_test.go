package pipeline

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/extract"
	"github.com/Lazzar19/RoleRadar/internal/match"
	"github.com/Lazzar19/RoleRadar/internal/source"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func TestMatchTaskStoresAPreviewWithoutAScore(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Systems Software Intern",
		Status:       domain.JobOpen,
	})
	handle := matchHandler(pool, match.DefaultRules())
	task := matchTask(job, profile.Version)

	if err := handle(ctx, task); err != nil {
		t.Fatalf("match error = %v", err)
	}
	if err := handle(ctx, task); err != nil {
		t.Fatalf("second match error = %v", err)
	}
	stored := requireEvaluation(t, ctx, pool, job, profile.Version)
	if stored.Kind != domain.DecisionPreview || stored.OverallScore != nil || stored.RoleScore != nil || stored.Model != match.RulesModel {
		t.Fatalf("evaluation = %+v", stored)
	}
	note, err := pool.FindNotification(ctx, job.ID, "candidate", domain.DecisionPreview)
	if err != nil {
		t.Fatalf("FindNotification() error = %v", err)
	}
	if note.Status != domain.DeliveryPending || note.EvaluationID == nil || *note.EvaluationID != stored.ID {
		t.Fatalf("notification = %+v", note)
	}
}

func TestMatchTaskStoresTheScoreAndSkipsWeakOrClosedJobs(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	strong := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
		Description:  "Build services in Go.",
		Status:       domain.JobOpen,
	})
	weak := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Engineer",
		Description:  "Students will not be considered.",
		Status:       domain.JobOpen,
	})
	closedCompany := "Example"
	closed := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &closedCompany,
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
		Description:  "Build services in Go.",
		Status:       domain.JobClosed,
	})
	handle := matchHandler(pool, match.DefaultRules())

	if err := handle(ctx, matchTask(strong, profile.Version)); err != nil {
		t.Fatalf("strong match error = %v", err)
	}
	scored := requireEvaluation(t, ctx, pool, strong, profile.Version)
	if scored.Kind != domain.DecisionEvaluated || scored.OverallScore == nil || *scored.OverallScore != 80 {
		t.Fatalf("evaluation = %+v", scored)
	}
	if _, err := pool.FindNotification(ctx, strong.ID, "candidate", domain.DecisionEvaluated); err != nil {
		t.Fatalf("FindNotification() error = %v", err)
	}

	if err := handle(ctx, matchTask(weak, profile.Version)); err != nil {
		t.Fatalf("weak match error = %v", err)
	}
	low := requireEvaluation(t, ctx, pool, weak, profile.Version)
	if low.ExperienceScore == nil || *low.ExperienceScore != 0 || low.OverallScore == nil {
		t.Fatalf("weak evaluation = %+v", low)
	}
	if _, err := pool.FindNotification(ctx, weak.ID, "candidate", domain.DecisionEvaluated); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("weak notification error = %v, want not found", err)
	}

	if err := handle(ctx, matchTask(closed, profile.Version)); err != nil {
		t.Fatalf("closed match error = %v", err)
	}
	if _, err := pool.FindEvaluationByKey(ctx, closed.ID, profile.Version, closed.ContentHash, match.RulesPrompt, match.RulesModel); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closed evaluation error = %v, want not found", err)
	}
	if _, err := pool.FindNotification(ctx, closed.ID, "candidate", domain.DecisionEvaluated); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closed notification error = %v, want not found", err)
	}
}

func TestClosedJobIsScoredAfterItReopens(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	src := domain.JobSource{
		Name:    "reopen-" + domain.NewID(),
		Type:    domain.SourceGreenhouse,
		Enabled: true,
		Config:  domain.SourceConfig{BoardToken: "example"},
	}
	if err := pool.UpsertSource(ctx, &src); err != nil {
		t.Fatalf("UpsertSource() error = %v", err)
	}
	company := "Example"
	id := "a1"
	other := "b2"
	posting := source.DiscoveredPosting{
		ExternalID:   &id,
		Title:        "Backend Intern " + domain.NewID(),
		Company:      &company,
		OriginalURL:  "https://boards.example/jobs/a1",
		CanonicalURL: "https://boards.example/jobs/a1",
		Completeness: domain.CompletenessFull,
		Description:  "Build services in Go.",
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
	}
	now := time.Now().UTC()
	if _, err := Apply(ctx, pool, src, source.Snapshot{Complete: true, Postings: []source.DiscoveredPosting{posting}}, now); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
	if _, err := Apply(ctx, pool, src, source.Snapshot{Complete: true, Postings: []source.DiscoveredPosting{{
		ExternalID:   &other,
		Title:        "Platform Intern",
		OriginalURL:  "https://boards.example/jobs/b2",
		CanonicalURL: "https://boards.example/jobs/b2",
		Completeness: domain.CompletenessFull,
		Description:  "A different posting.",
	}}}, now); err != nil {
		t.Fatalf("close Apply() error = %v", err)
	}
	closed := requireJob(t, ctx, pool, src.ID, id)
	if closed.Status != domain.JobClosed {
		t.Fatalf("status = %s", closed.Status)
	}
	handle := matchHandler(pool, match.DefaultRules())
	if err := handle(ctx, matchTask(closed, profile.Version)); err != nil {
		t.Fatalf("closed match error = %v", err)
	}
	if _, err := pool.FindEvaluationByKey(ctx, closed.ID, profile.Version, closed.ContentHash, match.RulesPrompt, match.RulesModel); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("closed evaluation error = %v, want not found", err)
	}
	if _, err := Apply(ctx, pool, src, source.Snapshot{Complete: true, Postings: []source.DiscoveredPosting{posting}}, now); err != nil {
		t.Fatalf("reopen Apply() error = %v", err)
	}
	opened := requireJob(t, ctx, pool, src.ID, id)
	if opened.Status != domain.JobOpen {
		t.Fatalf("reopened status = %s", opened.Status)
	}
	if err := handle(ctx, matchTask(opened, profile.Version)); err != nil {
		t.Fatalf("reopened match error = %v", err)
	}
	if _, err := pool.FindEvaluationByKey(ctx, opened.ID, profile.Version, opened.ContentHash, match.RulesPrompt, match.RulesModel); err != nil {
		t.Fatalf("reopened evaluation error = %v", err)
	}
	if _, err := pool.FindNotification(ctx, opened.ID, "candidate", domain.DecisionEvaluated); err != nil {
		t.Fatalf("reopened notification error = %v", err)
	}
}

func TestMatchThresholdComesFromRules(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
		Description:  "Build services in Go.",
		Status:       domain.JobOpen,
	})
	rules := match.DefaultRules()
	rules.Threshold = 101
	if err := matchHandler(pool, rules)(ctx, matchTask(job, profile.Version)); err != nil {
		t.Fatalf("match error = %v", err)
	}
	stored, err := pool.FindEvaluationByKey(ctx, job.ID, profile.Version, job.ContentHash, rules.Version(), match.RulesModel)
	if err != nil {
		t.Fatalf("FindEvaluationByKey() error = %v", err)
	}
	if stored.OverallScore == nil || *stored.OverallScore != 80 {
		t.Fatalf("evaluation = %+v", stored)
	}
	if _, err := pool.FindNotification(ctx, job.ID, "candidate", domain.DecisionEvaluated); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("notification error = %v, want not found", err)
	}
}

func TestPreviousRulesVersionDoesNotBlock(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Infrastructure Engineering Intern",
		Status:       domain.JobOpen,
	})
	previous := domain.JobEvaluation{
		JobID:          job.ID,
		ProfileID:      profile.ID,
		ProfileVersion: profile.Version,
		ContentHash:    job.ContentHash,
		PromptVersion:  "rules-v1",
		Model:          match.RulesModel,
		Kind:           domain.DecisionPreview,
		EvaluatedAt:    time.Now().UTC(),
	}
	if err := pool.SaveDecision(ctx, &previous, nil); err != nil {
		t.Fatalf("SaveDecision() error = %v", err)
	}
	if err := matchHandler(pool, match.DefaultRules())(ctx, matchTask(job, profile.Version)); err != nil {
		t.Fatalf("match error = %v", err)
	}
	fresh := requireEvaluation(t, ctx, pool, job, profile.Version)
	if fresh.ID == previous.ID || fresh.PromptVersion != match.RulesPrompt {
		t.Fatalf("evaluation = %+v, previous %s", fresh, previous.ID)
	}
	kept, err := pool.FindEvaluationByKey(ctx, job.ID, profile.Version, job.ContentHash, "rules-v1", match.RulesModel)
	if err != nil || kept.ID != previous.ID {
		t.Fatalf("previous evaluation = %+v error = %v", kept, err)
	}
}

func matchHandler(pool *store.Pool, rules match.Rules) func(context.Context, domain.Task) error {
	return Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, Scoring{Rules: rules}, "candidate", slog.New(slog.DiscardHandler))
}

type scriptedExtractor struct {
	calls int
	facts domain.Extraction
	err   error
}

func (s *scriptedExtractor) Extract(context.Context, domain.Job) (domain.Extraction, error) {
	s.calls++
	if s.err != nil {
		return domain.Extraction{}, s.err
	}
	return s.facts, nil
}

func studentProfile() domain.CandidateProfile {
	return domain.CandidateProfile{
		Name:               "candidate-" + domain.NewID(),
		Version:            testVersion(),
		Active:             true,
		RoleSynonyms:       []string{"intern", "internship", "praksa", "staž"},
		PreferredRoles:     []string{"backend engineer"},
		PreferredSkills:    []string{"Go", "Linux"},
		PreferredLocations: []domain.Location{{Raw: "Serbia"}, {Raw: "Remote", Remote: true}},
		PreferredCompanies: []string{"Example"},
		ExcludedCompanies:  []string{"Excluded Co"},
		ExperienceLevel:    "student",
	}
}

func testVersion() int {
	version := int(time.Now().UnixNano() % 1_000_000_000)
	if version < 2 {
		return 2
	}
	return version
}

func insertMatchJob(t *testing.T, ctx context.Context, pool *store.Pool, job domain.Job) domain.Job {
	t.Helper()
	src := domain.JobSource{
		Name:    "match-" + domain.NewID(),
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
		job.URL = "https://boards.example/jobs/" + domain.NewID()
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
		OriginalURL:  job.URL,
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
	return domain.Task{
		Type:           domain.TaskMatch,
		JobID:          &job.ID,
		ContentHash:    &hash,
		ProfileVersion: &version,
	}
}

func requireEvaluation(t *testing.T, ctx context.Context, pool *store.Pool, job domain.Job, version int) domain.JobEvaluation {
	t.Helper()
	stored, err := pool.FindEvaluationByKey(ctx, job.ID, version, job.ContentHash, match.RulesPrompt, match.RulesModel)
	if err != nil {
		t.Fatalf("FindEvaluationByKey() error = %v", err)
	}
	return stored
}

func strPtr(value string) *string {
	return &value
}

func TestExtractorScoresAFullPostingOnce(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	description := "Backend intern opening. Students are welcome to apply for this internship. The team wants strong Go skills and Linux experience. Networking is a plus. Work is remote in Europe. Some experience is helpful."
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Description:  description,
		Status:       domain.JobOpen,
	})
	facts := quotedFacts()
	extractor := &scriptedExtractor{facts: facts}
	handle := Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, Scoring{
		Rules:     match.DefaultRules(),
		Extractor: extractor,
		Model:     "fixture-model",
		MinChars:  80,
	}, "candidate", slog.New(slog.DiscardHandler))
	task := matchTask(job, profile.Version)

	if err := handle(ctx, task); err != nil {
		t.Fatalf("match error = %v", err)
	}
	if err := handle(ctx, task); err != nil {
		t.Fatalf("second match error = %v", err)
	}
	if extractor.calls != 1 {
		t.Fatalf("extractor calls = %d, want 1", extractor.calls)
	}
	stored, err := pool.FindEvaluationByKey(ctx, job.ID, profile.Version, job.ContentHash, extract.PromptVersion, "fixture-model")
	if err != nil {
		t.Fatalf("FindEvaluationByKey() error = %v", err)
	}
	want := match.DecideFacts(job, profile, match.DefaultRules(), facts)
	if stored.OverallScore == nil || want.Overall == nil || *stored.OverallScore != *want.Overall || stored.Model != "fixture-model" {
		t.Fatalf("evaluation = %+v, want overall %v", stored, want.Overall)
	}
	if !strings.Contains(string(stored.EvaluationData), `"role_category"`) {
		t.Fatalf("evaluation data = %s", stored.EvaluationData)
	}
	note, err := pool.FindNotification(ctx, job.ID, "candidate", domain.DecisionEvaluated)
	if err != nil {
		t.Fatalf("FindNotification() error = %v", err)
	}
	if note.Status != domain.DeliveryPending {
		t.Fatalf("notification = %+v", note)
	}
}

func TestExtractorSkipsPreviewsAndShortPostings(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	extractor := &scriptedExtractor{}
	handle := Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, Scoring{
		Rules:     match.DefaultRules(),
		Extractor: extractor,
		Model:     "fixture-model",
		MinChars:  80,
	}, "candidate", slog.New(slog.DiscardHandler))

	preview := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessPreview,
		Title:        "Systems Software Intern",
		Status:       domain.JobOpen,
	})
	if err := handle(ctx, matchTask(preview, profile.Version)); err != nil {
		t.Fatalf("preview match error = %v", err)
	}
	company := "Example"
	short := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
		Description:  "Build services in Go.",
		Status:       domain.JobOpen,
	})
	if err := handle(ctx, matchTask(short, profile.Version)); err != nil {
		t.Fatalf("short match error = %v", err)
	}
	if extractor.calls != 0 {
		t.Fatalf("extractor calls = %d, want 0", extractor.calls)
	}
	if stored := requireEvaluation(t, ctx, pool, short, profile.Version); stored.Model != match.RulesModel {
		t.Fatalf("model = %s", stored.Model)
	}
}

func TestRejectedExtractionDoesNotNotify(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Description:  "Backend intern opening. Students are welcome to apply for this internship and the description is long enough to call the model.",
		Status:       domain.JobOpen,
	})
	extractor := &scriptedExtractor{facts: domain.Extraction{
		RoleCategory: "backend",
		Evidence:     []domain.Evidence{{Claim: "role_category", Quote: "not-in-the-posting"}},
	}}
	handle := Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, Scoring{
		Rules:     match.DefaultRules(),
		Extractor: extractor,
		Model:     "fixture-model",
		MinChars:  80,
	}, "candidate", slog.New(slog.DiscardHandler))

	if err := handle(ctx, matchTask(job, profile.Version)); err == nil {
		t.Fatal("match error = nil, want a rejected extraction")
	}
	if extractor.calls != 1 {
		t.Fatalf("extractor calls = %d", extractor.calls)
	}
	for _, kind := range []domain.DecisionKind{domain.DecisionPreview, domain.DecisionEvaluated} {
		_, err := pool.FindNotification(ctx, job.ID, "candidate", kind)
		if !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("notification %s error = %v", kind, err)
		}
	}
}

func TestBudgetSpentScoresTheDescriptionWithRules(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
		Description:  "Backend Intern. Students are welcome to apply for this internship. Build services in Go and Linux. The team is remote and this description is long enough for the model.",
		Status:       domain.JobOpen,
	})
	extractor := &scriptedExtractor{err: extract.ErrBudget}
	handle := Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, Scoring{
		Rules:     match.DefaultRules(),
		Extractor: extractor,
		Model:     "fixture-model",
		MinChars:  80,
	}, "candidate", slog.New(slog.DiscardHandler))
	if err := handle(ctx, matchTask(job, profile.Version)); err != nil {
		t.Fatalf("match error = %v", err)
	}
	stored := requireEvaluation(t, ctx, pool, job, profile.Version)
	if stored.Model != match.RulesModel || stored.OverallScore == nil {
		t.Fatalf("evaluation = %+v", stored)
	}
}

func quotedFacts() domain.Extraction {
	return domain.Extraction{
		RoleCategory:     "backend",
		InternshipShaped: true,
		Seniority:        "intern",
		RequiredSkills:   []string{"Go", "Linux"},
		PreferredSkills:  []string{"Networking"},
		Locations:        []string{"Remote", "Europe"},
		Language:         "en",
		Concerns:         []string{"Some experience is helpful"},
		Evidence: []domain.Evidence{
			{Claim: "role_category", Quote: "Backend intern"},
			{Claim: "internship_shaped", Quote: "Students are welcome"},
			{Claim: "seniority", Quote: "internship"},
			{Claim: "required_skills:Go", Quote: "strong Go skills"},
			{Claim: "required_skills:Linux", Quote: "Linux experience"},
			{Claim: "preferred_skills:Networking", Quote: "Networking"},
			{Claim: "locations:Remote", Quote: "remote"},
			{Claim: "locations:Europe", Quote: "Europe"},
			{Claim: "concerns:Some experience is helpful", Quote: "Some experience is helpful"},
		},
	}
}

func TestWeightChangeKeepsTheOldEvaluationAndReusesFacts(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	job := insertMatchJob(t, ctx, pool, domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        "Backend Intern",
		Company:      &company,
		Description:  "Backend intern opening. Students are welcome to apply for this internship. The team wants strong Go skills and Linux experience. Networking is a plus. Work is remote in Europe. Some experience is helpful.",
		Status:       domain.JobOpen,
	})
	extractor := &scriptedExtractor{facts: quotedFacts()}
	first := Scoring{Rules: match.DefaultRules(), Extractor: extractor, Model: "fixture-model", MinChars: 80}
	if err := Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, first, "candidate", slog.New(slog.DiscardHandler))(ctx, matchTask(job, profile.Version)); err != nil {
		t.Fatalf("first match error = %v", err)
	}
	changed := match.DefaultRules()
	changed.Threshold = 101
	second := Scoring{Rules: changed, Extractor: extractor, Model: "fixture-model", MinChars: 80}
	if err := Handler(pool, source.Greenhouse{}, source.Lever{}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, nil, second, "candidate", slog.New(slog.DiscardHandler))(ctx, matchTask(job, profile.Version)); err != nil {
		t.Fatalf("second match error = %v", err)
	}
	if extractor.calls != 1 {
		t.Fatalf("extractor calls = %d, want 1", extractor.calls)
	}
	if _, err := pool.FindEvaluationByKey(ctx, job.ID, profile.Version, job.ContentHash, extract.PromptVersion, "fixture-model"); err != nil {
		t.Fatalf("old evaluation error = %v", err)
	}
	stored, err := pool.FindEvaluationByKey(ctx, job.ID, profile.Version, job.ContentHash, extract.PromptVersion+"+30.30.20.10.10.t101", "fixture-model")
	if err != nil {
		t.Fatalf("new evaluation error = %v", err)
	}
	if stored.OverallScore == nil || stored.PromptVersion == extract.PromptVersion {
		t.Fatalf("new evaluation = %+v", stored)
	}
}
