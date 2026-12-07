package messaging

import (
	"strings"
	"testing"

	"github.com/nyaruka/phonenumbers"
)

func TestNormalizePhone(t *testing.T) {
	t.Setenv(EnvPhoneRegion, "US")
	for in, want := range map[string]string{
		"+1 (202) 555-0123":   "+12025550123",
		"202 555 0123":        "+12025550123",
		"0012025550123":       "+12025550123",
		"12025550123":         "+12025550123",
		"+44 (0)20 7946 0018": "+442079460018",
		"+1 200 555 0100":     "+12005550100", // possible length, unassigned area code
		"hello":               "", "123": "", "+372 0000 0000": "", "+372 1111 111": "",
	} {
		if got := NormalizePhone(in); got != want {
			t.Errorf("NormalizePhone(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPhoneRegionCompatibility(t *testing.T) {
	t.Setenv(EnvPhoneRegion, "")
	ee := phonenumbers.GetExampleNumberForType("EE", phonenumbers.MOBILE)
	national := phonenumbers.GetNationalSignificantNumber(ee)
	want := phonenumbers.Format(ee, phonenumbers.E164)
	for _, in := range []string{national, "0" + national, "+3720" + national} {
		if got := NormalizePhone(in); got != want {
			t.Errorf("legacy region for %q: got %q, want %q", in, got, want)
		}
	}
	t.Setenv(EnvPhoneRegion, "gb")
	if got := NormalizePhone("020 7946 0018"); got != "+442079460018" {
		t.Errorf("configured region: %q", got)
	}
	it := phonenumbers.GetExampleNumber("IT")
	italian := phonenumbers.Format(it, phonenumbers.E164)
	if got := NormalizePhone(italian); got != italian {
		t.Errorf("Italian leading zero: %q", got)
	}
}

func TestNormalizeEmail(t *testing.T) {
	for in, want := range map[string]string{
		"Fixture_Three.Mail+news@Gmail.com": "fixture_threemail@gmail.com",
		"a.b@studio.example":                "a.b@studio.example",
		"not an email":                      "",
	} {
		if got := NormalizeEmail(in); got != want {
			t.Errorf("NormalizeEmail(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFoldName(t *testing.T) {
	for in, want := range map[string]string{
		"Õnne Väärt-Šmidt": "onne vaart smidt",
		"Дмитрий Иванов":   "dmitrii ivanov",
		"  Jørgen  🎉 ":     "jorgen",
	} {
		if got := FoldName(in); got != want {
			t.Errorf("FoldName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNameScore(t *testing.T) {
	cases := []struct {
		q, n string
		min  float64
	}{
		{"kristo peterson", "kristo peterson", 1},
		{"kristo", "kristo peterson", 0.95},
		{"kri pet", "kristo peterson", 0.9},
		{"kirsto", "kristo peterson", 0.75},
		{"mart", "kristo peterson", 0},
	}
	for _, c := range cases {
		got := nameScore(FoldName(c.q), FoldName(c.n))
		if (c.min == 0 && got != 0) || got < c.min {
			t.Errorf("nameScore(%q, %q) = %v, want >= %v", c.q, c.n, got, c.min)
		}
	}
}

// The connectors register their networks' rules; these tests use handles
// shaped like WhatsApp's and iMessage's, so they register the same.
func init() {
	RegisterNetwork("whatsapp", NetworkRules{Identifier: func(rest string) (string, string) {
		if user, ok := strings.CutSuffix(rest, "@s.whatsapp.net"); ok {
			return IdentPhone, NormalizePhone("+" + user)
		}
		return "", ""
	}})
	RegisterNetwork("imessage", NetworkRules{Identifier: func(rest string) (string, string) {
		if strings.Contains(rest, "@") {
			return IdentEmail, NormalizeEmail(rest)
		}
		return IdentPhone, NormalizePhone(rest)
	}})
	RegisterNetwork("linkedin", NetworkRules{OpaqueDirectIDs: true})
}

func TestNetworkRules(t *testing.T) {
	RegisterNetwork("test", NetworkRules{
		ReadsReplies: func(rest string) bool { return rest != "bot" },
		Identifier:   func(rest string) (string, string) { return IdentEmail, rest },
		AppURL:       func(rest string) string { return "test://" + rest },
	})
	for h, want := range map[string]bool{"test:bot": false, "test:ann": true, "other:bot": true} {
		if got := ReadsReplies(h); got != want {
			t.Errorf("ReadsReplies(%s) = %v", h, got)
		}
	}
	if k, v := derivedIdentifiers("test:a@b.example"); k != IdentEmail || v != "a@b.example" {
		t.Errorf("derivedIdentifiers = %s %s", k, v)
	}
	if k, _ := derivedIdentifiers("other:a@b.example"); k != "" {
		t.Errorf("a network without rules derives %s", k)
	}
	if got := (chatNetwork{c: &NetworkConfig{Network: "test"}}).AppURL("test:x"); got != "test://x" {
		t.Errorf("AppURL = %q", got)
	}
	if !directIsHandle("test:x") || directIsHandle("linkedin:x") {
		t.Error("directIsHandle follows OpaqueDirectIDs")
	}
}
