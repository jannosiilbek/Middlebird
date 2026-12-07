package email

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// MailboxLists accesses only IDs and provider pagination tokens from the selected mailbox.
type MailboxLists interface {
	DraftPage(context.Context, Account, string, int) ([]string, string, error)
	QueryPage(context.Context, Account, string, string, int) ([]string, string, error)
	AddLabel(context.Context, Account, []string, string) error
}

const maxLabelMatches = 100

type plan struct {
	account, owner, caller, label string
	ids                           []string
	expires                       time.Time
	busy, done                    bool
}
type planStore struct {
	mu    sync.Mutex
	plans map[string]*plan
}
type draftListInput struct {
	Account string `json:"account" jsonschema:"Exact mailbox ID from inbox_list_accounts."`
	Cursor  string `json:"cursor,omitempty" jsonschema:"Next cursor returned for this mailbox."`
	Limit   int    `json:"limit,omitempty" jsonschema:"Drafts per page, 1 to 100, default 25."`
}
type mailboxPage struct {
	Messages []string `json:"message_ids" jsonschema:"Middlebird message IDs in this mailbox."`
	Next     string   `json:"next_cursor,omitempty" jsonschema:"Cursor for the next page in the same mailbox."`
}
type labelPreviewInput struct {
	Account string `json:"account" jsonschema:"Exact mailbox ID from inbox_list_accounts."`
	Query   string `json:"query" jsonschema:"Native mailbox search query selecting individual messages."`
	Label   string `json:"label" jsonschema:"Name of one existing user-created label to add."`
}
type labelPreview struct {
	Messages []string `json:"message_ids" jsonschema:"Exact matching messages, up to 100; partial selections cannot be applied."`
	Count    int      `json:"count" jsonschema:"Number of matching message IDs shown."`
	Complete bool     `json:"complete" jsonschema:"True when every matching ID is present."`
	Plan     string   `json:"plan_id,omitempty" jsonschema:"Short-lived plan bound to this caller, mailbox, label and message set."`
}
type applyInput struct {
	Account  string `json:"account" jsonschema:"Mailbox ID used for the preview."`
	Plan     string `json:"plan_id" jsonschema:"Plan ID from the reviewed preview."`
	Approved bool   `json:"approved" jsonschema:"True only after the user approves this exact preview."`
}
type applyResult struct {
	Count int `json:"count" jsonschema:"Number of pinned message IDs submitted to the provider."`
}

func (c *ToolsConfig) mailboxOperations(w *WriteConfig) []api.Operation {
	return []api.Operation{
		api.New(api.Spec{Name: c.name("list_drafts"), Route: c.route("GET", "/drafts"), Title: "List " + c.Title + " drafts", Description: "List one page of draft message IDs in a specific mailbox. Read individual drafts by message ID.", Scope: ScopeRead, Effect: api.Read(true)}, c.listDrafts),
		api.New(api.Spec{Name: c.name("preview_label_by_query"), Route: c.route("GET", "/labels/preview"), Title: "Preview adding a label to matching messages", Description: "Show exact message IDs for a native mailbox query. A complete nonempty selection of up to 100 messages receives a ten-minute plan. Review the result with the user before applying.", Scope: ScopeRead, Effect: api.Read(true)}, func(ctx context.Context, in labelPreviewInput) (labelPreview, string, error) {
			return c.previewLabel(ctx, w, in)
		}),
		api.New(api.Spec{Name: c.name("apply_label_plan"), Route: c.route("POST", "/labels/apply"), Title: "Apply an approved message label plan", Description: "After explicit approval of the preview, add its existing user label to only its pinned individual messages. Requires read and write access.", Scope: ScopeWrite, Effect: api.Write(false, true)}, func(ctx context.Context, in applyInput) (applyResult, string, error) { return c.applyLabel(ctx, w, in) }),
	}
}
func (c *ToolsConfig) exactMailbox(ctx context.Context, id string) (Account, error) {
	if err := c.Ready(); err != nil {
		return Account{}, err
	}
	if id == "" || !strings.HasPrefix(id, c.Network+":") {
		return Account{}, api.Invalid("provide the exact mailbox ID")
	}
	return c.accountByID(ctx, id)
}
func (c *ToolsConfig) listDrafts(ctx context.Context, in draftListInput) (mailboxPage, string, error) {
	var out mailboxPage
	a, err := c.exactMailbox(ctx, in.Account)
	if err != nil {
		return out, "", err
	}
	if in.Limit == 0 {
		in.Limit = 25
	}
	if in.Limit < 1 || in.Limit > 100 || len(in.Cursor) > 4096 {
		return out, "", api.Invalid("invalid page size or cursor")
	}
	var token struct{ Account, Owner, Page string }
	if in.Cursor != "" {
		raw, e := base64.RawURLEncoding.DecodeString(in.Cursor)
		if e != nil || json.Unmarshal(raw, &token) != nil || token.Account != a.ID || token.Owner != a.Address || token.Page == "" {
			return out, "", api.Invalid("cursor belongs to another mailbox or is invalid")
		}
	}
	ids, next, err := c.Lists.DraftPage(ctx, a, token.Page, in.Limit)
	if err != nil {
		return out, "", err
	}
	out.Messages = ids
	if next != "" {
		token.Account, token.Owner, token.Page = a.ID, a.Address, next
		raw, e := json.Marshal(token)
		if e != nil {
			return out, "", e
		}
		out.Next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return out, fmt.Sprintf("%d drafts.", len(ids)), nil
}
func (c *ToolsConfig) previewLabel(ctx context.Context, w *WriteConfig, in labelPreviewInput) (labelPreview, string, error) {
	out := labelPreview{Messages: []string{}}
	a, err := c.exactMailbox(ctx, in.Account)
	if err != nil {
		return out, "", err
	}
	if strings.TrimSpace(in.Query) == "" || len(in.Query) > 2048 || strings.TrimSpace(in.Label) == "" || len(in.Label) > 256 {
		return out, "", api.Invalid("provide a bounded query and an existing user label name")
	}
	catalog, err := c.Store.labels(ctx, c.Network, a.ID, false)
	if err != nil {
		return out, "", err
	}
	var labels []string
	for _, l := range catalog {
		if l.Type == "user" && strings.EqualFold(l.Name, in.Label) {
			labels = append(labels, l.NativeID)
		}
	}
	if len(labels) != 1 {
		return out, "", api.Invalid("label must identify exactly one existing user label in this account")
	}
	seen := map[string]bool{}
	page := ""
	for range 10 {
		ids, next, e := c.Lists.QueryPage(ctx, a, in.Query, page, maxLabelMatches+1)
		if e != nil {
			return out, "", e
		}
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			if len(out.Messages) < maxLabelMatches {
				out.Messages = append(out.Messages, id)
			}
		}
		if len(seen) > maxLabelMatches || next != "" && next == page {
			break
		}
		if next == "" {
			out.Complete = true
			break
		}
		page = next
	}
	slices.Sort(out.Messages)
	out.Count = len(out.Messages)
	if !out.Complete || out.Count == 0 {
		return out, fmt.Sprintf("Showing %d matches. No applicable plan.", out.Count), nil
	}
	now := w.now()
	p := &plan{account: a.ID, owner: a.Address, caller: api.CallerOf(ctx).Name, label: labels[0], ids: slices.Clone(out.Messages), expires: now.Add(10 * time.Minute)}
	c.plans.mu.Lock()
	defer c.plans.mu.Unlock()
	if c.plans.plans == nil {
		c.plans.plans = map[string]*plan{}
	}
	maps.DeleteFunc(c.plans.plans, func(_ string, p *plan) bool { return !p.busy && !p.expires.After(now) })
	if len(c.plans.plans) >= 128 {
		return out, "", api.Precondition("too many active plans; retry after expiration")
	}
	out.Plan = rand.Text()
	c.plans.plans[out.Plan] = p
	return out, fmt.Sprintf("Review %d messages before approving the plan.", out.Count), nil
}
func (c *ToolsConfig) applyLabel(ctx context.Context, w *WriteConfig, in applyInput) (applyResult, string, error) {
	var out applyResult
	if !in.Approved {
		return out, "", api.Invalid("explicit approval of the exact preview is required")
	}
	if !api.CallerAllows(ctx, ScopeRead) && !api.CallerAllows(ctx, c.Network+":read") {
		return out, "", api.PermissionDenied("read access is required for the reviewed plan")
	}
	a, err := c.exactMailbox(ctx, in.Account)
	if err != nil {
		return out, "", err
	}
	c.plans.mu.Lock()
	p := c.plans.plans[in.Plan]
	if p == nil || p.account != a.ID || p.owner != a.Address || p.caller != api.CallerOf(ctx).Name || !p.expires.After(w.now()) || p.busy {
		c.plans.mu.Unlock()
		return out, "", api.Precondition("plan is invalid, expired, or in progress")
	}
	out.Count = len(p.ids)
	if p.done {
		c.plans.mu.Unlock()
		return out, "Plan already applied.", nil
	}
	p.busy = true
	c.plans.mu.Unlock()
	err = c.Lists.AddLabel(ctx, a, p.ids, p.label)
	c.plans.mu.Lock()
	p.busy = false
	p.done = err == nil
	c.plans.mu.Unlock()
	if err != nil {
		return applyResult{}, "", err
	}
	return out, fmt.Sprintf("Applied label to %d pinned messages.", out.Count), nil
}
