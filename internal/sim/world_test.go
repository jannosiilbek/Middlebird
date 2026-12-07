package sim

import (
	"strings"
	"testing"
	"time"
)

func TestParseWorldDefaults(t *testing.T) {
	w, err := ParseWorld([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if !w.Now.Equal(time.Date(2026, 10, 30, 9, 0, 0, 0, time.UTC)) || w.Timezone != "Europe/Tallinn" || w.Me.Name == "" || len(w.Me.Networks) != len(ChatNetworks) {
		t.Errorf("defaults = %+v", w)
	}
}

func TestParseWorldChecks(t *testing.T) {
	for _, tc := range []struct{ name, world, err string }{
		{"unknown field", "nope: 1", "field nope not found"},
		{"bad timezone", "timezone: Mars/Base", "timezone"},
		{"unknown network", "me: {networks: [myspace]}", "not a chat network"},
		{"person is me", "people: {me: {name: Me}}", "user's key"},
		{"nameless person", "people: {ann: {}}", "no name"},
		{"bad phone", "people: {ann: {name: Ann, phone: call-me}}", "not a phone number"},
		{"unknown sender", "people: {ann: {name: Ann}}\nconversations: [{with: ann, on: whatsapp, messages: [{from: bob, text: hi}]}]", "not in the conversation"},
		{"with and group", "people: {ann: {name: Ann}}\nconversations: [{with: ann, group: G, on: whatsapp}]", "either with"},
		{"email group", "me: {gmail: {work: me@w.example}}\nconversations: [{group: G, on: 'gmail:work'}]", "email has no groups"},
		{"unknown mailbox", "people: {ann: {name: Ann}}\nconversations: [{with: ann, on: 'gmail:home'}]", "not one of me.gmail"},
		{"bad time", "people: {ann: {name: Ann}}\nconversations: [{with: ann, on: telegram, messages: [{from: ann, at: yesterday}]}]", "relative time"},
		{"task without account", "tasks: [{title: T}]", "name the account"},
		{"task bad due", "me: {gmail: {work: me@w.example}}\ntasks: [{title: T, due: soon}]", "due"},
		{"event ends first", "me: {gmail: {work: me@w.example}}\nevents: [{title: E, start: -1h, end: -2h}]", "after start"},
		{"guest without email", "me: {gmail: {work: me@w.example}}\npeople: {ann: {name: Ann}}\nevents: [{title: E, with: [ann]}]", "no email address"},
		{"contact in unknown account", "people: {ann: {name: Ann, contact: [home]}}", "not one of me.gmail"},
		{"unknown agent", "agents: [writer]", "not an agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseWorld([]byte(tc.world))
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("err = %v, want %q", err, tc.err)
			}
		})
	}
}

func TestWorldRecords(t *testing.T) {
	w, err := ParseWorld([]byte(`
me: {gmail: {work: me@w.example}}
tasks: [{title: Pay, due: +2d}, {title: File, due: 2026-12-01}]
events: [{title: Standup, start: +1h}]
`))
	if err != nil {
		t.Fatal(err)
	}
	if w.Tasks[0].Account != "work" || w.Tasks[0].Due != "2026-11-01" || w.Tasks[1].Due != "2026-12-01" {
		t.Errorf("tasks = %+v %+v", w.Tasks[0], w.Tasks[1])
	}
	if e := w.Events[0]; e.Account != "work" || e.End != "2026-10-30T11:00:00Z" {
		t.Errorf("event = %+v", e)
	}
}

func TestWorldTime(t *testing.T) {
	w, _ := ParseWorld([]byte("{}"))
	for in, want := range map[string]string{
		"":                     "2026-10-30T09:00:00Z",
		"-2h":                  "2026-10-30T07:00:00Z",
		"-3d":                  "2026-10-27T09:00:00Z",
		"+10m":                 "2026-10-30T09:10:00Z",
		"2026-01-02T03:04:05Z": "2026-01-02T03:04:05Z",
	} {
		got, err := w.Time(in)
		if err != nil || got.UTC().Format(time.RFC3339) != want {
			t.Errorf("Time(%q) = %v, %v; want %s", in, got, err, want)
		}
	}
}

func TestCheckTarget(t *testing.T) {
	w, _ := ParseWorld([]byte("me: {gmail: {work: me@w.example}, networks: [whatsapp]}"))
	for target, ok := range map[string]bool{"whatsapp": true, "telegram": false, "gmail:work": true, "gtasks:work": true, "gcal:home": false, "gcontacts:work": true} {
		if err := w.checkTarget(target); (err == nil) != ok {
			t.Errorf("checkTarget(%s) = %v", target, err)
		}
	}
}

func TestReachableSkipsOccupiedDramaNumber(t *testing.T) {
	w, err := ParseWorld([]byte("people: {first: {name: First}, second: {name: Second}}"))
	if err != nil {
		t.Fatal(err)
	}
	p := w.People["first"]
	if err := w.Reachable(p, "whatsapp"); err != nil {
		t.Fatal(err)
	}
	first := p.Phone
	if !strings.HasPrefix(first, "+447700900") {
		t.Fatalf("outside fictional number range: %q", first)
	}
	p.Phone = ""
	w.People["second"].Phone = "+44 7700 900 " + first[len(first)-3:]
	if err := w.Reachable(p, "imessage"); err != nil {
		t.Fatal(err)
	}
	if p.Phone == first || p.Phone == "" {
		t.Fatal("assigned another person's number")
	}
	saved := p.Phone
	if err := w.Reachable(p, "whatsapp"); err != nil || p.Phone != saved {
		t.Fatal("changed established phone")
	}
}
