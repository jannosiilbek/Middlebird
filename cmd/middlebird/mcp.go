package main

import (
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/version"
	"github.com/spf13/cobra"
)

func newMCPCmd(f *rootFlags) *cobra.Command {
	var endpoint, connectorID string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Serve MCP on stdio by proxying to the running daemon",
		Long: "Serve MCP on stdin/stdout for clients that launch servers as subprocesses.\n\n" +
			"Connectors run only in the `middlebird serve` daemon; this command forwards every request\n" +
			"to it over HTTP, authenticating with the token in $MIDDLEBIRD_TOKEN. The endpoint is --url,\n" +
			"else $MIDDLEBIRD_URL (for a daemon on another machine), else the local daemon from the config.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			target, err := mcpEndpoint(endpoint, connectorID, f.configPath)
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return gateway.RunStdioProxy(ctx, gateway.ProxyOptions{Endpoint: target, Token: os.Getenv("MIDDLEBIRD_TOKEN"), Version: version.String()})
		},
	}
	cmd.Flags().StringVar(&connectorID, "connector", "", "select this connector on the configured MCP endpoint")
	cmd.Flags().StringVar(&endpoint, "url", "", "daemon MCP endpoint (default $MIDDLEBIRD_URL, else http://<listen>/mcp from the config)")
	return cmd
}

// mcpEndpoint respects an explicitly configured endpoint, including a reverse
// proxy prefix. A connector selection must never silently open the full catalog.
func mcpEndpoint(endpoint, id, configPath string) (string, error) {
	if endpoint == "" {
		endpoint = os.Getenv("MIDDLEBIRD_URL")
	}
	if endpoint == "" {
		cfg, err := config.Load(configPath)
		if err != nil {
			return "", err
		}
		endpoint = "http://" + cfg.Listen + "/mcp"
	}
	if id == "" {
		return endpoint, nil
	}
	if !connector.ValidID(id) {
		return "", fmt.Errorf("invalid connector id %q", id)
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("selecting a connector requires an HTTP or HTTPS MCP endpoint")
	}
	path := strings.TrimSuffix(u.EscapedPath(), "/")
	switch {
	case strings.HasSuffix(path, "/mcp"):
		u.Path = strings.TrimSuffix(u.Path, "/") + "/" + id
		u.RawPath = path + "/" + id
	case strings.HasSuffix(path, "/mcp/"+id):
		u.Path = strings.TrimSuffix(u.Path, "/")
		u.RawPath = path
	default:
		return "", fmt.Errorf("--connector %s requires an endpoint ending in /mcp or /mcp/%s", id, id)
	}
	return u.String(), nil
}
