package slack

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/clock"
	sdk "github.com/slack-go/slack"
)

// A newly selected channel imports only its latest page. Subsequent sweeps page
// the interval since the last completed sweep, including gaps while offline.
// Slack history omits ordinary thread replies. Socket Mode supplies live replies.
type checkpoint struct{ Oldest, Latest, Newest string }

func (c *Connector) page(ctx context.Context, w workspace, channel string) error {
	key := w.account() + "/" + channel + ":history"
	raw, err := c.net.Store.Meta(ctx, key)
	if err != nil {
		return err
	}
	var p checkpoint
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
	}
	result, err := c.client(w).GetConversationHistoryContext(ctx, &sdk.GetConversationHistoryParameters{ChannelID: channel, Limit: 15, Oldest: p.Oldest, Latest: p.Latest})
	if err != nil {
		return err
	}
	for _, m := range result.Messages {
		src := message{Channel: channel, TS: m.Timestamp, Text: m.Text, User: m.User, Thread: m.ThreadTimestamp, Subtype: m.SubType}
		if m.Edited != nil {
			src.Edited = &struct{ TS string }{m.Edited.Timestamp}
		}
		if err = c.record(ctx, w, src, false); err != nil {
			return err
		}
	}
	if len(result.Messages) > 0 {
		if p.Latest == "" {
			p.Newest = result.Messages[0].Timestamp
		}
		if p.Oldest != "" && result.HasMore {
			p.Latest = result.Messages[len(result.Messages)-1].Timestamp
		} else {
			p.Oldest, p.Latest, p.Newest = p.Newest, "", ""
		}
	}
	if len(result.Messages) == 0 && p.Latest != "" {
		p.Oldest, p.Latest, p.Newest = p.Newest, "", ""
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return c.net.Store.SetMeta(ctx, key, string(data))
}

type memberSnapshot struct {
	user, app string
	checked   time.Time
	channels  []string // sorted; only published after a complete enumeration
}

// conversationIDs returns the selection or the current memberships of this
// installation's user. Do not query another user or use an app-level token.
func (c *Connector) conversationIDs(ctx context.Context, w workspace) ([]string, error) {
	if !w.AllConversations {
		return w.Channels, nil
	}
	client := c.client(w)
	params := &sdk.GetConversationsForUserParameters{Limit: 200, ExcludeArchived: true, Types: []string{"public_channel", "private_channel", "im", "mpim"}}
	var ids []string
	seen := map[string]bool{}
	for {
		page, next, err := client.GetConversationsForUserContext(ctx, params)
		if err != nil {
			return nil, err
		}
		for _, ch := range page {
			if channelID.MatchString(ch.ID) && !ch.IsArchived {
				ids = append(ids, ch.ID)
			}
		}
		if next == "" {
			slices.Sort(ids)
			return slices.Compact(ids), nil
		}
		if seen[next] {
			return nil, errors.New("repeated Slack membership cursor")
		}
		seen[next] = true
		params.Cursor = next
		if !pause(ctx, 1250*time.Millisecond) {
			return nil, ctx.Err()
		}
	}
}

func (c *Connector) reconcile(ctx context.Context) {
	type budget struct {
		next    time.Time
		channel int
	}
	budgets := map[string]budget{}
	for ctx.Err() == nil {
		teams, err := teamIDs(c.dir)
		if err != nil {
			c.log.Warn("Slack workspace list unavailable")
		}
		for _, team := range teams {
			b := budgets[team]
			if time.Now().Before(b.next) {
				continue
			}
			w, err := authorized(ctx, c.dir, c.keys, team)
			if err == nil {
				var ids []string
				ids, err = c.conversationIDs(ctx, w)
				if err == nil && w.AllConversations {
					c.memberships.Store(w.Team, &memberSnapshot{user: w.User, app: w.AppID, checked: time.Now(), channels: ids})
				}
				if err == nil && len(ids) > 0 {
					err = c.page(ctx, w, ids[b.channel%len(ids)])
					b.channel++
				}
				var rejected sdk.SlackErrorResponse
				if errors.As(err, &rejected) && (rejected.Err == "token_revoked" || rejected.Err == "invalid_auth" || rejected.Err == "account_inactive") {
					if e := c.disable(w); e != nil {
						c.log.Warn("Slack authorization invalidation deferred", "workspace", team)
					}
				}
			}
			delay := time.Minute + time.Second
			var limit *sdk.RateLimitedError
			if errors.As(err, &limit) && limit.RetryAfter > delay {
				delay = limit.RetryAfter
			}
			if err != nil && ctx.Err() == nil {
				c.log.Warn("Slack history update deferred", "workspace", team)
			}
			b.next = time.Now().Add(delay)
			budgets[team] = b
		}
		if !clock.Sleep(ctx, 5*time.Second) {
			return
		}
	}
}
