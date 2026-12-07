package gcontacts

import (
	"context"
	"fmt"
	"sync"

	people "google.golang.org/api/people/v1"

	"github.com/jannosiilbek/Middlebird/internal/google/googlefake"
)

// NewFake returns the empty account of address.
func NewFake(address string) *Fake { return &Fake{address: address} }

// Fake is an in-memory Google Contacts account, the People API of Middlebird's
// tests and simulator (see Connector.UseFakes). Middlebird only reads it, so
// its Hooks are told no writes.
type Fake struct {
	googlefake.Hooks
	address string

	mu       sync.Mutex
	contacts []*people.Person
	other    []*people.Person
}

// Contact is a contact to put in a fake account (see Fake.AddContact).
type Contact struct {
	Name, Phone, Email, Org string
}

// AddContact adds c to the user's contacts.
func (f *Fake) AddContact(c Contact) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := person(fmt.Sprintf("people/c%d", len(f.contacts)+1), c.Name, c.Phone, c.Email)
	if c.Org != "" {
		p.Organizations = []*people.Organization{{Name: c.Org}}
	}
	f.contacts = append(f.contacts, p)
}

// Contacts implements the People API (api).
func (f *Fake) Contacts(context.Context) ([]*people.Person, error) {
	if err := f.Check("Contacts"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.contacts, nil
}

// OtherContacts implements the People API (api).
func (f *Fake) OtherContacts(context.Context) ([]*people.Person, error) {
	if err := f.Check("OtherContacts"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.other, nil
}

func person(id, name, phone, email string) *people.Person {
	p := &people.Person{ResourceName: id, Names: []*people.Name{{DisplayName: name}}}
	if phone != "" {
		p.PhoneNumbers = []*people.PhoneNumber{{Value: phone}}
	}
	if email != "" {
		p.EmailAddresses = []*people.EmailAddress{{Value: email}}
	}
	return p
}
