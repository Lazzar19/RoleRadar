package source

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const mailboxFetchLimit = 4 << 20

// MailMessage is one unread mailbox message. ID is the provider message id.
// Err is set when that message could not be read. The other messages are still returned.
type MailMessage struct {
	ID         string
	ReceivedAt time.Time
	Raw        []byte
	Err        string
}

// FetchResult is one mailbox read. Validity is the server UIDVALIDITY.
type FetchResult struct {
	Validity uint32
	Messages []MailMessage
}

// MailCursor is the last stored IMAP position.
// Known is false when the cursor is a legacy UID with no validity.
type MailCursor struct {
	Validity uint32
	UID      uint32
	Known    bool
}

// Mailbox returns messages whose provider id is after the cursor.
// Fetch does not read the job pages linked from those messages.
type Mailbox interface {
	Fetch(ctx context.Context, cursor string) (FetchResult, error)
}

// MailOpener opens the mailbox named by a source's secret env var.
type MailOpener interface {
	Open(ctx context.Context, secretEnv string) (Mailbox, error)
}

// MailboxLocation is a parsed IMAP URL. The password is not logged.
type MailboxLocation struct {
	Address  string
	Server   string
	TLS      bool
	Username string
	Password string
	Mailbox  string
}

// ParseMailboxURL reads imaps://user:password@host:993/INBOX.
// imap:// uses STARTTLS. The returned error does not include the URL.
func ParseMailboxURL(raw string) (MailboxLocation, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return MailboxLocation{}, fmt.Errorf("mailbox url is empty")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return MailboxLocation{}, fmt.Errorf("mailbox url is invalid")
	}
	location := MailboxLocation{Server: parsed.Hostname()}
	switch strings.ToLower(parsed.Scheme) {
	case "imaps":
		location.TLS = true
		location.Address = hostWithPort(parsed, "993")
	case "imap":
		location.Address = hostWithPort(parsed, "143")
	default:
		return MailboxLocation{}, fmt.Errorf("mailbox url scheme must be imap or imaps")
	}
	if location.Server == "" {
		return MailboxLocation{}, fmt.Errorf("mailbox url is invalid")
	}
	if parsed.User == nil || parsed.User.Username() == "" {
		return MailboxLocation{}, fmt.Errorf("mailbox url needs a username and password")
	}
	password, ok := parsed.User.Password()
	if !ok || password == "" {
		return MailboxLocation{}, fmt.Errorf("mailbox url needs a username and password")
	}
	location.Username = parsed.User.Username()
	location.Password = password
	location.Mailbox = strings.Trim(parsed.Path, "/")
	if location.Mailbox == "" {
		location.Mailbox = "INBOX"
	}
	return location, nil
}

// buildCriteria searches job-alert senders.
// An empty cursor uses Since. A stored cursor uses the next UID and ignores Since.
func buildCriteria(after uint32, since time.Time) *imap.SearchCriteria {
	criteria := imap.NewSearchCriteria()
	linkedIn := imap.NewSearchCriteria()
	linkedIn.Header.Add("From", "jobalerts-noreply@linkedin.com")
	hello := imap.NewSearchCriteria()
	hello.Header.Add("From", "noreply@helloworld.rs")
	criteria.Or = [][2]*imap.SearchCriteria{{linkedIn, hello}}
	if after > 0 {
		set := new(imap.SeqSet)
		set.AddRange(after+1, 0)
		criteria.Uid = set
		return criteria
	}
	criteria.Since = since
	return criteria
}

func hostWithPort(parsed *url.URL, fallback string) string {
	port := parsed.Port()
	if port == "" {
		port = fallback
	}
	return net.JoinHostPort(parsed.Hostname(), port)
}

// EnvMailboxes opens the IMAP mailbox in the environment variable named by the source.
// BackfillDays limits the first read, when no cursor is stored yet.
type EnvMailboxes struct {
	BackfillDays int
}

// Open reads the env var and connects when Fetch is called.
func (m EnvMailboxes) Open(_ context.Context, secretEnv string) (Mailbox, error) {
	name := strings.TrimSpace(secretEnv)
	if name == "" {
		return nil, fmt.Errorf("email source has no secret_env")
	}
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return nil, fmt.Errorf("environment variable %s is empty", name)
	}
	location, err := ParseMailboxURL(raw)
	if err != nil {
		return nil, fmt.Errorf("environment variable %s is invalid", name)
	}
	var since time.Time
	if m.BackfillDays > 0 {
		since = time.Now().AddDate(0, 0, -m.BackfillDays)
	}
	return IMAP{Location: location, Since: since}, nil
}

// IMAP reads one mailbox over IMAP. It does not request LinkedIn pages.
// Since is used only when the cursor is empty.
type IMAP struct {
	Location MailboxLocation
	Since    time.Time
}

// Fetch returns messages with a UID greater than the cursor, oldest first.
// A new message id is <validity>:<uid>. A validity change searches from the start.
func (box IMAP) Fetch(ctx context.Context, cursor string) (FetchResult, error) {
	if err := ctx.Err(); err != nil {
		return FetchResult{}, err
	}
	parsed, err := ParseMailCursor(cursor)
	if err != nil {
		return FetchResult{}, err
	}
	conn, err := box.dial()
	if err != nil {
		return FetchResult{}, err
	}
	defer conn.Logout()
	conn.ErrorLog = silentLog{}
	conn.Timeout = 30 * time.Second
	if err := conn.Login(box.Location.Username, box.Location.Password); err != nil {
		return FetchResult{}, fmt.Errorf("imap login: %w", err)
	}
	status, err := conn.Select(box.Location.Mailbox, true)
	if err != nil {
		return FetchResult{}, fmt.Errorf("imap select mailbox: %w", err)
	}
	validity := status.UidValidity
	after := parsed.UID
	if parsed.Known && validity != 0 && parsed.Validity != validity {
		after = 0
	}
	if after == ^uint32(0) {
		return FetchResult{Validity: validity}, nil
	}
	// Since applies only when nothing has been stored. A saved cursor, including
	// one whose mailbox generation changed, keeps its UID search.
	since := time.Time{}
	if parsed.UID == 0 {
		since = box.Since
	}
	criteria := buildCriteria(after, since)
	uids, err := conn.UidSearch(criteria)
	if err != nil {
		return FetchResult{}, fmt.Errorf("imap search: %w", err)
	}
	if len(uids) == 0 {
		return FetchResult{Validity: validity}, nil
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	seqset := new(imap.SeqSet)
	seqset.AddNum(uids...)
	section := &imap.BodySectionName{Peek: true}
	items := []imap.FetchItem{imap.FetchUid, imap.FetchInternalDate, section.FetchItem()}
	ch := make(chan *imap.Message, 8)
	errCh := make(chan error, 1)
	go func() {
		errCh <- conn.UidFetch(seqset, items, ch)
	}()
	var messages []MailMessage
	for msg := range ch {
		if msg == nil || msg.Uid == 0 {
			continue
		}
		received := msg.InternalDate.UTC()
		if received.IsZero() {
			received = time.Now().UTC()
		}
		id := strconv.FormatUint(uint64(msg.Uid), 10)
		if validity > 0 {
			id = fmt.Sprintf("%d:%s", validity, id)
		}
		literal := msg.GetBody(section)
		if literal == nil {
			messages = append(messages, MailMessage{ID: id, ReceivedAt: received, Err: "imap message has no body"})
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(literal, mailboxFetchLimit+1))
		if err != nil {
			messages = append(messages, MailMessage{ID: id, ReceivedAt: received, Err: "imap read message"})
			continue
		}
		if len(raw) > mailboxFetchLimit {
			messages = append(messages, MailMessage{ID: id, ReceivedAt: received, Err: "imap message is too large"})
			continue
		}
		messages = append(messages, MailMessage{
			ID:         id,
			ReceivedAt: received,
			Raw:        raw,
		})
	}
	if err := <-errCh; err != nil {
		return FetchResult{}, fmt.Errorf("imap fetch: %w", err)
	}
	sort.Slice(messages, func(i, j int) bool {
		return lessMessageID(messages[i].ID, messages[j].ID)
	})
	return FetchResult{Validity: validity, Messages: messagesAfter(messages, after)}, nil
}

// messagesAfter drops a UID at or below the cursor. A UID search of n:* can
// still return the newest older message when nothing newer exists.
func messagesAfter(messages []MailMessage, after uint32) []MailMessage {
	if after == 0 {
		return messages
	}
	kept := make([]MailMessage, 0, len(messages))
	for _, msg := range messages {
		uid, ok := messageUID(msg.ID)
		if !ok || uid <= uint64(after) {
			continue
		}
		kept = append(kept, msg)
	}
	return kept
}

// ParseMailCursor reads a stored cursor. An empty cursor has UID 0.
// A bare number is a legacy cursor. <validity>:<uid> is the current form.
func ParseMailCursor(raw string) (MailCursor, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return MailCursor{}, nil
	}
	validityText, uidText, known := strings.Cut(raw, ":")
	if !known {
		uid, err := strconv.ParseUint(raw, 10, 32)
		if err != nil || uid == 0 {
			return MailCursor{}, fmt.Errorf("mailbox cursor is not a message id")
		}
		return MailCursor{UID: uint32(uid)}, nil
	}
	validity, validityErr := strconv.ParseUint(validityText, 10, 32)
	uid, uidErr := strconv.ParseUint(uidText, 10, 32)
	if validityErr != nil || uidErr != nil || validity == 0 || uid == 0 {
		return MailCursor{}, fmt.Errorf("mailbox cursor is not a message id")
	}
	return MailCursor{Validity: uint32(validity), UID: uint32(uid), Known: true}, nil
}

// FormatMailCursor writes <validity>:<uid>.
func FormatMailCursor(validity, uid uint32) string {
	return fmt.Sprintf("%d:%d", validity, uid)
}

func (box IMAP) dial() (*client.Client, error) {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	tlsConfig := &tls.Config{ServerName: box.Location.Server}
	if box.Location.TLS {
		conn, err := client.DialWithDialerTLS(dialer, box.Location.Address, tlsConfig)
		if err != nil {
			return nil, fmt.Errorf("imap connect: %w", err)
		}
		return conn, nil
	}
	conn, err := client.DialWithDialer(dialer, box.Location.Address)
	if err != nil {
		return nil, fmt.Errorf("imap connect: %w", err)
	}
	if err := conn.StartTLS(tlsConfig); err != nil {
		conn.Logout()
		return nil, fmt.Errorf("imap starttls: %w", err)
	}
	return conn, nil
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

func lessMessageID(left, right string) bool {
	a, aOK := messageUID(left)
	b, bOK := messageUID(right)
	if aOK && bOK {
		return a < b
	}
	return left < right
}

type silentLog struct{}

func (silentLog) Printf(string, ...interface{}) {}

func (silentLog) Println(...interface{}) {}
