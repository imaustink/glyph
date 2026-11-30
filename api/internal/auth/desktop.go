package auth

// Desktop sign-in handoff.
//
// The desktop app renders Glyph in an embedded webview (WKWebView on macOS,
// WebKitGTK on Linux). Embedded webviews can't use passkeys/WebAuthn for an
// arbitrary identity provider — WKWebView only exposes WebAuthn to apps that
// hold Apple's web-browser entitlement or an associated domain for the
// relying party — so SSO providers that sign users in with a passkey fail
// inside the app. Following RFC 8252 (OAuth 2.0 for Native Apps), the
// desktop app instead runs the OIDC sign-in in the user's system browser and
// gets the result back through a loopback redirect:
//
//  1. The app opens /auth/login?desktop_port=<p>&desktop_challenge=<c> in the
//     system browser, where <p> is a port it is listening on at 127.0.0.1 and
//     <c> = BASE64URL(SHA256(verifier)) for a random verifier only it knows.
//  2. The normal OIDC flow runs in the browser. On a successful callback,
//     instead of setting a session cookie in the browser, the server redirects
//     to http://127.0.0.1:<p>/callback?handoff=<token>, where the token is a
//     short-lived, single-use signed handoff bound to <c>.
//  3. The app navigates its webview to
//     /auth/desktop/complete?handoff=<token>&verifier=<verifier>; the server
//     checks the verifier against the challenge and sets the session cookie
//     in the webview's own cookie jar.
//
// Binding the handoff to the verifier means a handoff token that leaks (e.g.
// from browser history) can't be redeemed by anyone but the app that started
// the flow.

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glyph/api/internal/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	desktopPortCookieName      = "glyph_desktop_port"
	desktopChallengeCookieName = "glyph_desktop_challenge"
	desktopHandoffAudience     = "glyph-desktop-handoff"
	desktopHandoffTTL          = 2 * time.Minute
)

// A challenge is BASE64URL(SHA256(verifier)) without padding: 43 characters.
var desktopChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

type desktopHandoffClaims struct {
	Challenge string `json:"chal"`
	jwt.RegisteredClaims
}

// desktopHandoffKey derives the handoff signing key from the session secret.
// It must differ from the session key itself: a handoff token carries the
// user ID as its subject, so signed with the session key it would also pass
// as a session cookie, skipping the verifier check entirely.
func desktopHandoffKey(sessionSecret []byte) []byte {
	mac := hmac.New(sha256.New, sessionSecret)
	mac.Write([]byte("glyph desktop handoff v1"))
	return mac.Sum(nil)
}

// parseDesktopLoginParams validates the desktop_port/desktop_challenge query
// parameters /auth/login receives from the desktop app. ok is false when they
// are absent or malformed, in which case the login is an ordinary browser one.
func parseDesktopLoginParams(c *gin.Context) (port int, challenge string, ok bool) {
	rawPort, challenge := c.Query("desktop_port"), c.Query("desktop_challenge")
	if rawPort == "" || challenge == "" {
		return 0, "", false
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return 0, "", false
	}
	if !desktopChallengePattern.MatchString(challenge) {
		return 0, "", false
	}
	return port, challenge, true
}

// rememberDesktopLogin records (or, for a browser login, forgets) the desktop
// flow across the round trip to the identity provider.
func rememberDesktopLogin(c *gin.Context, cfg SessionConfig) {
	port, challenge, ok := parseDesktopLoginParams(c)
	if !ok {
		// A plain browser login must not be hijacked by a desktop flow that
		// was started earlier in this browser and never finished.
		clearTempCookie(c, desktopPortCookieName, cfg.CookieDomain, cfg.CookieSecure)
		clearTempCookie(c, desktopChallengeCookieName, cfg.CookieDomain, cfg.CookieSecure)
		return
	}
	setTempCookie(c, desktopPortCookieName, strconv.Itoa(port), cfg.CookieDomain, cfg.CookieSecure)
	setTempCookie(c, desktopChallengeCookieName, challenge, cfg.CookieDomain, cfg.CookieSecure)
}

// takeDesktopLogin returns the desktop flow recorded by rememberDesktopLogin,
// if any, and clears it.
func takeDesktopLogin(c *gin.Context, cfg SessionConfig) (port int, challenge string, ok bool) {
	rawPort, _ := c.Cookie(desktopPortCookieName)
	challenge, _ = c.Cookie(desktopChallengeCookieName)
	if rawPort == "" && challenge == "" {
		return 0, "", false
	}
	clearTempCookie(c, desktopPortCookieName, cfg.CookieDomain, cfg.CookieSecure)
	clearTempCookie(c, desktopChallengeCookieName, cfg.CookieDomain, cfg.CookieSecure)

	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 || !desktopChallengePattern.MatchString(challenge) {
		return 0, "", false
	}
	return port, challenge, true
}

// desktopHandoffURL mints a handoff token for userID and returns the loopback
// URL the browser should be redirected to.
func desktopHandoffURL(cfg SessionConfig, userID string, port int, challenge string) (string, error) {
	now := time.Now()
	claims := desktopHandoffClaims{
		Challenge: challenge,
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        uuid.NewString(),
			Subject:   userID,
			Audience:  jwt.ClaimStrings{desktopHandoffAudience},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(desktopHandoffTTL)),
			Issuer:    "glyph-api",
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(desktopHandoffKey(cfg.SessionSecret))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("http://127.0.0.1:%d/callback?handoff=%s", port, url.QueryEscape(token)), nil
}

// usedHandoffs remembers redeemed handoff token IDs until they expire, so each
// token can be redeemed only once.
type usedHandoffs struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func newUsedHandoffs() *usedHandoffs {
	return &usedHandoffs{seen: make(map[string]time.Time)}
}

// claim marks id as used and reports whether it was unused before.
func (u *usedHandoffs) claim(id string, expires time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := time.Now()
	for k, exp := range u.seen {
		if now.After(exp) {
			delete(u.seen, k)
		}
	}
	if _, dup := u.seen[id]; dup {
		return false
	}
	u.seen[id] = expires
	return true
}

// redeemDesktopHandoff validates a handoff token against the verifier and
// returns the user ID it was issued for.
func redeemDesktopHandoff(cfg SessionConfig, used *usedHandoffs, token, verifier string) (uuid.UUID, error) {
	claims := &desktopHandoffClaims{}
	parsed, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return desktopHandoffKey(cfg.SessionSecret), nil
	}, jwt.WithExpirationRequired(), jwt.WithAudience(desktopHandoffAudience))
	if err != nil || !parsed.Valid {
		return uuid.Nil, fmt.Errorf("invalid handoff token: %w", err)
	}

	sum := sha256.Sum256([]byte(verifier))
	expected := base64.RawURLEncoding.EncodeToString(sum[:])
	if verifier == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(claims.Challenge)) != 1 {
		return uuid.Nil, fmt.Errorf("verifier does not match challenge")
	}

	if claims.ID == "" || !used.claim(claims.ID, claims.ExpiresAt.Time) {
		return uuid.Nil, fmt.Errorf("handoff token already used")
	}

	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid handoff subject: %w", err)
	}
	return userID, nil
}

// desktopCompleteHandler finishes a desktop sign-in inside the app's webview:
// it redeems the handoff token and sets the session cookie there.
func desktopCompleteHandler(cfg SessionConfig, users store.UserStore, used *usedHandoffs) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, err := redeemDesktopHandoff(cfg, used, c.Query("handoff"), c.Query("verifier"))
		if err != nil {
			slog.Warn("desktop sign-in handoff rejected", "error", err)
			c.Redirect(http.StatusFound, cfg.FrontendURL+"?error=desktop_handoff_failed")
			return
		}
		if _, err := users.GetByID(c.Request.Context(), userID); err != nil {
			slog.Warn("desktop sign-in handoff for unknown user", "user_id", userID)
			c.Redirect(http.StatusFound, cfg.FrontendURL+"?error=desktop_handoff_failed")
			return
		}

		sessionToken, err := createSessionToken(userID.String(), cfg.SessionSecret, sessionDuration)
		if err != nil {
			slog.Error("session token creation failed", "error", err)
			c.Redirect(http.StatusFound, cfg.FrontendURL+"?error=server_error")
			return
		}
		setSessionCookie(c, sessionToken, cfg.CookieDomain, cfg.CookieSecure, int(sessionDuration.Seconds()))
		c.Redirect(http.StatusFound, cfg.FrontendURL)
	}
}

// clearTempCookie clears a cookie set by setTempCookie (which lives on the
// /auth path, so clearing it on / would not remove it).
func clearTempCookie(c *gin.Context, name, domain string, secure bool) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(name, "", -1, "/auth", domain, secure, true)
}
