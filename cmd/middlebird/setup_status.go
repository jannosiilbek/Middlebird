package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jannosiilbek/Middlebird/internal/config"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/jannosiilbek/Middlebird/internal/service"
	"github.com/jannosiilbek/Middlebird/internal/sources"
	"github.com/spf13/cobra"
)

// The local process cannot observe a tool call in the intended client.
type setupStatus struct {
	ServiceInstalled bool   `json:"service_installed"`
	ServiceRunning   bool   `json:"service_running"`
	Health           string `json:"health"`
	Account          string `json:"account_state"`
	ClientRead       string `json:"client_read"`
	Blocker          string `json:"blocker"`
	Next             string `json:"next_action"`
}

func printSetupStatus(cmd *cobra.Command, path string, st service.State, account string) error {
	provider, alias, qualified := strings.Cut(account, ":")
	if !slices.Contains(messaging.NetworkOrder, provider) || (qualified && alias == "") {
		return errors.New("choose a supported messaging provider or exact account ID")
	}
	cfg, err := config.Load(path)
	if err != nil || !setupLoopback(cfg.Listen) {
		return errors.New("check the local configuration and loopback listen address")
	}
	return printJSON(cmd, checkFirstRead(cmd.Context(), st, cfg.Listen, provider, account, os.Getenv("MIDDLEBIRD_TOKEN")))
}

// Require an explicit numeric port before using a configured address with a bearer token.
func setupLoopback(listen string) bool {
	host, port, err := net.SplitHostPort(listen)
	n, portErr := strconv.ParseUint(port, 10, 16)
	return err == nil && portErr == nil && n > 0 && config.IsLoopback(host)
}

func checkFirstRead(ctx context.Context, st service.State, listen, provider, account, token string) setupStatus {
	r := setupStatus{ServiceInstalled: st.Installed, ServiceRunning: st.Running, Health: "unreachable", Account: "unchecked", ClientRead: "unverified", Blocker: "listener_unreachable"}
	health := serveHealth(ctx, listen)
	if health == nil || health.Connectors == nil || (health.Status != "ok" && health.Status != "degraded") {
		r.Next = "Check the configured loopback listener and service status."
		if !st.Installed && !st.Running {
			r.Next = "Finish the chosen account setup, then install the login service."
		}
		return r
	}
	r.Health = health.Status
	if token == "" {
		r.Blocker = "token_missing"
		r.Next = "Load the chosen provider's read token into MIDDLEBIRD_TOKEN locally."
		return r
	}
	r.Blocker = "account_check_failed"
	// Send the credential to the configured loopback endpoint only.
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listen+"/v1/inbox/accounts?sources="+provider, nil)
	if err != nil {
		r.Next = "Check the local listener address."
		return r
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		r.Next = "Retry the local account check when the service is reachable."
		return r
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		r.Blocker = "token_rejected"
		r.Account = "access_denied"
		r.Next = "Load the dedicated read token for this Middlebird installation."
		return r
	case http.StatusForbidden:
		r.Blocker = "scope_denied"
		r.Account = "access_denied"
		r.Next = "Check the local token and the chosen provider's read scope."
		return r
	default:
		r.Next = "Check that the inbox connector and provider are enabled and readable with this token."
		return r
	}
	var result struct {
		Accounts []struct{ Account, Source, State string }
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&result) != nil || result.Accounts == nil {
		r.Next = "Check the account endpoint and server version."
		return r
	}
	var states []string
	for _, a := range result.Accounts {
		if a.Source == provider && (provider == account || a.Account == account) {
			states = append(states, a.State)
		}
	}
	switch len(states) {
	case 0:
		r.Blocker = "account_missing"
		r.Account = "missing"
		r.Next = "Connect the chosen account or check its local alias."
	case 1:
		switch states[0] {
		case sources.AccountOK, "syncing":
			r.Blocker = "client_read_required"
			r.Account = states[0]
			r.Next = "In the intended client, call inbox_list_accounts for this provider and verify the chosen account."
		case sources.AccountStarting:
			r.Blocker = "account_starting"
			r.Account = "starting"
			r.Next = "Allow the connector to start, then repeat this check."
		case sources.AccountAuthError, sources.AccountRemoved:
			r.Blocker = "account_access_required"
			r.Account = states[0]
			r.Next = "Complete the chosen provider's login or macOS permission step locally, then recheck."
		default:
			r.Blocker = "account_unavailable"
			r.Account = "unavailable"
			r.Next = "Inspect the selected provider's status locally and retry the check."
		}
	default:
		r.Blocker = "account_selection_required"
		r.Account = "selection_needed"
		r.Next = "Repeat with the exact account ID from the local account list."
	}
	return r
}
