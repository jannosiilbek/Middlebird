package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/spf13/cobra"
)

func newContactsCmd(f *rootFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "contacts",
		Short: "Look up contacts across networks and fix how they are linked",
		Long: "Middlebird makes one contact of the address-book cards and network handles that share a phone\n" +
			"number or email address, and of a card's name on a network without either when no one else\n" +
			"carries it. Other matches by name are only suggested. These commands work on the shared index\n" +
			"(see `middlebird index`) and are safe while middlebird serve runs.",
	}
	open := func(ctx context.Context) (*messaging.Store, error) {
		s, _, err := openIndex(ctx, f)
		return s, err
	}
	find := &cobra.Command{
		Use:   "find <name, phone, email or handle>",
		Short: "Find a contact and show their cards and handles on every network",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			ms, err := s.FindPeople(cmd.Context(), messaging.PeopleQuery{Text: strings.Join(args, " ")})
			if err != nil {
				return err
			}
			if len(ms) == 0 {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Nobody matches.")
			}
			for _, m := range ms {
				printContact(cmd.OutOrStdout(), m.Person, fmt.Sprintf("%.2f by %s", m.Score, m.Matched))
			}
			return nil
		},
	}
	relink := &cobra.Command{
		Use:   "relink",
		Short: "Recompute every link now (the daemon links what changes on its own)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := open(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = s.Close() }()
			st, err := s.RelinkPeople(cmd.Context())
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d handles, %d people, %d on more than one network, %d possible name matches (%s).\n",
				st.Handles, st.Persons, st.Linked, st.Possible, st.Took.Round(1e6))
			return nil
		},
	}
	var contact string
	link := func(action messaging.LinkAction, use, short string) *cobra.Command {
		c := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.MinimumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				s, err := open(cmd.Context())
				if err != nil {
					return err
				}
				defer func() { _ = s.Close() }()
				res, err := s.ChangeLinks(cmd.Context(), action, args, contact)
				if err != nil {
					return err
				}
				for h, p := range res {
					_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%s → %s\n", h, p)
				}
				return nil
			},
		}
		c.Flags().StringVar(&contact, "contact", "", "contact ID (p_…) to merge into or to reject")
		return c
	}
	cmd.AddCommand(find, relink,
		link(messaging.LinkMerge, "merge <handle>...", "Confirm that these handles and cards are one contact (into --contact if given)"),
		link(messaging.LinkSplit, "split <handle>...", "Take these handles out of their contact (they are someone else)"),
		link(messaging.LinkReject, "reject --contact <id> <handle>...", "Record that these handles are not that contact"),
		link(messaging.LinkReset, "reset <handle>...", "Forget manual decisions about these handles"),
	)
	return cmd
}

func printContact(w io.Writer, p messaging.Person, note string) {
	me := ""
	if p.IsMe {
		me = " (you)"
	}
	_, _ = fmt.Fprintf(w, "%s%s  %s  [%s]\n", p.Name, me, p.ID, note)
	for _, h := range p.Handles {
		var ids []string
		for _, i := range h.Identifiers {
			ids = append(ids, i.Value)
		}
		_, _ = fmt.Fprintf(w, "  %-10s %s  %q  %s/%s %.2f  %s\n", h.Network, h.ID, h.Name, h.Status, h.Method, h.Confidence, strings.Join(ids, ", "))
	}
	for _, m := range p.Possible {
		_, _ = fmt.Fprintf(w, "  possibly %s (%s) on %s, by name only\n", m.Name, m.PersonID, strings.Join(m.Networks, ", "))
	}
}
