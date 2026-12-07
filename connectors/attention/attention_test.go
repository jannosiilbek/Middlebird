package attention

import (
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/sqlindex"
)

// Without the shared index the connector is down and says what to do;
// with it, it starts its intake and serves; once stopped, it is
// unavailable.
func TestStart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	env := connector.Env{DataDir: connector.DataDir(dir, ID), Logger: slog.New(slog.DiscardHandler)}
	c := New()
	if err := c.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	if h := c.Health(ctx); h.Status != connector.StatusDown || !strings.Contains(h.Detail, "middlebird index merge") {
		t.Fatalf("health without the index = %+v", h)
	}
	if _, _, err := c.listAttentions(ctx, ListAttentionsInput{}); api.KindOf(err) != api.KindPrecondition {
		t.Fatalf("list without the index: %v", err)
	}
	if err := c.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	ix, err := messaging.Open(ctx, messaging.IndexPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := ix.Close(); err != nil {
		t.Fatal(err)
	}
	c = New()
	if err := c.Start(ctx, env); err != nil {
		t.Fatal(err)
	}
	if h := c.Health(ctx); h.Status != connector.StatusOK {
		t.Fatalf("health = %+v", h)
	}
	out, _, err := c.listFilters(ctx, ListFiltersInput{})
	if err != nil || len(out.Filters) != 4 {
		t.Fatalf("filters = %+v, %v", out, err)
	}
	if seq, err := c.Changes(ctx); err != nil || seq < 0 {
		t.Fatalf("changes = %d, %v", seq, err)
	}
	if err := c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.listFilters(ctx, ListFiltersInput{}); api.KindOf(err) != api.KindUnavailable || c.Busy() {
		t.Fatalf("list after stopping: %v", err)
	}
	if err := c.Stop(ctx); err != nil {
		t.Fatal(err)
	}
}

// Migration 2 merges the shipped filters in pairs, but only a pair the
// user has edited neither rule of; the others stay as the user left them,
// and positions close up.
func TestMergeShippedFilters(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), IndexFile)
	sh, err := sqlindex.OpenShared(ctx, path, migrations[:1])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sh.Write.ExecContext(ctx, `UPDATE filters SET enabled = 0, updated_ts = 1 WHERE id = 'f_defa000005'`); err != nil {
		t.Fatal(err)
	}
	if err := sh.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	fs, err := s.Filters(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i, f := range fs {
		if f.Position != i {
			t.Fatalf("%s at %d, listed %d", f.Title, f.Position, i)
		}
		got = append(got, f.ID+" "+f.Title)
	}
	want := []string{"f_defa000002 Spam, promotions, social and forums", "f_defa000003 Updates", "f_defa000004 Channels",
		"f_defa000005 Group messages not for me", "f_defa000006 Archived conversations"}
	if !slices.Equal(got, want) {
		t.Fatalf("filters = %q", got)
	}
}
