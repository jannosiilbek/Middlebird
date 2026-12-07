package messaging

// IdentifierInfo is a phone number, email or username in tool output.
type IdentifierInfo struct {
	Kind  string `json:"kind" jsonschema:"phone, email or username."`
	Value string `json:"value" jsonschema:"Normalised value: phones in E.164 (+12025550123), emails and usernames lowercased."`
}

// HandleInfo is one identity of a contact on one network, or one of their
// address-book cards, in tool output.
type HandleInfo struct {
	ID          string           `json:"id" jsonschema:"Handle ID, as used for sender_id in messages (e.g. whatsapp:12025550153@s.whatsapp.net), or card ID (applecontacts:<account>/<card>, gcontacts:<account>/people/<id>)."`
	Network     string           `json:"source" jsonschema:"Where it is: a network (whatsapp, telegram, imessage, messenger, linkedin, slack, gmail, outlook) or, for a card, a contacts app (applecontacts, gcontacts)."`
	Name        string           `json:"name" jsonschema:"Its name there: the network's display name, or the name on the card."`
	Identifiers []IdentifierInfo `json:"identifiers,omitempty" jsonschema:"Phone numbers, emails and usernames known for it."`
	Link        string           `json:"link" jsonschema:"How it was linked to the contact: confirmed (by the user), or auto."`
	Method      string           `json:"method" jsonschema:"Evidence for the link: manual (merged by the user), split (split out by the user), phone or email (shares one with the contact's other handles or cards), name (the full name on an address-book card, on a network without phone numbers or emails, and no one else carries it), self (the user's own accounts) or single (nothing else to link)."`
	Confidence  float64          `json:"confidence" jsonschema:"Confidence of the link, 0 to 1."`
}

// ContactRef names the contact behind a handle, in tool output.
type ContactRef struct {
	ID           string `json:"id,omitempty" jsonschema:"Contact ID (p_…) for contacts_get_contact or the contact filter. Empty if the handle is not linked to a contact yet."`
	Name         string `json:"name" jsonschema:"Best-known name; may be a phone number or email address."`
	HandleID     string `json:"handle_id" jsonschema:"The contact's handle on this network, e.g. telegram:user123 or gmail:ann@example.com."`
	Organization string `json:"organization,omitempty" jsonschema:"Their company or organisation, as on the contact (see contacts_get_contact)."`
}

// PossibleMatchInfo is a contact that might be the same human.
type PossibleMatchInfo struct {
	PersonID string   `json:"contact_id" jsonschema:"ID of the other contact."`
	Name     string   `json:"name" jsonschema:"Their name."`
	Networks []string `json:"sources" jsonschema:"Networks and contacts apps they are on."`
}

// PersonInfo is a contact across networks and contacts apps, in tool output.
type PersonInfo struct {
	ID           string              `json:"id" jsonschema:"Contact ID (p_…), stable across merges. Pass it as contact_id to the contacts tools or as contact to the inbox tools for an exact match."`
	Name         string              `json:"name" jsonschema:"Best-known name: from an address-book card, else the most trusted network name."`
	IsMe         bool                `json:"is_me" jsonschema:"True for the user themself."`
	Tier         string              `json:"tier" jsonschema:"contact: someone the user deals with (an address-book card the user saved, a one-to-one chat, an email thread the user wrote in, or a link the user confirmed). acquaintance: only seen in groups, mail the user never answered, or a contact Google made by itself."`
	Organization string              `json:"organization,omitempty" jsonschema:"Their company or organisation: the one set with contacts_update_contact, else the one on their address-book card."`
	Handles      []HandleInfo        `json:"handles" jsonschema:"The contact's identities on each messaging network and email."`
	Cards        []HandleInfo        `json:"cards,omitempty" jsonschema:"The contact's address-book cards in Apple Contacts and Google Contacts."`
	Possible     []PossibleMatchInfo `json:"possible_matches,omitempty" jsonschema:"Other contacts that may be the same human but were not linked: the same full name with no shared phone or email. Confirm with the user before merging them with contacts_link_contacts."`
}

// PersonInfoOf describes a person for tool output.
func PersonInfoOf(p Person) *PersonInfo {
	out := &PersonInfo{ID: p.ID, Name: p.Name, IsMe: p.IsMe, Tier: p.Tier, Organization: p.Organization, Handles: []HandleInfo{}}
	for _, h := range p.Handles {
		hi := HandleInfo{ID: h.ID, Network: h.Network, Name: h.Name, Link: h.Status, Method: h.Method, Confidence: h.Confidence}
		for _, i := range h.Identifiers {
			hi.Identifiers = append(hi.Identifiers, IdentifierInfo(i))
		}
		if h.Card {
			out.Cards = append(out.Cards, hi)
		} else {
			out.Handles = append(out.Handles, hi)
		}
	}
	for _, m := range p.Possible {
		out.Possible = append(out.Possible, PossibleMatchInfo(m))
	}
	return out
}
