package imessage

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

const (
	// maxAttachment is iMessage's practical limit for files.
	maxAttachment = 100 << 20
)

// Send verification timing. Variables so tests can shorten them.
var (
	// appearTimeout is how long Messages.app may take to record the message.
	appearTimeout = 15 * time.Second
	// settleTimeout is how long to wait, after the row appears, for it to be
	// marked sent or failed. A row still pending then counts as sent: it is
	// in Messages.app's outbox and will go out when the network allows.
	settleTimeout = 10 * time.Second
	verifyPoll    = 250 * time.Millisecond
	scriptTimeout = 30 * time.Second
)

func (c *Connector) newWriteConfig() *messaging.WriteConfig {
	return &messaging.WriteConfig{
		MaxAttachmentBytes: maxAttachment,
		Send:               c.sendMessage,
	}
}

// sendScript sends text or a file to a chat (by GUID) or, as a fallback for
// one-to-one chats, to a participant of the iMessage or SMS account.
// Everything variable arrives through argv, never through the script text.
// Variable names carry a send prefix because bare words such as kind are
// read-only AppleScript properties ("Can't set kind to …", -10006).
const sendScript = `on run argv
	set sendMode to item 1 of argv
	set sendTo to item 2 of argv
	set sendService to item 3 of argv
	set sendKind to item 4 of argv
	set sendPayload to item 5 of argv
	if sendKind is "file" then set sendPayload to POSIX file sendPayload
	tell application "Messages"
		if sendMode is "chat" then
			set sendDest to chat id sendTo
		else if sendService is "SMS" then
			set sendDest to participant sendTo of (first account whose service type = SMS)
		else
			set sendDest to participant sendTo of (first account whose service type = iMessage)
		end if
		send sendPayload to sendDest
	end tell
end run`

// osascript runs an AppleScript read from stdin with the given arguments.
func osascript(ctx context.Context, script string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, scriptTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", append([]string{"-"}, args...)...) // #nosec G204 -- fixed binary; args are data for the script
	cmd.Stdin = strings.NewReader(script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return errors.New("the Messages app did not respond within 30 seconds")
		}
		return scriptError(strings.TrimSpace(stderr.String()), err)
	}
	return nil
}

// errNoChat is returned when Messages.app cannot find the chat (-1728).
var errNoChat = errors.New("the Messages app cannot find this chat")

func scriptError(stderr string, err error) error {
	switch {
	case strings.Contains(stderr, "-1743"):
		return errors.New("macOS did not allow Middlebird to control Messages.app; the user must allow it in System Settings › Privacy & Security › Automation (enable Messages under the app that runs `middlebird serve`)")
	case strings.Contains(stderr, "-1728"):
		return fmt.Errorf("%w (%s)", errNoChat, stderr)
	case stderr != "":
		return fmt.Errorf("the Messages app refused the message: %s", stderr)
	default:
		return fmt.Errorf("osascript failed: %w", err)
	}
}

// chatTarget is a chat.db chat to send to.
type chatTarget struct {
	GUID    string
	Service string
	Style   int
}

func (c *Connector) sendMessage(ctx context.Context, req messaging.SendRequest) (messaging.Message, error) {
	if req.ReplyTo != nil {
		return messaging.Message{}, errors.New("iMessage threaded replies cannot be sent through Middlebird; send without reply_to_message_id")
	}
	db := c.chat()
	if db == nil {
		return messaging.Message{}, c.errNotReadable()
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()

	ident := chatIdentOf(req.Conversation.ID)
	targets, err := db.chatsFor(ctx, ident)
	if err != nil {
		return messaging.Message{}, err
	}
	if len(targets) == 0 {
		return messaging.Message{}, fmt.Errorf("conversation %s is not in Messages.app (any more); it cannot be sent to", req.Conversation.ID)
	}

	if a := req.Attachment; a != nil {
		staged, err := c.stage(a.Path)
		if err != nil {
			return messaging.Message{}, err
		}
		m, err := c.sendOne(ctx, db, ident, targets[0], "file", staged, "")
		if err != nil {
			return messaging.Message{}, err
		}
		if a.Caption != "" {
			// Messages.app sends a caption as its own bubble after the file.
			if _, err := c.sendOne(ctx, db, ident, targets[0], "text", a.Caption, a.Caption); err != nil {
				return m, fmt.Errorf("the file was sent (message %s) but the caption was not: %w", m.ID, err)
			}
		}
		return m, nil
	}
	return c.sendOne(ctx, db, ident, targets[0], "text", req.Text, req.Text)
}

// sendOne sends one text or file and waits until chat.db shows it.
func (c *Connector) sendOne(ctx context.Context, db *chatDB, ident string, t chatTarget, kind, payload, wantText string) (messaging.Message, error) {
	before, err := db.MaxRowID(ctx)
	if err != nil {
		return messaging.Message{}, err
	}
	err = c.runScript(ctx, sendScript, "chat", t.GUID, "", kind, payload)
	if errors.Is(err, errNoChat) && t.Style == styleDirect {
		// Phone-number self-chats and some one-to-one chats cannot be
		// addressed by GUID on macOS 26+; address the person instead.
		svc := "iMessage"
		if t.Service == "SMS" || t.Service == "RCS" {
			svc = "SMS"
		}
		err = c.runScript(ctx, sendScript, "participant", ident, svc, kind, payload)
	}
	if err != nil {
		return messaging.Message{}, err
	}
	r, err := c.verify(ctx, db, ident, before, kind == "file", wantText)
	if err != nil {
		return messaging.Message{}, err
	}
	return c.toMessage(ctx, db, r)
}

// verify waits for the sent message to appear in chat.db and to be marked
// sent, failing if it never appears or Messages.app records an error.
func (c *Connector) verify(ctx context.Context, db *chatDB, ident string, before int64, file bool, wantText string) (msgRow, error) {
	want := strings.TrimSpace(wantText)
	match := func(r msgRow) bool {
		if file {
			return r.HasAttachment
		}
		return messageText(r) == want
	}
	var found *msgRow
	appear := time.Now().Add(appearTimeout)
	var settle time.Time
	for {
		if found == nil {
			rows, err := db.SentAfter(ctx, ident, before)
			if err != nil {
				return msgRow{}, err
			}
			for i := range rows {
				if match(rows[i]) {
					found = &rows[i]
					settle = time.Now().Add(settleTimeout)
					break
				}
			}
		} else {
			r, err := db.MessageByRowID(ctx, found.RowID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return msgRow{}, err
			}
			if err == nil {
				found = &r
			}
		}
		if found != nil {
			if found.Error != 0 {
				return msgRow{}, fmt.Errorf("the Messages app could not deliver the message (error %d); it shows as not delivered in Messages", found.Error)
			}
			if found.Sent || found.Delivered || time.Now().After(settle) {
				return *found, nil
			}
		} else if time.Now().After(appear) {
			return msgRow{}, fmt.Errorf("the Messages app accepted the message but did not record it within %s, so it was most likely not sent (a known macOS problem, especially in group chats); check Messages.app before retrying", appearTimeout)
		}
		if !clock.Sleep(ctx, verifyPoll) {
			return msgRow{}, ctx.Err()
		}
	}
}

// stage copies an attachment into ~/Library/Messages/Attachments/middlebird,
// which Messages.app can always read (it may not read arbitrary folders).
// Files older than a day are cleaned up.
func (c *Connector) stage(path string) (string, error) {
	base := filepath.Join(c.home, "Library", "Messages", "Attachments", "middlebird")
	if entries, err := os.ReadDir(base); err == nil {
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
				_ = os.RemoveAll(filepath.Join(base, e.Name()))
			}
		}
	}
	rnd := make([]byte, 8)
	_, _ = rand.Read(rnd)
	dir := filepath.Join(base, hex.EncodeToString(rnd))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("prepare attachment for Messages.app: %w", err)
	}
	dst := filepath.Join(dir, filepath.Base(path))
	if err := copyFile(path, dst); err != nil {
		return "", fmt.Errorf("prepare attachment for Messages.app: %w", err)
	}
	return dst, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 -- validated by messaging.WriteConfig
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- under the staging dir
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
