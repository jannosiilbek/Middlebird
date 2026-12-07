package main

import (
	"os"
	"os/signal"
	"syscall"

	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/version"
	"github.com/spf13/cobra"
)

func newMCPCmd(f *rootFlags) *cobra.Command {
	var url, connectorID string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve MCP on stdio by proxying to the running daemon",
		Long: "Serve MCP on stdin/stdout for clients that launch servers as subprocesses.\n\n" +
			"Connectors run only in the `middlebird serve` daemon; this command forwards every request\n" +
			"to it over HTTP, authenticating with the token in $MIDDLEBIRD_TOKEN. The endpoint is --url,\n" +
			"else $MIDDLEBIRD_URL (for a daemon on another machine), else the local daemon from the config.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if url == "" {
				url = os.Getenv("MIDDLEBIRD_URL")
			}
			if url == "" {
				cfg, err := config.Load(f.configPath)
				if err != nil {
					return err
				}
				url = "http://" + cfg.Listen + "/mcp"
				if connectorID != "" {
					url += "/" + connectorID
				}
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return gateway.RunStdioProxy(ctx, gateway.ProxyOptions{Endpoint: url, Token: os.Getenv("MIDDLEBIRD_TOKEN"), Version: version.String()})
		},
	}
	cmd.Flags().StringVar(&connectorID, "connector", "", "expose only this connector (default: all)")
	cmd.Flags().StringVar(&url, "url", "", "daemon MCP endpoint (default $MIDDLEBIRD_URL, else http://<listen>/mcp from the config)")
	return cmd
}
