package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jannosiilbek/Middlebird/connectors/imessage"
	"github.com/jannosiilbek/Middlebird/connectors/linkedin"
	"github.com/jannosiilbek/Middlebird/connectors/messenger"
	"github.com/jannosiilbek/Middlebird/connectors/slack"
	"github.com/jannosiilbek/Middlebird/connectors/telegram"
	"github.com/jannosiilbek/Middlebird/connectors/whatsapp"
	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/flock"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/spf13/cobra"
)

// messagingNetworks are the connectors whose messages go into the shared index.
var messagingNetworks = []string{whatsapp.ID, telegram.ID, linkedin.ID, imessage.ID, messenger.ID, slack.ID}

func newIndexCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "index",
		Short: "Manage the shared message index",
		Long: "Middlebird keeps every messaging connector's conversations and messages in one shared index,\n" +
			"<data dir>/index/index.db, so searches and people lookups can span networks. Older\n" +
			"installs kept one messages.db per connector; `middlebird index merge` combines them.",
	}
	var dryRun bool
	merge := &cobra.Command{
		Use:   "merge",
		Short: "Combine the per-connector message stores into the shared index (stop middlebird serve first)",
		Long: "Copies each connector's messages.db into a new shared index. The connector files are only\n" +
			"read and stay where they are, so removing index/index.db undoes the merge (messages that\n" +
			"arrived in between are then only in the index). Start middlebird serve again afterwards.\n" +
			"--dry-run only counts what would be copied and works while middlebird serve runs.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(f.configPath)
			if err != nil {
				return err
			}
			if !dryRun {
				// Every connector's lock, so nothing writes while we copy.
				for _, id := range messagingNetworks {
					dir := connector.DataDir(cfg.DataDir, id)
					if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
						continue
					}
					lock, err := flock.AcquireDir(dir, fmt.Errorf("the %s connector is in use; stop middlebird serve (and any login) first", id))
					if err != nil {
						return err
					}
					defer lock.Release()
				}
			}
			rep, err := messaging.MergeIntoIndex(cmd.Context(), cfg.DataDir, messagingNetworks, dryRun)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
			_, _ = fmt.Fprintln(tw, "network\tconversations\tparticipants\tpeople\tmessages\t")
			for _, n := range rep.Networks {
				_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t\n", n.Network, n.Conversations, n.Participants, n.People, n.Messages)
			}
			_ = tw.Flush()
			if dryRun {
				_, _ = fmt.Fprintf(out, "Dry run: nothing written. The index would be %s.\n", rep.Path)
				return nil
			}
			_, _ = fmt.Fprintf(out, "Merged into %s in %s. Start middlebird serve again.\n", rep.Path, rep.Took.Round(time.Millisecond))
			return nil
		},
	}
	merge.Flags().BoolVar(&dryRun, "dry-run", false, "count what would be merged without writing anything")
	status := &cobra.Command{
		Use:   "status",
		Short: "Show whether the shared index is in use and what it holds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(f.configPath)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			p := messaging.IndexPath(cfg.DataDir)
			fi, err := os.Stat(p)
			if errors.Is(err, os.ErrNotExist) {
				_, _ = fmt.Fprintln(out, "No shared index yet; each connector uses its own messages.db. Run `middlebird index merge`.")
				return nil
			}
			if err != nil {
				return err
			}
			s, err := messaging.Open(cmd.Context(), p)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			_, _ = fmt.Fprintf(out, "Shared index %s (%.1f MB)\n", p, float64(fi.Size())/1e6)
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
			_, _ = fmt.Fprintln(tw, "network\tconversations\tmessages\toldest\tnewest\t")
			for _, id := range messagingNetworks {
				st, err := s.Stats(cmd.Context(), id)
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%s\t\n", id, st.Conversations, st.Messages, day(st.Oldest), day(st.Newest))
			}
			return tw.Flush()
		},
	}
	cmd.AddCommand(merge, status)
	cmd.AddCommand(newIndexSpacesCmds(f)...)
	return cmd
}

func day(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Format("2006-01-02")
}

func newIndexSpacesCmds(f *rootFlags) []*cobra.Command {
	open := func(cmd *cobra.Command) (*messaging.Store, *messaging.Semantic, error) {
		s, cfg, err := openIndex(cmd.Context(), f)
		if err != nil {
			return nil, nil, err
		}
		spaces, err := messaging.LoadSpaces(cfg.DataDir)
		if err != nil {
			_ = s.Close()
			return nil, nil, err
		}
		sem, err := messaging.NewSemantic(cmd.Context(), s, spaces, nil, nil)
		if err != nil {
			_ = s.Close()
			return nil, nil, err
		}
		return s, sem, nil
	}
	spaces := &cobra.Command{
		Use:   "spaces",
		Short: "List the embedding spaces and how far each is embedded",
		Long: "Embedding spaces turn messages into vectors for search by meaning. They are defined in\n" +
			"<data dir>/index/spaces.yaml (built-in defaults when it is missing); middlebird serve keeps them\n" +
			"up to date in the background with the models running in Ollama.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, sem, err := open(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			out := cmd.OutOrStdout()
			for _, st := range sem.Spaces(cmd.Context()) {
				def := ""
				if st.Default {
					def = ", default"
				}
				_, _ = fmt.Fprintf(out, "%s (%s%s): %s\n  unit %s, model %s, %d items embedded, %d changed messages pending\n  %s\n",
					st.ID, st.Title, def, st.Status, st.Unit, st.Model.Name, st.Items, st.Pending, st.Description)
			}
			return nil
		},
	}
	var only string
	embed := &cobra.Command{
		Use:   "embed",
		Short: "Embed everything that is not embedded yet, now (middlebird serve also does this in the background)",
		Long: "Runs one update of every embedding space (or --space) in the foreground and reports progress.\n" +
			"Safe while middlebird serve runs. Needs Ollama with the spaces' models pulled.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, sem, err := open(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			for _, st := range sem.Spaces(cmd.Context()) {
				if only != "" && st.ID != only {
					continue
				}
				start := time.Now()
				if err := sem.Update(cmd.Context(), st.ID); err != nil {
					return fmt.Errorf("%s: %w", st.ID, err)
				}
				for _, after := range sem.Spaces(cmd.Context()) {
					if after.ID == st.ID {
						_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s: %d items in %s (%s)\n", st.ID, after.Items, time.Since(start).Round(time.Second), after.Detail)
					}
				}
			}
			return nil
		},
	}
	embed.Flags().StringVar(&only, "space", "", "only this space")
	var space string
	var limit int
	semantic := &cobra.Command{
		Use:   "semantic <question>",
		Short: "Search by meaning in one embedding space (for trying spaces out)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, sem, err := open(cmd)
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			selected, err := sem.SpaceOrDefault(space)
			if err != nil {
				return err
			}
			start := time.Now()
			hits, err := sem.Search(cmd.Context(), selected, messaging.SemanticQuery{Text: strings.Join(args, " "), K: limit})
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d hits in %s\n", len(hits), time.Since(start).Round(time.Millisecond))
			for _, h := range hits {
				t := connector.Clip(strings.ReplaceAll(h.Text, "\n", " / "), 200)
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%.3f %s %s  %s\n", h.Score, h.First.Format("2006-01-02"), h.Network, t)
			}
			return nil
		},
	}
	semantic.Flags().StringVar(&space, "space", "", "embedding space (default: the first default space)")
	semantic.Flags().IntVar(&limit, "limit", 10, "number of hits")
	return []*cobra.Command{spaces, embed, semantic}
}
