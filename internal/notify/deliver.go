package notify

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func (b *Bot) deliverLoop(ctx context.Context) {
	if err := b.DeliverOnce(ctx); err != nil && ctx.Err() == nil {
		b.Logger.Error("deliver notifications", "err", err)
	}
	ticker := time.NewTicker(b.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := b.DeliverOnce(ctx); err != nil && ctx.Err() == nil {
				b.Logger.Error("deliver notifications", "err", err)
			}
		}
	}
}

// DeliverOnce sends due pending notifications for the allowed user.
// A pause after 429, 401, or 403 sends nothing until that time.
func (b *Bot) DeliverOnce(ctx context.Context) error {
	b.deliverMu.Lock()
	defer b.deliverMu.Unlock()
	if err := b.prepare(); err != nil {
		return err
	}
	if b.paused(b.Now()) {
		return nil
	}
	pending, err := b.Store.ListPendingNotifications(ctx, b.UserID, b.enabledTypes(), 20)
	if err != nil {
		return err
	}
	for _, notification := range pending {
		if b.paused(b.Now()) {
			return nil
		}
		if !b.due(notification.ID, b.Now()) {
			continue
		}
		if err := b.deliver(ctx, notification); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) enabledTypes() []domain.DecisionKind {
	var types []domain.DecisionKind
	if b.Preview {
		types = append(types, domain.DecisionPreview)
	}
	if b.Evaluated {
		types = append(types, domain.DecisionEvaluated)
	}
	return types
}

func (b *Bot) due(id string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	next, ok := b.next[id]
	return !ok || !now.Before(next)
}

func (b *Bot) deliver(ctx context.Context, notification domain.Notification) error {
	job, err := b.Store.GetJob(ctx, notification.JobID)
	if errors.Is(err, store.ErrNotFound) {
		return b.fail(ctx, notification.ID, "job was not found")
	}
	if err != nil {
		return err
	}
	if job.Status == domain.JobClosed {
		return b.fail(ctx, notification.ID, "job closed before delivery")
	}
	sourceName, originalURL, err := b.Store.JobOrigin(ctx, job.ID)
	if errors.Is(err, store.ErrNotFound) {
		sourceName = ""
		originalURL = job.URL
	} else if err != nil {
		return err
	}
	if originalURL == "" {
		originalURL = job.URL
	}
	text, err := b.messageText(ctx, notification, job, alertSourceName(sourceName, originalURL), originalURL)
	if errors.Is(err, errSkip) {
		return nil
	}
	if err != nil {
		return err
	}
	messageID, err := b.Client.Send(ctx, notification.Recipient, text, FeedbackButtons(notification.ID), true)
	if err != nil {
		return b.afterSendError(ctx, notification.ID, err)
	}
	if err := b.Store.MarkNotificationSent(ctx, notification.ID, messageID, b.Now().UTC()); err != nil {
		return err
	}
	b.forget(notification.ID)
	b.Logger.Info("notification sent", "notification_id", notification.ID, "type", notification.Type)
	return b.pace(ctx)
}

func (b *Bot) messageText(ctx context.Context, notification domain.Notification, job domain.Job, sourceName, originalURL string) (string, error) {
	switch notification.Type {
	case domain.DecisionPreview:
		return PreviewText(job, sourceName, originalURL), nil
	case domain.DecisionEvaluated:
		score, err := b.score(ctx, notification)
		if err != nil {
			return "", err
		}
		return EvaluatedText(job, score, sourceName, originalURL), nil
	default:
		return "", b.skip(ctx, notification.ID, "unknown notification type")
	}
}

func (b *Bot) score(ctx context.Context, notification domain.Notification) (int, error) {
	if notification.EvaluationID == nil || *notification.EvaluationID == "" {
		return 0, b.skip(ctx, notification.ID, "evaluated notification has no evaluation")
	}
	evaluation, err := b.Store.GetEvaluation(ctx, *notification.EvaluationID)
	if errors.Is(err, store.ErrNotFound) {
		return 0, b.skip(ctx, notification.ID, "evaluation was not found")
	}
	if err != nil {
		return 0, err
	}
	if evaluation.OverallScore == nil {
		return 0, b.skip(ctx, notification.ID, "evaluated notification has no score")
	}
	return *evaluation.OverallScore, nil
}

var errSkip = errors.New("notification skipped")

func (b *Bot) skip(ctx context.Context, id, reason string) error {
	if err := b.fail(ctx, id, reason); err != nil {
		return err
	}
	return errSkip
}

func (b *Bot) afterSendError(ctx context.Context, id string, cause error) error {
	var apiErr *APIError
	if !errors.As(cause, &apiErr) {
		return b.retry(ctx, id, cause)
	}
	switch apiErr.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return b.pauseAuth(ctx, id, cause)
	case http.StatusBadRequest, http.StatusNotFound:
		if blocksDelivery(apiErr.Description) {
			return b.pauseAuth(ctx, id, cause)
		}
		return b.fail(ctx, id, cause.Error())
	}
	if apiErr.Code == http.StatusTooManyRequests || apiErr.Status == http.StatusTooManyRequests {
		return b.pauseRate(ctx, id, apiErr)
	}
	if apiErr.Temporary {
		return b.retry(ctx, id, cause)
	}
	return b.fail(ctx, id, cause.Error())
}

func blocksDelivery(description string) bool {
	text := strings.ToLower(description)
	return strings.Contains(text, "chat not found") || strings.Contains(text, "bot was blocked")
}

func (b *Bot) pauseAuth(ctx context.Context, id string, cause error) error {
	b.mu.Lock()
	b.pausedUntil = b.Now().Add(10 * time.Minute)
	b.mu.Unlock()
	if err := b.Store.MarkNotificationRetry(ctx, id, cause.Error()); err != nil {
		return err
	}
	b.Logger.Warn("notification delivery paused", "notification_id", id, "err", cause)
	return nil
}

func (b *Bot) pauseRate(ctx context.Context, id string, apiErr *APIError) error {
	wait := apiErr.RetryAfter
	if wait < time.Second {
		wait = time.Second
	}
	now := b.Now()
	until := now.Add(wait)
	b.mu.Lock()
	if _, ok := b.since[id]; !ok {
		b.since[id] = now
	}
	started := b.since[id]
	b.pausedUntil = until
	b.next[id] = until
	b.mu.Unlock()
	if now.Sub(started) > b.HardLimit {
		return b.fail(ctx, id, apiErr.Error())
	}
	if err := b.Store.MarkNotificationRetry(ctx, id, apiErr.Error()); err != nil {
		return err
	}
	b.Logger.Warn("notification delivery paused", "notification_id", id, "err", apiErr)
	return nil
}

func (b *Bot) retry(ctx context.Context, id string, cause error) error {
	now := b.Now()
	b.mu.Lock()
	if _, ok := b.since[id]; !ok {
		b.since[id] = now
	}
	started := b.since[id]
	b.tries[id]++
	attempt := b.tries[id]
	wait := b.RetryBase
	if attempt > 1 && wait > 0 {
		shift := attempt - 1
		if shift > 5 {
			shift = 5
		}
		wait *= time.Duration(1 << shift)
	}
	if wait > 15*time.Minute {
		wait = 15 * time.Minute
	}
	b.next[id] = now.Add(wait)
	b.mu.Unlock()
	if now.Sub(started) > b.HardLimit {
		return b.fail(ctx, id, cause.Error())
	}
	if err := b.Store.MarkNotificationRetry(ctx, id, cause.Error()); err != nil {
		return err
	}
	b.Logger.Warn("notification delivery delayed", "notification_id", id, "err", cause)
	return nil
}

func (b *Bot) fail(ctx context.Context, id, reason string) error {
	b.forget(id)
	if err := b.Store.MarkNotificationFailed(ctx, id, reason); err != nil {
		return err
	}
	b.Logger.Error("notification failed", "notification_id", id, "err", reason)
	return nil
}

func (b *Bot) paused(now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return now.Before(b.pausedUntil)
}

func (b *Bot) pace(ctx context.Context) error {
	if b.Pace <= 0 {
		return nil
	}
	timer := time.NewTimer(b.Pace)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *Bot) forget(id string) {
	b.mu.Lock()
	delete(b.next, id)
	delete(b.tries, id)
	delete(b.since, id)
	b.mu.Unlock()
}
