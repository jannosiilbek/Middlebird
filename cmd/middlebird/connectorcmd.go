package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/jannosiilbek/Middlebird/connectors/inbox"
	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/prompt"
	"github.com/spf13/cobra"
)

// loadConfig loads the config and makes sure Middlebird's data dir exists.
func loadConfig(f *rootFlags) (*config.Config, error) {
	cfg, err := config.Load(f.configPath)
	if err != nil {
		return nil, err
	}
	if err := cfg.EnsureDataDir(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// connectorDir loads the config, makes sure Middlebird's data dir exists and
// returns the data dir of connector id.
func connectorDir(f *rootFlags, id string) (string, error) {
	cfg, err := loadConfig(f)
	if err != nil {
		return "", err
	}
	return connector.DataDir(cfg.DataDir, id), nil
}

// openIndex opens the shared index (see `middlebird index`).
func openIndex(ctx context.Context, f *rootFlags) (*messaging.Store, *config.Config, error) {
	cfg, err := config.Load(f.configPath)
	if err != nil {
		return nil, nil, err
	}
	s, err := messaging.OpenIndex(ctx, cfg.DataDir)
	if errors.Is(err, messaging.ErrNoIndex) {
		return nil, nil, errors.New("no shared index yet; run `middlebird index merge` first")
	}
	if err != nil {
		return nil, nil, err
	}
	return s, cfg, nil
}

// prompter asks in the terminal; debug also prints each step to stderr.
func prompter(cmd *cobra.Command, debug bool) *prompt.Prompter {
	p := &prompt.Prompter{In: os.Stdin, Out: cmd.OutOrStdout()}
	if debug {
		p.Debug = cmd.ErrOrStderr()
	}
	return p
}

// printJSON prints v as indented JSON.
func printJSON(cmd *cobra.Command, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), string(b))
	return nil
}

// statusCmd builds connector id's status command, which prints what read
// returns for the connector's data dir.
func statusCmd(f *rootFlags, id, short string, read func(ctx context.Context, dir string) (any, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: short,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, id)
			if err != nil {
				return err
			}
			st, err := read(cmd.Context(), dir)
			if err != nil {
				return err
			}
			return printJSON(cmd, st)
		},
	}
}

// accountOf prints a chat network's account (titled title) as
// inbox_list_accounts shows it: accountOf("WhatsApp")(whatsapp.ReadStatus(…)).
func accountOf(title string) func(messaging.AccountStatus, error) (any, error) {
	return func(st messaging.AccountStatus, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return inbox.AccountInfoOf(title, st), nil
	}
}

// accountsOf is accountOf for a network with several accounts.
func accountsOf(title string) func([]messaging.AccountStatus, error) (any, error) {
	return func(as []messaging.AccountStatus, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		out := make([]inbox.AccountInfo, len(as))
		for i, st := range as {
			out[i] = inbox.AccountInfoOf(title, st)
		}
		return out, nil
	}
}

// logoutCmd completes cmd (its Use, Short, Long and Aliases set) as
// connector id's logout command: it calls logout for the connector's data
// dir, deleting the local message index unless --keep-messages is given,
// and then prints done.
func logoutCmd(f *rootFlags, id string, cmd *cobra.Command, done string, logout func(ctx context.Context, dir string, deleteMessages bool) error) *cobra.Command {
	var keepMessages bool
	cmd.Args = cobra.NoArgs
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		dir, err := connectorDir(f, id)
		if err != nil {
			return err
		}
		if err := logout(cmd.Context(), dir, !keepMessages); err != nil {
			return err
		}
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), done)
		return nil
	}
	cmd.Flags().BoolVar(&keepMessages, "keep-messages", false, "keep the local message index")
	return cmd
}
