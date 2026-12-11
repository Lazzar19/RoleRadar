package pipeline

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Lazzar19/RoleRadar/internal/domain"
	"github.com/Lazzar19/RoleRadar/internal/source"
	"github.com/Lazzar19/RoleRadar/internal/store"
)

func runMailbox(ctx context.Context, db PollStore, mail source.MailOpener, logger *slog.Logger, taskID string, src domain.JobSource, rulesVersion string) error {
	if mail == nil {
		return fmt.Errorf("source %s has no mailbox", src.Name)
	}
	started := time.Now().UTC()
	runID, err := db.StartSourceRun(ctx, src.ID, started)
	if err != nil {
		return err
	}
	box, err := mail.Open(ctx, src.Config.SecretEnv)
	if err != nil {
		logger.Error("source run failed", "run_id", runID, "task_id", taskID, "source", src.Name, "err", err)
		_ = db.FinishSourceRun(ctx, runID, "failed", 0, 0, err.Error(), time.Now().UTC())
		_ = db.MarkSourceChecked(ctx, src.ID, time.Now().UTC())
		return err
	}
	discovered, stored, note, ingestErr := ingestMailbox(ctx, db, src, box, logger, rulesVersion)
	finished := time.Now().UTC()
	if ingestErr != nil {
		logger.Error("source run failed", "run_id", runID, "task_id", taskID, "source", src.Name, "err", ingestErr)
		_ = db.FinishSourceRun(ctx, runID, "failed", discovered, stored, ingestErr.Error(), finished)
		_ = db.MarkSourceChecked(ctx, src.ID, finished)
		return ingestErr
	}
	if err := db.FinishSourceRun(ctx, runID, "succeeded", discovered, stored, note, finished); err != nil {
		return err
	}
	if err := db.MarkSourceSucceeded(ctx, src.ID, finished); err != nil {
		return err
	}
	if err := db.MarkSourceChecked(ctx, src.ID, finished); err != nil {
		return err
	}
	logger.Info("mailbox messages stored", "run_id", runID, "task_id", taskID, "source", src.Name, "discovered", discovered, "stored", stored)
	return nil
}

// ingestMailbox stores each new email, then its preview listings.
// A parser error, or a message that could not be read, is stored and the cursor still advances.
// A fetch or database error leaves the cursor on the last email that was stored.
func ingestMailbox(ctx context.Context, db PollStore, src domain.JobSource, box source.Mailbox, logger *slog.Logger, rulesVersion string) (int, int, string, error) {
	cursor, err := source.ParseMailCursor(src.Cursor)
	if err != nil {
		return 0, 0, "", err
	}
	result, err := box.Fetch(ctx, src.Cursor)
	if err != nil {
		return 0, 0, "", err
	}
	if cursor.Known && result.Validity != 0 && cursor.Validity != result.Validity {
		logger.Warn("mailbox uid validity changed", "source", src.Name, "validity", result.Validity)
	}
	if len(result.Messages) == 0 && !cursor.Known && cursor.UID > 0 && result.Validity > 0 {
		if err := db.SetSourceCursor(ctx, src.ID, source.FormatMailCursor(result.Validity, cursor.UID), time.Now().UTC()); err != nil {
			return 0, 0, "", err
		}
	}
	messages := result.Messages
	sort.Slice(messages, func(i, j int) bool {
		return lessMessageID(messages[i].ID, messages[j].ID)
	})
	var discovered, stored, parseFailures, emptyAlerts int
	var emptyIDs []string
	for _, msg := range messages {
		msg.ID = providerMessageID(result.Validity, msg.ID)
		if strings.TrimSpace(msg.ID) == "" {
			return discovered, stored, "", fmt.Errorf("mailbox message has no provider id")
		}
		if _, err := db.FindRawMessage(ctx, src.ID, msg.ID); err == nil {
			if err := db.SetSourceCursor(ctx, src.ID, msg.ID, time.Now().UTC()); err != nil {
				return discovered, stored, "", err
			}
			continue
		} else if !errors.Is(err, store.ErrNotFound) {
			return discovered, stored, "", err
		}

		received := msg.ReceivedAt.UTC()
		if received.IsZero() {
			received = time.Now().UTC()
		}
		if msg.Err != "" {
			raw := &domain.RawMessage{
				SourceID:          src.ID,
				ProviderMessageID: msg.ID,
				ReceivedAt:        received,
				ParseStatus:       source.MessageFailed,
				ParseError:        msg.Err,
				RawBody:           "(message body not stored)",
			}
			if err := db.InsertRawMessage(ctx, raw); err != nil {
				return discovered, stored, "", err
			}
			if err := db.SetSourceCursor(ctx, src.ID, msg.ID, time.Now().UTC()); err != nil {
				return discovered, stored, "", err
			}
			parseFailures++
			logger.Info("mailbox message could not be read", "source", src.Name, "message", msg.ID)
			continue
		}

		postings, parseErr := source.ParseJobAlert(msg.Raw)
		if parseErr == nil && len(postings) == 0 {
			emptyAlerts++
			emptyIDs = append(emptyIDs, msg.ID)
		}
		if parseErr != nil {
			raw := &domain.RawMessage{
				SourceID:          src.ID,
				ProviderMessageID: msg.ID,
				ReceivedAt:        received,
				ParseStatus:       source.MessageFailed,
				ParseError:        parseErr.Error(),
				RawBody:           string(msg.Raw),
			}
			if err := db.InsertRawMessage(ctx, raw); err != nil {
				return discovered, stored, "", err
			}
			if err := db.SetSourceCursor(ctx, src.ID, msg.ID, time.Now().UTC()); err != nil {
				return discovered, stored, "", err
			}
			parseFailures++
			logger.Info("mailbox message could not be parsed", "source", src.Name, "message", msg.ID)
			continue
		}

		result, err := Apply(WithRulesVersion(ctx, rulesVersion), db, src, source.Snapshot{Postings: postings, Complete: false}, time.Now().UTC())
		if err != nil {
			return discovered, stored, "", err
		}
		raw := &domain.RawMessage{
			SourceID:          src.ID,
			ProviderMessageID: msg.ID,
			ReceivedAt:        received,
			ParseStatus:       source.MessageParsed,
			RawBody:           string(msg.Raw),
		}
		if err := db.InsertRawMessage(ctx, raw); err != nil {
			return discovered, stored, "", err
		}
		if err := db.SetSourceCursor(ctx, src.ID, msg.ID, time.Now().UTC()); err != nil {
			return discovered, stored, "", err
		}
		discovered += len(postings)
		stored += result.Stored
	}
	note := ""
	if parseFailures > 0 {
		note = fmt.Sprintf("%d messages could not be parsed", parseFailures)
	}
	if emptyAlerts > 0 {
		emptyNote := fmt.Sprintf("%d alerts had no listings", emptyAlerts)
		if note == "" {
			note = emptyNote
		} else {
			note = note + "; " + emptyNote
		}
		logger.Warn("mailbox alert had no listings", "source", src.Name, "messages", emptyIDs)
	}
	return discovered, stored, note, nil
}

func providerMessageID(validity uint32, id string) string {
	id = strings.TrimSpace(id)
	if validity == 0 || strings.Contains(id, ":") {
		return id
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return id
	}
	return fmt.Sprintf("%d:%s", validity, id)
}

func lessMessageID(left, right string) bool {
	a, aOK := messageUID(left)
	b, bOK := messageUID(right)
	if aOK && bOK {
		return a < b
	}
	return left < right
}

func messageUID(id string) (uint64, bool) {
	id = strings.TrimSpace(id)
	if _, uid, ok := strings.Cut(id, ":"); ok {
		id = uid
	}
	parsed, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return 0, false
	}
	return parsed, true
}
