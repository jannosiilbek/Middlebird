package messaging

import (
	"context"
	"slices"
	"strings"

	"github.com/jannosiilbek/Middlebird/internal/api"
)

// NetworkOrder lists the messaging networks of the shared index, in display
// order. A token reads one with <network>:read, or all with ScopeRead.
var NetworkOrder = []string{"whatsapp", "telegram", "imessage", "messenger", "linkedin", "gmail", "slack", "outlook"}

// ScopeRead grants reading every network of the shared index.
const ScopeRead = "inbox:read"

// NetworkScopes returns <network>:<access> for every network.
func NetworkScopes(access string) []string {
	out := make([]string, len(NetworkOrder))
	for i, n := range NetworkOrder {
		out[i] = n + ":" + access
	}
	return out
}

// Readable returns the networks the caller may read, limited to want when
// given. It fails when that leaves none.
func Readable(ctx context.Context, want []string) ([]string, error) {
	for _, n := range want {
		if !slices.Contains(NetworkOrder, n) {
			return nil, api.Invalid("unknown source %q; use %s", n, strings.Join(NetworkOrder, ", "))
		}
	}
	all := api.CallerAllows(ctx, ScopeRead)
	var out []string
	for _, n := range NetworkOrder {
		if len(want) > 0 && !slices.Contains(want, n) {
			continue
		}
		if all || api.CallerAllows(ctx, n+":read") {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, api.PermissionDenied("permission denied: your token may not read any of these networks")
	}
	return out, nil
}

// AccountPrefix resolves an exact inbox subscription account to its conversation namespace.
func AccountPrefix(account string) (string, bool) {
	network, alias, qualified := strings.Cut(account, ":")
	if !slices.Contains(NetworkOrder, network) {
		return "", false
	}
	switch network {
	case "gmail", "outlook":
		if !qualified || alias == "" || strings.ContainsAny(alias, "/: \t\r\n") {
			return "", false
		}
	case "slack":
		if !qualified || !SlackTeamID(alias) {
			return "", false
		}
	default:
		return network + ":", !qualified
	}
	return account + "/", true
}

// SlackTeamID reports whether id can name a single Slack workspace.
func SlackTeamID(id string) bool {
	if len(id) < 2 || len(id) > 64 || id[0] != 'T' {
		return false
	}
	for _, r := range id[1:] {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}
