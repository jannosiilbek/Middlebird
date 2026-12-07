// Package email is the shared domain for email connectors (Gmail now,
// others later): a common model, email's part of the messaging index (see
// Store), and a reusable set of read and write tools that each email
// connector registers under its own prefix.
//
// Middlebird stores headers and a plain-text body per message, never HTML and
// never attachment files (only their metadata).
//
// All IDs are namespaced by network and account alias so they stay unique
// across connectors and mailboxes:
//
//	account  gmail:work
//	thread   gmail:work/18c2f0a1b2c3d4e5
//	message  gmail:work/18c2f0a1b2c3d4e5/18c2f0a1b2c3d4e9
//	label    gmail:work/Label_12 (system labels keep their name: gmail:work/INBOX)
package email

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
)

// Account is one mailbox.
type Account struct {
	// ID is <network>:<alias>.
	ID      string
	Network string
	// Alias is the short name the user chose at login, e.g. "work".
	Alias string
	// Address is the mailbox's email address.
	Address string
}

// Label is a mailbox label (Gmail) or folder.
type Label struct {
	// ID is <account ID>/<native label ID>.
	ID        string
	AccountID string
	NativeID  string
	Name      string
	// Type is "system" for built-in labels (INBOX, SENT, …) or "user".
	Type string
}

// Identity is an address an account can send as (a Gmail send-as alias).
type Identity struct {
	Address string
	Name    string
	// SignatureHTML is the signature added to mail from this address.
	SignatureHTML string
	// Default is the address new mail is sent from.
	Default bool
}

// Address is a mailbox in a From/To/Cc/Bcc/Reply-To header.
type Address struct {
	Name  string `json:"name,omitempty"`
	Email string `json:"email"`
}

// String renders the address as Name <email>, or just the email.
func (a Address) String() string {
	if a.Name == "" || strings.EqualFold(a.Name, a.Email) {
		return a.Email
	}
	return a.Name + " <" + a.Email + ">"
}

// Attachment describes an attachment. Middlebird stores metadata only, never the
// file.
type Attachment struct {
	FileName  string `json:"file_name,omitempty"`
	MIMEType  string `json:"mime_type,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	// Inline is true for parts referenced from the HTML body (Content-ID),
	// typically images in signatures.
	Inline bool `json:"inline,omitempty"`
	// ContentID is the part's Content-ID, without angle brackets, which
	// the HTML body uses as cid:<id>.
	ContentID string `json:"content_id,omitempty"`
}

// The system labels the email layer interprets.
const (
	LabelInbox   = messaging.LabelInbox
	LabelUnread  = "UNREAD"
	LabelStarred = "STARRED"
	LabelSent    = "SENT"
	LabelDraft   = messaging.LabelDraft
	LabelTrash   = "TRASH"
	LabelSpam    = "SPAM"
)

// SystemLabels are the provider's own labels, which keep their name as
// their ID.
var SystemLabels = []string{LabelInbox, LabelSent, LabelDraft, LabelStarred, "IMPORTANT", LabelUnread, LabelTrash, LabelSpam,
	"CATEGORY_PERSONAL", "CATEGORY_SOCIAL", "CATEGORY_PROMOTIONS", "CATEGORY_UPDATES", "CATEGORY_FORUMS"}

// OtherTabs are the inbox tabs other than Primary, by their labels.
var OtherTabs = []string{"CATEGORY_PROMOTIONS", "CATEGORY_SOCIAL", "CATEGORY_UPDATES", "CATEGORY_FORUMS"}

// LabelFlags reports whether labels mark a message unread and starred.
func LabelFlags(labels []string) (unread, starred bool) {
	return slices.Contains(labels, LabelUnread), slices.Contains(labels, LabelStarred)
}

// Message is one email.
type Message struct {
	// ID is <thread ID>/<native message ID>.
	ID        string
	ThreadID  string
	AccountID string
	NativeID  string

	From    Address
	To      []Address
	Cc      []Address
	Bcc     []Address
	ReplyTo []Address
	Subject string
	Date    time.Time
	Snippet string
	// Body is the plain-text body: the text/plain part, or the HTML part
	// converted to text when there is none.
	Body string
	// BodyFromHTML is true when Body was converted from HTML.
	BodyFromHTML bool
	// Labels are native label IDs, e.g. INBOX, UNREAD, Label_12.
	Labels      []string
	Unread      bool
	Starred     bool
	Attachments []Attachment

	// RFC 5322 threading headers, kept for replies later.
	MessageIDHeader string
	InReplyTo       string
	References      string
	SizeBytes       int64

	Deleted bool
}

// Thread summarises a conversation of messages.
type Thread struct {
	ID            string
	AccountID     string
	NativeID      string
	Subject       string
	Snippet       string
	FirstMessage  time.Time
	LastMessageAt time.Time
	MessageCount  int
	UnreadCount   int
	Starred       bool
	HasAttachment bool
	Labels        []string // union of message labels
	Participants  []Address
}

// automated matches the local parts of addresses nobody reads: a first
// word such as info or support, a no-reply marker anywhere
// (jobalerts-noreply), or a word ending in alerts, notifications or
// newsletter (jobalerts).
var automated = regexp.MustCompile(`^((no-?reply|do-?not-?reply|notifications?|notify|mailer-daemon|postmaster|bounces?|alerts?|news(letter)?|info|support|hello|team|billing|receipts?|updates?)([+._-][^@]*)?` +
	`|[^@]*(^|[+._-])(no-?reply|do-?not-?reply)([+._-][^@]*)?` +
	`|[^@]*(alerts|notifications|newsletters?)([+._-][^@]*)?)@`)

// ReadsReplies reports whether mail to address reaches someone who reads
// replies: not no-reply, notification, newsletter and similar addresses.
func ReadsReplies(address string) bool { return !automated.MatchString(strings.ToLower(address)) }

// Rules are a mail network's handle rules (messaging.RegisterNetwork): a
// handle is <network>:<address>, which carries its address for linking;
// automated addresses don't read replies.
var Rules = messaging.NetworkRules{
	ReadsReplies: ReadsReplies,
	Identifier: func(address string) (string, string) {
		if e := messaging.NormalizeEmail(address); e != "" {
			return messaging.IdentEmail, e
		}
		return "", ""
	},
}

var aliasRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidAlias reports whether s can be used as an account alias: lowercase
// letters, digits, - and _, starting with a letter or digit, at most 32.
func ValidAlias(s string) bool { return aliasRE.MatchString(s) }

// AccountID builds an account ID, the same way as sources.AccountID.
func AccountID(network, alias string) string { return sources.AccountID(network, alias) }

// ThreadID builds a thread ID.
func ThreadID(accountID, nativeThreadID string) string { return accountID + "/" + nativeThreadID }

// MessageID builds a message ID.
func MessageID(threadID, nativeMessageID string) string { return threadID + "/" + nativeMessageID }

// LabelID builds a label ID.
func LabelID(accountID, nativeLabelID string) string { return accountID + "/" + nativeLabelID }

// ParsedID is a namespaced ID split into its parts. Fields not present in
// the ID are empty.
type ParsedID struct {
	Network, Alias, Thread, Message string
}

// AccountID returns the account part of the ID.
func (p ParsedID) AccountID() string { return AccountID(p.Network, p.Alias) }

// ThreadID returns the thread part of the ID ("" for an account ID).
func (p ParsedID) ThreadID() string {
	if p.Thread == "" {
		return ""
	}
	return ThreadID(p.AccountID(), p.Thread)
}

// ParseID splits an account, thread or message ID.
func ParseID(id string) (ParsedID, error) {
	var p ParsedID
	network, rest, ok := strings.Cut(id, ":")
	if !ok || network == "" {
		return p, fmt.Errorf("ID %q has no network prefix", id)
	}
	parts := strings.Split(rest, "/")
	if len(parts) > 3 || parts[0] == "" {
		return p, fmt.Errorf("ID %q is not of the form %s:<account>[/<thread>[/<message>]]", id, network)
	}
	for _, s := range parts[1:] {
		if s == "" {
			return p, fmt.Errorf("ID %q has an empty part", id)
		}
	}
	p.Network, p.Alias = network, parts[0]
	if len(parts) > 1 {
		p.Thread = parts[1]
	}
	if len(parts) > 2 {
		p.Message = parts[2]
	}
	return p, nil
}
