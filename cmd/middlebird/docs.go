package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/jannosiilbek/Middlebird/internal/docs"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/spf13/cobra"
)

func newDocsCmd() *cobra.Command {
	var out, openapi string
	cmd := &cobra.Command{
		Use:   "docs",
		Short: "Generate the API reference (docs/reference.md, docs/openapi.json) from live server metadata",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Document every built-in connector, independent of local config.
			reg, err := registry(nil, nil)
			if err != nil {
				return err
			}
			g, err := gateway.New(gateway.Options{Registry: reg, Logger: slog.New(slog.DiscardHandler)})
			if err != nil {
				return err
			}
			descs, err := g.Describe(cmd.Context())
			if err != nil {
				return err
			}
			for _, f := range []struct{ path, text string }{{out, docs.Reference(descs, g.Operations())}, {openapi, docs.OpenAPI(g)}} {
				if f.path == "" {
					continue
				}
				if f.path == "-" {
					_, _ = fmt.Fprint(cmd.OutOrStdout(), f.text)
					continue
				}
				if err := os.WriteFile(f.path, []byte(f.text), 0o644); err != nil { // #nosec G306 -- generated docs are meant to be world-readable
					return err
				}
				cmd.PrintErrf("wrote %s\n", f.path)
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&out, "out", "o", "docs/reference.md", `reference output file ("-" for stdout, "" to skip)`)
	cmd.Flags().StringVar(&openapi, "openapi", "docs/openapi.json", `OpenAPI output file ("-" for stdout, "" to skip)`)
	return cmd
}
