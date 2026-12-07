package connector

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Text is an operation's text rendering (see api.Handler): s without
// trailing newlines.
func Text(s string) string { return strings.TrimRight(s, "\n") }

// JSONResource is a resource read result holding v as indented JSON.
func JSONResource(uri string, v any) (*mcp.ReadResourceResult, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: uri, MIMEType: "application/json", Text: string(b)}}}, nil
}

// Summary is the first line of a list operation's text: how many nouns it
// returned and, when next is set, the cursor for more.
func Summary(n int, noun, next string) string {
	s := fmt.Sprintf("%d %s(s)", n, noun)
	if next != "" {
		s += "; more available, pass cursor " + next
	}
	return s + ".\n"
}

// UpdatesSummary is the first line of a get_updates operation's text: how
// many updates it returned, the cursor to pass next, and whether more wait.
func UpdatesSummary(n int, cursor string, more bool) string {
	s := fmt.Sprintf("%d update(s). Next cursor: %s", n, cursor)
	if more {
		s += " (more waiting; call again)"
	}
	return s + "\n"
}

// InvalidCursor is an operation's error for a cursor it cannot use.
func InvalidCursor() error {
	return api.Invalid("cursor is not valid; pass next_cursor exactly as the previous call returned it, with the same arguments, or omit it to start over")
}

// CursorError is an operation's error for err: a cursor the store rejected
// (errors.Is(err, bad), e.g. sqlindex.ErrBadCursor) becomes InvalidCursor;
// other errors, and nil, pass through.
func CursorError(err, bad error) error {
	if errors.Is(err, bad) {
		return InvalidCursor()
	}
	return err
}

// Values of the filters that include, exclude or only take a kind of
// item (archived, automated).
const (
	Include = "include"
	Exclude = "exclude"
	Only    = "only"
)

// Included reads such a filter (v, or def when empty): nil for include,
// else whether to take only the items of that kind.
func Included(field, v, def string) (*bool, error) {
	switch cmp.Or(v, def) {
	case Include:
		return nil, nil
	case Exclude, Only:
		only := cmp.Or(v, def) == Only
		return &only, nil
	}
	return nil, api.Invalid("unknown %s value %q; use include, exclude or only", field, v)
}

// Texts.

// Clip cuts s to its first n runes followed by "…" when it is longer.
func Clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}

// ClipTrim is Clip for display texts: it trims surrounding white space
// from s and from the cut part.
func ClipTrim(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return strings.TrimSpace(string([]rune(s)[:n])) + "…"
}

// Times.

// RFC3339 formats t in UTC; "" for the zero time.
func RFC3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// UserZone is the user's time zone: TZ, else the zone /etc/localtime names,
// else time.Local. Times without an offset are read in it.
var UserZone = sync.OnceValue(func() *time.Location {
	if tz := os.Getenv("TZ"); tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			return l
		}
	}
	if p, err := os.Readlink("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(p, "zoneinfo/"); ok {
			if l, err := time.LoadLocation(name); err == nil {
				return l
			}
		}
	}
	return time.Local
})

// IsDate reports whether s is a plain YYYY-MM-DD date.
func IsDate(s string) bool {
	_, err := time.Parse(time.DateOnly, strings.TrimSpace(s))
	return err == nil
}

// ParseTime reads a time given by a caller: RFC 3339, or a date and
// time without offset (2026-10-31T09:00) in loc. The result is in UTC.
func ParseTime(s string, loc *time.Location) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, api.Invalid("%q is not a time (2026-10-31T09:00 in the user's time zone, or RFC 3339)", s)
}

// ParseBound reads an input field that bounds a time window: a time as
// ParseTime takes it, or a date, meaning its midnight in loc. "" is the
// zero time.
func ParseBound(field, v string, loc *time.Location) (time.Time, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.ParseInLocation(time.DateOnly, v, loc); err == nil {
		return t.UTC(), nil
	}
	t, err := ParseTime(v, loc)
	if err != nil {
		return t, fmt.Errorf("%s: %w; a date (2026-10-31) works too", field, err)
	}
	return t, nil
}

// ParseWindow reads the after and before fields of a time window, as
// ParseBound does.
func ParseWindow(after, before string, loc *time.Location) (a, b time.Time, err error) {
	if a, err = ParseBound("after", after, loc); err != nil {
		return a, b, err
	}
	b, err = ParseBound("before", before, loc)
	return a, b, err
}

// ParseUTC parses an RFC 3339 time from a data source, in UTC; the zero
// time if s is empty or malformed.
func ParseUTC(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// OrNone is s, or "none" when it is empty, for status texts.
func OrNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
