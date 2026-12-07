package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/jannosiilbek/Middlebird/connectors/telegram"
	"github.com/spf13/cobra"
)

func newTelegramCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telegram",
		Short: "Set up, log in to, inspect and log out of the Telegram connector",
		Long: "Middlebird reads Telegram as your own user account (like Telegram Desktop), which needs\n" +
			"API credentials from https://my.telegram.org. Run `setup` once, then `login`; a running\n" +
			"`middlebird serve` connects within 15 seconds. All prompts run in your terminal; nothing is passed as a flag.",
	}

	setup := &cobra.Command{
		Use:   "setup",
		Short: "Store your Telegram api_id and api_hash (from my.telegram.org) in the Keychain",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, telegram.ID)
			if err != nil {
				return err
			}
			return telegram.Setup(keychainOf(dir), prompter(cmd, false))
		},
	}

	var phone bool
	login := &cobra.Command{
		Use:   "login",
		Short: "Log in to your Telegram account (QR code by default, or --phone)",
		Long: "Log in interactively. By default a QR code is shown: scan it in Telegram on your phone\n" +
			"under Settings → Devices → Link Desktop Device. With --phone you are asked for your phone\n" +
			"number and the login code Telegram sends you. If your account has two-step verification,\n" +
			"you are asked for that password (input hidden). The session is stored in the Keychain.\n" +
			"Works while `middlebird serve` runs; it connects within 15 seconds.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, telegram.ID)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			o := telegram.LoginOptions{DataDir: dir, Secrets: keychainOf(dir), Prompt: prompter(cmd, false)}
			if phone {
				o.Phone = "-"
			}
			return telegram.Login(ctx, o)
		},
	}
	login.Flags().BoolVar(&phone, "phone", false, "log in with phone number and login code instead of a QR code")

	status := statusCmd(f, telegram.ID, "Show setup, login and index state (works while the daemon runs)", func(ctx context.Context, dir string) (any, error) {
		return accountOf("Telegram")(telegram.ReadStatus(ctx, dir, keychainOf(dir)))
	})

	logout := logoutCmd(f, telegram.ID, &cobra.Command{
		Use:   "logout",
		Short: "End the Telegram session and delete it and the local index (stop `middlebird serve` first)",
	}, "Logged out. API credentials stay in the Keychain (delete them in Keychain Access, service \"middlebird\", if no longer needed).",
		func(ctx context.Context, dir string, deleteMessages bool) error {
			return telegram.Logout(ctx, dir, keychainOf(dir), deleteMessages)
		})

	cmd.AddCommand(setup, login, status, logout)
	return cmd
}
