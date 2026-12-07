package imessage

import (
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// iMessage handles are phone numbers and email addresses, which read
// replies; SMS sender names (DEMO_BANK) and short codes (13002) don't.
func init() {
	messaging.RegisterNetwork(ID, messaging.NetworkRules{
		ReadsReplies: func(rest string) bool { k, _ := address(rest); return k != "" },
		Identifier:   address,
		AppURL: func(rest string) string {
			if strings.Contains(rest, "@") || strings.HasPrefix(rest, "+") {
				return "sms:" + rest // group chats have no address to open
			}
			return ""
		},
	})
}

// address reads an iMessage handle (or an address-book value): an email
// address, or a phone number with or without its country code (SMS from
// Estonian numbers comes without one), normalised as the linker compares
// them; "", "" for SMS sender names, short codes and numbers that are not
// valid. chat.db keeps some handles with stray whitespace.
func address(s string) (kind, value string) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "@") {
		if e := messaging.NormalizeEmail(s); e != "" {
			return messaging.IdentEmail, e
		}
		return "", ""
	}
	if d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s); len(d) > 6 {
		if p := messaging.NormalizePhone(s); p != "" {
			return messaging.IdentPhone, p
		}
	}
	return "", ""
}
