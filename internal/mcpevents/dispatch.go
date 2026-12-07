package mcpevents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

const subscriptionHead = `(CASE event_name WHEN 'inbox.message.tag_added' THEN (SELECT COALESCE(MAX(seq),0) FROM inbox_tag_events) ELSE (SELECT COALESCE(MAX(seq),0) FROM inbox_arrivals) END)`

type pending struct {
	id, principal, account, owner, conversation, sender string
	includeTags, excludeTags                            string
	blob                                                []byte
	cursor, started, expires, revision, attempts        int64
}

type eventData struct {
	Conversation string `json:"conversation_id"`
	Message      string `json:"message_id"`
}
type envelope struct {
	EventID   string    `json:"eventId"`
	Name      string    `json:"name"`
	Timestamp time.Time `json:"timestamp"`
	Data      eventData `json:"data"`
	Cursor    string    `json:"cursor"`
}

// Run services one item per subscription per pass. The local signal is a hint;
// the scan also recovers committed work from restarts and other processes.
func (s *Service) Run(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	cleanup := time.NewTicker(time.Hour)
	defer cleanup.Stop()
	for ctx.Err() == nil {
		if err := s.pass(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("inbox events dispatch pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.index.ArrivalSignal():
		case <-s.wake:
		case <-cleanup.C:
			err := s.index.Batch(ctx, func(b *messaging.Batch) error {
				_, err := b.Tx().ExecContext(ctx, "DELETE FROM inbox_subscriptions WHERE expires<?", s.now().Add(-retention).UnixMilli())
				return err
			})
			if err != nil {
				s.log.Warn("inbox event subscription cleanup failed", "err", err)
			}
		}
	}
}

func (s *Service) pass(ctx context.Context) error {
	now := s.now().UnixMilli()
	rows, err := s.index.Reader().QueryContext(ctx, `SELECT id FROM inbox_subscriptions
 WHERE expires>? AND due<=? AND stopped='' AND cursor<`+subscriptionHead+`
 ORDER BY due,id LIMIT 64`, now, now)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return errors.Join(err, rows.Close())
		}
		ids = append(ids, id)
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)
	for _, id := range ids {
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			if err := s.dispatch(ctx, id); err != nil && ctx.Err() == nil {
				s.log.Error("inbox event dispatch failed", "subscription", id[:12], "err", err)
			}
		}()
	}
	wg.Wait()
	return nil
}

func (s *Service) dispatch(ctx context.Context, id string) error {
	unlock := s.lock(id)
	defer unlock()
	now := s.now()
	var p pending
	p.id = id
	var head int64
	var rulesJSON, name string
	err := s.index.Reader().QueryRowContext(ctx, `SELECT principal,account,owner,conversation,sender,destination,cursor,started,expires,revision,attempts,include_tag_ids,exclude_tag_ids,rules,event_name,
 `+subscriptionHead+` FROM inbox_subscriptions WHERE id=? AND due<=? AND expires>? AND stopped=''`, id, now.UnixMilli(), now.UnixMilli()).
		Scan(&p.principal, &p.account, &p.owner, &p.conversation, &p.sender, &p.blob, &p.cursor, &p.started, &p.expires, &p.revision, &p.attempts, &p.includeTags, &p.excludeTags, &rulesJSON, &name, &head)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	network := messaging.NetworkOf(p.account)
	allowed, err := s.allowed(p.principal, network)
	if err != nil {
		return err
	}
	finish := func(cursor, attempts int64, due time.Time, reason string) error {
		return s.index.Batch(ctx, func(b *messaging.Batch) error {
			_, err := b.Tx().ExecContext(ctx, `UPDATE inbox_subscriptions SET cursor=?,attempts=?,due=?,stopped=?,revision=revision+1 WHERE id=? AND revision=?`, cursor, attempts, due.UnixMilli(), reason, id, p.revision)
			return err
		})
	}
	if !allowed {
		return finish(p.cursor, 0, now, "permission revoked")
	}
	var rules messaging.ArrivalRules
	if err := json.Unmarshal([]byte(rulesJSON), &rules); err != nil {
		return err
	}
	arrival, err := s.index.NextLiveArrival(ctx, p.cursor, head, messaging.ArrivalFilter{
		Account: p.account, Owner: p.owner, Conversation: p.conversation, Sender: p.sender, Started: p.started,
		Rules: rules, TagAdded: name == tagEventName, IncludeTagIDs: p.includeTags, ExcludeTagIDs: p.excludeTags,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return finish(head, 0, now, "")
	}
	if err != nil {
		return err
	}
	if arrival.Observed < now.Add(-retention).UnixMilli() {
		return finish(p.cursor, 0, now, "replay expired")
	}
	owner, err := s.account(ctx, p.account)
	if err != nil {
		return finish(p.cursor, p.attempts, now.Add(time.Minute), "")
	}
	if owner != p.owner {
		return finish(p.cursor, 0, now, "account changed")
	}
	d, err := s.openDestination(id, p.blob)
	if err != nil {
		return finish(p.cursor, 0, now, "invalid destination")
	}
	e := envelope{EventID: arrival.EventID, Name: name, Timestamp: time.UnixMilli(arrival.Timestamp).UTC(), Cursor: s.checkpoint(id, arrival.Sequence),
		Data: eventData{Conversation: arrival.Conversation, Message: arrival.Message}}
	body, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(body) > 256*1024 {
		return finish(p.cursor, 0, now, "payload too large")
	}
	// Claim before I/O. A crash releases the claim by elapsed time, preserving cursor.
	claimed := false
	err = s.index.Batch(ctx, func(b *messaging.Batch) error {
		result, err := b.Tx().ExecContext(ctx, `UPDATE inbox_subscriptions SET due=?,revision=revision+1 WHERE id=? AND revision=? AND expires>? AND stopped=''`, now.Add(30*time.Second).UnixMilli(), id, p.revision, s.now().UnixMilli())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		claimed = n == 1
		return err
	})
	if err != nil || !claimed {
		return err
	}
	p.revision++
	a, err := s.allowed(p.principal, network)
	if err != nil {
		return err
	}
	if !a {
		return finish(p.cursor, 0, now, "permission revoked")
	}
	res, postErr := s.post(ctx, d, id, e.EventID, body, false)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if postErr == nil && res.status >= 200 && res.status < 300 {
		err := finish(arrival.Sequence, 0, s.now(), "")
		if err == nil {
			s.log.Info("inbox event accepted", "network", network, "attempt", p.attempts+1, "provider_to_observation_ms", arrival.Observed-arrival.Timestamp, "observation_to_ack_ms", s.now().UnixMilli()-arrival.Observed)
			s.signal()
		}
		return err
	}
	reason := ""
	switch {
	case res.status == http.StatusGone:
		reason = "receiver gone"
	case res.status == http.StatusRequestEntityTooLarge:
		reason = "payload too large"
	case postErr == nil && res.status < 500 && res.status != 408 && res.status != 429:
		reason = "receiver rejected delivery"
	case p.attempts+1 >= 12:
		reason = "retry limit reached"
	}
	// The provider's requested quiet period is always a lower bound.
	delay := min(2*time.Hour, 5*time.Second<<min(p.attempts, 11))
	delay = delay/2 + time.Duration(rand.Int64N(int64(delay/2)+1)) //nolint:gosec // retry timing
	s.log.Warn("inbox event delivery deferred", "subscription", id[:12], "status", res.status, "attempt", p.attempts+1, "stopped", reason)
	return finish(p.cursor, p.attempts+1, s.now().Add(max(delay, res.retry)), reason)
}
