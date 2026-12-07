package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors/gmail"
	"github.com/jannosiilbek/Middlebird/internal/google"
	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
)

func newGmailCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gmail",
		Short: "Set up, log in to, sync, inspect and log out of Gmail accounts",
		Long: "Middlebird reads Gmail through the official Gmail API with a Google \"Desktop app\" OAuth client.\n" +
			"Run `setup` once (it can import gog's client), then `login --alias <name>` per account.\n" +
			"A running `middlebird serve` picks up new logins and sync window changes within 15 seconds.",
	}

	setup := &cobra.Command{
		Use:   "setup [client.json]",
		Short: "Store a Google OAuth client (Desktop app) in the Keychain",
		Long: "Imports a Google OAuth client from a JSON file: the file Google Cloud Console offers for a\n" +
			"\"Desktop app\" client, or gog's credentials.json (the default, " + google.GogCredentialsPath() + ").\n" +
			"gog keeps the client secret in the Keychain rather than the file; setup then reads that one item\n" +
			"(macOS asks you to allow it) and never touches gog's tokens. As a last resort it asks for the secret.\n" +
			"The project of the client must have the Gmail API enabled.",
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := ""
			if len(args) == 1 {
				path = args[0]
			}
			dir, err := connectorDir(f, gmail.ID)
			if err != nil {
				return err
			}
			return google.Setup(google.SetupOptions{
				Path: path, Secrets: keychainOf(dir), Out: cmd.OutOrStdout(),
				GogSecret: func() (string, error) { return google.GogClientSecret(keyring.Get) },
				AskSecret: func() (string, error) {
					return prompter(cmd, false).Secret("Client secret (input hidden): ")
				},
			})
		},
	}

	var alias, hint string
	login := &cobra.Command{
		Use:   "login --alias NAME",
		Short: "Log in to a Google account (Gmail, Google Tasks and Google Calendar) in the browser",
		Long: "Opens Google's consent page in your browser (loopback redirect to 127.0.0.1 with PKCE) and\n" +
			"stores the account's refresh token in the Keychain under the alias, e.g. work or personal.\n" +
			"Run it again with the same alias to renew a revoked login. Works while `middlebird serve` runs.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, gmail.ID)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return gmail.Login(ctx, gmail.LoginOptions{Alias: alias, Hint: hint, Secrets: keychainOf(dir), Out: cmd.OutOrStdout()})
		},
	}
	login.Flags().StringVar(&alias, "alias", "", "short name for the account (lowercase letters, digits, - and _)")
	login.Flags().StringVar(&hint, "email", "", "email address to preselect in Google's account chooser")
	_ = login.MarkFlagRequired("alias")

	var account, since string
	var all bool
	syncCmd := &cobra.Command{
		Use:   "sync --account NAME (--since 30d | --all)",
		Short: "Set how much of an account's mail is indexed, and sync it",
		Long: "Sets the account's sync window: --since 30d (days, w weeks, m months, y years, or a date such as\n" +
			"2026-01-31) or --all. Widening the window indexes only the missing older mail. If `middlebird serve`\n" +
			"is running it picks the change up within 15 seconds; otherwise the sync runs here in the\n" +
			"foreground until done (Ctrl-C stops it; it resumes where it left off). New accounts default to 30d.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if all == (since != "") {
				return errors.New("pass exactly one of --since or --all")
			}
			var t time.Time
			if !all {
				var err error
				if t, err = gmail.ParseSince(since, time.Now()); err != nil {
					return err
				}
			}
			dir, err := connectorDir(f, gmail.ID)
			if err != nil {
				return err
			}
			o := gmail.SyncOptions{Secrets: keychainOf(dir), Alias: account, All: all, Since: t, Out: cmd.OutOrStdout(), DataDir: dir}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return gmail.Sync(ctx, o)
		},
	}
	syncCmd.Flags().StringVar(&account, "account", "", "account alias")
	syncCmd.Flags().StringVar(&since, "since", "", "index mail since this far back (30d, 6w, 3m, 2y) or this date (2026-01-31)")
	syncCmd.Flags().BoolVar(&all, "all", false, "index the whole mailbox")
	_ = syncCmd.MarkFlagRequired("account")

	status := statusCmd(f, gmail.ID, "Show accounts, sync state and index statistics (works while the daemon runs)", func(ctx context.Context, dir string) (any, error) {
		return accountsOf("Gmail")(gmail.ReadStatus(ctx, dir, keychainOf(dir)))
	})

	var logoutAlias string
	var keepMessages bool
	logout := &cobra.Command{
		Use:   "logout --alias NAME",
		Short: "Revoke and delete an account's login, and delete its index (stop `middlebird serve` first)",
		Long: "Revokes the account's refresh token at Google, deletes it from the Keychain and removes the\n" +
			"account from Middlebird. Its indexed mail is deleted too unless --keep-messages is given (which also\n" +
			"works while `middlebird serve` runs).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, gmail.ID)
			if err != nil {
				return err
			}
			if !keepMessages {
				if err := gmail.CheckUnlocked(dir); err != nil {
					return err
				}
			}
			if err := google.Logout(cmd.Context(), keychainOf(dir), logoutAlias, &http.Client{Timeout: 15 * time.Second}); err != nil {
				return err
			}
			if !keepMessages {
				if err := gmail.DeleteAccountData(cmd.Context(), dir, logoutAlias); err != nil {
					return err
				}
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Logged out %s.\n", logoutAlias)
			return nil
		},
	}
	logout.Flags().StringVar(&logoutAlias, "alias", "", "account alias")
	logout.Flags().BoolVar(&keepMessages, "keep-messages", false, "keep the account's indexed mail")
	_ = logout.MarkFlagRequired("alias")

	var reindexAlias string
	reindex := &cobra.Command{
		Use:   "reindex --account NAME",
		Short: "Download and parse an account's sync window again (e.g. after an update)",
		Long: "Discards the account's indexed messages (not its login, labels or sync window) so they are\n" +
			"fetched and parsed again. A running `middlebird serve` starts within 15 seconds.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, gmail.ID)
			if err != nil {
				return err
			}
			if err := gmail.Reindex(cmd.Context(), dir, reindexAlias); err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Discarded the index of %s; it is synced again within 15 seconds while `middlebird serve` runs.\n", reindexAlias)
			return nil
		},
	}
	reindex.Flags().StringVar(&reindexAlias, "account", "", "account alias")
	_ = reindex.MarkFlagRequired("account")

	cmd.AddCommand(setup, login, syncCmd, reindex, status, logout)
	return cmd
}
