package main

import (
	"context"
	"fmt"

	"github.com/jannosiilbek/Middlebird/connectors/outlook"
	"github.com/spf13/cobra"
)

func newOutlookCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{Use: "outlook", Short: "Connect Microsoft-hosted mailboxes through delegated Microsoft Graph access"}
	var tenant string
	setup := &cobra.Command{
		Use: "setup CLIENT_ID", Short: "Register your Microsoft public-client application ID locally",
		Args: cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			dir, err := connectorDir(f, outlook.ID)
			if err != nil {
				return err
			}
			return outlook.Configure(keychainOf(dir), args[0], tenant)
		},
	}
	setup.Flags().StringVar(&tenant, "tenant", "common", "Microsoft tenant GUID, common, organizations or consumers")

	var alias string
	var write, send bool
	login := &cobra.Command{
		Use: "login --alias NAME", Short: "Authorize one mailbox using a device code; restart the service after login",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, outlook.ID)
			if err != nil {
				return err
			}
			if err = outlook.Login(cmd.Context(), dir, keychainOf(dir), alias, write, send, cmd.OutOrStdout()); err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), "Authorized. Restart the Middlebird service to load this grant.")
			return err
		},
	}
	login.Flags().StringVar(&alias, "alias", "", "local mailbox alias")
	_ = login.MarkFlagRequired("alias")
	login.Flags().BoolVar(&write, "write", false, "allow changing read/unread state (Mail.ReadWrite)")
	login.Flags().BoolVar(&send, "send", false, "allow sending and replying as this mailbox (Mail.Send)")
	status := statusCmd(f, outlook.ID, "List locally authorized Outlook mailboxes and their granted capabilities", func(_ context.Context, dir string) (any, error) {
		accounts, err := outlook.Accounts(dir, keychainOf(dir))
		if err != nil {
			return nil, err
		}
		type entry struct {
			Alias   string `json:"alias"`
			Address string `json:"address"`
			Write   bool   `json:"write"`
			Send    bool   `json:"send"`
		}
		out := make([]entry, 0, len(accounts))
		for _, a := range accounts {
			out = append(out, entry{a.Alias, a.Email, a.Write, a.Send})
		}
		return out, nil
	})
	var remove string
	logout := &cobra.Command{
		Use: "logout --alias NAME", Short: "Remove the local grant and indexed mail for one mailbox (stop the service first)",
		Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, outlook.ID)
			if err != nil {
				return err
			}
			return outlook.Disconnect(cmd.Context(), dir, keychainOf(dir), remove)
		},
	}
	logout.Flags().StringVar(&remove, "alias", "", "local mailbox alias")
	_ = logout.MarkFlagRequired("alias")
	cmd.AddCommand(setup, login, status, logout)
	return cmd
}
