package main

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/spf13/cobra"
)

func newTokenCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage client bearer tokens",
	}
	open := func() (*auth.Store, error) {
		cfg, err := loadConfig(f)
		if err != nil {
			return nil, err
		}
		return auth.Open(cfg.DataDir)
	}

	var name string
	var scopes []string
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a token (printed once; only its hash is stored)",
		Example: "  middlebird token create --name claude-code --scopes echo:read\n" +
			"  middlebird token create --name full-access --scopes '*'",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			secret, tok, err := s.Create(name, scopes)
			if err != nil {
				return err
			}
			cmd.PrintErrf("Created token %q (id %s) with scopes %s.\nIt is shown only once; store it now:\n\n", tok.Name, tok.ID, strings.Join(tok.Scopes, ","))
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), secret)
			return nil
		},
	}
	create.Flags().StringVar(&name, "name", "", "client name, recorded in the audit log (required)")
	create.Flags().StringSliceVar(&scopes, "scopes", nil, "comma-separated scopes: <connector>:<access>, <connector>:* or * (required)")
	_ = create.MarkFlagRequired("name")
	_ = create.MarkFlagRequired("scopes")

	list := &cobra.Command{
		Use:   "list",
		Short: "List tokens",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			ts, err := s.List()
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			_, _ = fmt.Fprintln(tw, "ID\tNAME\tSCOPES\tCREATED")
			for _, t := range ts {
				_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", t.ID, t.Name, strings.Join(t.Scopes, ","), t.CreatedAt.Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		},
	}

	revoke := &cobra.Command{
		Use:   "revoke <name-or-id>",
		Short: "Revoke a token (takes effect immediately, also on a running daemon)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			tok, err := s.Revoke(args[0])
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Revoked token %q (id %s).\n", tok.Name, tok.ID)
			return nil
		},
	}

	var add, remove []string
	scopesCmd := &cobra.Command{
		Use:     "scopes <name-or-id> [--add a,b] [--remove c]",
		Short:   "Change a token's scopes (the secret stays the same; also applies to a running daemon)",
		Example: "  middlebird token scopes claude-code --add email:read",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(add) == 0 && len(remove) == 0 {
				return fmt.Errorf("pass --add and/or --remove")
			}
			s, err := open()
			if err != nil {
				return err
			}
			tok, err := s.SetScopes(args[0], add, remove)
			if err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Token %q (id %s) now has scopes %s.\n", tok.Name, tok.ID, strings.Join(tok.Scopes, ","))
			return nil
		},
	}
	scopesCmd.Flags().StringSliceVar(&add, "add", nil, "scopes to add")
	scopesCmd.Flags().StringSliceVar(&remove, "remove", nil, "scopes to remove")

	cmd.AddCommand(create, list, revoke, scopesCmd)
	return cmd
}
