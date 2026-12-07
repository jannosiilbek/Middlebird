package linkedin

import (
	"net/http"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// LinkedIn conversations, direct ones too, are thread IDs, not the
// partner's handle.
func init() {
	messaging.RegisterNetwork(ID, messaging.NetworkRules{
		OpaqueDirectIDs: true,
		AppURL:          func(rest string) string { return "https://www.linkedin.com/messaging/thread/" + rest + "/" },
	})
}

// pace keeps Middlebird's reads from LinkedIn (inbox pages, message pages,
// shared posts) at one per 3 to 6 seconds, the pace of someone clicking
// through their inbox. LinkedIn restricts accounts it suspects of
// automation, so a rate limit pauses everything for half an hour at
// first, doubling up to 12 hours.
var pace = connector.Pace{
	Every: 3 * time.Second, Jitter: 1,
	Cooldown: 30 * time.Minute, MaxCooldown: 12 * time.Hour,
	Limited: rateLimited,
}

// statusBotCheck is LinkedIn's "request denied" answer to traffic it takes
// for a bot.
const statusBotCheck = 999

// rateLimited classifies LinkedIn's answers: 429 and 999 (linkedingo
// reports neither with a wait).
func rateLimited(err error) (bool, time.Duration) {
	switch statusCode(err) {
	case http.StatusTooManyRequests, statusBotCheck:
		return true, 0
	}
	return false, 0
}
