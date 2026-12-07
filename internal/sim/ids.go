package sim

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// The simulated networks' IDs look like the live ones, so the networks'
// own rules (messaging.RegisterNetwork: phone numbers in WhatsApp IDs,
// addresses in iMessage IDs, opaque LinkedIn threads) apply to them alike.

// handle is the ID of person key (or MeKey) on a chat network.
func (w *World) handle(network, key string) string {
	phone, name := w.Me.Phone, w.Me.Name
	if key != MeKey {
		p := w.People[key]
		phone, name = p.Phone, p.Name
		if network == "imessage" && phone == "" && p.Email != "" {
			return network + ":" + p.Email
		}
	}
	phone = messaging.NormalizePhone(phone)
	switch network {
	case "whatsapp":
		if phone != "" {
			return network + ":" + strings.TrimPrefix(phone, "+") + "@s.whatsapp.net"
		}
		return fmt.Sprintf("%s:%d@lid", network, number(key))
	case "imessage":
		if phone != "" {
			return network + ":" + phone
		}
	case "telegram":
		return fmt.Sprintf("%s:user%d", network, number(key))
	case "messenger":
		return fmt.Sprintf("%s:%d", network, number(key))
	case "linkedin":
		return network + ":urn:li:fsd_profile:" + slug(name)
	}
	return fmt.Sprintf("%s:%s", network, key)
}

// ConversationID is the ID of a conversation of the history: a direct one
// is the person's handle (a thread ID on LinkedIn, whose direct IDs are
// opaque), a group one its own ID.
func (w *World) ConversationID(network string, c *Conversation) string {
	switch {
	case c.Group != "" && network == "whatsapp":
		return fmt.Sprintf("%s:%d@g.us", network, number("group "+c.Group))
	case c.Group != "" && network == "telegram":
		return fmt.Sprintf("%s:chat%d", network, number("group "+c.Group))
	case c.Group != "":
		return fmt.Sprintf("%s:group%d", network, number("group "+c.Group))
	case network == "linkedin":
		return fmt.Sprintf("%s:2-%x", network, number("thread "+c.With))
	}
	return w.handle(network, c.With)
}

// number is a stable number for a key, the native ID of IDs that are
// numbers on the network.
func number(key string) uint64 {
	sum := sha256.Sum256([]byte(key))
	return binary.BigEndian.Uint64(sum[:8])>>20 + 100000
}

func slug(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), "-"))
}
