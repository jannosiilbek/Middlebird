package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/gateway"
	"github.com/jannosiilbek/Middlebird/internal/messaging"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestAppPairing walks an app through what it does with a remote Middlebird:
// hello, pairing, a call with its own token from its own origin, a file
// grant for an <img src>, and being signed out.
func TestAppPairing(t *testing.T) {
	messaging.Networks.Register(photoNetwork{})
	t.Cleanup(func() { messaging.Networks.Unregister(photoNetwork{}) })
	base, tokens, dir := startDaemonOpts(t, gateway.Options{CORSOrigins: []string{"https://client.example"}})
	app := []string{"Origin", "https://client.example"}

	if st, out, h := rest(t, "GET", base+"/v1/hello", "", "", app...); st != 200 || out["service"] != "middlebird" || out["pairing"] != true ||
		h.Get("Access-Control-Allow-Origin") != "https://client.example" {
		t.Fatalf("hello = %d %v %v", st, out, h)
	}
	if st, _, h := rest(t, "OPTIONS", base+"/v1/inbox/conversations", "", "", "Origin", "https://client.example", "Access-Control-Request-Method", "GET"); st != 204 ||
		!strings.Contains(h.Get("Access-Control-Allow-Headers"), "Last-Event-ID") {
		t.Fatalf("preflight = %d %v", st, h)
	}

	if st, out, _ := rest(t, "POST", base+"/v1/pair", "", `{"code":"gat_nope","device_name":"Phone"}`, app...); st != 403 {
		t.Fatalf("pair with a wrong code = %d %v", st, out)
	}
	code, _, err := auth.NewCode(dir)
	if err != nil {
		t.Fatal(err)
	}
	if st, out, _ := rest(t, "POST", base+"/v1/pair", "", `{"code":"`+code+`","device_name":"Phone","platform":"symbian"}`, app...); st != 400 {
		t.Fatalf("pair with an unknown platform = %d %v", st, out)
	}
	code, _, _ = auth.NewCode(dir)
	st, out, _ := rest(t, "POST", base+"/v1/pair", "", `{"code":"`+code+`","device_name":"Casey's iPhone","platform":"ios"}`, app...)
	device, _ := out["device"].(map[string]any)
	token, _ := out["token"].(string)
	if st != 200 || !strings.HasPrefix(token, auth.TokenPrefix) || device["name"] != "Casey's iPhone" || device["platform"] != "ios" {
		t.Fatalf("pair = %d %v", st, out)
	}
	if st, out, _ := rest(t, "GET", base+"/v1/echo?text=hi", token, "", app...); st != 200 || out["text"] != "hi" {
		t.Fatalf("call with the device token = %d %v", st, out)
	}

	// A file grant opens file downloads, and nothing else.
	st, out, _ = rest(t, "POST", base+"/v1/file-grant", token, "", app...)
	grant, _ := out["access"].(string)
	if st != 200 || !strings.HasPrefix(grant, auth.GrantPrefix) {
		t.Fatalf("file grant = %d %v", st, out)
	}
	photo := base + "/v1/inbox/messages/whatsapp:c1%2Fm1/attachment?" + url.Values{auth.GrantParam: {grant}}.Encode()
	resp, err := http.Get(photo)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "\xff\xd8\xff" {
		t.Fatalf("file with a grant = %d %q", resp.StatusCode, body)
	}
	if st, _, _ := rest(t, "GET", base+"/v1/inbox/conversations?"+auth.GrantParam+"="+grant, "", ""); st != 403 {
		t.Errorf("grant on a non-file route = %d", st)
	}
	if st, _, _ := rest(t, "GET", base+"/v1/inbox/messages/whatsapp:c1%2Fm1/attachment", grant, ""); st != 401 {
		t.Errorf("grant as a bearer header = %d", st)
	}

	// Revoking the device signs it out, grants included.
	if _, err := tokens.RevokeDevice(device["device_id"].(string)); err != nil {
		t.Fatal(err)
	}
	if st, _, _ := rest(t, "GET", base+"/v1/echo?text=hi", token, ""); st != 401 {
		t.Errorf("revoked token = %d", st)
	}
	if resp, err := http.Get(photo); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("grant of a revoked device = %v %v", resp.StatusCode, err)
	} else {
		_ = resp.Body.Close()
	}
}

// TestPublicHost checks that a loopback listener answers to the name in
// public_url (a `tailscale serve` proxy keeps the Host) and no other.
func TestPublicHost(t *testing.T) {
	base := startDaemonWith(t, gateway.Options{Hosts: []string{"mac.tailnet.ts.net"}})
	if st, _, _ := rest(t, "GET", base+"/v1/hello", "", "", "Host", "mac.tailnet.ts.net"); st != 200 {
		t.Errorf("public host = %d", st)
	}
	if st, _, _ := rest(t, "GET", base+"/v1/hello", "", "", "Host", "evil.example"); st != 403 {
		t.Errorf("other host = %d", st)
	}
}

// TestPublicHostMCP checks the same rule on /mcp, which a client on
// another machine reaches through the public_url proxy.
func TestPublicHostMCP(t *testing.T) {
	base, tokens, _ := startDaemonOpts(t, gateway.Options{Hosts: []string{"mac.tailnet.ts.net"}})
	tok, _, err := tokens.Create("remote", []string{"echo:read"})
	if err != nil {
		t.Fatal(err)
	}
	connect := func(host string) error {
		c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
			Endpoint:   base + "/mcp",
			HTTPClient: &http.Client{Transport: hostRT{bearerRT{tok}, host}},
			MaxRetries: -1,
		}, nil)
		if err == nil {
			_ = cs.Close()
		}
		return err
	}
	if err := connect("mac.tailnet.ts.net"); err != nil {
		t.Errorf("public host: %v", err)
	}
	if err := connect("evil.example"); err == nil {
		t.Error("other host connected")
	}
}

type hostRT struct {
	next http.RoundTripper
	host string
}

func (h hostRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = h.host
	return h.next.RoundTrip(r)
}
