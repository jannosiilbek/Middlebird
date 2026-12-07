package gmail

import (
	"context"
	"fmt"
	"io"

	"golang.org/x/oauth2"

	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/jannosiilbek/Middlebird/internal/secrets"
)

// LoginOptions configures Login.
type LoginOptions struct {
	Alias   string
	Hint    string // optional email address to preselect in Google's chooser
	Secrets secrets.Store
	Out     io.Writer
	// OpenBrowser opens the consent URL; nil uses the OS default.
	OpenBrowser func(url string) error
}

// Login logs a Google account in for every Google connector (see
// google.Login) and identifies it by its Gmail profile.
func Login(ctx context.Context, o LoginOptions) error {
	return google.Login(ctx, google.LoginOptions{
		Alias: o.Alias, Hint: o.Hint, Secrets: o.Secrets, Out: o.Out, OpenBrowser: o.OpenBrowser,
		Identify: func(ctx context.Context, ts oauth2.TokenSource) (string, string, error) {
			a, err := newGmailAPI(ctx, google.Account{}, google.HTTPClient(ctx, ts), nil)
			if err != nil {
				return "", "", err
			}
			prof, err := a.Profile(ctx)
			if err != nil {
				return "", "", fmt.Errorf("reading the Gmail profile failed: %w", err)
			}
			return prof.EmailAddress, fmt.Sprintf("%d messages in the mailbox. A running `middlebird serve` starts syncing within 15 seconds; "+
				"by default the last %d days. Change it with `middlebird gmail sync --account %s --since 90d` (or --all)", prof.MessagesTotal, defaultWindowDays, o.Alias), nil
		},
	})
}
