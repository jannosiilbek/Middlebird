package attention

import (
	"slices"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/clock"
	"github.com/jannosiilbek/Middlebird/internal/email"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
)

// Conditions test a message's fields without case, any-of over their
// values; a field a message does not have holds for neither is nor is_not.
func TestConditions(t *testing.T) {
	f := newFx(t)
	f.sql(`INSERT INTO persons (id, name) VALUES ('p_ann', 'Ann')`)
	f.sql(`INSERT INTO person_aliases (old_id, new_id) VALUES ('p_old', 'p_ann')`)
	shop := &subject{MessageFacts: messaging.MessageFacts{
		Message: messaging.Message{ID: "gmail:work/t1/m1", ConversationID: "gmail:work/t1", SenderID: "gmail:deals@news.example.com", SenderName: "Shop",
			Kind: messaging.KindText, Text: "Big Sale today"},
		Network: "gmail", Account: "gmail:work", Type: messaging.Email, Domain: "news.example.com", Tier: messaging.TierNone, Automated: true, Addressed: true,
		Subject: "Sale", Labels: []string{"INBOX", "Label_7"}, Recipients: []string{"board@house.example", "me@home.example"},
	}, labelNames: []string{"Receipts"}}
	ann := &subject{MessageFacts: messaging.MessageFacts{
		Message: messaging.Message{ID: "telegram:grp/1", ConversationID: "telegram:grp", SenderID: "telegram:ann", SenderName: "Ann", Kind: messaging.KindVoice},
		Network: "telegram", Account: "telegram", Type: messaging.Group, Contact: "p_ann", Tier: messaging.TierContact,
	}}
	for _, tc := range []struct {
		c         Condition
		shop, ann bool
	}{
		{Condition{"source", OpIs, []string{"whatsapp", "gmail"}}, true, false},
		{Condition{"source", OpIsNot, []string{"gmail"}}, false, true},
		{Condition{"account", OpIs, []string{"gmail:work"}}, true, false},
		{Condition{"account", OpContains, []string{"tele"}}, false, true},
		{Condition{"conversation", OpIs, []string{"telegram:grp"}}, false, true},
		{Condition{"type", OpIs, []string{"group", "channel"}}, false, true},
		{Condition{"kind", OpIsNot, []string{"text"}}, false, true},
		{Condition{"sender", OpMatches, []string{`^gmail:.*@news\.`}}, true, false},
		{Condition{"sender_name", OpIs, []string{"ANN"}}, false, true},
		{Condition{"domain", OpIs, []string{"news.example.com"}}, true, false},
		{Condition{"domain", OpIsNot, []string{"example.org"}}, true, false},
		{Condition{"contact", OpIs, []string{"p_old"}}, false, true},
		{Condition{"contact", OpIsNot, []string{"p_bob"}}, false, true},
		{Condition{"tier", OpIs, []string{"none"}}, true, false},
		{Condition{"automated", OpIs, []string{"true"}}, true, false},
		{Condition{"addressed", OpIs, []string{"false"}}, false, true},
		{Condition{"subject", OpIs, []string{"sale"}}, true, false},
		{Condition{"subject", OpIsNot, []string{"sale"}}, false, false},
		{Condition{"recipients", OpContains, []string{"board@"}}, true, false},
		{Condition{"recipients", OpIs, []string{"ME@home.example"}}, true, false},
		{Condition{"recipients", OpIsNot, []string{"other@house.example"}}, true, false},
		{Condition{"labels", OpIs, []string{"receipts"}}, true, false},
		{Condition{"labels", OpIs, []string{"label_7"}}, true, false},
		{Condition{"labels", OpIsNot, []string{"SPAM", "TRASH"}}, true, false},
		{Condition{"labels", OpIsNot, []string{"inbox"}}, false, false},
		{Condition{"text", OpContains, []string{"SALE"}}, true, false},
		{Condition{"text", OpNotContains, []string{"sale"}}, false, true},
		{Condition{"text", OpMatches, []string{`^big\b`}}, true, false},
		{Condition{"archived", OpIs, []string{"false"}}, true, true},
	} {
		r := compile(f.ctx, f.ix, Filter{ID: "f_t", Conditions: []Condition{tc.c}})
		if r.err != nil {
			t.Fatalf("%v: %v", tc.c, r.err)
		}
		if got := r.matches(shop); got != tc.shop {
			t.Errorf("%v on the shop's email: %v", tc.c, got)
		}
		if got := r.matches(ann); got != tc.ann {
			t.Errorf("%v on Ann's voice message: %v", tc.c, got)
		}
	}
	both := compile(f.ctx, f.ix, Filter{ID: "f_t", Conditions: []Condition{{"source", OpIs, []string{"gmail"}}, {"automated", OpIs, []string{"false"}}}})
	if both.matches(shop) {
		t.Error("a rule matched with one of its conditions failing")
	}
	if bad := compile(f.ctx, f.ix, Filter{ID: "f_t", Conditions: []Condition{{"nope", OpIs, []string{"x"}}}}); bad.err == nil || bad.matches(shop) {
		t.Error("a rule on an unknown field matched")
	}
}

// Check takes only conditions the filter can test, and returns them in
// their own spelling.
func TestCheck(t *testing.T) {
	f := newFx(t)
	if err := email.On(f.ix).PutLabel(f.ctx, "gmail:work", email.Label{NativeID: "Label_7", Name: "Receipts", Type: "user"}); err != nil {
		t.Fatal(err)
	}
	got, err := Check(f.ctx, f.k().mails, []Condition{
		{"type", OpIs, []string{" Group ", "group", "EMAIL"}}, {"automated", OpIs, []string{"TRUE"}}, {"labels", OpIs, []string{"receipts", "spam"}},
		{"labels", OpContains, []string{"rece"}}, {"text", OpMatches, []string{`invoice \d+`}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []Condition{{"type", OpIs, []string{"group", "email"}}, {"automated", OpIs, []string{"true"}}, {"labels", OpIs, []string{"receipts", "spam"}},
		{"labels", OpContains, []string{"rece"}}, {"text", OpMatches, []string{`invoice \d+`}}}
	if !slices.EqualFunc(got, want, func(a, b Condition) bool {
		return a.Field == b.Field && a.Op == b.Op && slices.Equal(a.Values, b.Values)
	}) {
		t.Fatalf("checked = %v", got)
	}
	for _, bad := range [][]Condition{
		nil,
		{{"nope", OpIs, []string{"x"}}},
		{{"type", OpContains, []string{"gr"}}},
		{{"automated", OpIsNot, []string{"true"}}},
		{{"automated", OpIs, []string{"maybe"}}},
		{{"automated", OpIs, []string{"true", "false"}}},
		{{"type", OpIs, []string{"forum"}}},
		{{"text", OpMatches, []string{"(unclosed"}}},
		{{"labels", OpIs, []string{"Nope"}}},
		{{"text", OpIs, []string{" "}}},
		slices.Repeat([]Condition{{"text", OpIs, []string{"x"}}}, MaxConditions+1),
	} {
		if _, err := Check(f.ctx, f.k().mails, bad); api.KindOf(err) != api.KindInvalid {
			t.Errorf("%v: %v", bad, err)
		}
	}
}

// The filter's rules are created at the top by default, moved, switched
// off and removed; positions stay 0 to n-1.
func TestFilterRules(t *testing.T) {
	f := newFx(t)
	titles := func() []string {
		t.Helper()
		var out []string
		for i, r := range f.filters().Filters {
			if r.Position != i {
				t.Fatalf("%s at %d, listed %d", r.Title, r.Position, i)
			}
			out = append(out, r.Title)
		}
		return out
	}
	shipped := []string{"Spam, promotions, social and forums", "Updates", "Group and channel talk not for me", "Archived conversations"}
	if got := titles(); !slices.Equal(got, shipped) {
		t.Fatalf("shipped = %v", got)
	}
	news := f.createFilter(CreateFilterInput{Title: " Newsletters ", Action: ActionSkip, Conditions: []ConditionInfo{when("domain", OpIs, "news.example.com")}})
	if news.Title != "Newsletters" || news.Position != 0 || !news.Enabled || news.CreatedAt == "" {
		t.Fatalf("created = %+v", news)
	}
	boss := f.createFilter(CreateFilterInput{Title: "Boss", Action: ActionReview, Conditions: []ConditionInfo{when("sender", OpIs, "gmail:boss@work.example")},
		Position: ptr(3), Enabled: ptr(false)})
	if boss.Position != 3 || boss.Enabled {
		t.Fatalf("created = %+v", boss)
	}
	if got := titles(); !slices.Equal(got, slices.Concat([]string{"Newsletters"}, shipped[:2], []string{"Boss"}, shipped[2:])) {
		t.Fatalf("after creating = %v", got)
	}
	out, _, err := f.c.updateFilter(f.ctx, UpdateFilterInput{FilterRef: FilterRef{FilterID: news.ID}, Position: ptr(99), Enabled: ptr(false),
		Conditions: &[]ConditionInfo{when("domain", OpIs, "letters.example.com")}})
	if err != nil || out.Filter.Position != 5 || out.Filter.Enabled || out.Filter.Conditions[0].Values[0] != "letters.example.com" {
		t.Fatalf("updated = %+v, %v", out, err)
	}
	if _, _, err := f.c.updateFilter(f.ctx, UpdateFilterInput{FilterRef: FilterRef{FilterID: news.ID}, Title: ptr(" ")}); err == nil {
		t.Fatal("an empty title was taken")
	}
	if _, _, err := f.c.updateFilter(f.ctx, UpdateFilterInput{FilterRef: FilterRef{FilterID: "f_nope"}, Enabled: ptr(true)}); !isKind(err, api.KindNotFound) {
		t.Fatalf("update of a missing rule: %v", err)
	}
	gone, _, err := f.c.deleteFilter(f.ctx, FilterRef{FilterID: boss.ID})
	if err != nil || gone.Filter.Title != "Boss" {
		t.Fatalf("deleted = %+v, %v", gone, err)
	}
	if got := titles(); !slices.Equal(got, append(slices.Clone(shipped), "Newsletters")) {
		t.Fatalf("after deleting = %v", got)
	}
	if _, _, err := f.c.deleteFilter(f.ctx, FilterRef{FilterID: boss.ID}); !isKind(err, api.KindNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if _, _, err := f.c.createFilter(f.ctx, CreateFilterInput{Title: "Bad", Action: ActionSkip, Conditions: []ConditionInfo{when("type", OpIs, "forum")}}); !isKind(err, api.KindInvalid) {
		t.Fatalf("a bad condition: %v", err)
	}
	if fs := f.filters().Fields; len(fs) != len(Fields) || fs[0].Name != "source" || !slices.Equal(fs[0].Ops, []string{OpIs, OpIsNot}) {
		t.Fatalf("fields = %+v", fs)
	}
}

// A rule's preview tries it in its place over the latest messages from
// others: what an enabled rule before it decides does not count for it,
// and a disabled rule shows what it would decide without stopping the
// rules after it. A review rule decides the messages it matches.
func TestFilterPreview(t *testing.T) {
	f := newFx(t)
	f.pass()
	news := f.chat("telegram:news", messaging.Channel, "1", t0, "telegram:news", "Breaking")
	f.chat("telegram:news", messaging.Channel, "2", t0.Add(1), "telegram:news", "More")
	ann := f.chat("telegram:ann", messaging.Direct, "1", t0.Add(2), "telegram:ann", "Hi")
	f.chat("telegram:ann", messaging.Direct, "2", t0.Add(3), me, "Hello")
	f.pass()
	f.settle()
	dry := f.createFilter(CreateFilterInput{Title: "Telegram", Action: ActionSkip, Conditions: []ConditionInfo{when("source", OpIs, "telegram")}, Enabled: ptr(false)})
	keep := f.createFilter(CreateFilterInput{Title: "Breaking news", Action: ActionReview, Conditions: []ConditionInfo{when("text", OpContains, "breaking")}, Position: ptr(1)})
	byID := map[string]FilterInfo{}
	for _, r := range f.filters().Filters {
		byID[r.ID] = r
	}
	for id, want := range map[string]int{dry.ID: 3, keep.ID: 1, "f_defa000004": 1, "f_defa000002": 0} {
		p := byID[id].Preview
		if p == nil || p.Messages != 3 || p.Decides != want || len(p.Samples) != want {
			t.Errorf("%s: preview %+v, want %d", byID[id].Title, p, want)
		}
	}
	if s := byID[keep.ID].Preview.Samples; len(s) != 1 || s[0].MessageID != news || s[0].Text != "Breaking" {
		t.Errorf("samples = %+v", s)
	}
	f.chat("telegram:news", messaging.Channel, "3", clock.Now(), "telegram:news", "Breaking: more")
	f.pass()
	f.settle()
	if got := f.reviews()[messaging.MessageID("telegram:news", "3")]; got != "queued: Breaking news" {
		t.Fatalf("a review rule's message: %q (ann's %q)", got, f.reviews()[ann])
	}
}

func isKind(err error, kind api.Kind) bool { return err != nil && api.KindOf(err) == kind }
