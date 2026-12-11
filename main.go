package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/config"
	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/extract"
	"github.com/Lazzar19/RoleRadar/internal/health"
	"github.com/Lazzar19/RoleRadar/internal/match"
	"github.com/Lazzar19/RoleRadar/internal/notify"
	"github.com/Lazzar19/RoleRadar/internal/pipeline"
	"github.com/Lazzar19/RoleRadar/internal/schedule"
	"github.com/Lazzar19/RoleRadar/internal/source"
	"github.com/Lazzar19/RoleRadar/internal/store"
	"github.com/Lazzar19/RoleRadar/internal/worker"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if len(os.Args) > 1 && os.Args[1] == "compare" {
		if err := compareRules(context.Background()); err != nil {
			logger.Error("compare rules", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "explain" {
		if len(os.Args) != 3 || strings.TrimSpace(os.Args[2]) == "" {
			logger.Error("explain job", "err", errors.New("usage: explain <job-id>"))
			os.Exit(1)
		}
		if err := explainJob(context.Background(), strings.TrimSpace(os.Args[2])); err != nil {
			logger.Error("explain job", "err", err)
			os.Exit(1)
		}
		return
	}
	cfg, err := config.Load()
	if err != nil {
		logger.Error("configuration is invalid", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, logger); err != nil {
		logger.Error("process stopped", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config.Config, logger *slog.Logger) error {
	logger.Info("applying migrations")
	if err := store.Migrate(ctx, cfg.DatabaseURL, logger); err != nil {
		return err
	}

	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := upsertSources(ctx, pool, cfg.Sources); err != nil {
		return err
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancelWorkers()
		wg.Wait()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = schedule.Scheduler{
			Store:           pool,
			Interval:        cfg.GreenhouseInterval,
			Jitter:          cfg.GreenhouseJitter,
			MailboxInterval: cfg.MailboxInterval,
			MailboxJitter:   cfg.MailboxJitter,
			CareerInterval:  cfg.CareerInterval,
			CareerJitter:    cfg.CareerJitter,
			Logger:          logger,
		}.Run(workerCtx)
	}()

	boards := source.Greenhouse{BaseURL: cfg.GreenhouseBaseURL}
	rules := match.Rules{
		Weights: match.Weights{
			Role:       cfg.MatchWeightRole,
			Skills:     cfg.MatchWeightSkills,
			Experience: cfg.MatchWeightExperience,
			Location:   cfg.MatchWeightLocation,
			Company:    cfg.MatchWeightCompany,
		},
		Threshold: cfg.MatchThreshold,
	}
	scoring := pipeline.Scoring{
		Rules:    rules,
		Model:    cfg.LLMModel,
		MinChars: cfg.ExtractMinChars,
		MaxChars: cfg.ExtractMaxChars,
	}
	if cfg.LLMAPIKey != "" {
		scoring.Extractor = extract.Client{
			BaseURL:     cfg.LLMAPIBase,
			APIKey:      cfg.LLMAPIKey,
			Model:       cfg.LLMModel,
			MaxChars:    cfg.ExtractMaxChars,
			DailyTokens: cfg.ExtractDailyTokens,
			Budget:      pool,
			Logger:      logger,
		}
	}
	logger.Info("starting queue workers", "count", cfg.WorkerCount)
	for i := range cfg.WorkerCount {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := worker.ID(i)
			err := worker.Worker{
				Queue:       pool,
				Handler:     pipeline.Handler(pool, boards, source.Lever{BaseURL: cfg.LeverBaseURL}, source.Career{}, source.Ashby{}, source.SmartRecruiters{}, source.EnvMailboxes{BackfillDays: cfg.MailboxBackfillDays}, scoring, cfg.NotifyRecipient, logger),
				ID:          id,
				TaskTimeout: cfg.TaskTimeout,
				MaxAttempts: cfg.TaskMaxAttempts,
				Poll:        cfg.WorkerPoll,
				RetryBase:   cfg.TaskRetryBase,
				Logger:      logger,
			}.Run(workerCtx)
			if err != nil {
				logger.Error("worker stopped", "worker", id, "err", err)
			}
		}(i)
	}

	if cfg.TelegramToken != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := (&notify.Bot{
				Token:     cfg.TelegramToken,
				UserID:    cfg.NotifyRecipient,
				BaseURL:   cfg.TelegramAPIBase,
				Store:     pool,
				Preview:   cfg.NotifyPreview,
				Evaluated: cfg.NotifyEvaluated,
				Logger:    logger,
			}).Run(workerCtx)
			if err != nil && workerCtx.Err() == nil {
				logger.Error("telegram stopped", "err", err)
			}
		}()
	}

	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           health.Handler(pool, logger),
		ReadHeaderTimeout: 5 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", cfg.HTTPAddr)
		errCh <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return nil
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func upsertSources(ctx context.Context, pool *store.Pool, sources []config.ConfiguredSource) error {
	for _, spec := range sources {
		src := domain.JobSource{
			Name:    spec.Name,
			Type:    domain.SourceType(spec.Type),
			Enabled: spec.Enabled,
			Config: domain.SourceConfig{
				BoardToken: spec.BoardToken,
				Site:       spec.Site,
				FeedURL:    spec.FeedURL,
				SecretEnv:  spec.SecretEnv,
			},
		}
		if err := pool.UpsertSource(ctx, &src); err != nil {
			return err
		}
	}
	return nil
}

func compareRules(ctx context.Context) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	current := configuredRules(cfg)
	proposed, ok, err := proposedRules(current)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("set at least one PROPOSED_MATCH_WEIGHT_* value or PROPOSED_MATCH_THRESHOLD")
	}
	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	rows, err := pool.ListLabeled(ctx)
	if err != nil {
		return err
	}
	examples := make([]match.Example, 0, len(rows))
	for _, row := range rows {
		label, ok := relevanceLabel(row.Feedback)
		if !ok {
			continue
		}
		example := match.Example{Job: row.Job, Profile: row.Profile, Label: label}
		if len(row.Facts) > 0 {
			var facts domain.Extraction
			if err := json.Unmarshal(row.Facts, &facts); err == nil {
				example.Facts = &facts
			}
		}
		examples = append(examples, example)
	}
	before := match.Score(examples, current)
	after := match.Score(examples, proposed)
	fmt.Printf("labeled %d\n", before.Examples)
	fmt.Printf("current relevant notified %d/%d\n", before.RelevantNotified, before.Relevant)
	fmt.Printf("current not relevant notified %d/%d\n", before.NotRelevantNotified, before.NotRelevant)
	fmt.Printf("proposed relevant notified %d/%d\n", after.RelevantNotified, after.Relevant)
	fmt.Printf("proposed not relevant notified %d/%d\n", after.NotRelevantNotified, after.NotRelevant)
	fmt.Printf("current version %s\n", current.Version())
	fmt.Printf("proposed version %s\n", proposed.Version())
	return nil
}

func configuredRules(cfg config.Config) match.Rules {
	return match.Rules{
		Weights: match.Weights{
			Role:       cfg.MatchWeightRole,
			Skills:     cfg.MatchWeightSkills,
			Experience: cfg.MatchWeightExperience,
			Location:   cfg.MatchWeightLocation,
			Company:    cfg.MatchWeightCompany,
		},
		Threshold: cfg.MatchThreshold,
	}
}

// explanation is the decision text for one stored job. It has no posting text.
type explanation struct {
	Outcome   match.Outcome
	SendAfter *time.Time
	Keep      bool
	Cancel    []string
	Same      []store.SameRoleNotification
}

func explainJob(ctx context.Context, jobID string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	pool, err := store.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	job, err := pool.GetJob(ctx, jobID)
	if err != nil {
		return err
	}
	profile, err := pool.GetActiveProfile(ctx)
	if err != nil {
		return err
	}
	recipient := strings.TrimSpace(cfg.NotifyRecipient)
	if recipient == "" {
		recipient = "candidate"
	}
	same, err := pool.ListSameRoleNotifications(ctx, job.ID, recipient)
	if err != nil {
		return err
	}
	keep, cancel := pipeline.KeepRoleNotification(job.Locations, same)
	fmt.Print(explainText(explanation{
		Outcome:   match.Decide(job, profile, configuredRules(cfg)),
		SendAfter: pipeline.SendAfter(job.Locations, time.Now()),
		Keep:      keep,
		Cancel:    cancel,
		Same:      same,
	}))
	return nil
}

func explainText(outcome explanation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "kind %s\n", outcome.Outcome.Kind)
	fmt.Fprintf(&b, "notify %t\n", outcome.Outcome.Notify)
	fmt.Fprintf(&b, "overall %s\n", scoreText(outcome.Outcome.Overall))
	fmt.Fprintf(&b, "role %s\n", scoreText(outcome.Outcome.Role))
	fmt.Fprintf(&b, "skills %s\n", scoreText(outcome.Outcome.Skills))
	fmt.Fprintf(&b, "experience %s\n", scoreText(outcome.Outcome.Experience))
	fmt.Fprintf(&b, "location %s\n", scoreText(outcome.Outcome.Location))
	fmt.Fprintf(&b, "company %s\n", scoreText(outcome.Outcome.Company))
	if outcome.SendAfter == nil {
		b.WriteString("send after now\n")
	} else {
		fmt.Fprintf(&b, "send after %s\n", outcome.SendAfter.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&b, "keep %t\n", outcome.Keep)
	if len(outcome.Cancel) == 0 {
		b.WriteString("cancel none\n")
	} else {
		for _, id := range outcome.Cancel {
			fmt.Fprintf(&b, "cancel %s\n", id)
		}
	}
	if len(outcome.Same) == 0 {
		b.WriteString("same none\n")
	} else {
		for _, item := range outcome.Same {
			line := fmt.Sprintf("same %s %s", item.ID, item.Status)
			if place := placeText(item.Locations); place != "" {
				line += " " + place
			}
			fmt.Fprintf(&b, "%s\n", line)
		}
	}
	return b.String()
}

func scoreText(value *int) string {
	if value == nil {
		return "none"
	}
	return strconv.Itoa(*value)
}

func placeText(locations []domain.Location) string {
	var parts []string
	for _, location := range locations {
		if raw := strings.TrimSpace(location.Raw); raw != "" {
			parts = append(parts, raw)
			continue
		}
		if location.City != nil && strings.TrimSpace(*location.City) != "" {
			parts = append(parts, strings.TrimSpace(*location.City))
		}
	}
	return strings.Join(parts, ", ")
}

func proposedRules(current match.Rules) (match.Rules, bool, error) {
	keys := []string{
		"PROPOSED_MATCH_WEIGHT_ROLE",
		"PROPOSED_MATCH_WEIGHT_SKILLS",
		"PROPOSED_MATCH_WEIGHT_EXPERIENCE",
		"PROPOSED_MATCH_WEIGHT_LOCATION",
		"PROPOSED_MATCH_WEIGHT_COMPANY",
		"PROPOSED_MATCH_THRESHOLD",
	}
	set := false
	for _, key := range keys {
		if strings.TrimSpace(os.Getenv(key)) != "" {
			set = true
			break
		}
	}
	if !set {
		return match.Rules{}, false, nil
	}
	role, err := proposedInt("PROPOSED_MATCH_WEIGHT_ROLE", current.Weights.Role)
	if err != nil {
		return match.Rules{}, false, err
	}
	skills, err := proposedInt("PROPOSED_MATCH_WEIGHT_SKILLS", current.Weights.Skills)
	if err != nil {
		return match.Rules{}, false, err
	}
	experience, err := proposedInt("PROPOSED_MATCH_WEIGHT_EXPERIENCE", current.Weights.Experience)
	if err != nil {
		return match.Rules{}, false, err
	}
	location, err := proposedInt("PROPOSED_MATCH_WEIGHT_LOCATION", current.Weights.Location)
	if err != nil {
		return match.Rules{}, false, err
	}
	company, err := proposedInt("PROPOSED_MATCH_WEIGHT_COMPANY", current.Weights.Company)
	if err != nil {
		return match.Rules{}, false, err
	}
	threshold, err := proposedInt("PROPOSED_MATCH_THRESHOLD", current.Threshold)
	if err != nil {
		return match.Rules{}, false, err
	}
	return match.Rules{
		Weights:   match.Weights{Role: role, Skills: skills, Experience: experience, Location: location, Company: company},
		Threshold: threshold,
	}, true, nil
}

func proposedInt(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", key)
	}
	return n, nil
}

func relevanceLabel(kind domain.FeedbackType) (match.Label, bool) {
	switch kind {
	case domain.FeedbackInteresting:
		return match.LabelRelevant, true
	case domain.FeedbackNotRelevant:
		return match.LabelNotRelevant, true
	default:
		return "", false
	}
}
