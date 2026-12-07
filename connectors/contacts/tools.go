package contacts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/contacts"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// --- wire types ---

// AccountInfo describes a contacts account in tool output.
type AccountInfo struct {
	Source       string `json:"source" jsonschema:"Contacts app: applecontacts (the macOS address book) or gcontacts (Google Contacts)."`
	SourceTitle  string `json:"source_title" jsonschema:"The contacts app's name, e.g. Google Contacts."`
	Account      string `json:"account" jsonschema:"Account ID, e.g. gcontacts:work, or applecontacts:<ID> for one of the accounts macOS Contacts syncs."`
	Alias        string `json:"alias" jsonschema:"Account alias, the part after the colon."`
	Name         string `json:"name" jsonschema:"The account as the user knows it: an email address or the account's name in Contacts (iCloud, On My Mac)."`
	State        string `json:"state" jsonschema:"starting: reading for the first time; ok: synced and re-read every few minutes; auth_error: access was denied or revoked, see detail for what the user must do; error: other problem, see detail (Middlebird retries, and keeps the cards it had); not_logged_in: in the index but no longer connected."`
	Detail       string `json:"detail" jsonschema:"Human-readable explanation of the state."`
	LastSyncedAt string `json:"last_synced_at,omitempty" jsonschema:"When Middlebird last read the account, RFC 3339 in UTC."`
	Cards        int    `json:"cards" jsonschema:"Cards of the account in Middlebird's index."`
}

// ContactSummary is a contact with how much the user talks with them.
type ContactSummary struct {
	messaging.PersonInfo
	MessageCount  int     `json:"message_count" jsonschema:"Messages between the user and the contact on the networks your token may read: theirs anywhere plus both sides of one-to-one chats and email threads."`
	LastContactAt string  `json:"last_contact_at,omitempty" jsonschema:"Time of the newest such message, RFC 3339 in UTC. Omitted if they never wrote to each other."`
	Automated     bool    `json:"automated" jsonschema:"True if none of the contact's handles reads replies: no-reply and similar email, SMS sender names and short codes, Telegram's service account."`
	Score         float64 `json:"score,omitempty" jsonschema:"With query: how well the contact matched, 0 to 1."`
	MatchedBy     string  `json:"matched_by,omitempty" jsonschema:"With query: what matched: name, phone, email, username or id."`
}

// ListAccountsInput is the input of contacts_list_accounts.
type ListAccountsInput struct {
	Sources []string `json:"sources,omitempty" jsonschema:"Only these contacts apps. Omit for all your token may read."`
}

// ListAccountsOutput is the output of contacts_list_accounts.
type ListAccountsOutput struct {
	Accounts []AccountInfo `json:"accounts" jsonschema:"Accounts per contacts app."`
}

// Sorts of contacts_list_contacts.
var sorts = []string{messaging.SortRecent, messaging.SortMessages, messaging.SortName}

// allTiers is the tier value for both tiers.
const allTiers = "all"

var tiers = []string{messaging.TierContact, messaging.TierAcquaintance, allTiers}

// ListContactsInput is the input of contacts_list_contacts.
type ListContactsInput struct {
	Query     string   `json:"query,omitempty" jsonschema:"Find contacts: a name (accents, case and small typos don't matter), a phone number in any format (local numbers are read as Estonian), an email address, an @username, a handle ID or a contact ID. Results are then best match first. Omit to list contacts."`
	Sources   []string `json:"sources,omitempty" jsonschema:"Only contacts with a card in these contacts apps: applecontacts, gcontacts."`
	Networks  []string `json:"networks,omitempty" jsonschema:"Only contacts with a handle on these networks: whatsapp, telegram, imessage, messenger, linkedin or gmail."`
	After     string   `json:"after,omitempty" jsonschema:"Only contacts last in contact after this time (RFC 3339, 2026-10-31T09:00 in the user's time zone, or a date for its start)."`
	Before    string   `json:"before,omitempty" jsonschema:"Only contacts last in contact before this time (same forms; a date means the start of that day). Leaves out contacts never in contact."`
	Sort      string   `json:"sort,omitempty" jsonschema:"recent (default): most recent contact first, never in contact last. messages: most messages first. name: by name. With query it orders equally good matches."`
	Automated string   `json:"automated,omitempty" jsonschema:"include (default), exclude or only contacts that don't read replies (see automated in the output)."`
	Tier      string   `json:"tier,omitempty" jsonschema:"contact: people the user deals with (see tier in the output); acquaintance: people only seen in groups or in mail never answered; all: both. Default contact when listing, all with query."`
	Limit     int      `json:"limit,omitempty" jsonschema:"Maximum contacts, 1 to 100. Default 20."`
	connector.Page
}

// ListContactsOutput is the output of contacts_list_contacts.
type ListContactsOutput struct {
	Contacts []ContactSummary `json:"contacts" jsonschema:"Matching contacts, in the order asked for. The user is left out unless query names them."`
	connector.NextPage
}

// GetContactInput is the input of contacts_get_contact.
type GetContactInput struct {
	ContactID string `json:"contact_id" jsonschema:"Contact ID (p_…) from contacts_list_contacts or an inbox tool."`
}

// GetContactOutput is the output of contacts_get_contact.
type GetContactOutput struct {
	Contact       ContactSummary               `json:"contact" jsonschema:"The contact with cards, handles, links and possible matches."`
	Conversations []messaging.ConversationInfo `json:"conversations" jsonschema:"One-to-one chats and email threads with the contact, most recent first (up to 100)."`
	Groups        []messaging.ConversationInfo `json:"groups" jsonschema:"Group conversations the contact is in, most recent first (up to 50)."`
	GroupCount    int                          `json:"group_count" jsonschema:"Number of group conversations the contact is in."`
}

// LinkContactsInput is the input of contacts_link_contacts.
type LinkContactsInput struct {
	Action    string   `json:"action" jsonschema:"merge: these handles and cards are one contact (into contact_id if given). split: take them out of their contact into one of their own; use it when the user says they are not the same person, which lasts. reject: they are not contact_id. reset: forget earlier manual decisions about them."`
	HandleIDs []string `json:"handle_ids" jsonschema:"Handle or card IDs from a contact's handles and cards (e.g. telegram:user123, gcontacts:work/people/c42)."`
	ContactID string   `json:"contact_id,omitempty" jsonschema:"For merge: the contact to merge into. For reject: the contact they are not."`
}

// LinkContactsOutput is the output of contacts_link_contacts.
type LinkContactsOutput struct {
	Contacts []messaging.PersonInfo `json:"contacts" jsonschema:"The contacts the handles and cards belong to afterwards."`
}

// UpdateContactInput is the input of contacts_update_contact.
type UpdateContactInput struct {
	ContactID    string  `json:"contact_id" jsonschema:"Contact ID (p_…) from contacts_list_contacts or an inbox tool."`
	Organization *string `json:"organization,omitempty" jsonschema:"Their company or organisation, e.g. Acme OÜ. Empty goes back to the one on their address-book card."`
}

// UpdateContactOutput is the output of contacts_update_contact.
type UpdateContactOutput struct {
	Contact messaging.PersonInfo `json:"contact" jsonschema:"The contact as it is now."`
}

// GetPhotoInput is the input of contacts_get_photo.
type GetPhotoInput struct {
	ContactID string `json:"contact_id" jsonschema:"Contact ID (p_…) from contacts_list_contacts or an inbox tool."`
}

// --- tools ---

const local = "Reads Middlebird's local index of contacts apps and messaging networks, so it is fast and contacts nobody. "

// Operations implements connector.Connector.
func (c *Connector) Operations() []api.Operation {
	read := func(t api.Operation) api.Operation { return t.WithAnyOf(domain.Scopes("read")...) }
	sourceEnum := api.Enum("sources", contacts.SourceOrder...)
	return []api.Operation{
		read(api.New(api.Spec{
			Name:  "contacts_list_accounts",
			Route: "GET /v1/contacts/accounts",
			Title: "List contacts apps and accounts",
			Description: "Lists the user's contacts apps (Apple Contacts, Google Contacts), each account with its connection state and how many cards Middlebird holds. " +
				"Check it when a contact seems missing: its detail says when the user has to grant access or log in again. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[ListAccountsInput](sourceEnum),
			Scope:  ScopeRead,
		}, c.listAccounts)),

		read(api.New(api.Spec{
			Name:  "contacts_list_contacts",
			Route: "GET /v1/contacts",
			Title: "Find or list contacts",
			Description: "Finds contacts by name, phone number in any format, email, @username, handle or contact ID (query), or lists them, most recent contact first. " +
				"A contact is one person across every contacts app and network: their address-book cards and their handles on WhatsApp, Telegram, iMessage, Messenger, LinkedIn and email, " +
				"each with how it was linked, plus message count and last contact. Listing shows contacts the user deals with; people only seen in groups or in mail never answered are acquaintances (tier), found by query or tier all. " +
				"Filter by sources (contacts apps), networks, after/before last contact, automated and tier; sort by recent, messages or name. " +
				"Use it first when the user names someone, then pass the contact ID to contacts_get_contact, or as contact to inbox_get_messages for everything with them. " +
				local + "Results are paged with cursor.",
			Effect: api.Read(false),
			Input: api.Schema[ListContactsInput](api.Refine(sourceEnum, api.Enum("networks", messaging.NetworkOrder...), api.Enum("sort", sorts...),
				api.Enum("automated", connector.Include, connector.Exclude, connector.Only), api.Enum("tier", tiers...), api.Bounds("limit", 1, 100, 20))),
			Scope: ScopeRead,
		}, c.listContacts)),

		read(api.New(api.Spec{
			Name:  "contacts_get_contact",
			Route: "GET /v1/contacts/{contact_id}",
			Title: "Get contact",
			Description: "Returns one contact in full: names, address-book cards, every phone number, email and username with where it came from, handles on each network " +
				"with how each was linked and how confident that is, possible matches, their one-to-one chats and email threads, the groups they are in, message count and last contact. " +
				"Read the messages with inbox_get_messages contact=<contact ID>. Fails if the contact ID is unknown. " + local,
			Effect: api.Read(false),
			Input:  api.Schema[GetContactInput](api.Required("contact_id")),
			Scope:  ScopeRead,
		}, c.getContact)),

		read(api.New(api.Spec{
			Name:  "contacts_get_photo",
			Route: "GET /v1/contacts/{contact_id}/photo",
			Title: "Get contact photo",
			Description: "Returns a contact's photo from their address-book cards (Apple Contacts, then Google Contacts), read from the contacts app at once. " +
				"MCP clients get it as image content; the HTTP API answers with the image itself. Fails with not found when no card of theirs has a photo.",
			Effect: api.Read(true),
			Input:  api.Schema[GetPhotoInput](api.Required("contact_id")),
			Scope:  ScopeRead,
		}, c.getPhoto)),

		api.New(api.Spec{
			Name:  "contacts_link_contacts",
			Route: "POST /v1/contacts/links",
			Title: "Change how contacts are linked",
			Description: "Corrects how Middlebird groups handles and cards into contacts: merge them into one contact, split them out (for 'not the same person'), " +
				"reject one wrong match, or reset to automatic linking. Manual decisions are kept from then on. Only use it on the user's instruction or after the user confirmed a possible match. " +
				"It changes only Middlebird's local index, never a contacts app or network. Fails on unknown handle or card IDs.",
			Effect: api.WriteLocal(true, true),
			Input: api.Schema[LinkContactsInput](api.Refine(
				api.Enum("action", string(messaging.LinkMerge), string(messaging.LinkSplit), string(messaging.LinkReject), string(messaging.LinkReset)),
				api.Items("handle_ids", 1, 0))),
			Scope: ScopeManage,
		}, c.linkContacts),

		api.New(api.Spec{
			Name:  "contacts_update_contact",
			Route: "PATCH /v1/contacts/{contact_id}",
			Title: "Update contact",
			Description: "Sets what Middlebird knows about a contact beyond their cards: their organisation, which then shows on the contact everywhere, Attention included. " +
				"Only the fields given change; an empty organisation goes back to the one on their address-book card. " +
				"It changes only Middlebird's local index, never a contacts app. Returns the contact.",
			Effect: api.WriteLocal(true, true),
			Input:  api.Schema[UpdateContactInput](api.Required("contact_id")),
			Scope:  ScopeManage,
		}, c.updateContact),
	}
}

// --- access ---

// seen is what of the contacts a caller may see: cards in apps, handles
// on nets.
type seen struct{ apps, nets []string }

// visible returns what the caller may see. Reading no network is fine: it
// then sees cards only.
func visible(ctx context.Context) (seen, error) {
	apps, err := domain.Allowed(ctx, nil, "read")
	if err != nil {
		return seen{}, err
	}
	nets, _ := messaging.Readable(ctx, nil)
	return seen{apps, nets}, nil
}

func (v seen) all() []string { return append(slices.Clone(v.apps), v.nets...) }

// summary describes a contact found on v.
func (v seen) summary(m messaging.PersonMatch) ContactSummary {
	p := messaging.PersonInfoOf(m.Person)
	all := v.all()
	// Possible matches only where the caller may look.
	p.Possible = slices.DeleteFunc(p.Possible, func(pm messaging.PossibleMatchInfo) bool {
		return !slices.ContainsFunc(pm.Networks, func(n string) bool { return slices.Contains(all, n) })
	})
	return ContactSummary{PersonInfo: *p, MessageCount: m.Messages, LastContactAt: connector.RFC3339(m.Last), Automated: m.Automated, Score: m.Score, MatchedBy: m.Matched}
}

// --- handlers ---

func (c *Connector) listAccounts(ctx context.Context, in ListAccountsInput) (ListAccountsOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	counts, err := s.CardCounts(ctx)
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	out := ListAccountsOutput{Accounts: []AccountInfo{}}
	var b strings.Builder
	err = domain.EachAccount(ctx, contacts.Indexed{Store: s}, in.Sources, &b, func(name string, src contacts.Source, ok bool, st sources.AccountStatus) error {
		title := name
		if ok {
			title = src.Title()
		}
		a := AccountInfo{Source: name, SourceTitle: title, Account: st.Account.ID, Alias: st.Account.Alias, Name: st.Account.Name, State: st.State, Detail: st.Detail,
			LastSyncedAt: connector.RFC3339(st.LastSyncedAt), Cards: counts[st.Account.ID]}
		out.Accounts = append(out.Accounts, a)
		fmt.Fprintf(&b, "%s %s (%s): %s, %d cards. %s\n", title, a.Account, connector.OrNone(a.Name), a.State, a.Cards, a.Detail)
		return nil
	})
	if err != nil {
		return ListAccountsOutput{}, "", err
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) listContacts(ctx context.Context, in ListContactsInput) (ListContactsOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return ListContactsOutput{}, "", err
	}
	v, err := visible(ctx)
	if err != nil {
		return ListContactsOutput{}, "", err
	}
	q := messaging.PeopleQuery{Text: in.Query, Networks: v.all(), Sort: in.Sort, Limit: in.Limit, Cursor: in.Cursor}
	if len(in.Sources) > 0 {
		apps, err := domain.Allowed(ctx, in.Sources, "read")
		if err != nil {
			return ListContactsOutput{}, "", err
		}
		q.Having = append(q.Having, apps)
	}
	if len(in.Networks) > 0 {
		nets, err := messaging.Readable(ctx, in.Networks)
		if err != nil {
			return ListContactsOutput{}, "", err
		}
		q.Having = append(q.Having, nets)
	}
	if q.After, q.Before, err = connector.ParseWindow(in.After, in.Before, connector.UserZone()); err != nil {
		return ListContactsOutput{}, "", err
	}
	if q.Automated, err = connector.Included("automated", in.Automated, connector.Include); err != nil {
		return ListContactsOutput{}, "", err
	}
	switch in.Tier {
	case "":
		if strings.TrimSpace(in.Query) == "" {
			q.Tier = messaging.TierContact
		}
	case allTiers:
	case messaging.TierContact, messaging.TierAcquaintance:
		q.Tier = in.Tier
	default:
		return ListContactsOutput{}, "", api.Invalid("unknown tier %q; use contact, acquaintance or all", in.Tier)
	}
	ms, next, err := s.ListPeople(ctx, q)
	if err := connector.CursorError(err, sqlindex.ErrBadCursor); err != nil {
		return ListContactsOutput{}, "", err
	}
	out := ListContactsOutput{Contacts: make([]ContactSummary, 0, len(ms)), NextPage: connector.NextPage{NextCursor: next}}
	var b strings.Builder
	b.WriteString(connector.Summary(len(ms), "contact", next))
	for _, m := range ms {
		cs := v.summary(m)
		out.Contacts = append(out.Contacts, cs)
		contactText(&b, cs)
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) getContact(ctx context.Context, in GetContactInput) (GetContactOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return GetContactOutput{}, "", err
	}
	v, err := visible(ctx)
	if err != nil {
		return GetContactOutput{}, "", err
	}
	p, err := s.GetPerson(ctx, in.ContactID, v.all())
	if errors.Is(err, messaging.ErrNotFound) || (err == nil && len(p.Handles) == 0) {
		return GetContactOutput{}, "", api.NotFound("contact %q not found; contacts_list_contacts looks contacts up", in.ContactID)
	}
	if err != nil {
		return GetContactOutput{}, "", err
	}
	sc, err := s.ScopeOf(ctx, p)
	if err != nil {
		return GetContactOutput{}, "", err
	}
	act, err := s.ActivityWith(ctx, sc)
	if err != nil {
		return GetContactOutput{}, "", err
	}
	m := messaging.PersonMatch{Person: p, Activity: act, Automated: !slices.ContainsFunc(p.Handles, func(h messaging.Handle) bool { return messaging.ReadsReplies(h.ID) })}
	out := GetContactOutput{Contact: v.summary(m), GroupCount: len(sc.Groups)}
	convs := func(ids []string, limit int) ([]messaging.ConversationInfo, error) {
		out := []messaging.ConversationInfo{}
		if len(ids) == 0 || len(v.nets) == 0 {
			return out, nil
		}
		cs, err := s.ListConversations(ctx, messaging.ConversationQuery{Networks: v.nets, IDs: ids, Limit: limit})
		for _, c := range cs {
			out = append(out, messaging.ConversationInfoOf(c))
		}
		return out, err
	}
	if out.Conversations, err = convs(sc.Direct, 100); err != nil {
		return GetContactOutput{}, "", err
	}
	if out.Groups, err = convs(sc.Groups, 50); err != nil {
		return GetContactOutput{}, "", err
	}
	var b strings.Builder
	contactText(&b, out.Contact)
	for _, cv := range out.Conversations {
		fmt.Fprintf(&b, "    chat %s [%s] %s, last %s\n", cv.Name, cv.Network, cv.ID, cv.LastMessageAt)
	}
	for _, g := range out.Groups {
		fmt.Fprintf(&b, "    group %s [%s] %s\n", g.Name, g.Network, g.ID)
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) getPhoto(ctx context.Context, in GetPhotoInput) (api.File, string, error) {
	s, err := c.open()
	if err != nil {
		return api.File{}, "", err
	}
	v, err := visible(ctx)
	if err != nil {
		return api.File{}, "", err
	}
	none := api.NotFound("contact %q has no photo on a card", in.ContactID)
	p, err := s.GetPerson(ctx, in.ContactID, v.apps)
	if errors.Is(err, messaging.ErrNotFound) {
		return api.File{}, "", none
	}
	if err != nil {
		return api.File{}, "", err
	}
	cards := slices.DeleteFunc(slices.Clone(p.Handles), func(h messaging.Handle) bool { return !h.Card })
	slices.SortStableFunc(cards, func(a, b messaging.Handle) int {
		return slices.Index(contacts.SourceOrder, a.Network) - slices.Index(contacts.SourceOrder, b.Network)
	})
	for _, h := range cards {
		src, ok := contacts.Registry.Lookup(h.Network)
		if !ok {
			continue
		}
		data, err := src.Photo(ctx, h.ID)
		if errors.Is(err, messaging.ErrNotFound) {
			continue
		}
		if err != nil {
			return api.File{}, "", err
		}
		mt := http.DetectContentType(data)
		f, err := api.NewFile(api.FileName(p.ID, mt), mt, data)
		if err != nil {
			return api.File{}, "", err
		}
		return f, connector.Text(fmt.Sprintf("%s: %s", p.Name, f.Summary())), nil
	}
	return api.File{}, "", none
}

func (c *Connector) linkContacts(ctx context.Context, in LinkContactsInput) (LinkContactsOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return LinkContactsOutput{}, "", err
	}
	res, err := s.ChangeLinks(ctx, messaging.LinkAction(in.Action), in.HandleIDs, in.ContactID)
	if err != nil {
		return LinkContactsOutput{}, "", err
	}
	out := LinkContactsOutput{Contacts: []messaging.PersonInfo{}}
	seen := map[string]bool{}
	var b strings.Builder
	for _, h := range in.HandleIDs {
		pid := res[h]
		fmt.Fprintf(&b, "%s → %s\n", h, pid)
		if pid == "" || seen[pid] {
			continue
		}
		seen[pid] = true
		p, err := s.GetPerson(ctx, pid, nil)
		if err != nil {
			return LinkContactsOutput{}, "", err
		}
		out.Contacts = append(out.Contacts, *messaging.PersonInfoOf(p))
	}
	return out, connector.Text(b.String()), nil
}

func (c *Connector) updateContact(ctx context.Context, in UpdateContactInput) (UpdateContactOutput, string, error) {
	s, err := c.open()
	if err != nil {
		return UpdateContactOutput{}, "", err
	}
	if in.Organization == nil {
		return UpdateContactOutput{}, "", api.Invalid("nothing to change: give organization")
	}
	err = s.SetOrganization(ctx, in.ContactID, *in.Organization)
	if errors.Is(err, messaging.ErrNotFound) {
		return UpdateContactOutput{}, "", api.NotFound("contact %q not found; contacts_list_contacts looks contacts up", in.ContactID)
	}
	if err != nil {
		return UpdateContactOutput{}, "", err
	}
	p, err := s.GetPerson(ctx, in.ContactID, nil)
	if err != nil {
		return UpdateContactOutput{}, "", err
	}
	out := UpdateContactOutput{Contact: *messaging.PersonInfoOf(p)}
	return out, connector.Text(fmt.Sprintf("%s (%s): organisation %s", p.Name, p.ID, connector.OrNone(p.Organization))), nil
}

// contactText renders a contact for the text result.
func contactText(b *strings.Builder, p ContactSummary) {
	me := ""
	if p.IsMe {
		me = " (the user)"
	}
	fmt.Fprintf(b, "- %s%s, %s: %d messages", p.Name, me, p.ID, p.MessageCount)
	if p.Organization != "" {
		fmt.Fprintf(b, ", %s", p.Organization)
	}
	if p.LastContactAt != "" {
		fmt.Fprintf(b, ", last %s", p.LastContactAt)
	}
	if p.Automated {
		b.WriteString(", automated")
	}
	if p.Tier == messaging.TierAcquaintance {
		b.WriteString(", acquaintance")
	}
	b.WriteString("\n")
	for _, h := range append(slices.Clone(p.Cards), p.Handles...) {
		var ids []string
		for _, i := range h.Identifiers {
			ids = append(ids, i.Value)
		}
		fmt.Fprintf(b, "    %s %s %q (%s by %s)", h.Network, h.ID, h.Name, h.Link, h.Method)
		if len(ids) > 0 {
			fmt.Fprintf(b, " %s", strings.Join(ids, ", "))
		}
		b.WriteString("\n")
	}
	for _, m := range p.Possible {
		fmt.Fprintf(b, "    possibly the same as %s (%s) on %s\n", m.Name, m.PersonID, strings.Join(m.Networks, ", "))
	}
}
