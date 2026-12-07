package main

import (
	"context"
	"os"

	"github.com/jannosiilbek/Middlebird/connectors/imessage"
	"github.com/spf13/cobra"
)

func newIMessageCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "imessage",
		Short: "Inspect the iMessage connector",
		Long: "Middlebird reads iMessage and SMS from Messages.app on this Mac. Reading needs Full Disk\n" +
			"Access, sending needs Automation permission for Messages; both are granted in System\n" +
			"Settings › Privacy & Security to the app that runs `middlebird serve`. There is nothing to log in to.",
	}
	status := statusCmd(f, imessage.ID, "Check access to the Messages database and show the index (works while the daemon runs)", func(ctx context.Context, dir string) (any, error) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		return accountOf("iMessage")(imessage.ReadStatus(ctx, dir, home))
	})
	status.Long = "Checks whether this process can read ~/Library/Messages/chat.db and summarises Middlebird's\n" +
		"iMessage index. macOS grants Full Disk Access per app, so this checks the terminal you run it\n" +
		"in; `middlebird serve` may differ. inbox_list_accounts reports what the daemon sees."
	cmd.AddCommand(status)
	return cmd
}
