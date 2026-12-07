package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/wakit"
)

// LinkOptions configures Link.
type LinkOptions struct {
	// DataDir is the connector's data directory.
	DataDir string
	// Phone switches from QR to pairing-code mode. E.164, e.g. +12025550123.
	Phone string
	// Out receives QR codes, pairing codes and progress.
	Out    io.Writer
	Logger *slog.Logger
	// Attempts is how many pairing codes or QR rounds to try before giving up.
	Attempts int
	// SyncQuiet ends the history wait after this long without new history
	// (default 60s); SyncMax caps the whole wait (default 20m).
	SyncQuiet, SyncMax time.Duration
}

// Link pairs Middlebird with the user's phone, then stays connected while the
// phone transfers message history so it lands in the local index. It must
// run while `middlebird serve` is stopped.
func Link(ctx context.Context, o LinkOptions) error {
	if o.Attempts <= 0 {
		o.Attempts = 3
	}
	if o.SyncQuiet == 0 {
		o.SyncQuiet = 60 * time.Second
	}
	if o.SyncMax == 0 {
		o.SyncMax = 20 * time.Minute
	}
	c := New()
	if o.Logger != nil {
		c.log = o.Logger
	}
	if err := c.open(ctx, o.DataDir); err != nil {
		return err
	}
	defer c.release()

	dev, err := c.sessions.GetFirstDevice(ctx)
	if err != nil {
		return err
	}
	if dev.ID != nil {
		return fmt.Errorf("already linked as %s; run `middlebird whatsapp unlink` first to link again", dev.ID.ToNonAD().User)
	}

	var paired bool
	for attempt := 1; attempt <= o.Attempts && !paired; attempt++ {
		dev, err = c.sessions.GetFirstDevice(ctx)
		if err != nil {
			return err
		}
		c.newClient(dev)
		paired, err = c.pairOnce(ctx, o, attempt)
		if err != nil {
			c.client.Disconnect()
			return err
		}
		if !paired {
			c.client.Disconnect()
			_, _ = fmt.Fprintf(o.Out, "Pairing timed out (attempt %d of %d).\n", attempt, o.Attempts)
		}
	}
	if !paired {
		return errors.New("pairing did not complete; run the command again when ready")
	}
	defer c.client.Disconnect()
	_, _ = fmt.Fprintf(o.Out, "Linked as %s. Waiting for history sync from the phone (keep WhatsApp open on the phone)…\n", c.client.Store.ID.ToNonAD().User)
	return c.waitForHistory(ctx, o)
}

func (c *Connector) pairOnce(ctx context.Context, o LinkOptions, attempt int) (bool, error) {
	qrCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, err := c.client.GetQRChannel(qrCtx)
	if err != nil {
		return false, err
	}
	if err := c.client.Connect(); err != nil {
		return false, fmt.Errorf("connect to WhatsApp: %w", err)
	}
	codeShown := false
	for item := range ch {
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			if o.Phone == "" {
				_, _ = fmt.Fprintf(o.Out, "\nScan with WhatsApp → Settings → Linked devices → Link a device (code %d, valid %s):\n", attempt, item.Timeout.Round(time.Second))
				qrterminal.GenerateHalfBlock(item.Code, qrterminal.L, o.Out)
				continue
			}
			if codeShown {
				continue
			}
			code, err := c.client.PairPhone(ctx, o.Phone, true, whatsmeow.PairClientChrome, "Chrome (Mac OS)")
			if err != nil {
				return false, fmt.Errorf("request pairing code: %w", err)
			}
			codeShown = true
			_, _ = fmt.Fprintf(o.Out, "PAIRING CODE: %s\nOn the phone: tap the notification, or WhatsApp → Settings → Linked devices → Link a device → Link with phone number instead, then enter the code. It expires in about 2 minutes.\n", formatCode(code))
		case whatsmeow.QRChannelSuccess.Event:
			return true, nil
		case whatsmeow.QRChannelTimeout.Event:
			return false, nil
		case whatsmeow.QRChannelEventPasskeyRequest:
			return false, errors.New("WhatsApp asked for passkey verification, which Middlebird does not support yet")
		case whatsmeow.QRChannelEventError:
			return false, fmt.Errorf("pairing failed: %w", item.Error)
		default:
			if strings.HasPrefix(item.Event, "err-") {
				return false, fmt.Errorf("pairing failed: %s", item.Event)
			}
		}
	}
	return false, nil
}

func formatCode(code string) string {
	if len(code) == 8 && !strings.Contains(code, "-") {
		return code[:4] + "-" + code[4:]
	}
	return code
}

// waitForHistory keeps the connection open until history sync goes quiet.
func (c *Connector) waitForHistory(ctx context.Context, o LinkOptions) error {
	start := time.Now()
	deadline := start.Add(o.SyncMax)
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	lastChunks := -1
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		_, sy := c.Snapshot()
		if sy.Chunks != lastChunks {
			_, _ = fmt.Fprintf(o.Out, "  history: %d chunks, %d conversations, %d messages, %d%%\n", sy.Chunks, sy.Conversations, sy.Messages, sy.Progress)
			lastChunks = sy.Chunks
		}
		quietSince := sy.LastChunkAt
		if quietSince.IsZero() {
			quietSince = start
		}
		switch {
		case sy.Chunks > 0 && time.Since(quietSince) > o.SyncQuiet:
			_, _ = fmt.Fprintf(o.Out, "History sync quiet for %s; done. Start the daemon with `middlebird serve`; later history arrives there.\n", o.SyncQuiet)
			return nil
		case sy.Chunks == 0 && time.Since(start) > 3*time.Minute:
			_, _ = fmt.Fprintln(o.Out, "No history received yet; it will continue when `middlebird serve` runs.")
			return nil
		case time.Now().After(deadline):
			_, _ = fmt.Fprintln(o.Out, "Stopping the wait; remaining history will arrive when `middlebird serve` runs.")
			return nil
		}
	}
}

// Unlink logs the device out on WhatsApp's side (when possible) and deletes
// the session; with deleteMessages it also deletes the local index.
func Unlink(ctx context.Context, dataDir string, deleteMessages bool, log *slog.Logger) error {
	if log == nil {
		log = slog.Default()
	}
	return messaging.Logout(ctx, dataDir, ID, ErrLocked, deleteMessages, func() error {
		sessions, err := wakit.OpenStore(ctx, filepath.Join(dataDir, sessionFile), "whatsapp session store")
		if err != nil {
			return err
		}
		defer func() { _ = sessions.Close() }()
		dev, err := sessions.GetFirstDevice(ctx)
		if err != nil || dev.ID == nil {
			return nil //nolint:nilerr // nothing linked: nothing to log out
		}
		client := whatsmeow.NewClient(dev, wakit.Logger(log))
		if err := client.Connect(); err == nil {
			lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err = client.Logout(lctx)
			cancel()
			if err != nil {
				log.Warn("whatsapp logout failed; remove Middlebird under Linked devices on the phone", "err", err)
			}
			client.Disconnect()
		}
		return nil
	}, sessionFile)
}

// ReadStatus reports link and index state without connecting, so it works
// while `middlebird serve` is running.
func ReadStatus(ctx context.Context, dataDir string) (messaging.AccountStatus, error) {
	c := New()
	return messaging.ReadAccount(ctx, dataDir, c.net, func(msgs *messaging.Store) (func(), error) {
		c.msgs = msgs
		c.loadSyncStats(ctx)
		if _, err := os.Stat(filepath.Join(dataDir, sessionFile)); err != nil {
			return nil, nil
		}
		sessions, err := wakit.OpenStore(ctx, filepath.Join(dataDir, sessionFile), "whatsapp session store")
		if err != nil {
			return nil, err
		}
		defer func() { _ = sessions.Close() }()
		if dev, err := sessions.GetFirstDevice(ctx); err == nil && dev.ID != nil {
			c.SetStatus(func(r *runState) { r.linked, r.account, r.pushName = true, dev.ID.ToNonAD(), dev.PushName })
		}
		return nil, nil
	})
}
