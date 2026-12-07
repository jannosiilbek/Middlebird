package gmail

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	gm "google.golang.org/api/gmail/v1"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/google"
)

// api is the part of the Gmail API Middlebird uses. The real implementation is
// rate-limited and retries throttling; tests use a fake.
type api interface {
	Profile(ctx context.Context) (*gm.Profile, error)
	Labels(ctx context.Context) ([]*gm.Label, error)
	ListMessages(ctx context.Context, q, pageToken string, limit int) (*gm.ListMessagesResponse, error)
	GetMessage(ctx context.Context, id, format string) (*gm.Message, error)
	Attachment(ctx context.Context, messageID, attachmentID string) ([]byte, error)
	History(ctx context.Context, startHistoryID uint64, pageToken string) (*gm.ListHistoryResponse, error)
	ListThreads(ctx context.Context, q string, maxResults int64, pageToken string) (*gm.ListThreadsResponse, error)
	GetThread(ctx context.Context, id, format string, metadataHeaders ...string) (*gm.Thread, error)

	// Writes. raw is an RFC 822 message; threadID files it in a thread.
	Send(ctx context.Context, raw []byte, threadID string) (*gm.Message, error)
	CreateDraft(ctx context.Context, raw []byte, threadID string) (*gm.Draft, error)
	UpdateDraft(ctx context.Context, draftID string, raw []byte, threadID string) (*gm.Draft, error)
	DeleteDraft(ctx context.Context, draftID string) error
	SendDraft(ctx context.Context, draftID string) (*gm.Message, error)
	ListDrafts(ctx context.Context, pageToken string, limit int) (*gm.ListDraftsResponse, error)
	AddLabel(ctx context.Context, ids []string, label string) error
	ModifyMessage(ctx context.Context, id string, add, remove []string) error
	ModifyThread(ctx context.Context, id string, add, remove []string) error
	Trash(ctx context.Context, threadID, messageID string, trash bool) error
	CreateLabel(ctx context.Context, name string) (*gm.Label, error)
	// SendAs lists the addresses the account can send from, with signatures.
	SendAs(ctx context.Context) ([]*gm.SendAs, error)
}

// Quota units per call (https://developers.google.com/workspace/gmail/api/reference/quota).
const (
	unitsProfile   = 1
	unitsLabels    = 1
	unitsList      = 5
	unitsGet       = 20
	unitsHistory   = 2
	unitsThreads   = 10
	unitsGetThread = 40
	unitsSend      = 100
	unitsDraft     = 15 // create 10, update 15, delete 10
	unitsDrafts    = 5
	unitsModify    = 10 // messages 5, threads 10; trash likewise

	// Reserve headroom under the published 6,000 units/minute per user/project.
	unitsPerSecond = 50
	unitsBurst     = 120 // one full thread read

	listPageSize = 500
)

// pace is how every call of one account is paced (see google.Pace).
var pace = google.Pace(unitsPerSecond, unitsBurst)

// messageFields limits messages.get responses to what Middlebird indexes.
const messageFields = "id,threadId,labelIds,snippet,internalDate,sizeEstimate,payload"

type gmailAPI struct {
	svc  *gm.Service
	pace *connector.Pacer
}

func newGmailAPI(ctx context.Context, _ google.Account, hc *http.Client, p *connector.Pacer) (api, error) {
	svc, err := gm.NewService(ctx, option.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &gmailAPI{svc: svc, pace: p}, nil
}

func (a *gmailAPI) Profile(ctx context.Context) (*gm.Profile, error) {
	return google.Call(ctx, a.pace, unitsProfile, func() (*gm.Profile, error) { return a.svc.Users.GetProfile("me").Context(ctx).Do() })
}

func (a *gmailAPI) Labels(ctx context.Context) ([]*gm.Label, error) {
	r, err := google.Call(ctx, a.pace, unitsLabels, func() (*gm.ListLabelsResponse, error) { return a.svc.Users.Labels.List("me").Context(ctx).Do() })
	if err != nil {
		return nil, err
	}
	return r.Labels, nil
}

func (a *gmailAPI) ListMessages(ctx context.Context, q, pageToken string, limit int) (*gm.ListMessagesResponse, error) {
	return google.Call(ctx, a.pace, unitsList, func() (*gm.ListMessagesResponse, error) {
		c := a.svc.Users.Messages.List("me").MaxResults(int64(limit)).Fields("messages(id,threadId),nextPageToken").Context(ctx)
		if q != "" {
			c = c.Q(q)
		}
		if pageToken != "" {
			c = c.PageToken(pageToken)
		}
		return c.Do()
	})
}

func readUnits(base int, format string) int {
	switch format {
	case "minimal", "metadata":
		return base
	default:
		return base * 3
	}
}

func (a *gmailAPI) GetMessage(ctx context.Context, id, format string) (*gm.Message, error) {
	return google.Call(ctx, a.pace, readUnits(unitsGet, format), func() (*gm.Message, error) {
		c := a.svc.Users.Messages.Get("me", id).Format(format).Context(ctx)
		if format == "full" {
			c = c.Fields(messageFields)
		}
		return c.Do()
	})
}

func (a *gmailAPI) Attachment(ctx context.Context, messageID, attachmentID string) ([]byte, error) {
	r, err := google.Call(ctx, a.pace, unitsGet, func() (*gm.MessagePartBody, error) {
		return a.svc.Users.Messages.Attachments.Get("me", messageID, attachmentID).Context(ctx).Do()
	})
	if err != nil {
		return nil, err
	}
	return decodeData(r.Data)
}

func (a *gmailAPI) History(ctx context.Context, start uint64, pageToken string) (*gm.ListHistoryResponse, error) {
	return google.Call(ctx, a.pace, unitsHistory, func() (*gm.ListHistoryResponse, error) {
		c := a.svc.Users.History.List("me").StartHistoryId(start).MaxResults(500).Context(ctx)
		if pageToken != "" {
			c = c.PageToken(pageToken)
		}
		return c.Do()
	})
}

func (a *gmailAPI) ListThreads(ctx context.Context, q string, maxResults int64, pageToken string) (*gm.ListThreadsResponse, error) {
	return google.Call(ctx, a.pace, unitsThreads, func() (*gm.ListThreadsResponse, error) {
		c := a.svc.Users.Threads.List("me").Q(q).MaxResults(maxResults).Context(ctx)
		if pageToken != "" {
			c = c.PageToken(pageToken)
		}
		return c.Do()
	})
}

func (a *gmailAPI) GetThread(ctx context.Context, id, format string, headers ...string) (*gm.Thread, error) {
	return google.Call(ctx, a.pace, readUnits(unitsGetThread, format), func() (*gm.Thread, error) {
		c := a.svc.Users.Threads.Get("me", id).Format(format).Context(ctx)
		if len(headers) > 0 {
			c = c.MetadataHeaders(headers...)
		}
		return c.Do()
	})
}

// Sends are not retried: after a server error the email may have gone out.
func (a *gmailAPI) Send(ctx context.Context, raw []byte, threadID string) (*gm.Message, error) {
	return connector.Paced(ctx, a.pace, unitsSend, func() (*gm.Message, error) {
		return a.svc.Users.Messages.Send("me", &gm.Message{ThreadId: threadID}).Media(bytes.NewReader(raw), rfc822).Context(ctx).Do()
	})
}

// rfc822 uploads raw messages as media, which allows up to 35 MB.
var rfc822 = googleapi.ContentType("message/rfc822")

func (a *gmailAPI) CreateDraft(ctx context.Context, raw []byte, threadID string) (*gm.Draft, error) {
	return google.Call(ctx, a.pace, unitsDraft, func() (*gm.Draft, error) {
		return a.svc.Users.Drafts.Create("me", &gm.Draft{Message: &gm.Message{ThreadId: threadID}}).Media(bytes.NewReader(raw), rfc822).Context(ctx).Do()
	})
}

func (a *gmailAPI) UpdateDraft(ctx context.Context, draftID string, raw []byte, threadID string) (*gm.Draft, error) {
	return google.Call(ctx, a.pace, unitsDraft, func() (*gm.Draft, error) {
		return a.svc.Users.Drafts.Update("me", draftID, &gm.Draft{Id: draftID, Message: &gm.Message{ThreadId: threadID}}).Media(bytes.NewReader(raw), rfc822).Context(ctx).Do()
	})
}

func (a *gmailAPI) DeleteDraft(ctx context.Context, draftID string) error {
	_, err := google.Call(ctx, a.pace, unitsDraft, func() (struct{}, error) {
		return struct{}{}, a.svc.Users.Drafts.Delete("me", draftID).Context(ctx).Do()
	})
	return err
}

func (a *gmailAPI) SendDraft(ctx context.Context, draftID string) (*gm.Message, error) {
	return connector.Paced(ctx, a.pace, unitsSend, func() (*gm.Message, error) {
		return a.svc.Users.Drafts.Send("me", &gm.Draft{Id: draftID}).Context(ctx).Do()
	})
}

func (a *gmailAPI) ListDrafts(ctx context.Context, pageToken string, limit int) (*gm.ListDraftsResponse, error) {
	return google.Call(ctx, a.pace, unitsDrafts, func() (*gm.ListDraftsResponse, error) {
		c := a.svc.Users.Drafts.List("me").MaxResults(int64(limit)).Fields("drafts(id,message(id,threadId)),nextPageToken").Context(ctx)
		if pageToken != "" {
			c = c.PageToken(pageToken)
		}
		return c.Do()
	})
}

func (a *gmailAPI) AddLabel(ctx context.Context, ids []string, label string) error {
	_, err := google.Call(ctx, a.pace, 50, func() (struct{}, error) {
		return struct{}{}, a.svc.Users.Messages.BatchModify("me", &gm.BatchModifyMessagesRequest{Ids: ids, AddLabelIds: []string{label}}).Context(ctx).Do()
	})
	return err
}

func (a *gmailAPI) ModifyMessage(ctx context.Context, id string, add, remove []string) error {
	_, err := google.Call(ctx, a.pace, unitsModify, func() (*gm.Message, error) {
		return a.svc.Users.Messages.Modify("me", id, &gm.ModifyMessageRequest{AddLabelIds: add, RemoveLabelIds: remove}).Fields("id").Context(ctx).Do()
	})
	return err
}

func (a *gmailAPI) ModifyThread(ctx context.Context, id string, add, remove []string) error {
	_, err := google.Call(ctx, a.pace, unitsModify, func() (*gm.Thread, error) {
		return a.svc.Users.Threads.Modify("me", id, &gm.ModifyThreadRequest{AddLabelIds: add, RemoveLabelIds: remove}).Fields("id").Context(ctx).Do()
	})
	return err
}

// Trash moves a thread (messageID "") or one message to or out of the trash.
func (a *gmailAPI) Trash(ctx context.Context, threadID, messageID string, trash bool) error {
	_, err := google.Call(ctx, a.pace, 20, func() (struct{}, error) {
		var err error
		switch {
		case messageID != "" && trash:
			_, err = a.svc.Users.Messages.Trash("me", messageID).Fields("id").Context(ctx).Do()
		case messageID != "":
			_, err = a.svc.Users.Messages.Untrash("me", messageID).Fields("id").Context(ctx).Do()
		case trash:
			_, err = a.svc.Users.Threads.Trash("me", threadID).Fields("id").Context(ctx).Do()
		default:
			_, err = a.svc.Users.Threads.Untrash("me", threadID).Fields("id").Context(ctx).Do()
		}
		return struct{}{}, err
	})
	return err
}

func (a *gmailAPI) CreateLabel(ctx context.Context, name string) (*gm.Label, error) {
	return google.Call(ctx, a.pace, unitsDraft, func() (*gm.Label, error) {
		return a.svc.Users.Labels.Create("me", &gm.Label{Name: name, LabelListVisibility: "labelShow", MessageListVisibility: "show"}).Context(ctx).Do()
	})
}

func (a *gmailAPI) SendAs(ctx context.Context) ([]*gm.SendAs, error) {
	r, err := google.Call(ctx, a.pace, unitsLabels, func() (*gm.ListSendAsResponse, error) {
		return a.svc.Users.Settings.SendAs.List("me").Context(ctx).Do()
	})
	if err != nil {
		return nil, err
	}
	return r.SendAs, nil
}

// decodeData decodes Gmail's base64url body data, padded or not.
func decodeData(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}
