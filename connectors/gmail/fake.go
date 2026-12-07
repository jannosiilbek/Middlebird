package gmail

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	gm "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
)

// Fake is an in-memory Gmail mailbox, the Gmail API of Middlebird's tests and
// simulator (see Connector.UseFakes): it keeps messages, labels, drafts and
// the history of changes, and answers the calls Middlebird makes. Its Hooks
// are told every message sent (send) and every label change (label, by
// thread).
type Fake struct {
	googlefake.Hooks
	address string
	now     func() time.Time

	mu        sync.Mutex
	msgs      map[string]*gm.Message
	history   []*gm.History
	historyID uint64
	expired   uint64 // History from an ID before this one is gone (see expireHistory)
	pageSize  int
	gets      int
	pages     []string          // the page tokens ListMessages was asked for
	raws      map[string][]byte // raw sources of messages, by ID
	drafts    map[string]string // draft ID → message ID
	seq       int
	labels    []*gm.Label // created with CreateLabel
	sendAs    []*gm.SendAs
}

// NewFake returns an empty fake mailbox of the account address.
func NewFake(address string) *Fake {
	return &Fake{address: address, now: clock.Now, msgs: map[string]*gm.Message{}, historyID: 100, pageSize: listPageSize, raws: map[string][]byte{}, drafts: map[string]string{}}
}

// Mail is a message to put in a fake mailbox (see Fake.AddMail).
type Mail struct {
	// ID is Gmail's message ID; ThreadID files it in a thread (default: a
	// thread of its own).
	ID, ThreadID string
	// From, To and Cc are RFC 5322 address lists, e.g. "Ann <ann@example.com>".
	From, To, Cc string
	Subject      string
	Body         string
	Date         time.Time
	// Labels default to INBOX and UNREAD.
	Labels []string
	// InReplyTo is the Message-ID header of the message this one answers.
	InReplyTo string
}

// AddMail puts m in the mailbox as newly arrived (in the history, so the
// next sync picks it up) and returns its ID.
func (f *Fake) AddMail(m Mail) string {
	if m.ID == "" {
		m.ID = f.nextID("m")
	}
	if m.ThreadID == "" {
		m.ThreadID = "t-" + m.ID
	}
	if m.Labels == nil {
		m.Labels = []string{"INBOX", "UNREAD"}
	}
	if m.Date.IsZero() {
		m.Date = f.now()
	}
	part := plain(m.Body)
	part.Headers = append(hdr("From", m.From, "To", cmp.Or(m.To, f.address), "Cc", m.Cc, "Subject", m.Subject, "Message-ID", "<"+m.ID+"@mail>",
		"In-Reply-To", m.InReplyTo, "Date", m.Date.Format(time.RFC1123Z)), part.Headers...)
	f.add(&gm.Message{Id: m.ID, ThreadId: m.ThreadID, LabelIds: m.Labels, Snippet: clip(m.Body, 100), InternalDate: m.Date.UnixMilli(), Payload: part, SizeEstimate: int64(len(m.Body))})
	return m.ID
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func (f *Fake) labeled(thread string, add, remove []string) {
	f.Wrote(googlefake.Write{Kind: googlefake.WriteLabel, Thread: thread, Add: add, Remove: remove})
}

// sent tells the hooks about the message id, sent from raw.
func (f *Fake) sent(id, thread string, raw []byte) {
	w := googlefake.Write{Kind: googlefake.WriteSend, ID: id, Thread: thread}
	if p, err := email.ParseRaw(raw); err == nil {
		w.To, w.Subject, w.Text = p.Header.Get("To"), p.Header.Get("Subject"), p.Text
	}
	f.Wrote(w)
}

func (f *Fake) add(m *gm.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs[m.Id] = m
	f.historyID++
	f.history = append(f.history, &gm.History{Id: f.historyID, MessagesAdded: []*gm.HistoryMessageAdded{{Message: &gm.Message{Id: m.Id, ThreadId: m.ThreadId}}}})
}

func (f *Fake) relabel(id string, add, remove []string, recordHistory bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.msgs[id]
	f.historyID++
	h := &gm.History{Id: f.historyID}
	ref := &gm.Message{Id: id, ThreadId: m.ThreadId}
	if len(add) > 0 {
		m.LabelIds = append(m.LabelIds, add...)
		h.LabelsAdded = []*gm.HistoryLabelAdded{{Message: ref, LabelIds: add}}
	}
	if len(remove) > 0 {
		var keep []string
		for _, l := range m.LabelIds {
			if !slices.Contains(remove, l) {
				keep = append(keep, l)
			}
		}
		m.LabelIds = keep
		h.LabelsRemoved = []*gm.HistoryLabelRemoved{{Message: ref, LabelIds: remove}}
	}
	if recordHistory {
		f.history = append(f.history, h)
	}
}

func (f *Fake) remove(id string, recordHistory bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.msgs[id]
	delete(f.msgs, id)
	f.historyID++
	if recordHistory {
		f.history = append(f.history, &gm.History{Id: f.historyID, MessagesDeleted: []*gm.HistoryMessageDeleted{{Message: &gm.Message{Id: id, ThreadId: m.ThreadId}}}})
	}
}

// expireHistory drops the mailbox's change history, as Gmail does after
// about a week: History from any ID handed out so far fails with a 404.
func (f *Fake) expireHistory() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.historyID++
	f.expired = f.historyID
}

// Profile implements the Gmail API (api).
func (f *Fake) Profile(context.Context) (*gm.Profile, error) {
	if err := f.Check("Profile"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return &gm.Profile{EmailAddress: f.address, HistoryId: f.historyID, MessagesTotal: int64(len(f.msgs))}, nil
}

// Labels implements the Gmail API (api).
func (f *Fake) Labels(context.Context) ([]*gm.Label, error) {
	if err := f.Check("Labels"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*gm.Label{{Id: "INBOX", Name: "INBOX", Type: "system"}, {Id: "UNREAD", Name: "UNREAD", Type: "system"}}, f.labels...), nil
}

func (f *Fake) sorted(q string) []*gm.Message {
	var after int64
	if strings.HasPrefix(q, "after:") {
		after, _ = strconv.ParseInt(strings.TrimPrefix(q, "after:"), 10, 64)
	}
	var out []*gm.Message
	for _, m := range f.msgs {
		if m.InternalDate/1000 > after {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].InternalDate == out[j].InternalDate {
			return out[i].Id < out[j].Id
		}
		return out[i].InternalDate > out[j].InternalDate
	})
	return out
}

// ListMessages implements the Gmail API (api). Like Gmail's (without
// includeSpamTrash), it lists no spam or trash.
func (f *Fake) ListMessages(_ context.Context, q, page string, limit int) (*gm.ListMessagesResponse, error) {
	if err := f.Check("ListMessages"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	all := slices.DeleteFunc(f.sorted(q), func(m *gm.Message) bool {
		return slices.Contains(m.LabelIds, email.LabelSpam) || slices.Contains(m.LabelIds, email.LabelTrash)
	})
	f.pages = append(f.pages, page)
	start, _ := strconv.Atoi(page)
	if start < 0 || start > len(all) {
		return nil, notFound
	}
	end := min(start+min(limit, f.pageSize), len(all))
	resp := &gm.ListMessagesResponse{}
	for _, m := range all[start:end] {
		resp.Messages = append(resp.Messages, &gm.Message{Id: m.Id, ThreadId: m.ThreadId})
	}
	if end < len(all) {
		resp.NextPageToken = strconv.Itoa(end)
	}
	return resp, nil
}

var notFound = googlefake.ErrNotFound

// GetMessage implements the Gmail API (api).
func (f *Fake) GetMessage(_ context.Context, id, format string) (*gm.Message, error) {
	if err := f.Check("GetMessage"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	m, ok := f.msgs[id]
	if !ok {
		return nil, notFound
	}
	if format == "raw" {
		if raw, ok := f.raws[id]; ok {
			return &gm.Message{Id: id, Raw: base64.URLEncoding.EncodeToString(raw)}, nil
		}
		return &gm.Message{Id: id, Raw: b64("Subject: raw\r\n\r\nbody")}, nil
	}
	cp := *m
	cp.LabelIds = append([]string(nil), m.LabelIds...)
	return &cp, nil
}

// Attachment implements the Gmail API (api).
func (f *Fake) Attachment(context.Context, string, string) ([]byte, error) {
	if err := f.Check("Attachment"); err != nil {
		return nil, err
	}
	return nil, notFound
}

// History implements the Gmail API (api).
func (f *Fake) History(_ context.Context, start uint64, _ string) (*gm.ListHistoryResponse, error) {
	if err := f.Check("History"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if start < f.expired {
		return nil, googlefake.Error(googlefake.NotFound, "Requested entity was not found.")
	}
	resp := &gm.ListHistoryResponse{HistoryId: f.historyID}
	for _, h := range f.history {
		if h.Id > start {
			resp.History = append(resp.History, h)
		}
	}
	return resp, nil
}

// ListThreads implements the Gmail API (api).
func (f *Fake) ListThreads(_ context.Context, q string, _ int64, _ string) (*gm.ListThreadsResponse, error) {
	if err := f.Check("ListThreads"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	resp := &gm.ListThreadsResponse{}
	seen := map[string]bool{}
	for _, m := range f.sorted("") {
		if strings.Contains(strings.ToLower(headerMap(m.Payload.Headers).get("Subject")), strings.ToLower(q)) && !seen[m.ThreadId] {
			seen[m.ThreadId] = true
			resp.Threads = append(resp.Threads, &gm.Thread{Id: m.ThreadId, Snippet: m.Snippet})
		}
	}
	return resp, nil
}

// GetThread implements the Gmail API (api).
func (f *Fake) GetThread(_ context.Context, id, _ string, _ ...string) (*gm.Thread, error) {
	if err := f.Check("GetThread"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	t := &gm.Thread{Id: id}
	for _, m := range f.sorted("") {
		if m.ThreadId == id {
			t.Messages = append([]*gm.Message{m}, t.Messages...)
		}
	}
	if len(t.Messages) == 0 {
		return nil, notFound
	}
	return t, nil
}

// fromRaw builds the message Gmail would store for an uploaded raw email;
// one that does not parse fails as Gmail fails it, with a 400.
func (f *Fake) fromRaw(id, thread string, raw []byte, labels ...string) (*gm.Message, error) {
	p, err := email.ParseRaw(raw)
	if err != nil {
		return nil, &googleapi.Error{Code: http.StatusBadRequest, Message: "Invalid raw message: " + err.Error(), Errors: []googleapi.ErrorItem{{Reason: "invalidArgument"}}}
	}
	payload := &gm.MessagePart{MimeType: "multipart/mixed", Parts: []*gm.MessagePart{plain(p.Text)}}
	for i, a := range p.Attachments {
		payload.Parts = append(payload.Parts, &gm.MessagePart{MimeType: a.MIMEType, Filename: a.FileName,
			Headers: hdr("Content-Disposition", "attachment"), Body: &gm.MessagePartBody{AttachmentId: fmt.Sprint("A", i), Size: int64(len(a.Data))}})
	}
	payload.Headers = hdr("From", cmp.Or(p.Header.Get("From"), "Me <"+f.address+">"), "To", p.Header.Get("To"), "Cc", p.Header.Get("Cc"), "Bcc", p.Header.Get("Bcc"),
		"Subject", p.Header.Get("Subject"), "Message-ID", "<"+id+"@mail>", "In-Reply-To", p.Header.Get("In-Reply-To"), "References", p.Header.Get("References"))
	if thread == "" {
		thread = "t-" + id
	}
	f.mu.Lock()
	f.raws[id] = raw
	f.mu.Unlock()
	return &gm.Message{Id: id, ThreadId: thread, LabelIds: labels, InternalDate: f.now().UnixMilli(), Payload: payload}, nil
}

func (f *Fake) nextID(prefix string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	return fmt.Sprint(prefix, f.seq)
}

// Send implements the Gmail API (api).
func (f *Fake) Send(_ context.Context, raw []byte, thread string) (*gm.Message, error) {
	if err := f.Check("Send"); err != nil {
		return nil, err
	}
	m, err := f.fromRaw(f.nextID("s"), thread, raw, "SENT")
	if err != nil {
		return nil, err
	}
	f.add(m)
	f.sent(m.Id, m.ThreadId, raw)
	return &gm.Message{Id: m.Id, ThreadId: m.ThreadId}, nil
}

// CreateDraft implements the Gmail API (api).
func (f *Fake) CreateDraft(_ context.Context, raw []byte, thread string) (*gm.Draft, error) {
	if err := f.Check("CreateDraft"); err != nil {
		return nil, err
	}
	m, err := f.fromRaw(f.nextID("d"), thread, raw, "DRAFT")
	if err != nil {
		return nil, err
	}
	f.add(m)
	id := f.nextID("r")
	f.mu.Lock()
	f.drafts[id] = m.Id
	f.mu.Unlock()
	return &gm.Draft{Id: id, Message: &gm.Message{Id: m.Id}}, nil
}

// UpdateDraft implements the Gmail API (api).
func (f *Fake) UpdateDraft(_ context.Context, draftID string, raw []byte, thread string) (*gm.Draft, error) {
	if err := f.Check("UpdateDraft"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	old, ok := f.drafts[draftID]
	f.mu.Unlock()
	if !ok {
		return nil, notFound
	}
	m, err := f.fromRaw(f.nextID("d"), thread, raw, "DRAFT")
	if err != nil {
		return nil, err
	}
	f.remove(old, true)
	f.add(m)
	f.mu.Lock()
	f.drafts[draftID] = m.Id
	f.mu.Unlock()
	return &gm.Draft{Id: draftID, Message: &gm.Message{Id: m.Id}}, nil
}

// DeleteDraft implements the Gmail API (api).
func (f *Fake) DeleteDraft(_ context.Context, draftID string) error {
	if err := f.Check("DeleteDraft"); err != nil {
		return err
	}
	f.mu.Lock()
	old, ok := f.drafts[draftID]
	delete(f.drafts, draftID)
	f.mu.Unlock()
	if !ok {
		return notFound
	}
	f.remove(old, true)
	return nil
}

// SendDraft implements the Gmail API (api). As Gmail does, it sends the
// draft as a new message, with an ID of its own, and deletes the draft.
func (f *Fake) SendDraft(_ context.Context, draftID string) (*gm.Message, error) {
	if err := f.Check("SendDraft"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	old, ok := f.drafts[draftID]
	delete(f.drafts, draftID)
	f.mu.Unlock()
	if !ok {
		return nil, notFound
	}
	f.mu.Lock()
	thread, raw := f.msgs[old].ThreadId, f.raws[old]
	f.mu.Unlock()
	m, err := f.fromRaw(f.nextID("s"), thread, raw, "SENT")
	if err != nil {
		return nil, err
	}
	f.remove(old, true)
	f.add(m)
	f.sent(m.Id, m.ThreadId, raw)
	return &gm.Message{Id: m.Id, ThreadId: m.ThreadId}, nil
}

// ListDrafts implements the Gmail API (api).
func (f *Fake) ListDrafts(_ context.Context, page string, limit int) (*gm.ListDraftsResponse, error) {
	if err := f.Check("ListDrafts"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	r := &gm.ListDraftsResponse{}
	var keys []string
	for k := range f.drafts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	start, _ := strconv.Atoi(page)
	if start < 0 || start > len(keys) {
		return nil, notFound
	}
	end := min(len(keys), start+limit)
	for _, d := range keys[start:end] {
		m := f.msgs[f.drafts[d]]
		r.Drafts = append(r.Drafts, &gm.Draft{Id: d, Message: &gm.Message{Id: m.Id, ThreadId: m.ThreadId}})
	}
	if end < len(keys) {
		r.NextPageToken = strconv.Itoa(end)
	}
	return r, nil
}

// AddLabel adds one existing label to the specified messages in the fake mailbox.
func (f *Fake) AddLabel(ctx context.Context, ids []string, label string) error {
	for _, id := range ids {
		if err := f.ModifyMessage(ctx, id, []string{label}, nil); err != nil {
			return err
		}
	}
	return nil
}

// ModifyMessage implements the Gmail API (api).
func (f *Fake) ModifyMessage(_ context.Context, id string, add, remove []string) error {
	if err := f.Check("ModifyMessage"); err != nil {
		return err
	}
	f.mu.Lock()
	m, ok := f.msgs[id]
	f.mu.Unlock()
	if !ok {
		return notFound
	}
	thread := m.ThreadId
	f.relabel(id, add, remove, true)
	f.labeled(thread, add, remove)
	return nil
}

// ModifyThread implements the Gmail API (api).
func (f *Fake) ModifyThread(_ context.Context, id string, add, remove []string) error {
	if err := f.Check("ModifyThread"); err != nil {
		return err
	}
	f.mu.Lock()
	var ids []string
	for _, m := range f.msgs {
		if m.ThreadId == id {
			ids = append(ids, m.Id)
		}
	}
	f.mu.Unlock()
	if len(ids) == 0 {
		return notFound
	}
	defer f.labeled(id, add, remove)
	for _, mid := range ids {
		f.relabel(mid, add, remove, true)
	}
	return nil
}

// Trash implements the Gmail API (api).
func (f *Fake) Trash(ctx context.Context, thread, message string, trash bool) error {
	add, remove := []string{"TRASH"}, []string(nil)
	if !trash {
		add, remove = nil, add
	}
	if message != "" {
		return f.ModifyMessage(ctx, message, add, remove)
	}
	return f.ModifyThread(ctx, thread, add, remove)
}

// CreateLabel implements the Gmail API (api).
func (f *Fake) CreateLabel(_ context.Context, name string) (*gm.Label, error) {
	if err := f.Check("CreateLabel"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	l := &gm.Label{Id: fmt.Sprint("Label_n", f.seq), Name: name, Type: "user"}
	f.labels = append(f.labels, l)
	return l, nil
}

// SendAs implements the Gmail API (api).
func (f *Fake) SendAs(context.Context) ([]*gm.SendAs, error) {
	if err := f.Check("SendAs"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sendAs, nil
}

func b64(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) }

// hdr builds headers from name, value pairs.
func hdr(kv ...string) []*gm.MessagePartHeader {
	var out []*gm.MessagePartHeader
	for i := 0; i+1 < len(kv); i += 2 {
		out = append(out, &gm.MessagePartHeader{Name: kv[i], Value: kv[i+1]})
	}
	return out
}

func textPart(mime, body string) *gm.MessagePart {
	return &gm.MessagePart{MimeType: mime, Headers: hdr("Content-Type", mime+"; charset=utf-8"), Body: &gm.MessagePartBody{Data: b64(body), Size: int64(len(body))}}
}

func plain(body string) *gm.MessagePart { return textPart("text/plain", body) }
