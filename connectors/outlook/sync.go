package outlook

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

type deltaSource interface {
	Delta(context.Context, string, string, time.Time) (deltaPage, error)
}

const (
	baselineWindow   = 30 * 24 * time.Hour
	pagesPerFolder   = 4
	filteredDeltaCap = 5000
)

type folderCheckpoint struct {
	Link string `json:"link,omitempty"`
	// Window stays fixed for the lifetime of a Graph delta token.
	Window time.Time `json:"window,omitempty"`
	// LiveAfter stays at the baseline start once live. A later delta can
	// contain a message received before several already-completed polls.
	LiveAfter    time.Time `json:"live_after,omitempty"`
	BaselineRows int       `json:"baseline_rows,omitempty"`
}

type mailboxCheckpoint struct {
	Owner   string                      `json:"owner"`
	Folders map[string]folderCheckpoint `json:"folders"`
}

type trackedFolder struct{ name, label, other string }

var trackedFolders = [...]trackedFolder{{"inbox", email.LabelInbox, email.LabelSent}, {"sentitems", email.LabelSent, email.LabelInbox}}

// syncMailbox gives both folders a bounded turn. Every page commits its
// effects and opaque continuation together. A 429 pauses the whole mailbox.
func syncMailbox(ctx context.Context, store *email.Store, account email.Account, owner string, graph deltaSource) (bool, error) {
	if owner == "" || account.Network != "outlook" || !email.ValidAlias(account.Alias) || account.ID != email.AccountID("outlook", account.Alias) {
		return false, errors.New("invalid Outlook mailbox identity")
	}
	if err := store.EnsureSync(ctx, account.ID, clock.Now().Add(-baselineWindow)); err != nil {
		return false, err
	}
	state, _, err := store.Sync(ctx, account.ID)
	if err != nil {
		return false, err
	}
	raw := state.ChangeCursor
	cp := mailboxCheckpoint{Owner: owner, Folders: map[string]folderCheckpoint{}}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cp); err != nil || cp.Owner != owner || cp.Folders == nil {
			return false, errors.New("the Outlook mailbox delta checkpoint does not match this account")
		}
	}
	var done, failed [len(trackedFolders)]bool
	for range pagesPerFolder {
		for i, folder := range trackedFolders {
			if done[i] || failed[i] {
				continue
			}
			var pageErr error
			done[i], pageErr = syncFolderPage(ctx, store, account, graph, folder, &cp, &raw)
			if pageErr != nil {
				if _, limited := connector.AsLimited(pageErr); limited || ctx.Err() != nil {
					return false, pageErr
				}
				err = errors.Join(err, pageErr)
				failed[i] = true
			}
		}
	}
	return done[0] && done[1], err
}

func syncFolderPage(ctx context.Context, store *email.Store, account email.Account, graph deltaSource, folder trackedFolder, cp *mailboxCheckpoint, raw *string) (bool, error) {
	before := cp.Folders[folder.name]
	now := clock.Now().UTC()
	st := before
	if st.Window.IsZero() {
		st.Window = now.Add(-baselineWindow)
	}
	page, err := graph.Delta(ctx, folder.name, st.Link, st.Window)
	reset := errors.Is(err, errDeltaExpired) && st.Link != ""
	if err != nil && !reset {
		return false, err
	}
	if !reset && ((page.NextLink == "") == (page.DeltaLink == "") || (page.NextLink != "" && page.NextLink == st.Link)) {
		return false, errors.New("invalid Outlook delta page continuation")
	}
	baseline := st.LiveAfter.IsZero()
	completed := !reset && page.DeltaLink != ""
	var nextCursor string
	err = store.Batch(ctx, func(b *email.Batch) error {
		if reset {
			st = folderCheckpoint{}
			if err := b.ClearFolderSeen(ctx, account.ID, folder.label); err != nil {
				return err
			}
		} else {
			for _, row := range page.Messages {
				if row.ID == "" {
					return errors.New("an Outlook delta message has no immutable ID")
				}
				if row.Removed {
					if err := b.RemoveFolderSnapshot(ctx, account.ID, row.ID, folder.label, folder.other); err != nil {
						return err
					}
					continue
				}
				if row.ConversationID == "" {
					return errors.New("an Outlook delta message has no conversation ID")
				}
				msg := folderMessage(account, folder.label, row)
				first, err := b.PutFolderSnapshot(ctx, msg, folder.other)
				if err != nil {
					return err
				}
				if baseline {
					st.BaselineRows++
					if err := b.MarkFolderSeen(ctx, account.ID, folder.label, row.ID); err != nil {
						return err
					}
				} else if first && folder.label == email.LabelInbox && !row.IsDraft && row.From.Email != "" && !row.ReceivedAt.Before(st.LiveAfter) {
					if err := b.RecordArrival(ctx, msg.ID, messaging.EmailHandle(ID, account.Address)); err != nil {
						return err
					}
				}
			}
			st.Link = page.NextLink
			if completed {
				if baseline {
					if err := b.FinishFolderBaseline(ctx, account.ID, folder.label, folder.other, st.Window.UnixMilli(), st.BaselineRows >= filteredDeltaCap); err != nil {
						return err
					}
					// Keep the start of this baseline as the live cutoff across polls.
					st.LiveAfter = st.Window.Add(baselineWindow)
				}
				st.Link = page.DeltaLink
			}
		}
		cp.Folders[folder.name] = st
		data, err := json.Marshal(cp)
		if err != nil {
			return err
		}
		nextCursor = string(data)
		return b.SaveDeltaCursor(ctx, account.ID, *raw, nextCursor)
	})
	if err != nil {
		cp.Folders[folder.name] = before
		return false, err
	}
	*raw = nextCursor
	return completed, nil
}

func folderMessage(account email.Account, label string, row graphMessage) email.Message {
	// Native IDs can contain slashes. Encode only their path components;
	// NativeID must remain the original opaque Graph ID for provider calls.
	thread := email.ThreadID(account.ID, base64.RawURLEncoding.EncodeToString([]byte(row.ConversationID)))
	when := row.ReceivedAt
	if when.IsZero() || label == email.LabelSent && !row.SentAt.IsZero() {
		when = row.SentAt
	}
	m := email.Message{
		ID:       email.MessageID(thread, base64.RawURLEncoding.EncodeToString([]byte(row.ID))),
		ThreadID: thread, AccountID: account.ID, NativeID: row.ID,
		From: row.From, To: row.To, Cc: row.Cc, Bcc: row.Bcc, ReplyTo: row.ReplyTo,
		Subject: row.Subject, Body: row.Body, Snippet: row.Snippet, Date: when,
		MessageIDHeader: row.InternetMessageID, Labels: []string{label},
	}
	if !row.IsRead {
		m.Labels = append(m.Labels, email.LabelUnread)
	}
	if row.IsDraft {
		m.Labels = append(m.Labels, email.LabelDraft)
	}
	return m
}
