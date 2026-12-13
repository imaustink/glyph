package auth

import "strings"

// backchannelBase is where the API fetches the provider's documents from:
// internalURL when set (OIDC_INTERNAL_URL), otherwise the issuer itself.
func backchannelBase(issuerURL, internalURL string) string {
	if internalURL != "" {
		return strings.TrimRight(internalURL, "/")
	}
	return strings.TrimRight(issuerURL, "/")
}

// backchannelURL points a provider endpoint the API calls itself (token,
// JWKS) at internalURL: an endpoint under the issuer has the issuer prefix
// replaced, anything else is left alone. With no internalURL it returns u.
//
// Only server-to-server calls go through this. The issuer the API enforces
// on tokens and the authorize URL the browser is sent to stay public: the
// internal URL is a different route to the same provider (its in-cluster
// Service, say), not a different provider.
func backchannelURL(u, issuerURL, internalURL string) string {
	if internalURL == "" {
		return u
	}
	issuer := strings.TrimRight(issuerURL, "/")
	if u == issuer || strings.HasPrefix(u, issuer+"/") {
		return backchannelBase(issuerURL, internalURL) + strings.TrimPrefix(u, issuer)
	}
	return u
}
