package whatsapp

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/whatsmeow"
)

// A WhatsApp user's JID is their phone number; chats open on wa.me.
func init() {
	messaging.RegisterNetwork(ID, messaging.NetworkRules{
		Identifier: func(rest string) (string, string) {
			if user, ok := strings.CutSuffix(rest, "@s.whatsapp.net"); ok {
				if p := messaging.NormalizePhone("+" + user); p != "" {
					return messaging.IdentPhone, p
				}
			}
			return "", ""
		},
		AppURL: func(rest string) string {
			if user, ok := strings.CutSuffix(rest, "@s.whatsapp.net"); ok && messaging.IsDigits(user) {
				return "https://wa.me/" + user
			}
			return ""
		},
	})
}

// pace keeps Middlebird's requests for older history (messages to the user's own
// phone, which WhatsApp's servers relay) at one per 10 to 15 seconds.
// WhatsApp bans accounts it takes for automation, and an answer can take
// the phone a while, so there is no hurry. A rate-overlimit (429) pauses
// them for half an hour at first.
var pace = connector.Pace{
	Every: 10 * time.Second, Jitter: 0.5,
	Cooldown: 30 * time.Minute, MaxCooldown: 12 * time.Hour,
	Limited: func(err error) (bool, time.Duration) {
		var iq *whatsmeow.IQError
		return errors.Is(err, whatsmeow.ErrIQRateOverLimit) || (errors.As(err, &iq) && iq.Code == http.StatusTooManyRequests), 0
	},
}
