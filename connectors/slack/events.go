package slack

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

var stampPattern = regexp.MustCompile(`^[0-9]{10}\.[0-9]{6}$`)

func timestamp(ts string) (time.Time, bool) {
	if !stampPattern.MatchString(ts) {
		return time.Time{}, false
	}
	sec, _ := strconv.ParseInt(ts[:10], 10, 64)
	us, _ := strconv.ParseInt(ts[11:], 10, 64)
	return time.Unix(sec, us*1000).UTC(), true
}

type message struct {
	Tokens      struct{ OAuth []string }
	Type        string
	Subtype     string
	Channel     string
	ChannelType string `json:"channel_type"`
	User        string
	Text        string
	TS          string
	EventTS     string               `json:"event_ts"`
	Thread      string               `json:"thread_ts"`
	Deleted     string               `json:"deleted_ts"`
	Nested      *message             `json:"message"`
	Edited      *struct{ TS string } `json:"edited"`
}
type envelope struct {
	Team           string `json:"team_id"`
	App            string `json:"api_app_id"`
	ID             string `json:"event_id"`
	Authorizations []struct {
		Team string `json:"team_id"`
		User string `json:"user_id"`
		Bot  bool   `json:"is_bot"`
	}
	Event message
}

// Slack can report an authorization for a different install of the same app.
// Only consume events that identify this workspace's authorized human.
func (c *Connector) ingest(ctx context.Context, data []byte) error {
	var e envelope
	if err := json.Unmarshal(data, &e); err != nil {
		return err
	}
	if e.ID == "" || !messaging.SlackTeamID(e.Team) {
		return nil
	}
	w, err := load(c.keys, e.Team)
	if errors.Is(err, secrets.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if e.App != w.AppID || w.Disabled {
		return nil
	}
	if e.Event.Type == "app_uninstalled" || (e.Event.Type == "tokens_revoked" && slices.Contains(e.Event.Tokens.OAuth, w.User)) {
		return c.disable(w)
	}
	if e.Event.Type != "message" || !channelID.MatchString(e.Event.Channel) {
		return nil
	}
	for _, a := range e.Authorizations {
		if a.Team == w.Team && !a.Bot && a.User == w.User {
			if !w.AllConversations {
				if !slices.Contains(w.Channels, e.Event.Channel) {
					return nil
				}
			} else {
				ok, err := c.memberAtEvent(w, e.Event)
				if err != nil || !ok {
					return err
				}
			}
			return c.record(ctx, w, e.Event, true)
		}
	}
	return nil
}

// Keep a new channel's first event retryable until discovery has checked
// membership after it arrived. Other installations never trigger this lookup.
func (c *Connector) memberAtEvent(w workspace, event message) (bool, error) {
	v, ok := c.memberships.Load(w.Team)
	if ok {
		s := v.(*memberSnapshot)
		if s.user == w.User && s.app == w.AppID && time.Since(s.checked) < 3*time.Minute {
			if _, found := slices.BinarySearch(s.channels, event.Channel); found {
				return true, nil
			}
			ts, valid := timestamp(event.EventTS)
			if !valid {
				ts, valid = timestamp(event.TS)
			}
			if !valid || !ts.After(s.checked) {
				return false, nil
			}
		}
	}
	return false, errors.New("awaiting Slack membership refresh")
}

func (c *Connector) record(ctx context.Context, w workspace, event message, live bool) error {
	src := event
	edit, deleted := false, false
	switch event.Subtype {
	case "message_changed":
		if event.Nested == nil {
			return nil
		}
		src = *event.Nested
		edit = true
	case "message_deleted":
		src = message{TS: event.Deleted}
		deleted = true
	case "", "thread_broadcast", "file_share", "me_message", "bot_message":
	default:
		return nil
	}
	at, ok := timestamp(src.TS)
	if !ok {
		return nil
	}
	version := src.TS
	if src.Edited != nil {
		edit = true
		version = src.Edited.TS
	}
	if edit || deleted {
		if event.EventTS != "" {
			version = event.EventTS
		}
	}
	if _, ok = timestamp(version); !ok {
		return nil
	}
	conv := w.account() + "/" + event.Channel
	m := messaging.Message{ID: messaging.MessageID(conv, src.TS), ConversationID: conv, Timestamp: at, Text: src.Text, Edited: edit, Deleted: deleted, Kind: messaging.KindText}
	if src.User != "" {
		m.SenderID = w.account() + "/" + src.User
		m.FromMe = src.User == w.User
	}
	if src.Thread != "" && src.Thread != src.TS && stampPattern.MatchString(src.Thread) {
		m.ReplyToID = messaging.MessageID(conv, src.Thread)
	}
	kind := messaging.Group
	if strings.HasPrefix(event.Channel, "D") {
		kind = messaging.Direct
	} else if event.ChannelType == "channel" {
		kind = messaging.Channel
	}
	return c.net.Store.Batch(ctx, func(b *messaging.Batch) error {
		newer, err := b.AdvanceMeta(ctx, m.ID+":revision", version)
		if err != nil {
			return err
		}
		if newer {
			if _, err = b.PutMessage(ctx, m, kind); err != nil {
				return err
			}
		}
		if live && !edit && !deleted && !m.FromMe {
			return b.RecordArrival(ctx, m.ID, w.handle())
		}
		return nil
	})
}
