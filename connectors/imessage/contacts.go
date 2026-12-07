package imessage

import (
	"context"
	"slices"

	"github.com/jannosiilbek/Middlebird/internal/addressbook"
)

// contacts maps phone numbers and email addresses to names from the macOS
// address book, to name iMessage and SMS handles. (The applecontacts
// connector brings the cards themselves into the index.) Addresses are
// compared as the linker compares them (address), so a handle is named by
// a card only when the linker would join the two.
type contacts struct {
	byAddress map[string]string // normalised phone or email -> name
}

// loadContacts reads every readable address book; unreadable ones are
// skipped, so a missing permission just means no names.
func loadContacts(ctx context.Context, accounts []addressbook.Account) *contacts {
	c := &contacts{byAddress: map[string]string{}}
	for _, a := range accounts {
		book, err := addressbook.Read(ctx, a)
		if err != nil {
			continue
		}
		for _, card := range book.Cards {
			for _, v := range append(slices.Clone(card.Phones), card.Emails...) {
				c.add(v, card.Name)
			}
		}
	}
	return c
}

// add names a card's phone number or email address.
func (c *contacts) add(value, name string) {
	if _, key := address(value); key != "" && name != "" {
		c.byAddress[key] = name
	}
}

// Name returns the contact name for a handle (phone number or email), or "".
func (c *contacts) Name(handle string) string {
	if c == nil {
		return ""
	}
	if _, key := address(handle); key != "" {
		return c.byAddress[key]
	}
	return ""
}

// Len reports how many addresses have a name.
func (c *contacts) Len() int { return len(c.byAddress) }
