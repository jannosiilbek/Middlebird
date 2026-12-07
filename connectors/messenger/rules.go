package messenger

import (
	"errors"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
)

// Messenger chats open on messenger.com by thread key.
func init() {
	messaging.RegisterNetwork(ID, messaging.NetworkRules{
		AppURL: func(rest string) string { return "https://www.messenger.com/t/" + rest },
	})
}

// pace keeps Middlebird's background requests to Facebook (thread list, history
// pages, encrypted backup pages) at most one per 4 to 8 seconds, about as
// fast as a person scrolling back through a chat. Facebook answers
// automation it notices with a security check (checkpoint) on the whole
// account, so it gets the slowest pace of all networks: a crawl of a few
// hundred chats takes hours, which the history runner does not mind.
var pace = connector.Pace{
	Every: 4 * time.Second, Jitter: 1,
	Cooldown: 30 * time.Minute, MaxCooldown: maxPause,
	Limited: rateLimited,
}

// maxPause is the longest pause, also taken at once on a security check.
const maxPause = 12 * time.Hour

// rateLimited classifies Facebook's answers: 429 is a rate limit; a
// checkpoint, challenge or suspension in the middle of a sync means
// Facebook suspects automation, so background requests stop for the
// longest pause (the connection loop reports it to the user when the
// session is checked again).
func rateLimited(err error) (bool, time.Duration) {
	switch {
	case errors.Is(err, httpclient.ErrRateLimited):
		return true, 0
	case errors.Is(err, httpclient.ErrCheckpointRequired), errors.Is(err, httpclient.ErrChallengeRequired),
		errors.Is(err, httpclient.ErrAccountSuspended), errors.Is(err, httpclient.ErrConsentRequired):
		return true, maxPause
	}
	return false, 0
}
