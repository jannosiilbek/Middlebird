package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/service"
)

func TestSetupStatusResumesWithoutDisclosingAccountData(t *testing.T) {
	const rows = `{"accounts":[{"account":"gmail:private-alias","source":"gmail","state":"ok","detail":"private-detail"},{"account":"gmail:other","source":"gmail","state":"auth_error"}]}`
	for _, tc := range []struct {
		name, account, token, body, want, blocker string
		code                                      int
	}{
		{"no local credential", "gmail", "", "", "unchecked", "token_missing", 0},
		{"bad credential", "gmail", "fixture-token", "", "access_denied", "token_rejected", 401},
		{"missing scope", "gmail", "fixture-token", "", "access_denied", "scope_denied", 403},
		{"missing account", "gmail", "fixture-token", `{"accounts":[]}`, "missing", "account_missing", 200},
		{"ambiguous", "gmail", "fixture-token", rows, "selection_needed", "account_selection_required", 200},
		{"exact healthy account", "gmail:private-alias", "fixture-token", rows, "ok", "client_read_required", 200},
		{"interrupted consent", "gmail:other", "fixture-token", rows, "auth_error", "account_access_required", 200},
		{"absent exact account", "gmail:absent", "fixture-token", rows, "missing", "account_missing", 200},
		{"malformed response", "gmail", "fixture-token", "untrusted", "unchecked", "account_check_failed", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/healthz" {
					fmt.Fprint(w, `{"status":"degraded","connectors":{"gmail":"ok"}}`)
					return
				}
				if tc.code == 0 || r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/inbox/accounts?sources=gmail" || r.Header.Get("Authorization") != "Bearer fixture-token" {
					t.Error("unexpected account probe")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			got := checkFirstRead(context.Background(), service.State{Installed: true, Running: true}, strings.TrimPrefix(srv.URL, "http://"), "gmail", tc.account, tc.token)
			if got.Account != tc.want || got.Blocker != tc.blocker || got.ClientRead != "unverified" || got.Next == "" || got.Health != "degraded" {
				t.Fatalf("unexpected result %+v", got)
			}
			b, _ := json.Marshal(got)
			for _, private := range []string{"private-alias", "private-detail", "fixture-token"} {
				if strings.Contains(string(b), private) {
					t.Fatal("private field in setup output")
				}
			}
		})
	}
}
func TestSetupStatusFreshInstall(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	got := checkFirstRead(context.Background(), service.State{}, addr, "imessage", "imessage", "")
	if got.Health != "unreachable" || got.Blocker != "listener_unreachable" || got.ServiceInstalled || got.ServiceRunning || got.Account != "unchecked" || got.ClientRead != "unverified" || got.Next == "" {
		t.Fatalf("unexpected result %+v", got)
	}
}

func TestSetupLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"localhost:7777": true, "127.0.0.1:7777": true, "[::1]:7777": true,
		"127.0.0.1:7777@example.invalid": false, "localhost": false,
		"0.0.0.0:7777": false, "localhost:65536": false,
	} {
		if setupLoopback(addr) != want {
			t.Errorf("wrong result for %q", addr)
		}
	}
}
