// Package mcpevents delivers inbox arrivals to authenticated MCP subscriptions.
package mcpevents

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Go's IsGlobalUnicast includes private and special-use networks. Block those
// as well, including transition prefixes that can tunnel to an IPv4 address.
var reserved = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range strings.Fields("0.0.0.0/8 100.64.0.0/10 192.0.0.0/24 192.0.2.0/24 192.88.99.0/24 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 240.0.0.0/4 2001::/23 2001:db8::/32 2002::/16 3fff::/20") {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func public(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, p := range reserved {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func callbackURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 4096 && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && !strings.Contains(u.Host, "%")
}

func callbackClient() *http.Client {
	transport := &http.Transport{TLSHandshakeTimeout: 5 * time.Second, IdleConnTimeout: 30 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, errors.New("callback lookup failed")
			}
			for _, ip := range ips {
				if !public(ip) {
					return nil, errors.New("callback destination refused")
				}
			}
			// Dial the validated IP. net/http retains the URL hostname for SNI and TLS.
			var d net.Dialer
			for _, ip := range ips {
				var c net.Conn
				c, err = d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return c, nil
				}
			}
			return nil, err
		}}
	return &http.Client{Timeout: 6 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type destination struct {
	URL         string
	Key         []byte
	Previous    []byte
	RotateUntil int64
}

func decodeSecret(secret string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(secret, "whsec_")
	key, err := base64.StdEncoding.DecodeString(encoded)
	if !ok || err != nil || len(key) < 24 || len(key) > 64 {
		return nil, errors.New("invalid signing secret")
	}
	return key, nil
}

func signature(key []byte, id, stamp string, body []byte) string {
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "%s.%s.", id, stamp)
	h.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(h.Sum(nil))
}

type response struct {
	status int
	retry  time.Duration
	body   []byte
}

func (s *Service) post(ctx context.Context, d destination, sub, id string, body []byte, verify bool) (response, error) {
	if !callbackURL(d.URL) {
		return response{}, errors.New("invalid callback URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(body))
	if err != nil {
		return response{}, errors.New("invalid callback request")
	}
	now := s.now()
	stamp := strconv.FormatInt(now.Unix(), 10)
	sig := signature(d.Key, id, stamp, body)
	if len(d.Previous) > 0 && now.Unix() < d.RotateUntil {
		sig += " " + signature(d.Previous, id, stamp, body)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", id)
	req.Header.Set("webhook-timestamp", stamp)
	req.Header.Set("webhook-signature", sig)
	req.Header.Set("X-MCP-Subscription-Id", sub)
	resp, err := s.client.Do(req)
	if err != nil {
		return response{}, errors.New("callback connection failed")
	}
	defer resp.Body.Close()
	r := response{status: resp.StatusCode}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, e := strconv.ParseUint(v, 10, 31); e == nil {
			r.retry = time.Duration(secs) * time.Second
		} else if t, e := http.ParseTime(v); e == nil {
			r.retry = max(0, t.Sub(now))
		}
	}
	if verify && r.status >= 200 && r.status < 300 {
		r.body, err = io.ReadAll(io.LimitReader(resp.Body, 4097))
		if err != nil || len(r.body) > 4096 {
			return response{}, errors.New("invalid verification response")
		}
	}
	return r, nil
}
