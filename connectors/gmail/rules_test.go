package gmail

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	emailconn "github.com/jannosiilbek/Middlebird/connectors/email"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	gm "google.golang.org/api/gmail/v1"
)

func TestPinnedLabelAndDraftEndpoints(t *testing.T) {
	fake := newFake()
	fake.add(newMsg("a", "same", 0, "a@example.org", "A", plain(""), "INBOX"))
	fake.add(newMsg("older", "same", 20, "a@example.org", "Old", plain(""), "INBOX"))
	for _, id := range []string{"d1", "d2"} {
		fake.add(newMsg(id, id, 22, "me@example.com", "Draft", plain(""), "DRAFT"))
		fake.drafts["draft"+id] = id
	}
	c, _ := newTestConnector(t, fake)
	c.startLoop()
	waitFor(t, "ready", func() bool { return c.stateOf() == email.AccountOK })
	call := toolCaller(t, c)
	const account = "gmail:work"
	var first, second struct {
		IDs  []string `json:"message_ids"`
		Next string   `json:"next_cursor"`
	}
	call("email_list_drafts", map[string]any{"account": account, "limit": 1}, &first)
	call("email_list_drafts", map[string]any{"account": account, "limit": 1, "cursor": first.Next}, &second)
	if len(first.IDs) != 1 || len(second.IDs) != 1 || first.IDs[0] == second.IDs[0] || first.Next == "" || second.Next != "" {
		t.Fatalf("draft pages %+v %+v", first, second)
	}
	var stage struct {
		Plan string   `json:"plan_id"`
		IDs  []string `json:"message_ids"`
	}
	query := "after:" + fmt.Sprint(now.AddDate(0, 0, -2).Unix())
	call("email_preview_label_by_query", map[string]any{"account": account, "query": query, "label": "Clients/Acme"}, &stage)
	if stage.Plan == "" || !slices.Equal(stage.IDs, []string{account + "/same/a"}) {
		t.Fatalf("preview %+v", stage)
	}
	if e := call("email_apply_label_plan", map[string]any{"account": account, "plan_id": stage.Plan, "approved": false}, nil); !strings.Contains(e, "approval") {
		t.Fatal(e)
	}
	fake.add(newMsg("late", "same", 0, "late@example.org", "late", plain(""), "INBOX"))
	var result struct {
		Count int `json:"count"`
	}
	for range 2 {
		call("email_apply_label_plan", map[string]any{"account": account, "plan_id": stage.Plan, "approved": true}, &result)
	}
	if result.Count != 1 {
		t.Fatal(result)
	}
	fake.mu.Lock()
	for _, id := range []string{"a", "older", "late"} {
		if slices.Contains(fake.msgs[id].LabelIds, "Label_7") != (id == "a") || !slices.Contains(fake.msgs[id].LabelIds, "INBOX") {
			t.Errorf("wrong labels for %s", id)
		}
	}
	fake.mu.Unlock()
	if e := call("email_preview_label_by_query", map[string]any{"account": account, "query": query, "label": "INBOX"}, nil); !strings.Contains(e, "user label") {
		t.Fatal(e)
	}
	reg := connector.NewRegistry()
	if err := reg.Register(emailconn.New(c)); err != nil {
		t.Fatal(err)
	}
	tokens, err := auth.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	read, _, err := tokens.Create("read-only", []string{"gmail:read"})
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.New(gateway.Options{Registry: reg, Tokens: tokens.Verifier(), Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	h, err := g.Handler()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{{"GET", "/v1/email/drafts?account=gmail%3Awork&limit=1", "", http.StatusOK}, {"POST", "/v1/email/labels/apply", `{"account":"gmail:work","plan_id":"x","approved":true}`, http.StatusForbidden}} {
		req, e := http.NewRequestWithContext(t.Context(), tc.method, srv.URL+tc.path, strings.NewReader(tc.body))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Authorization", "Bearer "+read)
		req.Header.Set("Content-Type", "application/json")
		resp, e := http.DefaultClient.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		var out map[string]any
		e = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if e != nil || resp.StatusCode != tc.want {
			t.Fatalf("REST %s: %d %+v %v", tc.path, resp.StatusCode, out, e)
		}
	}
}
func TestHistoryTagTransitionsAndRetry(t *testing.T) {
	fake := newFake()
	c, _ := newTestConnector(t, fake)
	const a = "gmail:work"
	ctx := t.Context()
	w := worker{c: c, accountID: a, owner: "gmail:me@example.com"}
	const id = "gmail:work/t/m"
	if _, e := c.store.PutMessage(ctx, email.Message{ID: id, AccountID: a, NativeID: "m", ThreadID: "gmail:work/t", From: email.Address{Email: "other@example.org"}, Date: now}); e != nil {
		t.Fatal(e)
	}
	ref := &gm.Message{Id: "m", ThreadId: "t"}
	add := func(n uint64, r *gm.Message) *gm.History {
		return &gm.History{Id: n, LabelsAdded: []*gm.HistoryLabelAdded{{Message: r, LabelIds: []string{"Label_7"}}}}
	}
	records := []*gm.History{add(5, ref), add(6, ref), {Id: 7, LabelsRemoved: []*gm.HistoryLabelRemoved{{Message: ref, LabelIds: []string{"Label_7"}}}}, add(8, ref), add(9, &gm.Message{Id: "unknown", ThreadId: "t"})}
	same := add(10, ref)
	same.MessagesAdded = []*gm.HistoryMessageAdded{{Message: ref}}
	records = append(records, same)
	for range 2 {
		var order []string
		if e := w.applyHistory(ctx, records, map[string]bool{}, &order); e != nil {
			t.Fatal(e)
		}
	}
	var count int
	if e := c.store.Index().Reader().QueryRowContext(ctx, "SELECT count(*) FROM inbox_tag_events").Scan(&count); e != nil || count != 2 {
		t.Fatalf("replay count=%d err=%v", count, e)
	}
}
