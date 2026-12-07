// Command middlebird is a local MCP gateway to personal data sources.
package main

import (
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"

	"github.com/jannosiilbek/Middlebird/connectors"
	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/version"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

func main() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "middlebird:", err)
		os.Exit(1)
	}
}

type rootFlags struct {
	configPath string
}

func newRootCmd() *cobra.Command {
	f := &rootFlags{}
	root := &cobra.Command{
		Use:   "middlebird",
		Short: "Local MCP gateway to personal data sources",
		Long: "Middlebird exposes personal data sources (connectors) to AI agents as MCP servers.\n\n" +
			"Run `middlebird serve` to start the daemon on " + config.DefaultListen + ", create a client token with\n" +
			"`middlebird token create`, then register http://" + config.DefaultListen + "/mcp in your MCP client.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&f.configPath, "config", "", "config file (default $MIDDLEBIRD_HOME/config.yaml, MIDDLEBIRD_HOME defaults to ~/.middlebird)")
	root.AddCommand(
		newServeCmd(f),
		newMCPCmd(f),
		newTokenCmd(f),
		newWhatsAppCmd(f),
		newTelegramCmd(f),
		newLinkedInCmd(f),
		newIMessageCmd(f),
		newMessengerCmd(f),
		newGmailCmd(f),
		newOutlookCmd(f),
		newSlackCmd(f),
		newServiceCmd(f),
		newIndexCmd(f),
		newContactsCmd(f),
		newAgentsCmd(f),
		newDocsCmd(),
		newVersionCmd(),
	)
	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the Middlebird version",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, _ []string) {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "middlebird %s (%s, %s/%s)\nMCP protocol versions: %s\n", version.String(), runtime.Version(), runtime.GOOS, runtime.GOARCH,
				strings.Join(mcp.SupportedProtocolVersions(), ", "))
		},
	}
}

// registry returns a registry with the built-in connectors that cfg enables
// (all of them when cfg is nil), wired by wire (nil: live).
func registry(cfg *config.Config, wire connectors.Wire) (*connector.Registry, error) {
	if cfg == nil {
		return connectors.Registry(nil, wire)
	}
	return connectors.Registry(cfg.ConnectorEnabled, wire)
}

func stderrLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
}
