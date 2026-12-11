package main

import (
	"testing"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/match"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func TestExplainTextShowsTheDecision(t *testing.T) {
	overall, role, skills, experience, location, company := 70, 0, 30, 20, 10, 10
	at := time.Date(2026, 12, 11, 19, 0, 0, 0, time.UTC)
	text := explainText(explanation{
		Outcome: match.Outcome{
			Kind:       domain.DecisionEvaluated,
			Notify:     false,
			Overall:    &overall,
			Role:       &role,
			Skills:     &skills,
			Experience: &experience,
			Location:   &location,
			Company:    &company,
		},
		SendAfter: &at,
		Keep:      true,
		Cancel:    []string{"pending-europe"},
		Same: []store.SameRoleNotification{{
			ID:        "pending-europe",
			Status:    domain.DeliveryPending,
			Locations: []domain.Location{{Raw: "Munich, Germany"}},
		}},
	})
	want := `kind evaluated
notify false
overall 70
role 0
skills 30
experience 20
location 10
company 10
send after 2026-12-11T19:00:00Z
keep true
cancel pending-europe
same pending-europe pending Munich, Germany
`
	if text != want {
		t.Fatalf("explain = %q", text)
	}

	preview := explainText(explanation{
		Outcome: match.Outcome{Kind: domain.DecisionPreview, Notify: true},
		Keep:    true,
	})
	wantPreview := `kind preview
notify true
overall none
role none
skills none
experience none
location none
company none
send after now
keep true
cancel none
same none
`
	if preview != wantPreview {
		t.Fatalf("preview = %q", preview)
	}
}
