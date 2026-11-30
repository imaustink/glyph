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
//  1. The app navigates its webview to /auth/desktop/begin?challenge=<c>,
//     where <c> = BASE64URL(SHA256(verifier)) for a random verifier only it
//     knows. The server remembers <c> in a cookie in the webview's cookie jar
//     and shows a "finish signing in in your browser" page with a link that
//     starts over.
//  2. The app opens
//     /auth/login?desktop_port=<p>&desktop_challenge=<c>&desktop_state=<s> in
//     the system browser, where <p> is a port it is listening on at 127.0.0.1
//     and <s> is a random value it checks on the loopback request.
//  3. The normal OIDC flow runs in the browser. On a successful callback,
//     instead of setting a session cookie in the browser, the server redirects
//     to http://127.0.0.1:<p>/callback?handoff=<token>&state=<s>, where the
//     token is a short-lived, single-use signed handoff bound to <c>. The app
//     ignores loopback requests without the right state (RFC 8252 §8.9), so
//     other local software can't cut a sign-in short with a forged callback.
//  4. The app navigates its webview to
//     /auth/desktop/complete?handoff=<token>&verifier=<verifier>; the server
//     checks the verifier against the challenge, checks that the challenge is
//     the one step 1 left in this cookie jar, and sets the session cookie in
//     the webview's own cookie jar.
//
// Binding the handoff to the verifier means a handoff token that leaks (e.g.
// from browser history) can't be redeemed by anyone but the app that started
// the flow. Binding it to the begin cookie stops login CSRF: an attacker who
// ran a desktop flow of their own knows a matching handoff and verifier, but a
// victim's browser that opens the complete URL lacks the begin cookie for
// that challenge, so it is not signed in to the attacker's account.

import (
	"context"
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
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glyph/api/internal/store"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

const (
	desktopPortCookieName      = "glyph_desktop_port"
	desktopChallengeCookieName = "glyph_desktop_challenge"
	desktopStateCookieName     = "glyph_desktop_state"
	// desktopBeginCookieName holds, in the desktop webview's cookie jar, the
	// challenge of the sign-in that webview started.
	desktopBeginCookieName = "glyph_desktop_begin"
	desktopHandoffAudience = "glyph-desktop-handoff"
	desktopHandoffTTL      = 2 * time.Minute
)

// A challenge is BASE64URL(SHA256(verifier)) without padding: 43 characters.
// The desktop app's state is 32 random bytes in the same encoding, so it has
// the same shape.
var desktopChallengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// desktopLogin is a desktop sign-in in progress in the system browser.
type desktopLogin struct {
	port      int
	challenge string
	state     string
}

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

// parseDesktopLogin validates a desktop port, challenge and state. ok is false
// when any of them is absent or malformed.
func parseDesktopLogin(rawPort, challenge, state string) (login desktopLogin, ok bool) {
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return desktopLogin{}, false
	}
	if !desktopChallengePattern.MatchString(challenge) || !desktopChallengePattern.MatchString(state) {
		return desktopLogin{}, false
	}
	return desktopLogin{port: port, challenge: challenge, state: state}, true
}

// rememberDesktopLogin records (or, for a browser login, forgets) the desktop
// flow across the round trip to the identity provider.
func rememberDesktopLogin(c *gin.Context, cfg SessionConfig) {
	login, ok := parseDesktopLogin(c.Query("desktop_port"), c.Query("desktop_challenge"), c.Query("desktop_state"))
	if !ok {
		// A plain browser login must not be hijacked by a desktop flow that
		// was started earlier in this browser and never finished.
		clearDesktopLoginCookies(c, cfg)
		return
	}
	setTempCookie(c, desktopPortCookieName, strconv.Itoa(login.port), cfg.CookieDomain, cfg.CookieSecure)
	setTempCookie(c, desktopChallengeCookieName, login.challenge, cfg.CookieDomain, cfg.CookieSecure)
	setTempCookie(c, desktopStateCookieName, login.state, cfg.CookieDomain, cfg.CookieSecure)
}

func clearDesktopLoginCookies(c *gin.Context, cfg SessionConfig) {
	clearTempCookie(c, desktopPortCookieName, cfg.CookieDomain, cfg.CookieSecure)
	clearTempCookie(c, desktopChallengeCookieName, cfg.CookieDomain, cfg.CookieSecure)
	clearTempCookie(c, desktopStateCookieName, cfg.CookieDomain, cfg.CookieSecure)
}

// takeDesktopLogin returns the desktop flow recorded by rememberDesktopLogin,
// if any, and clears it.
func takeDesktopLogin(c *gin.Context, cfg SessionConfig) (login desktopLogin, ok bool) {
	rawPort, _ := c.Cookie(desktopPortCookieName)
	challenge, _ := c.Cookie(desktopChallengeCookieName)
	state, _ := c.Cookie(desktopStateCookieName)
	if rawPort == "" && challenge == "" && state == "" {
		return desktopLogin{}, false
	}
	clearDesktopLoginCookies(c, cfg)
	return parseDesktopLogin(rawPort, challenge, state)
}

// desktopHandoffURL mints a handoff token for userID and returns the loopback
// URL the browser should be redirected to. It echoes the app's state so the
// app can tell this redirect from a forged request to its loopback port.
func desktopHandoffURL(cfg SessionConfig, userID string, login desktopLogin) (string, error) {
	now := time.Now()
	claims := desktopHandoffClaims{
		Challenge: login.challenge,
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
	q := url.Values{"handoff": {token}, "state": {login.state}}
	return fmt.Sprintf("http://127.0.0.1:%d/callback?%s", login.port, q.Encode()), nil
}

// redeemDesktopHandoff validates a handoff token against the verifier and
// against begun, the challenge /auth/desktop/begin recorded in the redeeming
// cookie jar, and returns the user ID it was issued for. used records redeemed
// token IDs; it must be shared by every API replica (the Postgres store is),
// or a token could be redeemed once per replica.
func redeemDesktopHandoff(ctx context.Context, cfg SessionConfig, used store.DesktopHandoffStore, token, verifier, begun string) (uuid.UUID, error) {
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
	if begun == "" || subtle.ConstantTimeCompare([]byte(begun), []byte(claims.Challenge)) != 1 {
		return uuid.Nil, fmt.Errorf("sign-in was not begun in this browser")
	}

	if claims.ID == "" {
		return uuid.Nil, fmt.Errorf("handoff token has no ID")
	}
	fresh, err := used.Claim(ctx, claims.ID, claims.ExpiresAt.Time)
	if err != nil {
		return uuid.Nil, fmt.Errorf("recording handoff token: %w", err)
	}
	if !fresh {
		return uuid.Nil, fmt.Errorf("handoff token already used")
	}

	userID, err := uuid.Parse(claims.Subject)
	if err != nil {
		return uuid.Nil, fmt.Errorf("invalid handoff subject: %w", err)
	}
	return userID, nil
}

// desktopBeginHandler is where the desktop app sends its webview just before
// it opens the system browser. It records the sign-in's challenge in the
// webview's cookie jar, which /auth/desktop/complete requires, and shows a
// page telling the user to finish in the browser. The page links to
// /auth/login, which the app intercepts to start a fresh browser sign-in, so
// a sign-in the user abandons or that fails in the browser never leaves the
// app stuck.
//
// The cookie is what stops login CSRF on /auth/desktop/complete, so a
// cross-site page must not be able to set it: requests that fetch metadata
// marks as coming from another site are refused. The app's own navigation is
// not initiated by any page and arrives as Sec-Fetch-Site: none.
func desktopBeginHandler(cfg SessionConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		switch c.GetHeader("Sec-Fetch-Site") {
		case "", "none", "same-origin":
		default:
			desktopFailurePage(c, http.StatusForbidden)
			return
		}
		challenge := c.Query("challenge")
		if !desktopChallengePattern.MatchString(challenge) {
			desktopFailurePage(c, http.StatusBadRequest)
			return
		}
		setTempCookie(c, desktopBeginCookieName, challenge, cfg.CookieDomain, cfg.CookieSecure)
		c.Header("Cache-Control", "no-store")
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(desktopWaitingHTML))
	}
}

// desktopCompleteHandler finishes a desktop sign-in inside the app's webview:
// it redeems the handoff token and sets the session cookie there.
func desktopCompleteHandler(cfg SessionConfig, users store.UserStore, used store.DesktopHandoffStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		begun, _ := c.Cookie(desktopBeginCookieName)
		clearTempCookie(c, desktopBeginCookieName, cfg.CookieDomain, cfg.CookieSecure)
		userID, err := redeemDesktopHandoff(c.Request.Context(), cfg, used, c.Query("handoff"), c.Query("verifier"), begun)
		if err != nil {
			slog.Warn("desktop sign-in handoff rejected", "error", err)
			desktopFailurePage(c, http.StatusBadRequest)
			return
		}
		if _, err := users.GetByID(c.Request.Context(), userID); err != nil {
			slog.Warn("desktop sign-in handoff for unknown user", "user_id", userID)
			desktopFailurePage(c, http.StatusBadRequest)
			return
		}

		sessionToken, err := createSessionToken(userID.String(), cfg.SessionSecret, sessionDuration)
		if err != nil {
			slog.Error("session token creation failed", "error", err)
			desktopFailurePage(c, http.StatusInternalServerError)
			return
		}
		setSessionCookie(c, sessionToken, cfg.CookieDomain, cfg.CookieSecure, int(sessionDuration.Seconds()))
		c.Redirect(http.StatusFound, cfg.FrontendURL)
	}
}

// desktopFailurePage is the webview's response when a desktop sign-in can't
// be completed. It must not redirect into the app: the frontend would get a
// 401 from /auth/me and navigate to /auth/login, which the desktop app turns
// into a new system-browser sign-in. With an identity-provider session still
// alive, that sign-in comes straight back here, so a persistent failure would
// open browser tabs forever. Instead the user sees what happened and retries
// by clicking the link, which goes to /auth/login on this same server.
func desktopFailurePage(c *gin.Context, status int) {
	c.Header("Cache-Control", "no-store")
	c.Data(status, "text/html; charset=utf-8", []byte(desktopFailureHTML))
}

// desktopRetryURL starts a new desktop sign-in. desktop_retry tells the app
// the user asked for it, so it opens the browser even if a sign-in started
// moments ago; the server ignores the parameter.
const desktopRetryURL = "/auth/login?desktop_retry=1"

var (
	desktopFailureHTML = desktopPageHTML("Sign-in failed",
		"Sign-in couldn't be completed",
		"Glyph couldn't finish signing you in from your browser. The sign-in may have expired or already been used, or the server may be having trouble.",
		"Try again")
	desktopWaitingHTML = desktopPageHTML("Signing in",
		"Finish signing in in your browser",
		"Glyph opened your browser to sign you in. Once you're done there, you'll come back here automatically. If you closed the browser tab or something went wrong, start again.",
		"Open the browser again")
)

// desktopPageHTML renders a small self-contained page for the desktop
// webview, with a link that starts a new sign-in. The arguments are constants.
func desktopPageHTML(title, heading, message, linkText string) string {
	return fmt.Sprintf(desktopPageTemplate, title, heading, message, desktopRetryURL, linkText)
}

const desktopPageTemplate = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>%s – Glyph</title>
<style>
body{font-family:system-ui,-apple-system,sans-serif;margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#fafafa;color:#222}
main{max-width:28rem;padding:2rem;text-align:center}
h1{font-size:1.25rem;margin:0 0 .75rem}
p{margin:0 0 1.5rem;line-height:1.5;color:#555}
a{display:inline-block;padding:.5rem 1rem;border-radius:.375rem;background:#222;color:#fff;text-decoration:none}
@media (prefers-color-scheme:dark){body{background:#111;color:#eee}p{color:#aaa}a{background:#eee;color:#111}}
</style>
</head>
<body>
<main>
<h1>%s</h1>
<p>%s</p>
<a href="%s">%s</a>
</main>
</body>
</html>
`

// clearTempCookie clears a cookie set by setTempCookie (which lives on the
// /auth path, so clearing it on / would not remove it).
func clearTempCookie(c *gin.Context, name, domain string, secure bool) {
	c.SetSameSite(http.SameSiteLaxMode)
	c.SetCookie(name, "", -1, "/auth", domain, secure, true)
}
