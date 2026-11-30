package auth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/glyph/api/internal/store/memstore"
	"golang.org/x/oauth2"
)

func testDesktopSessionConfig() SessionConfig {
	return SessionConfig{
		OAuth2: oauth2.Config{
			ClientID:    "client",
			Endpoint:    oauth2.Endpoint{AuthURL: "https://idp.example/authorize", TokenURL: "https://idp.example/token"},
			RedirectURL: "https://glyph.example/auth/callback",
		},
		IssuerURL:     "https://idp.example",
		SessionSecret: []byte("test-session-secret"),
		FrontendURL:   "https://glyph.example",
	}
}

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func cookieNamed(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// testState stands in for the desktop app's random loopback state.
var testState = challengeFor("state")

func testDesktopLogin(verifier string) desktopLogin {
	return desktopLogin{port: 4000, challenge: challengeFor(verifier), state: testState}
}

// handoffFromURL extracts the handoff token from a loopback redirect URL.
func handoffFromURL(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse handoff URL: %v", err)
	}
	return u.Query().Get("handoff")
}

func TestLoginRemembersDesktopFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testDesktopSessionConfig()
	r := gin.New()
	r.GET("/auth/login", loginHandler(cfg))

	challenge := challengeFor("verifier")
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/auth/login?desktop_port=54321&desktop_challenge="+challenge+"&desktop_state="+testState, nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", w.Code)
	}
	if !strings.HasPrefix(w.Header().Get("Location"), "https://idp.example/authorize") {
		t.Fatalf("Location = %q, want the IdP's authorize endpoint", w.Header().Get("Location"))
	}
	cookies := w.Result().Cookies()
	if c := cookieNamed(cookies, desktopPortCookieName); c == nil || c.Value != "54321" {
		t.Fatalf("desktop port cookie = %+v, want 54321", c)
	}
	if c := cookieNamed(cookies, desktopChallengeCookieName); c == nil || c.Value != challenge {
		t.Fatalf("desktop challenge cookie = %+v, want %q", c, challenge)
	}
	if c := cookieNamed(cookies, desktopStateCookieName); c == nil || c.Value != testState {
		t.Fatalf("desktop state cookie = %+v, want %q", c, testState)
	}
}

func TestLoginWithoutDesktopParamsClearsDesktopFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testDesktopSessionConfig()
	r := gin.New()
	r.GET("/auth/login", loginHandler(cfg))

	for _, query := range []string{
		"",
		"?desktop_port=54321", // no challenge
		"?desktop_port=54321&desktop_challenge=" + challengeFor("v"),                             // no state
		"?desktop_port=0&desktop_challenge=" + challengeFor("v") + "&desktop_state=" + testState, // bad port
		"?desktop_port=54321&desktop_challenge=short&desktop_state=" + testState,                 // bad challenge
		"?desktop_port=54321&desktop_challenge=" + challengeFor("v") + "&desktop_state=short",    // bad state
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/auth/login"+query, nil))
		for _, name := range []string{desktopPortCookieName, desktopChallengeCookieName, desktopStateCookieName} {
			c := cookieNamed(w.Result().Cookies(), name)
			if c == nil || c.MaxAge >= 0 || c.Path != "/auth" {
				t.Errorf("query %q: cookie %s = %+v, want it cleared on /auth", query, name, c)
			}
		}
	}
}

func TestTakeDesktopLogin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testDesktopSessionConfig()
	challenge := challengeFor("verifier")

	run := func(cookies ...*http.Cookie) (desktopLogin, bool) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet, "/auth/callback", nil)
		for _, ck := range cookies {
			c.Request.AddCookie(ck)
		}
		return takeDesktopLogin(c, cfg)
	}

	if _, ok := run(); ok {
		t.Error("no cookies: want ok=false")
	}
	login, ok := run(
		&http.Cookie{Name: desktopPortCookieName, Value: "4000"},
		&http.Cookie{Name: desktopChallengeCookieName, Value: challenge},
		&http.Cookie{Name: desktopStateCookieName, Value: testState},
	)
	want := desktopLogin{port: 4000, challenge: challenge, state: testState}
	if !ok || login != want {
		t.Errorf("got (%+v, %v), want (%+v, true)", login, ok, want)
	}
	if _, ok := run(
		&http.Cookie{Name: desktopPortCookieName, Value: "nope"},
		&http.Cookie{Name: desktopChallengeCookieName, Value: challenge},
		&http.Cookie{Name: desktopStateCookieName, Value: testState},
	); ok {
		t.Error("malformed port: want ok=false")
	}
	if _, ok := run(
		&http.Cookie{Name: desktopPortCookieName, Value: "4000"},
		&http.Cookie{Name: desktopChallengeCookieName, Value: challenge},
	); ok {
		t.Error("missing state: want ok=false")
	}
}

func TestDesktopHandoffURLTargetsLoopback(t *testing.T) {
	cfg := testDesktopSessionConfig()
	raw, err := desktopHandoffURL(cfg, "00000000-0000-0000-0000-000000000001", testDesktopLogin("v"))
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "http" || u.Host != "127.0.0.1:4000" || u.Path != "/callback" {
		t.Fatalf("handoff URL = %q", raw)
	}
	if u.Query().Get("handoff") == "" {
		t.Fatalf("handoff URL %q has no handoff", raw)
	}
	// The app only accepts a loopback request that echoes its state.
	if got := u.Query().Get("state"); got != testState {
		t.Fatalf("state = %q, want %q", got, testState)
	}
}

func TestHandoffTokenIsNotASessionToken(t *testing.T) {
	cfg := testDesktopSessionConfig()
	raw, err := desktopHandoffURL(cfg, "00000000-0000-0000-0000-000000000001", testDesktopLogin("v"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseSessionToken(handoffFromURL(t, raw), cfg.SessionSecret); err == nil {
		t.Fatal("a handoff token must not be accepted as a session cookie")
	}
}

func TestRedeemDesktopHandoff(t *testing.T) {
	cfg := testDesktopSessionConfig()
	const userID = "00000000-0000-0000-0000-000000000001"
	mint := func(verifier string) string {
		raw, err := desktopHandoffURL(cfg, userID, testDesktopLogin(verifier))
		if err != nil {
			t.Fatal(err)
		}
		return handoffFromURL(t, raw)
	}

	t.Run("valid", func(t *testing.T) {
		got, err := redeemDesktopHandoff(context.Background(), cfg, memstore.NewDesktopHandoffStore(), mint("right"), "right", challengeFor("right"))
		if err != nil || got.String() != userID {
			t.Fatalf("got (%v, %v), want (%s, nil)", got, err, userID)
		}
	})
	t.Run("wrong verifier", func(t *testing.T) {
		if _, err := redeemDesktopHandoff(context.Background(), cfg, memstore.NewDesktopHandoffStore(), mint("right"), "wrong", challengeFor("right")); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("missing verifier", func(t *testing.T) {
		if _, err := redeemDesktopHandoff(context.Background(), cfg, memstore.NewDesktopHandoffStore(), mint("right"), "", challengeFor("right")); err == nil {
			t.Fatal("want error")
		}
	})
	t.Run("replay", func(t *testing.T) {
		used := memstore.NewDesktopHandoffStore()
		token := mint("right")
		if _, err := redeemDesktopHandoff(context.Background(), cfg, used, token, "right", challengeFor("right")); err != nil {
			t.Fatalf("first redeem: %v", err)
		}
		if _, err := redeemDesktopHandoff(context.Background(), cfg, used, token, "right", challengeFor("right")); err == nil {
			t.Fatal("second redeem: want error")
		}
	})
	t.Run("not begun in this browser", func(t *testing.T) {
		for _, begun := range []string{"", challengeFor("other")} {
			if _, err := redeemDesktopHandoff(context.Background(), cfg, memstore.NewDesktopHandoffStore(), mint("right"), "right", begun); err == nil {
				t.Fatalf("begun = %q: want error", begun)
			}
		}
	})
	t.Run("session token", func(t *testing.T) {
		session, err := createSessionToken(userID, cfg.SessionSecret, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := redeemDesktopHandoff(context.Background(), cfg, memstore.NewDesktopHandoffStore(), session, "right", challengeFor("right")); err == nil {
			t.Fatal("a session token must not be redeemable as a handoff")
		}
	})
	t.Run("other secret", func(t *testing.T) {
		other := cfg
		other.SessionSecret = []byte("other-secret")
		if _, err := redeemDesktopHandoff(context.Background(), other, memstore.NewDesktopHandoffStore(), mint("right"), "right", challengeFor("right")); err == nil {
			t.Fatal("want error")
		}
	})
}

func TestDesktopCompleteHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testDesktopSessionConfig()
	users := memstore.NewUserStore()
	email, name := "a@example.com", "A"
	user, err := users.Upsert(context.Background(), "sub", "iss", &email, &name)
	if err != nil {
		t.Fatal(err)
	}

	r := gin.New()
	r.GET("/auth/desktop/complete", desktopCompleteHandler(cfg, users, memstore.NewDesktopHandoffStore()))

	raw, err := desktopHandoffURL(cfg, user.ID.String(), testDesktopLogin("verifier"))
	if err != nil {
		t.Fatal(err)
	}
	handoff := handoffFromURL(t, raw)
	complete := func(verifier string, begun *http.Cookie) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		q := url.Values{"handoff": {handoff}, "verifier": {verifier}}
		req := httptest.NewRequest(http.MethodGet, "/auth/desktop/complete?"+q.Encode(), nil)
		if begun != nil {
			req.AddCookie(begun)
		}
		r.ServeHTTP(w, req)
		return w
	}
	begun := &http.Cookie{Name: desktopBeginCookieName, Value: challengeFor("verifier")}

	// Login CSRF: someone who knows a valid handoff and verifier (say, from
	// a desktop sign-in of their own) can't redeem it in a browser that
	// didn't begin that sign-in, so they can't sign a victim in to their
	// account. Neither attempt uses up the token.
	for name, cookie := range map[string]*http.Cookie{
		"no begin cookie":    nil,
		"other begin cookie": {Name: desktopBeginCookieName, Value: challengeFor("other")},
	} {
		w := complete("verifier", cookie)
		assertDesktopFailurePage(t, name, w)
		if cookieNamed(w.Result().Cookies(), sessionCookieName) != nil {
			t.Fatalf("%s: must not set a session cookie", name)
		}
	}

	// A wrong verifier is rejected without using up the token.
	w := complete("wrong", begun)
	assertDesktopFailurePage(t, "wrong verifier", w)
	if cookieNamed(w.Result().Cookies(), sessionCookieName) != nil {
		t.Fatal("wrong verifier: must not set a session cookie")
	}

	w = complete("verifier", begun)
	if w.Code != http.StatusFound || w.Header().Get("Location") != cfg.FrontendURL {
		t.Fatalf("status = %d, Location = %q", w.Code, w.Header().Get("Location"))
	}
	c := cookieNamed(w.Result().Cookies(), sessionCookieName)
	if c == nil {
		t.Fatal("no session cookie set")
	}
	claims, err := parseSessionToken(c.Value, cfg.SessionSecret)
	if err != nil || claims.Subject != user.ID.String() {
		t.Fatalf("session cookie: claims=%+v err=%v", claims, err)
	}
	if c := cookieNamed(w.Result().Cookies(), desktopBeginCookieName); c == nil || c.MaxAge >= 0 {
		t.Fatalf("begin cookie = %+v, want it cleared", c)
	}
}

func TestDesktopBeginHandler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testDesktopSessionConfig()
	r := gin.New()
	r.GET("/auth/desktop/begin", desktopBeginHandler(cfg))
	challenge := challengeFor("verifier")

	begin := func(query, fetchSite string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/auth/desktop/begin"+query, nil)
		if fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", fetchSite)
		}
		r.ServeHTTP(w, req)
		return w
	}

	// The app's own navigation: no initiating page, so "none" (or no fetch
	// metadata at all from an older webview).
	for _, site := range []string{"none", ""} {
		w := begin("?challenge="+challenge, site)
		if w.Code != http.StatusOK {
			t.Fatalf("Sec-Fetch-Site %q: status = %d, want 200", site, w.Code)
		}
		if c := cookieNamed(w.Result().Cookies(), desktopBeginCookieName); c == nil || c.Value != challenge || c.Path != "/auth" || !c.HttpOnly {
			t.Fatalf("Sec-Fetch-Site %q: begin cookie = %+v", site, c)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("Sec-Fetch-Site %q: Cache-Control = %q", site, w.Header().Get("Cache-Control"))
		}
		// The waiting page lets the user start over if the browser sign-in
		// is abandoned or fails, so the app never gets stuck on it.
		if !strings.Contains(w.Body.String(), `href="`+desktopRetryURL+`"`) {
			t.Fatalf("Sec-Fetch-Site %q: waiting page has no retry link", site)
		}
	}

	// A page on another site must not be able to plant the cookie; that is
	// what would make login CSRF on /auth/desktop/complete possible again.
	for _, site := range []string{"cross-site", "same-site"} {
		w := begin("?challenge="+challenge, site)
		if w.Code != http.StatusForbidden {
			t.Fatalf("Sec-Fetch-Site %q: status = %d, want 403", site, w.Code)
		}
		if cookieNamed(w.Result().Cookies(), desktopBeginCookieName) != nil {
			t.Fatalf("Sec-Fetch-Site %q: must not set the begin cookie", site)
		}
	}

	for _, query := range []string{"", "?challenge=short"} {
		w := begin(query, "none")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("query %q: status = %d, want 400", query, w.Code)
		}
		if cookieNamed(w.Result().Cookies(), desktopBeginCookieName) != nil {
			t.Fatalf("query %q: must not set the begin cookie", query)
		}
	}
}

// The API runs several replicas. A handoff redeemed on one must be rejected
// on another, which holds as long as they share the DesktopHandoffStore (in
// production, the Postgres one; see the integration test for that store).
func TestDesktopCompleteHandler_ReplayAcrossInstances(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := testDesktopSessionConfig()
	users := memstore.NewUserStore()
	email, name := "a@example.com", "A"
	user, err := users.Upsert(context.Background(), "sub", "iss", &email, &name)
	if err != nil {
		t.Fatal(err)
	}

	shared := memstore.NewDesktopHandoffStore()
	replicaA, replicaB := gin.New(), gin.New()
	replicaA.GET("/auth/desktop/complete", desktopCompleteHandler(cfg, users, shared))
	replicaB.GET("/auth/desktop/complete", desktopCompleteHandler(cfg, users, shared))

	raw, err := desktopHandoffURL(cfg, user.ID.String(), testDesktopLogin("verifier"))
	if err != nil {
		t.Fatal(err)
	}
	target := "/auth/desktop/complete?" + url.Values{"handoff": {handoffFromURL(t, raw)}, "verifier": {"verifier"}}.Encode()
	request := func() *http.Request {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.AddCookie(&http.Cookie{Name: desktopBeginCookieName, Value: challengeFor("verifier")})
		return req
	}

	w := httptest.NewRecorder()
	replicaA.ServeHTTP(w, request())
	if cookieNamed(w.Result().Cookies(), sessionCookieName) == nil {
		t.Fatal("first redemption: no session cookie set")
	}

	w = httptest.NewRecorder()
	replicaB.ServeHTTP(w, request())
	if cookieNamed(w.Result().Cookies(), sessionCookieName) != nil {
		t.Fatal("replay on another replica: must not set a session cookie")
	}
	assertDesktopFailurePage(t, "replay on another replica", w)
}

// A failed redemption must answer with an error page, not a redirect: a
// redirect into the frontend ends at /auth/login, which the desktop app turns
// into a fresh browser sign-in, looping forever on a persistent failure.
func assertDesktopFailurePage(t *testing.T, name string, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusBadRequest {
		t.Fatalf("%s: status = %d, want %d", name, w.Code, http.StatusBadRequest)
	}
	if loc := w.Header().Get("Location"); loc != "" {
		t.Fatalf("%s: must not redirect, Location = %q", name, loc)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("%s: Content-Type = %q", name, ct)
	}
	if !strings.Contains(w.Body.String(), `href="`+desktopRetryURL+`"`) {
		t.Fatalf("%s: page has no retry link", name)
	}
}
