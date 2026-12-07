package mcpevents

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

const tagEventName = "inbox.message.tag_added"
const eventName = "inbox.message.created"
const retention = 7 * 24 * time.Hour

// Service registers and delivers durable inbox event subscriptions.
type Service struct {
	index   *messaging.Store
	tokens  *auth.Store
	client  *http.Client
	cipher  cipher.AEAD
	key     []byte
	log     *slog.Logger
	now     func() time.Time
	account func(context.Context, string) (string, error)
	// Serialize renewal, unsubscribe and delivery for a subscription within the daemon.
	locks [64]sync.Mutex
	wake  chan struct{}
}

// New opens the subscription service with its persisted callback encryption key.
func New(ctx context.Context, index *messaging.Store, tokens *auth.Store, keys secrets.Store, log *slog.Logger) (*Service, error) {
	const name = "inbox/events-encryption-v1"
	encoded, err := keys.Get(name)
	if errors.Is(err, secrets.ErrNotFound) {
		var count int
		if e := index.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM inbox_subscriptions").Scan(&count); e != nil {
			return nil, e
		}
		if count > 0 {
			return nil, errors.New("missing inbox events encryption key")
		}
		key := make([]byte, 32)
		if _, err = rand.Read(key); err != nil {
			return nil, err
		}
		encoded = base64.StdEncoding.EncodeToString(key)
		err = keys.Set(name, encoded)
	}
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, errors.New("invalid events key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Service{index: index, tokens: tokens, client: callbackClient(), cipher: aead, key: key, now: time.Now, account: currentOwner, log: log, wake: make(chan struct{}, 1)}, nil
}

type filters filterFields

type filterFields struct {
	messaging.ArrivalRules
	Account      string   `json:"account" jsonschema:"Exact account ID from inbox_list_accounts."`
	Conversation string   `json:"conversation_id,omitempty" jsonschema:"Optional exact conversation ID in this account."`
	Sender       string   `json:"sender_id,omitempty" jsonschema:"Optional exact sender handle on this network."`
	IncludeTags  tagNames `json:"include_any_tags,omitempty" jsonschema:"Case-insensitive tag names, match any."`
	ExcludeTags  tagNames `json:"exclude_any_tags,omitempty" jsonschema:"Case-insensitive tag names, exclude any."`
}

func (f filters) network() string { return messaging.NetworkOf(f.Account) }

func (f filters) valid() bool {
	n := f.network()
	if len(f.Account) > 256 || !slices.Contains(messaging.NetworkOrder, n) {
		return false
	}
	prefix, ok := messaging.AccountPrefix(f.Account)
	if !ok {
		return false
	}
	senderPrefix := n + ":"
	if n == "slack" {
		senderPrefix = prefix
	}
	return len(f.Conversation) <= 1024 && len(f.Sender) <= 1024 && (f.Conversation == "" || strings.HasPrefix(f.Conversation, prefix)) && (f.Sender == "" || strings.HasPrefix(f.Sender, senderPrefix))
}

func (f filters) validTagEvent() bool {
	return messaging.SupportsMessageTags(f.Account) && len(f.IncludeTags) > 0 && len(f.ExcludeTags) == 0 && f.Sender == "" && f.Conversation == "" && f.ArrivalRules == (messaging.ArrivalRules{})
}

func currentOwner(ctx context.Context, account string) (string, error) {
	n, ok := messaging.Networks.Lookup(messaging.NetworkOf(account))
	if !ok {
		return "", errors.New("account unavailable")
	}
	a, err := n.AccountIdentity(ctx, account)
	if err != nil {
		return "", err
	}
	if a.State != sources.AccountOK && a.State != "syncing" {
		return "", errors.New("account unavailable")
	}
	if account == "imessage" {
		return account, nil
	}
	if a.Handle == "" {
		return "", errors.New("account identity unavailable")
	}
	return a.Handle, nil
}

func canRead(scopes []string, network string) bool {
	return auth.Allows(scopes, messaging.ScopeRead) || auth.Allows(scopes, network+":read")
}

func (s *Service) allowed(id, network string) (bool, error) {
	ts, err := s.tokens.List()
	if err != nil {
		return false, err
	}
	for _, t := range ts {
		if t.ID == id {
			return canRead(t.Scopes, network), nil
		}
	}
	return false, nil
}

func (s *Service) mac(parts ...string) string {
	h := hmac.New(sha256.New, s.key)
	for _, p := range parts {
		fmt.Fprintf(h, "%d:", len(p))
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Service) checkpoint(id string, seq int64) string {
	n := strconv.FormatInt(seq, 10)
	return n + "." + s.mac("cursor", id, n)
}

func (s *Service) parseCursor(id, c string) (int64, error) {
	n, _, _ := strings.Cut(c, ".")
	i, err := strconv.ParseInt(n, 10, 64)
	if err != nil || i < 0 || !hmac.Equal([]byte(s.checkpoint(id, i)), []byte(c)) {
		return 0, errors.New("invalid subscription cursor")
	}
	return i, nil
}

func (s *Service) lock(id string) func() {
	slot := sha256.Sum256([]byte(id))
	mu := &s.locks[slot[0]%64]
	mu.Lock()
	return mu.Unlock
}
func (s *Service) openDestination(id string, blob []byte) (destination, error) {
	var d destination
	data, err := s.cipher.Open(nil, nil, blob, []byte(id))
	if err == nil {
		err = json.Unmarshal(data, &d)
	}
	return d, err
}

type subscriptionRequest struct {
	Name      string  `json:"name"`
	Arguments filters `json:"arguments"`
	Delivery  struct {
		Mode   string `json:"mode"`
		URL    string `json:"url"`
		Secret string `json:"secret,omitempty"`
	} `json:"delivery"`
	Cursor *string `json:"cursor,omitempty"`
	TTL    *int64  `json:"ttlMs,omitempty"`
}

type subscriptionResult struct {
	ID        string    `json:"id"`
	Refresh   time.Time `json:"refreshBefore"`
	Cursor    string    `json:"cursor"`
	Truncated bool      `json:"truncated"`
}

func (s *Service) identity(principal string, p subscriptionRequest) (string, error) {
	if principal == "" || (p.Name != eventName && (p.Name != tagEventName || !p.Arguments.validTagEvent())) || !p.Arguments.valid() || p.Delivery.Mode != "webhook" || !callbackURL(p.Delivery.URL) {
		return "", errors.New("invalid event subscription")
	}
	args, err := p.Arguments.identityJSON()
	if err != nil {
		return "", err
	}
	return s.mac("subscription", principal, p.Name, string(args), p.Delivery.URL), nil
}

// Bound both the dispatch backlog and encrypted destinations held per credential.
func checkCapacity(ctx context.Context, db sqlindex.RowQuerier, principal string) error {
	var total, owned int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*), COUNT(*) FILTER (WHERE principal=?) FROM inbox_subscriptions", principal).Scan(&total, &owned); err != nil {
		return err
	}
	if total >= 256 || owned >= 64 {
		return errors.New("subscription capacity reached")
	}
	return nil
}

var errVerify = errors.New("callback verification failed")

func (s *Service) verify(ctx context.Context, id string, d destination) error {
	challenge := rand.Text()
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	r, err := s.post(ctx, d, id, rand.Text(), body, true)
	var echo struct {
		Challenge string `json:"challenge"`
	}
	if err != nil || r.status < 200 || r.status >= 300 || json.Unmarshal(r.body, &echo) != nil || !hmac.Equal([]byte(challenge), []byte(echo.Challenge)) {
		return errVerify
	}
	return nil
}

// rotateFrom accepts the old signing key briefly so a delivery in flight
// when the subscription is renewed can still be verified.
func (d *destination) rotateFrom(old destination, now time.Time) {
	if !hmac.Equal(d.Key, old.Key) {
		d.Previous = old.Key
		d.RotateUntil = now.Add(5 * time.Minute).Unix()
	} else if old.RotateUntil > now.Unix() {
		d.Previous, d.RotateUntil = old.Previous, old.RotateUntil
	}
}

// verifyCallback challenges stale destinations and reuses recent verification
// for the same principal and URL when creating another subscription.
func (s *Service) verifyCallback(ctx context.Context, principal, id string, d destination, verified int64, fresh, stopped bool, now time.Time) (string, int64, error) {
	callbackKey := s.mac("verified-callback", principal, d.URL)
	if fresh {
		err := s.index.Reader().QueryRowContext(ctx, "SELECT COALESCE(MAX(verified),0) FROM inbox_subscriptions WHERE principal=? AND callback_key=? AND expires>? AND stopped=''", principal, callbackKey, now.UnixMilli()).Scan(&verified)
		if err != nil {
			return "", 0, err
		}
	}
	if stopped || verified == 0 || verified <= now.Add(-time.Hour).Unix() {
		if err := s.verify(ctx, id, d); err != nil {
			return "", 0, err
		}
		verified = now.Unix()
	}
	return callbackKey, verified, nil
}

func (s *Service) subscribe(ctx context.Context, principal string, p subscriptionRequest) (subscriptionResult, error) {
	var out subscriptionResult
	rules, err := p.Arguments.Normalize(p.Arguments.Account)
	if err != nil {
		return out, err
	}
	rawRules, err := json.Marshal(rules)
	if err != nil {
		return out, err
	}
	id, err := s.identity(principal, p)
	if err != nil {
		return out, err
	}
	allowed, err := s.allowed(principal, p.Arguments.network())
	if err != nil || !allowed {
		return out, errors.New("permission denied")
	}
	var requestedCursor int64
	if p.Cursor != nil {
		requestedCursor, err = s.parseCursor(id, *p.Cursor)
		if err != nil {
			return out, err
		}
	}
	key, err := decodeSecret(p.Delivery.Secret)
	if err != nil {
		return out, err
	}
	ttl := 24 * time.Hour
	if p.TTL != nil {
		if *p.TTL <= 0 {
			return out, errors.New("ttlMs must be positive")
		}
		ttl = time.Duration(min(*p.TTL, ttl.Milliseconds())) * time.Millisecond
	}
	unlock := s.lock(id)
	defer unlock()
	owner, err := s.account(ctx, p.Arguments.Account)
	if err != nil {
		return out, err
	}
	now := s.now().UTC()
	var blob []byte
	var verified, previousCursor, floor, started int64
	var bound, stopped string
	err = s.index.Reader().QueryRowContext(ctx, `SELECT destination,verified,cursor,floor,started,owner,stopped FROM inbox_subscriptions WHERE id=?`, id).Scan(&blob, &verified, &previousCursor, &floor, &started, &bound, &stopped)
	exists := err == nil
	if !exists && !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	includeIDs, excludeIDs := "[]", "[]"
	if !exists {
		includeIDs, excludeIDs, err = s.resolveTags(ctx, p.Arguments)
		if err != nil {
			return out, err
		}
		if err := checkCapacity(ctx, s.index.Reader(), principal); err != nil {
			return out, err
		}
	}
	if exists && owner != bound {
		return out, errors.New("account changed; unsubscribe before subscribing again")
	}
	retryRequested := stopped == "retry limit reached" && p.Cursor != nil
	if stopped != "" && stopped != "replay expired" && !retryRequested {
		return out, fmt.Errorf("subscription stopped (%s); unsubscribe before replacing it", stopped)
	}
	d := destination{URL: p.Delivery.URL, Key: key}
	if exists {
		old, err := s.openDestination(id, blob)
		if err != nil {
			return out, err
		}
		d.rotateFrom(old, now)
	}
	callbackKey, verified, err := s.verifyCallback(ctx, principal, id, d, verified, !exists, stopped != "", now)
	if err != nil {
		return out, err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return out, err
	}
	sealed := s.cipher.Seal(nil, nil, raw, []byte(id)) //nolint:gosec // NewGCMWithRandomNonce generates and prepends the nonce.
	out.ID, out.Refresh = id, now.Add(ttl)
	err = s.index.Batch(ctx, func(b *messaging.Batch) error {
		tx := b.Tx()
		table := "inbox_arrivals"
		if p.Name == tagEventName {
			table = "inbox_tag_events"
		}
		var head int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name=?),0)`, table).Scan(&head); err != nil {
			return err
		}
		if !exists {
			if err := checkCapacity(ctx, tx, principal); err != nil {
				return err
			}
			floor, previousCursor, started = head, head, now.UnixMilli()
		}
		if p.Cursor != nil {
			if requestedCursor > head || requestedCursor < floor || !exists {
				out.Truncated = true
			} else {
				previousCursor = min(requestedCursor, previousCursor)
			}
		}
		var expired int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+table+` WHERE observed<?`, now.Add(-retention).UnixMilli()).Scan(&expired); err != nil {
			return err
		}
		if expired > previousCursor {
			previousCursor = expired
			out.Truncated = true
		}
		if stopped == "replay expired" || retryRequested {
			out.Truncated = out.Truncated || stopped == "replay expired"
			if _, err := tx.ExecContext(ctx, "UPDATE inbox_subscriptions SET stopped='', attempts=0 WHERE id=?", id); err != nil {
				return err
			}
		}
		out.Cursor = s.checkpoint(id, previousCursor)
		// Renewal preserves the head-of-line retry and any terminal delivery.
		_, err := tx.ExecContext(ctx, `INSERT INTO inbox_subscriptions(id,principal,account,owner,conversation,sender,destination,callback_key,started,floor,cursor,expires,verified,include_tag_ids,exclude_tag_ids,rules,event_name)
  VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET destination=excluded.destination,cursor=excluded.cursor,expires=excluded.expires,verified=excluded.verified,revision=revision+1`,
			id, principal, p.Arguments.Account, owner, p.Arguments.Conversation, p.Arguments.Sender, sealed, callbackKey, started, floor, previousCursor, out.Refresh.UnixMilli(), verified, includeIDs, excludeIDs, string(rawRules), p.Name)
		return err
	})
	if err == nil {
		s.signal()
	}
	return out, err
}

func (s *Service) unsubscribe(ctx context.Context, principal string, p subscriptionRequest) error {
	id, err := s.identity(principal, p)
	if err != nil {
		return err
	}
	unlock := s.lock(id)
	defer unlock()
	return s.index.Batch(ctx, func(b *messaging.Batch) error {
		_, err := b.Tx().ExecContext(ctx, "DELETE FROM inbox_subscriptions WHERE id=? AND principal=?", id, principal)
		return err
	})
}
func (s *Service) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
