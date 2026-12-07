package mcpevents

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// PreviewInput bounds the historical sample independently of optional subscription filters.
type PreviewInput struct {
	Event string `json:"event,omitempty" jsonschema:"inbox.message.created (default) or inbox.message.tag_added."`
	filterFields
	Limit int `json:"limit,omitempty" jsonschema:"Maximum eligible account receipts examined. Default 100, maximum 500."`
}

// UnmarshalJSON rejects null and explicitly empty criteria just as registration does.
func (p *PreviewInput) UnmarshalJSON(data []byte) error {
	type plain PreviewInput
	if err := json.Unmarshal(data, (*plain)(p)); err != nil {
		return err
	}
	return validateEnvelopeFields(data)
}

// Preview checks scope before touching the catalog or resolving an account.
func Preview(ctx context.Context, index *messaging.Store, in PreviewInput) (messaging.ReceiptPreview, error) {
	return preview(ctx, index, in, currentOwner, time.Now())
}
func preview(ctx context.Context, index *messaging.Store, in PreviewInput, ownerFor func(context.Context, string) (string, error), now time.Time) (messaging.ReceiptPreview, error) {
	var empty messaging.ReceiptPreview
	f := filters(in.filterFields)
	if _, err := messaging.Readable(ctx, []string{f.network()}); err != nil {
		return empty, err
	}
	if in.Limit == 0 {
		in.Limit = 100
	}
	if !f.valid() || in.Limit < 1 || in.Limit > 500 {
		return empty, api.Invalid("invalid account, filter or sample size")
	}
	if in.Event != "" && in.Event != eventName && (in.Event != tagEventName || !f.validTagEvent()) {
		return empty, api.Invalid("invalid event or tag-added filters")
	}
	if _, err := f.identityJSON(); err != nil {
		return empty, api.Invalid("%s", err)
	}
	rules, err := f.Normalize(f.Account)
	if err != nil {
		return empty, err
	}
	owner, err := ownerFor(ctx, f.Account)
	if err != nil {
		return empty, err
	}
	inc, exc, err := resolveTags(ctx, index, f)
	if err != nil {
		return empty, err
	}
	return index.PreviewReceipts(ctx, messaging.ArrivalFilter{Owner: owner, Account: f.Account, Conversation: f.Conversation, Sender: f.Sender, Rules: rules, IncludeTagIDs: inc, ExcludeTagIDs: exc, Started: now.Add(-retention).UnixMilli(), TagAdded: in.Event == tagEventName}, in.Limit)
}
