package messenger

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Encrypted chat history lives in Messenger's encrypted backup ("secure
// storage"). Reading it needs a history device enrolled with the user's
// secure storage PIN, which `middlebird messenger login` asks for. Without one,
// an encrypted chat has what came before Messenger encrypted it (its old
// unencrypted thread, see fetchOlder) and what arrived since Middlebird connected.

// fetchEncrypted indexes the next older page of an encrypted chat's
// archived history.
func (c *Connector) fetchEncrypted(ctx context.Context, cli *messagix.Client, convID string, key int64, t threadInfo, b backfillState) (int, error) {
	sess := c.session()
	if !sess.historyEnabled() {
		return 0, nil // reported by inbox_list_accounts; not an error for readers
	}
	dev := sess.HistoryDevice
	ts := b.OldestTS
	if ts == 0 {
		ts = time.Now().Add(time.Minute).UnixMilli()
	}
	thread := strconv.FormatInt(key, 10)
	page, err := connector.Paced(ctx, c.net.Pacer(), 1, func() (*securehistory.MessageRange, error) {
		return cli.GetSecureHistoryClient().FetchMessages(ctx, dev, thread, true, ts, historyBatch)
	})
	if err != nil {
		return 0, err
	}
	if page.ThreadMissing || page.Range == nil {
		b.Complete = true
		return 0, c.st.setBackfill(ctx, convID, b)
	}
	if page.Epochs != nil && len(page.Epochs.Edges) > 0 {
		if dev, err = dev.WithEpochs(page.Epochs); err != nil {
			return 0, err
		}
		if err := c.updateSession(func(s *session) { s.HistoryDevice = dev }); err != nil {
			return 0, err
		}
	}
	chat := e2eeJID(key, t)
	decrypted, err := page.Decrypt(dev, thread, c.selfID(), chat.Server == waTypes.GroupServer)
	if err != nil {
		return 0, fmt.Errorf("decrypting Messenger history failed: %w", err)
	}
	added := 0
	err = c.msgs.Batch(ctx, func(tx *messaging.Batch) error {
		added = 0
		for _, d := range decrypted {
			ok, err := c.ingestArchived(ctx, tx, chat, d)
			if err != nil {
				return err
			}
			if ok {
				added++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	hasMore := page.Range.HasMoreBefore != nil && *page.Range.HasMoreBefore
	next := page.Range.Before
	b.Complete = !hasMore || next >= ts
	b.OldestTS = next
	b.Fetched += added
	if err := c.st.setBackfill(ctx, convID, b); err != nil {
		return added, err
	}
	if added == 0 && !b.Complete {
		added = 1 // only events in this page; report progress so callers retry
	}
	return added, nil
}

// archivedFBMessage turns a message from the encrypted backup into the event
// whatsmeow would have delivered live.
func archivedFBMessage(chat waTypes.JID, msg *waArmadilloBackupMessage.BackupMessage, timestampMS int64, self int64) (*events.FBMessage, error) {
	payload, ok := msg.GetPayload().(*waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage)
	if !ok {
		return nil, nil // admin messages and transport events
	}
	var app waMsgApplication.MessageApplication
	if err := proto.Unmarshal(payload.EncryptedTransportMessage, &app); err != nil {
		return nil, fmt.Errorf("invalid archived Messenger message: %w", err)
	}
	decoded, err := whatsmeow.DecodeFBApplication(&app)
	if err != nil {
		return nil, err
	}
	md := msg.GetMetadata()
	if md.GetMessageID() == "" || md.GetSenderID() == "" {
		return nil, errors.New("archived Messenger message without ID or sender")
	}
	decoded.Info = waTypes.MessageInfo{
		MessageSource: waTypes.MessageSource{
			Chat:     chat,
			Sender:   waTypes.NewJID(md.GetSenderID(), waTypes.MessengerServer),
			IsFromMe: md.GetSenderID() == strconv.FormatInt(self, 10),
			IsGroup:  chat.Server == waTypes.GroupServer,
		},
		ID:        md.GetMessageID(),
		Timestamp: time.UnixMilli(timestampMS).UTC(),
	}
	return &decoded, nil
}

// ingestArchived indexes one decrypted backup message and applies its most
// recent edit, if any.
func (c *Connector) ingestArchived(ctx context.Context, b *messaging.Batch, chat waTypes.JID, d *securehistory.DecryptedMessage) (bool, error) {
	if d == nil || d.Message == nil {
		return false, nil
	}
	evt, err := archivedFBMessage(chat, d.Message.Message, d.Message.TimestampMS, c.selfID())
	if err != nil || evt == nil {
		return false, nil //nolint:nilerr // one undecodable message must not stop the page
	}
	added, err := c.writeFB(ctx, b, evt, false)
	if err != nil {
		return false, err
	}
	var latest *events.FBMessage
	var latestTS int64
	for _, s := range d.Supplementals {
		if s == nil {
			continue
		}
		sup, err := archivedFBMessage(chat, s.Message, s.TimestampMS, c.selfID())
		if err != nil || sup == nil {
			continue
		}
		if e := sup.GetConsumerApplication().GetPayload().GetContent().GetEditMessage(); e != nil && s.TimestampMS >= latestTS {
			latest, latestTS = sup, s.TimestampMS
		}
	}
	if latest != nil {
		if _, err := c.writeFB(ctx, b, latest, false); err != nil {
			return added, err
		}
	}
	return added, nil
}

// --- enrollment (during login) ---

// PINPrompt asks for the secure storage PIN. msg explains why it is asked
// again; an empty answer skips history.
type PINPrompt func(msg string) (string, error)

// ErrPINLimit means Messenger allows no more PIN attempts for now.
var ErrPINLimit = errors.New("no PIN attempts left; Messenger has locked encrypted history recovery for now")

// enrollHistory enrolls a history device with the user's PIN. It returns
// nil, nil when the account has no PIN backup or the user skipped.
func enrollHistory(ctx context.Context, cli *messagix.Client, wa *whatsmeow.Client, self int64, ask PINPrompt) (*securehistory.Device, error) {
	history := cli.GetSecureHistoryClient()
	backup, err := history.GetBackup(ctx)
	if errors.Is(err, securehistory.ErrNoPINBackup) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("checking Messenger secure storage failed: %w", err)
	}
	msg := ""
	for {
		pin, err := ask(msg)
		if err != nil || pin == "" {
			return nil, err
		}
		if len(pin) != 6 || !messaging.IsDigits(pin) {
			msg = "The PIN is six digits."
			continue
		}
		recovery, err := history.RecoverPIN(ctx, backup, []byte(pin))
		if err != nil {
			var re *securehistory.RecoveryError
			if errors.As(err, &re) && re.AttemptsRemaining != nil {
				if *re.AttemptsRemaining == 0 {
					return nil, ErrPINLimit
				}
				msg = fmt.Sprintf("That PIN was not accepted. Messenger allows %d more attempts.", *re.AttemptsRemaining)
				continue
			}
			return nil, fmt.Errorf("PIN recovery failed: %w", err)
		}
		virtual, err := history.GetVirtualDevice(ctx, backup, self, recovery.Code)
		if err != nil {
			return nil, err
		}
		epochs, err := virtual.DeriveEpochs()
		if err != nil {
			return nil, err
		}
		enrollment, err := virtual.PrepareDevice(backup.ID, history.RegistrationID, wa.Store.IdentityKey, epochs)
		if err != nil {
			return nil, err
		}
		return history.AddDevice(ctx, enrollment)
	}
}
