package main

import (
	"context"
	"crypto/rand"
	"errors"
	"log"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glyph/api/internal/auth"
	"github.com/glyph/api/internal/handler"
	"github.com/glyph/api/internal/mcp"
	glyphoauth "github.com/glyph/api/internal/oauth"
	"github.com/glyph/api/internal/store"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/oauth2"
)

// setupAuth configures the authentication layer and returns the API router group
// with the appropriate middleware applied.
//
// In production (OIDC ready): registers OIDC auth routes and session middleware.
// In dev/test mode: provisions a dev user and registers test-only endpoints.
func setupAuth(ctx context.Context, r *gin.Engine, pool *pgxpool.Pool, s *stores, sessionSecret []byte) *gin.RouterGroup {
	oidcIssuer := os.Getenv("OIDC_ISSUER_URL")
	oidcClientID := os.Getenv("OIDC_CLIENT_ID")
	oidcClientSecret := os.Getenv("OIDC_CLIENT_SECRET")
	frontendURL := os.Getenv("FRONTEND_URL")
	if frontendURL == "" {
		frontendURL = "http://localhost:5173"
	}
	cookieDomain := os.Getenv("COOKIE_DOMAIN")
	cookieSecure := os.Getenv("COOKIE_SECURE") == "true"

	oidcReady := oidcIssuer != "" && oidcClientID != "" && oidcClientSecret != "" &&
		!isPlaceholder(oidcIssuer) && !isPlaceholder(oidcClientID) && !isPlaceholder(oidcClientSecret)

	// E2E_RESET_ENABLED forces dev/test mode so that /test/reset and /test/become
	// are available even when OIDC credentials are present in the environment.
	if os.Getenv("E2E_RESET_ENABLED") == "true" {
		oidcReady = false
	}

	warnPartialOIDC(oidcReady, oidcIssuer, oidcClientID, oidcClientSecret)

	if oidcReady {
		return setupOIDCAuth(ctx, r, s, oidcIssuer, oidcClientID, oidcClientSecret, sessionSecret, cookieDomain, cookieSecure, frontendURL)
	}

	// Dev-auth mode disables authentication entirely: every request is
	// authenticated as a fixed "Dev User" (or as an arbitrary user chosen via
	// an unsigned dev_user_id cookie), and it exposes /test/reset (which
	// truncates every table) and /test/become. That must never be something
	// a deployment falls into by accident — a typo'd env var, an unmounted
	// secret, a chart installed with defaults — so in a production-like
	// environment (GIN_MODE=release) it requires an explicit, separate
	// opt-in on top of "OIDC just isn't configured".
	if gin.Mode() == gin.ReleaseMode && os.Getenv("GLYPH_DEV_AUTH") != "true" {
		log.Fatal("refusing to start: OIDC is not configured (or E2E_RESET_ENABLED is set) " +
			"while running with GIN_MODE=release. Dev-auth mode disables authentication and " +
			"exposes /test/reset + /test/become, so it will not start silently in a " +
			"production-like environment. Configure OIDC_ISSUER_URL, OIDC_CLIENT_ID, and " +
			"OIDC_CLIENT_SECRET, or set GLYPH_DEV_AUTH=true if running without OIDC here is intentional.")
	}
	return setupDevAuth(ctx, r, pool, s, sessionSecret)
}

// getOrGenerateConsentSecret reads OAUTH_CONSENT_SECRET from the environment
// or generates a random key for local dev. Used to sign short-lived OAuth
// consent tokens (distinct from the session secret to limit blast radius).
func getOrGenerateConsentSecret() []byte {
	if s := os.Getenv("OAUTH_CONSENT_SECRET"); s != "" {
		return []byte(s)
	}
	if gin.Mode() == gin.ReleaseMode {
		slog.Warn("OAUTH_CONSENT_SECRET not set in production — generating a random key; consent tokens will not survive restarts")
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("failed to generate OAuth consent secret: %v", err)
	}
	return b
}

func setupOIDCAuth(ctx context.Context, r *gin.Engine, s *stores, issuer, clientID, clientSecret string, sessionSecret []byte, cookieDomain string, cookieSecure bool, frontendURL string) *gin.RouterGroup {
	users := s.users
	callbackURL := os.Getenv("OIDC_REDIRECT_URL")
	if callbackURL == "" {
		port := os.Getenv("PORT")
		if port == "" {
			port = "8080"
		}
		callbackURL = "http://localhost:" + port + "/auth/callback"
	}

	// Resolve the authorize and token endpoints from the provider's discovery
	// document, so OIDC_ISSUER_URL on its own describes the provider — the
	// same value callbackHandler enforces on the ID token's iss claim.
	//
	// Use the canonical issuer discovery returns (the provider's own `issuer`
	// value) for IssuerURL, not the raw env var: jwt.WithIssuer does an
	// exact-string match against the ID token's iss claim, so a trailing-slash
	// or scheme difference in OIDC_ISSUER_URL would otherwise pass discovery yet
	// fail every token with an opaque "invalid_id_token".
	//
	// Fatal on failure rather than falling back to a compiled-in provider: a
	// fallback yields a server that validates tokens against the configured
	// issuer while sending users somewhere else to authenticate, which cannot
	// succeed and reports itself far from the cause.
	//
	// OIDC_INTERNAL_URL, if set, is where the API itself reaches the provider
	// (discovery, token exchange, JWKS): its in-cluster address, say, where the
	// public one isn't reachable from the pod. Browsers and the iss check still
	// use OIDC_ISSUER_URL.
	internalURL := os.Getenv("OIDC_INTERNAL_URL")
	endpoint, canonicalIssuer, err := auth.DiscoverEndpointVia(ctx, issuer, internalURL)
	if err != nil {
		log.Fatalf("OIDC discovery failed for issuer %q: %v", issuer, err)
	}

	sessionCfg := auth.SessionConfig{
		OAuth2: oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			Endpoint:     endpoint,
			RedirectURL:  callbackURL,
			Scopes:       []string{"openid", "email", "profile"},
		},
		IssuerURL:     canonicalIssuer,
		InternalURL:   internalURL,
		SessionSecret: sessionSecret,
		CookieDomain:  cookieDomain,
		CookieSecure:  cookieSecure,
		FrontendURL:   frontendURL,
	}

	auth.RegisterAuthRoutes(r, sessionCfg, users, s.handoffs)
	slog.Info("OIDC auth enabled", "issuer", issuer, "internal_url", internalURL, "client_id", clientID)

	sessionMw := auth.SessionMiddleware(sessionCfg, users)
	oauthCfg := glyphoauth.Config{
		Clients:       s.oauthClients,
		Codes:         s.oauthCodes,
		Tokens:        s.oauthTokens,
		Users:         s.users,
		Orgs:          s.orgs,
		ConsentSecret: getOrGenerateConsentSecret(),
		IssuerURL:     publicURL(),
	}
	glyphoauth.RegisterOAuthRoutes(r, oauthCfg, auth.OptionalSessionMiddleware(sessionCfg, users))
	bearerMw := glyphoauth.BearerTokenMiddleware(s.oauthTokens, s.users)

	apiGroup := r.Group("/api/v1", glyphoauth.DualAuthMiddleware(sessionMw, bearerMw), handler.CSRFMiddleware())
	glyphoauth.RegisterConsentRoutes(apiGroup, oauthCfg)
	registerMCP(r, s, oauthCfg, bearerMw)
	return apiGroup
}

func setupDevAuth(ctx context.Context, r *gin.Engine, pool *pgxpool.Pool, s *stores, _ []byte) *gin.RouterGroup {
	users := s.users
	devEmail := "dev@glyph.test"
	devName := "Dev User"
	if _, err := users.Upsert(ctx, "dev-user", "dev-issuer", &devEmail, &devName); err != nil {
		log.Fatalf("failed to create dev user: %v", err)
	}

	registerTestEndpoints(r, pool, users)

	devAuthMiddleware := makeDevAuthMiddleware(users, devEmail, devName)

	registerDevAuthMe(r, users, devEmail, devName)

	oauthCfg := glyphoauth.Config{
		Clients:       s.oauthClients,
		Codes:         s.oauthCodes,
		Tokens:        s.oauthTokens,
		Users:         s.users,
		Orgs:          s.orgs,
		ConsentSecret: getOrGenerateConsentSecret(),
		IssuerURL:     publicURL(),
	}
	// Dev mode has no real session concept to attach here (its "session" is
	// the unsigned dev_user_id cookie in makeDevAuthMiddleware, not a signed
	// JWT auth.SessionMiddleware could validate) — pass nil; /oauth/revoke
	// still works via client-credential revocation.
	glyphoauth.RegisterOAuthRoutes(r, oauthCfg, nil)
	bearerMw := glyphoauth.BearerTokenMiddleware(s.oauthTokens, s.users)

	slog.Warn("OIDC not configured — running in DEV MODE",
		"auth", "disabled",
		"test_reset", "available",
		"WARNING", "⚠️  /test/* endpoints are enabled — do NOT expose this to the public internet")
	slog.Info("dev user configured", "name", devName, "email", devEmail)

	apiGroup := r.Group("/api/v1", glyphoauth.DualAuthMiddleware(devAuthMiddleware, bearerMw), handler.CSRFMiddleware())
	glyphoauth.RegisterConsentRoutes(apiGroup, oauthCfg)
	registerMCP(r, s, oauthCfg, bearerMw)
	return apiGroup
}

// publicURL is the origin users and agents reach Glyph at. The API is served
// same-origin with the frontend (the frontend proxies /api, /oauth/token,
// /mcp, …), so this is FRONTEND_URL.
func publicURL() string {
	if u := os.Getenv("FRONTEND_URL"); u != "" {
		return strings.TrimRight(u, "/")
	}
	return "http://localhost:5173"
}

// registerMCP mounts the OAuth discovery documents and the MCP endpoint.
// /mcp authenticates with bearer tokens only (see mcp.RequireBearer) and
// executes tool calls against r itself, so they pass through the same
// /api/v1 middleware and handlers as any other API request.
func registerMCP(r *gin.Engine, s *stores, oauthCfg glyphoauth.Config, bearerMw gin.HandlerFunc) {
	glyphoauth.RegisterMetadataRoutes(r, oauthCfg)

	version := os.Getenv("GLYPH_VERSION")
	if version == "" {
		version = "dev"
	}
	srv := &mcp.Server{API: r, Orgs: s.orgs, Version: version, PublicURL: oauthCfg.IssuerURL}
	chain := append([]gin.HandlerFunc{glyphoauth.PublicCORS()}, mcp.RequireBearer(bearerMw, oauthCfg.ResourceMetadataURL())...)
	r.POST(glyphoauth.MCPResourcePath, append(chain, srv.Handle)...)
	r.GET(glyphoauth.MCPResourcePath, glyphoauth.PublicCORS(), mcp.MethodNotAllowed)
	r.DELETE(glyphoauth.MCPResourcePath, glyphoauth.PublicCORS(), mcp.MethodNotAllowed)
	r.OPTIONS(glyphoauth.MCPResourcePath, glyphoauth.PublicCORS())
}

func registerTestEndpoints(r *gin.Engine, pool *pgxpool.Pool, users store.UserStore) {
	// /test/reset — truncates all tables for E2E test isolation.
	r.POST("/test/reset", func(c *gin.Context) {
		// The collab service writes to page_collab_* (under a pages row lock)
		// while tests run, so the TRUNCATE can lose a deadlock to it. Retry.
		var dbErr error
		for attempt := 0; attempt < 5; attempt++ {
			_, dbErr = pool.Exec(c.Request.Context(),
				"TRUNCATE oauth_tokens, oauth_authorization_codes, oauth_client_orgs, oauth_clients, shares, org_members, organizations, page_collab_updates, page_collab_docs, page_contents, tasks, lanes, templates, pages, users CASCADE")
			var pgErr *pgconn.PgError
			if dbErr == nil || !errors.As(dbErr, &pgErr) || (pgErr.Code != "40P01" && pgErr.Code != "55P03") {
				break
			}
			time.Sleep(time.Duration(50*(attempt+1)) * time.Millisecond)
		}
		if dbErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": dbErr.Error()})
			return
		}
		aliceEmail, aliceName := "alice@test.com", "Alice"
		bobEmail, bobName := "bob@test.com", "Bob"
		alice, aErr := users.Upsert(c.Request.Context(), "e2e-alice", "dev-issuer", &aliceEmail, &aliceName)
		bob, bErr := users.Upsert(c.Request.Context(), "e2e-bob", "dev-issuer", &bobEmail, &bobName)
		if aErr != nil || bErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "seed users failed"})
			return
		}
		c.JSON(http.StatusOK, gin.H{
			"status": "reset",
			"userA":  gin.H{"id": alice.ID, "email": alice.Email, "name": alice.Name},
			"userB":  gin.H{"id": bob.ID, "email": bob.Email, "name": bob.Name},
		})
	})

	// /test/become/:userId — switches the session to a different dev user (test-only).
	r.POST("/test/become/:userId", func(c *gin.Context) {
		userIDStr := c.Param("userId")
		userID, err := uuid.Parse(userIDStr)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid userId"})
			return
		}
		u, err := users.GetByID(c.Request.Context(), userID)
		if err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "user not found"})
			return
		}
		c.SetCookie("dev_user_id", u.ID.String(), 3600, "/", "", false, true)
		c.JSON(http.StatusOK, gin.H{"id": u.ID, "email": u.Email, "name": u.Name})
	})
}

func makeDevAuthMiddleware(users store.UserStore, devEmail, devName string) gin.HandlerFunc {
	return func(c *gin.Context) {
		if cookieID, cookieErr := c.Cookie("dev_user_id"); cookieErr == nil {
			if uid, parseErr := uuid.Parse(cookieID); parseErr == nil {
				if u, getErr := users.GetByID(c.Request.Context(), uid); getErr == nil {
					c.Set(auth.ContextKey, u)
					c.Next()
					return
				}
			}
		}
		u, uErr := users.Upsert(c.Request.Context(), "dev-user", "dev-issuer", &devEmail, &devName)
		if uErr != nil {
			c.AbortWithStatusJSON(http.StatusInternalServerError,
				gin.H{"error": "dev auth: " + uErr.Error()})
			return
		}
		c.Set(auth.ContextKey, u)
		c.Next()
	}
}

func registerDevAuthMe(r *gin.Engine, users store.UserStore, devEmail, devName string) {
	r.GET("/auth/me", func(c *gin.Context) {
		if cookieID, cookieErr := c.Cookie("dev_user_id"); cookieErr == nil {
			if uid, parseErr := uuid.Parse(cookieID); parseErr == nil {
				if u, getErr := users.GetByID(c.Request.Context(), uid); getErr == nil {
					c.JSON(http.StatusOK, gin.H{"id": u.ID, "email": u.Email, "name": u.Name})
					return
				}
			}
		}
		u, uErr := users.Upsert(c.Request.Context(), "dev-user", "dev-issuer", &devEmail, &devName)
		if uErr != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "dev auth: " + uErr.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"id": u.ID, "email": devEmail, "name": devName})
	})
}

func warnPartialOIDC(oidcReady bool, issuer, clientID, clientSecret string) {
	if oidcReady {
		return
	}
	oidcVars := map[string]string{
		"OIDC_ISSUER_URL":    issuer,
		"OIDC_CLIENT_ID":     clientID,
		"OIDC_CLIENT_SECRET": clientSecret,
	}
	var set, unset []string
	for name, val := range oidcVars {
		if val != "" && !isPlaceholder(val) {
			set = append(set, name)
		} else {
			unset = append(unset, name)
		}
	}
	if len(set) > 0 && len(unset) > 0 {
		slog.Warn("OIDC partially configured, falling back to dev mode",
			"set", set,
			"missing", unset)
	}
}

func isPlaceholder(v string) bool {
	return strings.HasPrefix(v, "YOUR_") || strings.Contains(v, "YOUR_")
}
