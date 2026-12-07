package inbox

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Filters are the filters inbox_search and inbox_list_conversations share,
// with the same names and meaning: who, where and when.
type Filters struct {
	Contact string `json:"contact,omitempty" jsonschema:"Only what is with this contact on every network: their one-to-one chats and email threads, and what they wrote in groups. A contact ID (p_…, from contacts_list_contacts), name, phone, email or handle."`
	Where
	Types  []string `json:"types,omitempty" jsonschema:"Only these conversation types: direct, group, channel or email."`
	After  string   `json:"after,omitempty" jsonschema:"Only after this time (RFC 3339, 2026-10-31T09:00 in the user's time zone, or a date for its start): messages sent after it; conversations with a message after it."`
	Before string   `json:"before,omitempty" jsonschema:"Only before this time (same forms; a date means the start of that day): messages sent before it; conversations whose newest message is before it."`
}

// Where selects networks and accounts, in every inbox tool that reads more
// than one conversation.
type Where struct {
	Networks []string `json:"sources,omitempty" jsonschema:"Only these sources: whatsapp, telegram, imessage, messenger, linkedin, slack, gmail or outlook. Omit for every one your token may read."`
	Accounts []string `json:"accounts,omitempty" jsonschema:"Only these accounts, as inbox_list_accounts names them: a chat network (whatsapp), workspace (slack:T123) or mailbox (outlook:work or gmail:work; an unqualified alias means Gmail)."`
}

// scope is Filters resolved for one caller.
type scope struct {
	nets          []string
	conversations messaging.ConversationFilter
	contact       *messaging.PersonScope
	contactInfo   *messaging.PersonInfo
	after, before time.Time
}

// resolve checks the filters and applies the caller's networks. A contact
// filter writes a header line to b.
func (c *Connector) resolve(ctx context.Context, s *messaging.Store, f Filters, b *strings.Builder) (scope, error) {
	var sc scope
	var err error
	if sc.conversations, err = f.filter(ctx); err != nil {
		return sc, err
	}
	sc.nets = sc.conversations.Networks
	for _, t := range f.Types {
		ct := messaging.ConversationType(t)
		if !slices.Contains(messaging.ConversationTypes, ct) {
			return sc, api.Invalid("unknown type %q; use direct, group, channel or email", t)
		}
		sc.conversations.Types = append(sc.conversations.Types, ct)
	}
	if sc.after, sc.before, err = connector.ParseWindow(f.After, f.Before, connector.UserZone()); err != nil {
		return sc, err
	}
	if f.Contact != "" {
		p, err := s.ScopeFor(ctx, f.Contact, sc.nets)
		if err != nil {
			return sc, err
		}
		sc.contact, sc.contactInfo = &p, messaging.PersonInfoOf(p.Person)
		fmt.Fprintf(b, "Contact: %s (%s)\n", sc.contactInfo.Name, sc.contactInfo.ID)
	}
	return sc, nil
}

// filter is the conversation filter of the networks and accounts the
// caller asks for and may read.
func (w Where) filter(ctx context.Context) (messaging.ConversationFilter, error) {
	nets, err := messaging.Readable(ctx, w.Networks)
	if err != nil {
		return messaging.ConversationFilter{}, err
	}
	prefixes, err := accountPrefixes(w.Accounts)
	if err != nil {
		return messaging.ConversationFilter{}, err
	}
	return messaging.ConversationFilter{Networks: nets, IDPrefixes: prefixes}, nil
}

// accountPrefixes turns accounts as inbox_list_accounts names them into
// conversation ID prefixes.
func accountPrefixes(accounts []string) ([]string, error) {
	var out []string
	for _, a := range accounts {
		a = strings.TrimSpace(a)
		if strings.HasPrefix(a, "slack:") {
			prefix, ok := messaging.AccountPrefix(a)
			if !ok {
				return nil, api.Invalid("use an exact Slack workspace account from inbox_list_accounts")
			}
			out = append(out, prefix)
			continue
		}
		if a != "slack" && a != "outlook" && slices.Contains(messaging.NetworkOrder, a) { // Legacy network-wide filter, including bare gmail.
			out = append(out, a+":")
			continue
		}
		network, alias, qualified := strings.Cut(a, ":")
		if !qualified {
			network, alias = "gmail", a // legacy unqualified aliases select Gmail only
		}
		if !slices.Contains(messaging.EmailNetworks, network) || alias == "" || strings.ContainsAny(alias, "/:") {
			return nil, api.NotFound("account %q is not an account from inbox_list_accounts, e.g. whatsapp or gmail:work", a)
		}
		out = append(out, network+":"+strings.ToLower(alias)+"/")
	}
	return out, nil
}

// filterSchema adds the shared filters' enums and formats.
func filterSchema() func(*jsonschema.Schema) {
	types := make([]string, len(messaging.ConversationTypes))
	for i, t := range messaging.ConversationTypes {
		types[i] = string(t)
	}
	return api.Refine(api.Enum("sources", messaging.NetworkOrder...), api.Enum("types", types...))
}
