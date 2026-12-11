package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/match"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func TestKeepRoleNotificationPrefersSerbia(t *testing.T) {
	serbia := []domain.Location{{Raw: "Belgrade, Serbia"}}
	europe := []domain.Location{{Raw: "Munich, Germany"}}
	pendingEurope := []store.SameRoleNotification{{
		ID:        "europe",
		Status:    domain.DeliveryPending,
		Locations: europe,
	}}

	keep, cancel := keepRoleNotification(serbia, nil)
	if !keep || len(cancel) != 0 {
		t.Fatalf("first posting keep=%v cancel=%v", keep, cancel)
	}
	keep, cancel = keepRoleNotification(europe, []store.SameRoleNotification{{
		ID: "serbia", Status: domain.DeliverySent, Locations: serbia,
	}})
	if keep || len(cancel) != 0 {
		t.Fatalf("europe after Serbia keep=%v cancel=%v", keep, cancel)
	}
	keep, cancel = keepRoleNotification(serbia, pendingEurope)
	if !keep || len(cancel) != 1 || cancel[0] != "europe" {
		t.Fatalf("Serbia replacing Europe keep=%v cancel=%v", keep, cancel)
	}
	keep, cancel = keepRoleNotification(serbia, []store.SameRoleNotification{{
		ID: "sent-europe", Status: domain.DeliverySent, Locations: europe,
	}})
	if keep {
		t.Fatal("a second copy was kept after one was already sent")
	}
	keep, _ = keepRoleNotification(europe, pendingEurope)
	if keep {
		t.Fatal("a second European copy was kept")
	}
}

func TestSameRoleSendsOneNotification(t *testing.T) {
	pool := openPool(t)
	ctx := context.Background()
	profile := studentProfile()
	if err := pool.InsertProfile(ctx, &profile); err != nil {
		t.Fatalf("InsertProfile() error = %v", err)
	}
	company := "Example"
	title := "Backend Intern " + domain.NewID()
	first := insertMatchJob(t, ctx, pool, sameRoleJob(title, company))
	second := insertMatchJob(t, ctx, pool, sameRoleJob(title, company))
	handle := matchHandler(pool, match.DefaultRules())
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, job := range []domain.Job{first, second} {
		wg.Add(1)
		go func(job domain.Job) {
			defer wg.Done()
			<-start
			errs <- handle(ctx, matchTask(job, profile.Version))
		}(job)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("match error = %v", err)
		}
	}
	pending := 0
	for _, job := range []domain.Job{first, second} {
		note, err := pool.FindNotification(ctx, job.ID, "candidate", domain.DecisionEvaluated)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			t.Fatalf("FindNotification() error = %v", err)
		}
		if note.Status == domain.DeliveryPending {
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("pending notifications = %d", pending)
	}
}

func sameRoleJob(title, company string) domain.Job {
	return domain.Job{
		Completeness: domain.CompletenessFull,
		Title:        title,
		Company:      &company,
		Locations:    []domain.Location{{Raw: "Remote", Remote: true}},
		Description:  "Build services in Go.",
		Status:       domain.JobOpen,
	}
}
