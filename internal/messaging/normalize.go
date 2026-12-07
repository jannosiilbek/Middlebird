package messaging

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/nyaruka/phonenumbers"
	"golang.org/x/text/unicode/norm"
)

// EnvPhoneRegion sets the region used for national phone numbers.
const EnvPhoneRegion = "MIDDLEBIRD_PHONE_REGION"

// DefaultPhoneRegion preserves the interpretation used by existing installations.
const DefaultPhoneRegion = "EE"

// Identifier kinds. Values are stored normalised: phones in E.164,
// emails and usernames lowercased.
const (
	IdentPhone    = "phone"
	IdentEmail    = "email"
	IdentUsername = "username"
)

// NormalizePhone returns s in E.164 (+12025550123), or "" when s is not a
// plausible number. Try the configured region for national input, then try
// bare international digits as used in WhatsApp identifiers.
func NormalizePhone(s string) string {
	s = strings.TrimSpace(s)
	digits := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	if digits < 6 || digits > 15 {
		return ""
	}
	if strings.HasPrefix(s, "00") {
		s = "+" + s[2:]
	}
	if strings.HasPrefix(s, "+") {
		return phone(s, "")
	}
	region := strings.ToUpper(strings.TrimSpace(os.Getenv(EnvPhoneRegion)))
	if region == "" {
		region = DefaultPhoneRegion
	}
	if v := phone(s, region); v != "" {
		return v
	}
	return phone("+"+s, "")
}

// phone parses raw (in region, "" when raw has a country code) into E.164:
// a valid number, or a possible one that is no placeholder (numbering
// plans lag behind numbers people have).
func phone(raw, region string) string {
	num, err := phonenumbers.Parse(raw, region)
	if err != nil {
		return ""
	}
	if !phonenumbers.IsValidNumber(num) {
		national := phonenumbers.GetNationalSignificantNumber(num)
		if rest, ok := strings.CutPrefix(national, "0"); ok {
			return phone("+"+strconv.Itoa(int(num.GetCountryCode()))+rest, "")
		}
		if !phonenumbers.IsPossibleNumber(num) || strings.Count(national, national[:1]) == len(national) {
			return ""
		}
	}
	return phonenumbers.Format(num, phonenumbers.E164)
}

// NormalizeEmail lowercases an address and, for Gmail, drops dots and
// +tags from the local part, which Gmail ignores. It returns "" when s is
// not an address.
func NormalizeEmail(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || !strings.Contains(domain, ".") || strings.ContainsAny(s, " \t<>") {
		return ""
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, _, _ = strings.Cut(local, "+")
		local = strings.ReplaceAll(local, ".", "")
		domain = "gmail.com"
	}
	return local + "@" + domain
}

// NormalizeIdentifier normalises value for kind, or returns "".
func NormalizeIdentifier(kind, value string) string {
	switch kind {
	case IdentPhone:
		return NormalizePhone(value)
	case IdentEmail:
		return NormalizeEmail(value)
	case IdentUsername:
		return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), "@"))
	}
	return ""
}

var foldSpecial = map[rune]string{
	'ø': "o", 'ß': "ss", 'đ': "d", 'ł': "l", 'æ': "ae", 'œ': "oe", 'ı': "i", 'þ': "th",
}

var cyrillic = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "e", 'ж': "zh", 'з': "z", 'и': "i", 'й': "i",
	'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f",
	'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "shch", 'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya",
	'і': "i", 'ї': "yi", 'є': "ye", 'ґ': "g",
}

// FoldName turns a name into comparable form: lowercase Latin letters and
// digits separated by single spaces, with accents removed (Õnne → onne)
// and Cyrillic transliterated (Дмитрий → dmitrii).
func FoldName(s string) string {
	var b strings.Builder
	space := true
	for _, r := range norm.NFD.String(strings.ToLower(s)) {
		switch {
		case unicode.Is(unicode.Mn, r):
			continue
		case foldSpecial[r] != "":
			b.WriteString(foldSpecial[r])
			space = false
		case unicode.Is(unicode.Cyrillic, r):
			if t, ok := cyrillic[r]; ok {
				b.WriteString(t)
				space = false
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
			space = false
		default:
			if !space {
				b.WriteByte(' ')
				space = true
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// nameScore rates how well a folded query matches a folded name, from 0
// (no match) to 1 (identical).
func nameScore(query, name string) float64 {
	if query == "" || name == "" {
		return 0
	}
	if query == name {
		return 1
	}
	qt, nt := strings.Fields(query), strings.Fields(name)
	exact, prefix, fuzzy := 0, 0, 0
	for _, q := range qt {
		best := 0
		for _, n := range nt {
			switch {
			case q == n:
				best = max(best, 3)
			case strings.HasPrefix(n, q):
				best = max(best, 2)
			case len(q) >= 4 && editDistanceAtMost1(q, n):
				best = max(best, 1)
			}
		}
		switch best {
		case 3:
			exact++
		case 2:
			prefix++
		case 1:
			fuzzy++
		default:
			if strings.Contains(name, query) {
				return 0.6
			}
			return 0
		}
	}
	switch {
	case exact == len(qt):
		return 0.95
	case fuzzy == 0:
		return 0.9
	default:
		return 0.75
	}
}

// editDistanceAtMost1 reports whether a and b differ by at most one
// insertion, deletion, substitution or swap of two neighbouring letters.
func editDistanceAtMost1(a, b string) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == len(rb) {
		var diff []int
		for i := range ra {
			if ra[i] != rb[i] {
				diff = append(diff, i)
			}
		}
		if len(diff) == 2 && diff[1] == diff[0]+1 && ra[diff[0]] == rb[diff[1]] && ra[diff[1]] == rb[diff[0]] {
			return true
		}
	}
	if len(ra) > len(rb) {
		ra, rb = rb, ra
	}
	if len(rb)-len(ra) > 1 {
		return false
	}
	i, j, edits := 0, 0, 0
	for i < len(ra) && j < len(rb) {
		if ra[i] == rb[j] {
			i++
			j++
			continue
		}
		edits++
		if edits > 1 {
			return false
		}
		if len(ra) == len(rb) {
			i++
		}
		j++
	}
	return edits+(len(rb)-j)+(len(ra)-i) <= 1
}

// NetworkRules are what the shared index needs to know about one network's
// handle and conversation IDs; each network's connector registers its own
// (RegisterNetwork), so no shared code switches on network names. Every
// function gets the ID after "<network>:".
type NetworkRules struct {
	// ReadsReplies tells whether a handle reads replies: automated email,
	// SMS sender names and service accounts don't. Nil: every handle does.
	ReadsReplies func(rest string) bool
	// Identifier returns the phone number or email address a handle ID
	// itself contains (WhatsApp JIDs, iMessage addresses), or "", "".
	Identifier func(rest string) (kind, value string)
	// OpaqueDirectIDs is set when a direct conversation's ID is a thread
	// ID rather than the partner's handle (LinkedIn).
	OpaqueDirectIDs bool
	// AppURL returns a link that opens a chat in the network's own app or
	// website, or "" (see Network.AppURL).
	AppURL func(rest string) string
}

var networkRules sync.Map // network -> NetworkRules

// RegisterNetwork sets network's rules (see NetworkRules).
func RegisterNetwork(network string, r NetworkRules) {
	networkRules.Store(network, r)
}

// rulesOf returns the rules of id's network and the rest of id.
func rulesOf(id string) (NetworkRules, string) {
	net, rest, _ := strings.Cut(id, ":")
	r, _ := networkRules.Load(net)
	rules, _ := r.(NetworkRules)
	return rules, rest
}

// derivedIdentifiers are the phone number or email a handle ID itself
// contains, by its network's rule.
func derivedIdentifiers(handleID string) (kind, value string) {
	if r, rest := rulesOf(handleID); r.Identifier != nil {
		// A rule that cannot read a value (an SMS sender name, a number too
		// short to be one) carries none.
		if kind, value = r.Identifier(rest); value != "" {
			return kind, value
		}
	}
	return "", ""
}

// ReadsReplies reports whether a handle reads replies, by its network's
// rule: automated email, SMS sender names and service accounts don't.
func ReadsReplies(handle string) bool {
	if r, rest := rulesOf(handle); r.ReadsReplies != nil {
		return r.ReadsReplies(rest)
	}
	return true
}

// directIsHandle reports whether a direct conversation's ID is its
// partner's handle.
func directIsHandle(convID string) bool {
	r, _ := rulesOf(convID)
	return !r.OpaqueDirectIDs
}

// opaqueNetworks lists, sorted, the networks whose direct conversation IDs
// are no handles (see NetworkRules.OpaqueDirectIDs).
func opaqueNetworks() []string {
	var out []string
	networkRules.Range(func(net, r any) bool {
		if r.(NetworkRules).OpaqueDirectIDs {
			out = append(out, net.(string))
		}
		return true
	})
	slices.Sort(out)
	return out
}

// IsDigits reports whether s is a non-empty run of ASCII digits.
func IsDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}
