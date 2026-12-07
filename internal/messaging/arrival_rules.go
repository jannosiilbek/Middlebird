package messaging

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	netmail "net/mail"
	"path"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/text/cases"
)

const arrivalRulesSchema = `
ALTER TABLE inbox_arrivals ADD COLUMN rule_facts TEXT;
ALTER TABLE inbox_subscriptions ADD COLUMN rules TEXT NOT NULL DEFAULT '{}';
ALTER TABLE inbox_subscriptions ADD COLUMN event_name TEXT NOT NULL DEFAULT 'inbox.message.created';
CREATE TABLE inbox_tag_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, message_seq INTEGER NOT NULL, owner TEXT NOT NULL,
 observed INTEGER NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)),
 event_id TEXT NOT NULL UNIQUE DEFAULT (lower(hex(randomblob(16)))), tag_ids TEXT NOT NULL
);
CREATE INDEX inbox_tag_owner ON inbox_tag_events(owner,seq);
CREATE INDEX inbox_tag_message ON inbox_tag_events(message_seq);
CREATE TRIGGER inbox_tag_delete AFTER DELETE ON messages BEGIN DELETE FROM inbox_tag_events WHERE message_seq=OLD.seq; END;
CREATE TABLE inbox_tag_checkpoint(account TEXT NOT NULL, owner TEXT NOT NULL, history TEXT NOT NULL, PRIMARY KEY(account,owner));
`

// ArrivalRules restrict receipt matching to immutable envelope facts captured at ingestion.
type ArrivalRules struct {
	SenderDomain    string `json:"sender_domain,omitempty" jsonschema:"Exact domain of the From address. Subdomains do not match."`
	SubjectContains string `json:"subject_contains,omitempty" jsonschema:"Case-insensitive literal substring of the subject."`
	HasAttachment   *bool  `json:"has_attachment,omitempty" jsonschema:"Presence of any non-inline attachment."`
	AttachmentType  string `json:"attachment_type,omitempty" jsonschema:"One exact MIME type or final filename extension including the dot, such as application/pdf or .pdf."`
}

var extensionType = regexp.MustCompile(`^\.[a-z0-9][a-z0-9_+-]{0,31}$`)
var exactMIME = regexp.MustCompile(`^[a-z0-9][a-z0-9!#$&^_.+-]*/[a-z0-9][a-z0-9!#$&^_.+-]*$`)

func domainName(s string) (string, error) {
	s = strings.TrimSuffix(strings.TrimSpace(s), ".")
	if s == "" || strings.ContainsAny(s, "@/:*[]") {
		return "", errors.New("invalid sender domain")
	}
	ascii, err := idna.Lookup.ToASCII(s)
	if err != nil || len(ascii) > 253 {
		return "", errors.New("invalid sender domain")
	}
	for _, label := range strings.Split(ascii, ".") {
		if len(label) == 0 || len(label) > 63 {
			return "", errors.New("invalid sender domain")
		}
	}
	return strings.ToLower(ascii), nil
}

// Normalize validates account capabilities and returns the canonical rule identity.
func (r ArrivalRules) Normalize(account string) (ArrivalRules, error) {
	if r == (ArrivalRules{}) {
		return r, nil
	}
	if !SupportsMailEnvelope(account) {
		return r, errors.New("account does not support mail envelope filters")
	}
	var err error
	if r.SenderDomain != "" {
		r.SenderDomain, err = domainName(r.SenderDomain)
		if err != nil {
			return r, err
		}
	}
	if r.SubjectContains != "" {
		r.SubjectContains = cases.Fold().String(strings.TrimSpace(r.SubjectContains))
		if r.SubjectContains == "" || len(r.SubjectContains) > 256 {
			return r, errors.New("subject_contains must contain 1 to 256 bytes")
		}
	}
	if r.AttachmentType != "" {
		r.AttachmentType = strings.ToLower(strings.TrimSpace(r.AttachmentType))
		if len(r.AttachmentType) > 127 || (!extensionType.MatchString(r.AttachmentType) && !exactMIME.MatchString(r.AttachmentType)) {
			return r, errors.New("attachment_type must be an exact MIME type or final extension")
		}
		if r.HasAttachment != nil && !*r.HasAttachment {
			return r, errors.New("attachment_type conflicts with has_attachment=false")
		}
	}
	return r, nil
}

// SupportsMailEnvelope reports whether this account indexes structured sender, subject and attachment metadata.
func SupportsMailEnvelope(account string) bool { return NetworkOf(account) == "gmail" }

type arrivalFacts struct {
	Domain        string   `json:"domain"`
	Subject       string   `json:"subject"`
	HasAttachment bool     `json:"has_attachment"`
	Types         []string `json:"types"`
}

func (b *Batch) snapshotFacts(ctx context.Context, id string, seq int64) error {
	var from, subject, raw string
	err := b.tx.QueryRowContext(ctx, "SELECT from_email,subject,attachments FROM email_messages WHERE id=?", id).Scan(&from, &subject, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	f := arrivalFacts{Subject: cases.Fold().String(subject)}
	addr, err := netmail.ParseAddress(from)
	if err == nil && addr.Name == "" && addr.Address == from {
		if i := strings.LastIndexByte(addr.Address, '@'); i >= 0 {
			f.Domain, _ = domainName(addr.Address[i+1:])
		}
	}
	var atts []struct {
		FileName string `json:"file_name"`
		MIME     string `json:"mime_type"`
		Inline   bool   `json:"inline"`
	}
	if err = json.Unmarshal([]byte(raw), &atts); err != nil {
		return err
	}
	for _, a := range atts {
		if a.Inline {
			continue
		}
		f.HasAttachment = true
		if mt, _, e := mime.ParseMediaType(a.MIME); e == nil && exactMIME.MatchString(mt) {
			f.Types = append(f.Types, mt)
		}
		if ext := strings.ToLower(path.Ext(a.FileName)); extensionType.MatchString(ext) {
			f.Types = append(f.Types, ext)
		}
	}
	slices.Sort(f.Types)
	f.Types = slices.Compact(f.Types)
	data, err := json.Marshal(f)
	if err != nil {
		return err
	}
	_, err = b.tx.ExecContext(ctx, "UPDATE inbox_arrivals SET rule_facts=? WHERE seq=?", string(data), seq)
	return err
}
