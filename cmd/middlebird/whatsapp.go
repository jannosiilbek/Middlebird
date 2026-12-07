package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/jannosiilbek/Middlebird/connectors/whatsapp"
	"github.com/spf13/cobra"
)

func newWhatsAppCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "whatsapp",
		Short: "Link, inspect and unlink the WhatsApp connector",
	}

	var phone string
	var attempts int
	link := &cobra.Command{
		Use:     "link",
		Aliases: []string{"login"},
		Short:   "Link Middlebird to your WhatsApp account as a device (stop `middlebird serve` first)",
		Long: "Link Middlebird to your WhatsApp account as a linked device named \"" + whatsapp.DeviceName + "\".\n\n" +
			"By default a QR code is shown in the terminal; scan it in WhatsApp → Settings → Linked devices.\n" +
			"With --phone, an 8-character pairing code is printed instead, to enter on the phone.\n" +
			"After pairing, the command stays connected while the phone sends message history,\n" +
			"then exits. Run `middlebird serve` afterwards.",
		Example: "  middlebird whatsapp link\n  middlebird whatsapp link --phone +12025550123",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, whatsapp.ID)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return whatsapp.Link(ctx, whatsapp.LinkOptions{DataDir: dir, Phone: phone, Out: cmd.OutOrStdout(), Logger: stderrLogger(), Attempts: attempts})
		},
	}
	link.Flags().StringVar(&phone, "phone", "", "pair with a code for this phone number (E.164, e.g. +12025550123) instead of a QR code")
	link.Flags().IntVar(&attempts, "attempts", 3, "how many pairing codes or QR rounds to offer before giving up")

	status := statusCmd(f, whatsapp.ID, "Show link state and index statistics (works while the daemon runs)", func(ctx context.Context, dir string) (any, error) {
		return accountOf("WhatsApp")(whatsapp.ReadStatus(ctx, dir))
	})

	unlink := logoutCmd(f, whatsapp.ID, &cobra.Command{
		Use:     "unlink",
		Aliases: []string{"logout"},
		Short:   "Log Middlebird out of WhatsApp and delete the session and local index (stop `middlebird serve` first)",
	}, "Unlinked. If Middlebird still appears under Linked devices on the phone, remove it there.",
		func(ctx context.Context, dir string, deleteMessages bool) error {
			return whatsapp.Unlink(ctx, dir, deleteMessages, stderrLogger())
		})

	cmd.AddCommand(link, status, unlink)
	return cmd
}
