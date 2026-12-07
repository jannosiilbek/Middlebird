package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/jannosiilbek/Middlebird/connectors/messenger"
	"github.com/spf13/cobra"
)

func newMessengerCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "messenger",
		Short: "Log in to, inspect and log out of the Facebook Messenger connector",
		Long: "Middlebird reads Messenger as your own account (like the Messenger app on another device).\n" +
			"Run `login` once; a running `middlebird serve` connects within 15 seconds. All prompts run in your terminal; nothing is passed as a flag.",
	}

	var debug bool
	login := &cobra.Command{
		Use:   "login",
		Short: "Log in to your Messenger account and optionally restore encrypted chat history",
		Long: "Log in interactively, the way the Messenger Android app does: your email or phone number and\n" +
			"password, then whatever Facebook asks for (a 2FA code, or approving the login in the Facebook app).\n" +
			"Passwords and codes are read without echo. Middlebird is then registered as a device for encrypted chats,\n" +
			"and you are offered to enter your Messenger secure storage PIN, which lets Middlebird read older encrypted\n" +
			"chat history (press Enter to skip). Run it again later to add the PIN. The session is stored in the\n" +
			"Keychain. Works while `middlebird serve` runs; it connects within 15 seconds.\n\n" +
			"Press Ctrl-C at any prompt to stop. At a code prompt, type back to choose another way to get the\n" +
			"code (e.g. Text message instead of WhatsApp). --debug prints each login step (never what you type).",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, messenger.ID)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return messenger.Login(ctx, messenger.LoginOptions{
				DataDir: dir,
				Secrets: keychainOf(dir),
				Prompt:  prompter(cmd, debug),
				Logger:  stderrLogger(),
			})
		},
	}

	status := statusCmd(f, messenger.ID, "Show login and index state (works while the daemon runs)", func(ctx context.Context, dir string) (any, error) {
		return accountOf("Messenger")(messenger.ReadStatus(ctx, dir, keychainOf(dir)))
	})

	logout := logoutCmd(f, messenger.ID, &cobra.Command{
		Use:   "logout",
		Short: "Delete the session, device keys and local index (stop `middlebird serve` first)",
	}, "Logged out. To end the Facebook login itself, remove it under Facebook → Settings → Password and security → Where you're logged in.",
		func(ctx context.Context, dir string, deleteMessages bool) error {
			return messenger.Logout(ctx, dir, keychainOf(dir), deleteMessages)
		})

	login.Flags().BoolVar(&debug, "debug", false, "print each login step to stderr (step types and field IDs only, never values)")
	cmd.AddCommand(login, status, logout)
	return cmd
}
