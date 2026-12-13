package auth

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestBackchannelURL(t *testing.T) {
	const issuer = "https://idp.example.com"
	const internal = "http://idp.idp.svc.cluster.local/"
	for _, c := range []struct{ in, internal, want string }{
		{issuer + "/api/oidc/token", internal, "http://idp.idp.svc.cluster.local/api/oidc/token"},
		{issuer + "/.well-known/jwks.json", internal, "http://idp.idp.svc.cluster.local/.well-known/jwks.json"},
		{issuer, internal, "http://idp.idp.svc.cluster.local"},
		// Not under the issuer: left alone (a JWKS on a CDN, say).
		{"https://keys.example.net/jwks", internal, "https://keys.example.net/jwks"},
		// A host that merely starts with the issuer's string is not under it.
		{"https://idp.example.com.evil.test/token", internal, "https://idp.example.com.evil.test/token"},
		// No internal URL: unchanged.
		{issuer + "/api/oidc/token", "", issuer + "/api/oidc/token"},
	} {
		if got := backchannelURL(c.in, issuer+"/", c.internal); got != c.want {
			t.Errorf("backchannelURL(%q, internal %q) = %q, want %q", c.in, c.internal, got, c.want)
		}
	}
}

// providerAt serves a discovery document that names a public issuer
// (https://idp.example.com), as a provider reached by its in-cluster address
// does, plus a JWKS with one key.
func providerAt(t *testing.T, key *rsa.PublicKey) *httptest.Server {
	t.Helper()
	const issuer = "https://idp.example.com"
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 issuer,
			"authorization_endpoint": issuer + "/authorize",
			"token_endpoint":         issuer + "/api/oidc/token",
			"jwks_uri":               issuer + "/.well-known/jwks.json",
		})
	})
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": encodeBigInt(key.N), "e": encodeBigInt(big.NewInt(int64(key.E))),
		}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestDiscoverEndpointVia_InternalURL(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := providerAt(t, &priv.PublicKey)

	ep, issuer, err := DiscoverEndpointVia(context.Background(), "https://idp.example.com", srv.URL)
	if err != nil {
		t.Fatalf("DiscoverEndpointVia: %v", err)
	}
	if issuer != "https://idp.example.com" {
		t.Errorf("issuer = %q, want the public issuer", issuer)
	}
	if ep.AuthURL != "https://idp.example.com/authorize" {
		t.Errorf("AuthURL = %q: the browser must still go to the public provider", ep.AuthURL)
	}
	if want := srv.URL + "/api/oidc/token"; ep.TokenURL != want {
		t.Errorf("TokenURL = %q, want %q", ep.TokenURL, want)
	}
}

func TestDiscoverEndpointVia_IssuerMismatchStillRefused(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := providerAt(t, &priv.PublicKey)
	if _, _, err := DiscoverEndpointVia(context.Background(), "https://other.example.com", srv.URL); err == nil {
		t.Fatal("expected an issuer mismatch: the internal URL must lead to the configured issuer")
	}
}

func TestKeyManager_InternalURL(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := providerAt(t, &priv.PublicKey)

	km := newKeyManager("https://idp.example.com")
	km.internalURL = srv.URL
	if _, err := km.getKey(context.Background(), "k1"); err != nil {
		t.Fatalf("getKey through the internal URL: %v", err)
	}
}
