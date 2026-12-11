package source

import (
	"strings"
	"testing"
	"time"
)

func TestParseMailboxURLHidesThePassword(t *testing.T) {
	location, err := ParseMailboxURL("imaps://student:supersecret@imap.example:993/INBOX")
	if err != nil {
		t.Fatalf("ParseMailboxURL() error = %v", err)
	}
	if location.Username != "student" || location.Password != "supersecret" {
		t.Fatal("credentials were not read")
	}
	if !location.TLS || location.Address != "imap.example:993" || location.Mailbox != "INBOX" {
		t.Fatalf("location = %+v", location)
	}
	if location.Server != "imap.example" {
		t.Fatalf("server = %s", location.Server)
	}

	_, err = ParseMailboxURL("imaps://student:supersecret@")
	if err == nil {
		t.Fatal("ParseMailboxURL() error = nil, want an invalid url error")
	}
	if strings.Contains(err.Error(), "supersecret") || strings.Contains(err.Error(), "imap.example") {
		t.Fatalf("error includes the mailbox url: %v", err)
	}

	if _, err := ParseMailboxURL("https://student:supersecret@imap.example/INBOX"); err == nil {
		t.Fatal("ParseMailboxURL() error = nil, want a scheme error")
	}
}

func TestMessageIDsSortNumerically(t *testing.T) {
	if !lessMessageID("9", "10") {
		t.Fatal("message id 9 sorted after 10")
	}
}

func TestMessagesAfterDropsTheCursorAndOlder(t *testing.T) {
	got := messagesAfter([]MailMessage{{ID: "5"}, {ID: "6"}, {ID: "7"}}, 6)
	if len(got) != 1 || got[0].ID != "7" {
		t.Fatalf("messages = %+v", got)
	}
	all := messagesAfter([]MailMessage{{ID: "1"}, {ID: "2"}}, 0)
	if len(all) != 2 {
		t.Fatalf("empty cursor filtered messages: %+v", all)
	}
	next := messagesAfter([]MailMessage{{ID: "1:5"}, {ID: "1:6"}}, 5)
	if len(next) != 1 || next[0].ID != "1:6" {
		t.Fatalf("messages = %+v", next)
	}
}

func TestBuildCriteriaUsesSinceOnlyForAnEmptyCursor(t *testing.T) {
	since := time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	fresh := buildCriteria(0, since)
	if fresh.Uid != nil || !fresh.Since.Equal(since) {
		t.Fatalf("empty cursor uid=%v since=%s", fresh.Uid, fresh.Since)
	}
	stored := buildCriteria(50, since)
	if stored.Uid == nil || !stored.Since.IsZero() {
		t.Fatalf("stored cursor uid=%v since=%s", stored.Uid, stored.Since)
	}
}

func TestParseMailCursor(t *testing.T) {
	empty, err := ParseMailCursor("")
	if err != nil || empty.Known || empty.UID != 0 || empty.Validity != 0 {
		t.Fatalf("empty cursor = %+v error = %v", empty, err)
	}
	legacy, err := ParseMailCursor("50")
	if err != nil || legacy.Known || legacy.UID != 50 {
		t.Fatalf("legacy cursor = %+v error = %v", legacy, err)
	}
	current, err := ParseMailCursor("1:50")
	if err != nil || !current.Known || current.Validity != 1 || current.UID != 50 {
		t.Fatalf("cursor = %+v error = %v", current, err)
	}
	if FormatMailCursor(current.Validity, current.UID) != "1:50" {
		t.Fatalf("formatted cursor = %s", FormatMailCursor(current.Validity, current.UID))
	}
	if _, err := ParseMailCursor("x"); err == nil {
		t.Fatal("ParseMailCursor(x) error = nil")
	}
}
