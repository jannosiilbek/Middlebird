package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/jannosiilbek/Middlebird/internal/api"
	"github.com/jannosiilbek/Middlebird/internal/auth"
	"github.com/jannosiilbek/Middlebird/internal/connector"
)

// REST transport endpoints for client pairing and scoped file downloads.

// Credentials redeems one-time codes and issues file grants;
// *auth.Store implements it.
type Credentials interface {
	Pair(code string, d auth.Device) (secret string, tok auth.Token, err error)
	Grant(tokenName string) (grant string, expires time.Time, err error)
}

// Hello is the answer of GET /v1/hello.
type Hello struct {
	Service string `json:"service"`
	Version string `json:"version"`
	// Pairing says whether devices can pair (POST /v1/pair).
	Pairing bool `json:"pairing"`
}

// PairRequest is the body of POST /v1/pair.
type PairRequest struct {
	Code       string `json:"code"`
	DeviceName string `json:"device_name"`
	Platform   string `json:"platform,omitempty"`
}

// PairResponse is the answer of POST /v1/pair.
type PairResponse struct {
	// Token is the device's bearer token, shown only this once.
	Token  string            `json:"token"`
	Device auth.PairedDevice `json:"device"`
}

// FileGrant is the answer of POST /v1/file-grant.
type FileGrant struct {
	// Access goes in the access parameter of file downloads.
	Access    string `json:"access"`
	ExpiresAt string `json:"expires_at"`
}

func (g *Gateway) helloHandler(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, Hello{Service: Name, Version: g.opts.Version, Pairing: g.opts.Credentials != nil})
}

func (g *Gateway) pairHandler(w http.ResponseWriter, req *http.Request) {
	if g.opts.Credentials == nil {
		writeError(w, &api.Error{Kind: api.KindNotFound, Err: errors.New("this Middlebird does not pair devices")})
		return
	}
	var in PairRequest
	body, err := io.ReadAll(http.MaxBytesReader(nil, req.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(body, &in)
	}
	if err != nil {
		writeError(w, api.Invalid("the request body must be a JSON object with code, device_name and platform: %v", err))
		return
	}
	secret, tok, err := g.opts.Credentials.Pair(in.Code, auth.Device{Name: in.DeviceName, Platform: in.Platform})
	switch {
	case errors.Is(err, auth.ErrCode):
		writeError(w, &api.Error{Kind: api.KindDenied, Err: err})
		return
	case errors.Is(err, auth.ErrDevice):
		writeError(w, &api.Error{Kind: api.KindInvalid, Err: err})
		return
	case err != nil:
		g.opts.Logger.Error("pairing a device failed", "err", err)
		writeError(w, err)
		return
	}
	g.opts.Logger.Info("device paired", "token", tok.Name, "platform", tok.Device.Platform)
	writeJSON(w, http.StatusOK, PairResponse{Token: secret, Device: tok.PairedDevice()})
}

func (g *Gateway) grantHandler(w http.ResponseWriter, req *http.Request) {
	if g.opts.Credentials == nil {
		writeError(w, &api.Error{Kind: api.KindNotFound, Err: errors.New("this Middlebird issues no file grants")})
		return
	}
	info := sdkauth.TokenInfoFromContext(req.Context())
	if info == nil {
		writeError(w, &api.Error{Kind: api.KindUnauthenticated, Err: errors.New("a file grant needs a token")})
		return
	}
	grant, exp, err := g.opts.Credentials.Grant(info.UserID)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, FileGrant{Access: grant, ExpiresAt: connector.RFC3339(exp)})
}

// withGrant lets a file download authenticate with a grant in its access
// parameter: the grant becomes the bearer token of that one request, and
// leaves the query so the operation never sees it. Other routes refuse a
// grant.
func (g *Gateway) withGrant(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		grant := q.Get(auth.GrantParam)
		if grant == "" || req.Header.Get("Authorization") != "" {
			next.ServeHTTP(w, req)
			return
		}
		if _, pattern := g.files.Handler(req); pattern == "" {
			writeError(w, &api.Error{Kind: api.KindDenied, Err: errors.New("a file grant opens only file downloads; send the token as a bearer header")})
			return
		}
		q.Del(auth.GrantParam)
		req = req.Clone(auth.WithGrant(req.Context(), grant))
		req.URL.RawQuery = q.Encode()
		req.Header.Set("Authorization", "Bearer "+grant)
		next.ServeHTTP(w, req)
	})
}
