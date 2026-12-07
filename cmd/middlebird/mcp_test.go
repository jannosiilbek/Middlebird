package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Exercise flag parsing and the first actual upstream handshake without opening
// a live daemon session. A deliberate rejection ends the CLI after routing.
func TestMCPConnectorEndpoint(t *testing.T) {
	for _, tc := range []struct{ name, env, flag, id, want string }{
		{"environment", "/private/mcp?test=1", "", "inbox", "/private/mcp/inbox?test=1"},
		{"explicit takes precedence", "/mcp/inbox", "/alternate/mcp", "email", "/alternate/mcp/email"},
		{"already scoped", "/mcp/inbox/", "", "inbox", "/mcp/inbox"},
		{"conflict", "/mcp/email", "", "inbox", ""},
		{"invalid ID", "/mcp", "", "../inbox", ""},
		{"custom endpoint without selector", "/custom", "", "", "/custom"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths <- r.URL.RequestURI()
				w.WriteHeader(http.StatusForbidden)
			}))
			defer server.Close()
			t.Setenv("MIDDLEBIRD_TOKEN", "fixture")
			t.Setenv("MIDDLEBIRD_URL", server.URL+tc.env)
			cmd := newMCPCmd(&rootFlags{})
			cmd.SilenceUsage = true
			var args []string
			if tc.flag != "" {
				args = append(args, "--url", server.URL+tc.flag)
			}
			if tc.id != "" {
				args = append(args, "--connector", tc.id)
			}
			cmd.SetArgs(args)
			if err := cmd.Execute(); err == nil {
				t.Fatal("expected endpoint error")
			}
			select {
			case got := <-paths:
				if tc.want == "" || got != tc.want {
					t.Fatalf("request at %q, want %q", got, tc.want)
				}
			default:
				if tc.want != "" {
					t.Fatalf("no request to %q", tc.want)
				}
			}
		})
	}
}
