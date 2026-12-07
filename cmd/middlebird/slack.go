package main

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/jannosiilbek/Middlebird/connectors/slack"
	"github.com/spf13/cobra"
)

func newSlackCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{Use: "slack", Short: "Connect Slack workspaces as their signed-in user"}
	var client string
	setup := &cobra.Command{Use: "setup", Short: "Configure a private Slack app for desktop OAuth and Socket Mode", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		dir, err := connectorDir(f, slack.ID)
		if err != nil {
			return err
		}
		tok, err := prompter(cmd, false).Secret("Slack app-level token (xapp-, hidden): ")
		if err != nil {
			return err
		}
		return slack.Configure(keychainOf(dir), client, tok)
	}}
	setup.Flags().StringVar(&client, "client-id", "", "Slack app Client ID")
	_ = setup.MarkFlagRequired("client-id")
	var channels []string
	var write, all bool
	login := &cobra.Command{Use: "login", Short: "Authorize a workspace as yourself and choose which conversations to follow", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		dir, err := connectorDir(f, slack.ID)
		if err != nil {
			return err
		}
		return slack.Login(cmd.Context(), dir, keychainOf(dir), channels, all, write, cmd.OutOrStdout(), func(u string) error { return openSlackConsent(cmd.Context(), u) })
	}}
	login.Flags().StringSliceVar(&channels, "channel", nil, "Slack conversation ID(s), e.g. C123,D456")
	login.Flags().BoolVar(&all, "all-conversations", false, "follow the signed-in member's channels, direct messages and group DMs in this workspace")
	login.MarkFlagsMutuallyExclusive("channel", "all-conversations")
	login.Flags().BoolVar(&write, "allow-send", false, "request permission to send text as your user")
	logout := &cobra.Command{Use: "logout TEAM_ID", Short: "Disconnect one workspace and delete its local message index (stop serve first)", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		dir, err := connectorDir(f, slack.ID)
		if err != nil {
			return err
		}
		if err = slack.Disconnect(cmd.Context(), dir, keychainOf(dir), args[0]); err != nil {
			return err
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), "Disconnected", args[0])
		return err
	}}
	cmd.AddCommand(setup, login, logout)
	return cmd
}
func openSlackConsent(ctx context.Context, u string) error {
	return exec.CommandContext(ctx, "open", u).Run() // #nosec G204 -- OAuth URL is constructed for slack.com.
}
