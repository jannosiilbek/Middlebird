package main

import (
	"context"

	"github.com/jannosiilbek/Middlebird/connectors/linkedin"
	"github.com/spf13/cobra"
)

func newLinkedInCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "linkedin",
		Short: "Log in to, inspect and log out of the LinkedIn connector",
		Long: "Middlebird reads LinkedIn messages through your own logged-in linkedin.com browser session.\n" +
			"Run `login` and follow the steps: you copy one request from Chrome's developer tools\n" +
			"and Middlebird reads it from the clipboard. Cookies are never passed as a flag.",
	}

	var stdin bool
	login := &cobra.Command{
		Use:   "login",
		Short: "Log in with your LinkedIn browser session (copied from Chrome as cURL)",
		Long: "Log in interactively. Open linkedin.com/messaging in Chrome, then in Developer Tools →\n" +
			"Network right-click a request to www.linkedin.com and choose Copy → Copy as cURL. Middlebird reads\n" +
			"it from the clipboard, checks it with LinkedIn, stores the session in the Keychain and clears\n" +
			"the clipboard. With --stdin the command is read from standard input instead.\n" +
			"Works while `middlebird serve` runs; the daemon picks up the new session by itself.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, linkedin.ID)
			if err != nil {
				return err
			}
			return linkedin.Login(cmd.Context(), linkedin.LoginOptions{
				DataDir: dir, Secrets: keychainOf(dir), Stdin: stdin,
				Prompt: prompter(cmd, false),
			})
		},
	}
	login.Flags().BoolVar(&stdin, "stdin", false, "read the cURL command from standard input instead of the clipboard")

	status := statusCmd(f, linkedin.ID, "Show login and index state (works while the daemon runs)", func(ctx context.Context, dir string) (any, error) {
		return accountOf("LinkedIn")(linkedin.ReadStatus(ctx, dir, keychainOf(dir)))
	})

	logout := logoutCmd(f, linkedin.ID, &cobra.Command{
		Use:   "logout",
		Short: "Delete the stored LinkedIn session and the local index (stop `middlebird serve` first)",
		Long: "Deletes Middlebird's copy of the session. Your browser stays logged in; to end the session\n" +
			"everywhere, log out of LinkedIn in the browser too.",
	}, "Logged out of Middlebird. Your browser's LinkedIn session is unchanged.",
		func(ctx context.Context, dir string, deleteMessages bool) error {
			return linkedin.Logout(ctx, dir, keychainOf(dir), deleteMessages)
		})

	cmd.AddCommand(login, status, logout)
	return cmd
}
