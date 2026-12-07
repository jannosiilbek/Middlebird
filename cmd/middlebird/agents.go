package main

import (
	"github.com/jannosiilbek/Middlebird/connectors/agents"
	internal "github.com/jannosiilbek/Middlebird/internal/agents"
	"github.com/spf13/cobra"
)

func newAgentsCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "Set up Middlebird's own agents (attention and the assistant)",
		Long: "Middlebird's agents run inside `middlebird serve` and call the Claude API with your own key.\n" +
			"Run `setup` once; their rules, runs and settings are available through the agents_* tools.",
	}
	setup := &cobra.Command{
		Use:   "setup",
		Short: "Store your Claude API key in the Keychain (checked with the Claude API first)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := connectorDir(f, agents.ID)
			if err != nil {
				return err
			}
			c := &internal.Claude{Secrets: keychainOf(dir)}
			return c.Setup(cmd.Context(), prompter(cmd, false))
		},
	}
	cmd.AddCommand(setup)
	return cmd
}
