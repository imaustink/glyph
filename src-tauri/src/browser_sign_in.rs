//! Sign-in through the system browser.
//!
//! The app renders Glyph in an embedded webview, and embedded webviews can't
//! use passkeys/WebAuthn for an arbitrary identity provider (on macOS,
//! WKWebView only offers WebAuthn to apps holding Apple's browser entitlement
//! or an associated domain for the relying party). An SSO provider that signs
//! users in with a passkey therefore fails inside the app with "The passkey
//! prompt was canceled or timed out."
//!
//! So, as RFC 8252 recommends for native apps, the app never runs the sign-in
//! in its own webview. When the web app navigates to the server's
//! `/auth/login`, the app instead:
//!
//! 1. listens on an ephemeral port on 127.0.0.1,
//! 2. navigates its webview to `/auth/desktop/begin?challenge=<challenge>`,
//!    where the challenge is `BASE64URL(SHA256(verifier))` for a random
//!    verifier only the app knows. The server records the challenge in the
//!    webview's cookie jar (so only this webview can redeem the sign-in) and
//!    shows a "finish signing in in your browser" page whose link starts over,
//! 3. opens `/auth/login?desktop_port=<port>&desktop_challenge=<challenge>&desktop_state=<state>`
//!    in the system browser, where the state is another random value,
//! 4. waits for the server to redirect the browser to
//!    `http://127.0.0.1:<port>/callback?handoff=<token>&state=<state>` once
//!    the sign-in is done, ignoring any loopback request without that state
//!    (RFC 8252 §8.9), and
//! 5. navigates its webview to `/auth/desktop/complete?handoff=..&verifier=..`,
//!    where the server sets the session cookie in the webview.

use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use base64::Engine;
use sha2::{Digest, Sha256};
use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Mutex;
use std::time::{Duration, Instant};
use tauri::{AppHandle, Manager};
use tauri_plugin_opener::OpenerExt;

/// Where the web app sends signed-out users.
const LOGIN_PATH: &str = "/auth/login";
/// Where the server records the sign-in in the webview and shows a waiting page.
const BEGIN_PATH: &str = "/auth/desktop/begin";
/// Where the server redeems a handoff token for a session cookie.
const COMPLETE_PATH: &str = "/auth/desktop/complete";
/// Added to the login URL by the server's waiting and error pages when the
/// user clicks to start over, so that click is never debounced away.
const RETRY_PARAM: &str = "desktop_retry";
/// How long to wait for the user to finish signing in in the browser.
const SIGN_IN_TIMEOUT: Duration = Duration::from_secs(10 * 60);
/// A signed-out page can fire several redirects to the login page at once
/// (one per failing request). Only the first of a burst opens the browser,
/// unless the user explicitly asked to start over.
const DEBOUNCE: Duration = Duration::from_secs(3);

/// Bumped whenever a sign-in starts; a waiting sign-in gives up once it no
/// longer holds the latest generation, so retrying never leaves stale
/// listeners behind.
static GENERATION: AtomicU64 = AtomicU64::new(0);
static LAST_START: Mutex<Option<Instant>> = Mutex::new(None);

const SIGNED_IN_PAGE: &str = "<!DOCTYPE html><html><head><meta charset=\"utf-8\">\
<title>Signed in to Glyph</title>\
<style>body{font-family:-apple-system,BlinkMacSystemFont,\"Segoe UI\",sans-serif;\
display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0}</style>\
</head><body><p>You're signed in. You can close this tab and return to Glyph.</p></body></html>";

/// Whether `url` is the login page of the server the app is connected to.
pub fn is_server_login(url: &url::Url, server_url: Option<&str>) -> bool {
    let Some(server) = server_url.and_then(|s| url::Url::parse(s).ok()) else {
        return false;
    };
    matches!(url.scheme(), "http" | "https")
        && url.origin() == server.origin()
        && url.path() == LOGIN_PATH
}

/// Starts a browser sign-in for the login page the webview tried to open.
pub fn start(app: AppHandle, mut login_url: url::Url) {
    let user_retry = take_user_retry(&mut login_url);
    {
        let mut last = LAST_START.lock().unwrap_or_else(|e| e.into_inner());
        if !user_retry && last.is_some_and(|t| t.elapsed() < DEBOUNCE) {
            return;
        }
        *last = Some(Instant::now());
    }
    let generation = GENERATION.fetch_add(1, Ordering::SeqCst) + 1;
    std::thread::spawn(move || {
        if let Err(e) = run(&app, login_url, generation) {
            log::error!("browser sign-in failed: {e}");
        }
    });
}

fn run(app: &AppHandle, login_url: url::Url, generation: u64) -> Result<(), String> {
    let listener = TcpListener::bind(("127.0.0.1", 0)).map_err(|e| e.to_string())?;
    listener.set_nonblocking(true).map_err(|e| e.to_string())?;
    let port = listener.local_addr().map_err(|e| e.to_string())?.port();

    let verifier = random_token()?;
    let state = random_token()?;
    let challenge = challenge_for(&verifier);
    let window = app
        .get_webview_window("main")
        .ok_or("main window not found")?;

    // Record the sign-in in the webview first: the server only redeems the
    // handoff in a cookie jar that began it. The page it shows also lets the
    // user start over if the browser sign-in is abandoned or fails.
    let mut begin_url = login_url.clone();
    begin_url.set_path(BEGIN_PATH);
    begin_url
        .query_pairs_mut()
        .clear()
        .append_pair("challenge", &challenge);
    window.navigate(begin_url).map_err(|e| e.to_string())?;

    let mut browser_url = login_url.clone();
    browser_url
        .query_pairs_mut()
        .append_pair("desktop_port", &port.to_string())
        .append_pair("desktop_challenge", &challenge)
        .append_pair("desktop_state", &state);
    app.opener()
        .open_url(browser_url.as_str(), None::<&str>)
        .map_err(|e| e.to_string())?;

    let Some(handoff) = wait_for_handoff(&listener, generation, &state)? else {
        return Ok(());
    };

    let mut complete_url = login_url;
    complete_url.set_path(COMPLETE_PATH);
    complete_url
        .query_pairs_mut()
        .clear()
        .append_pair("handoff", &handoff)
        .append_pair("verifier", &verifier);
    window.navigate(complete_url).map_err(|e| e.to_string())?;
    let _ = window.unminimize();
    let _ = window.set_focus();
    Ok(())
}

/// Accepts loopback connections until one delivers the handoff token with the
/// expected state. Returns None when the sign-in times out or a newer one
/// supersedes it.
fn wait_for_handoff(
    listener: &TcpListener,
    generation: u64,
    state: &str,
) -> Result<Option<String>, String> {
    let deadline = Instant::now() + SIGN_IN_TIMEOUT;
    while Instant::now() < deadline && GENERATION.load(Ordering::SeqCst) == generation {
        match listener.accept() {
            Ok((stream, _)) => {
                if let Some(handoff) = handle_connection(stream, state) {
                    return Ok(Some(handoff));
                }
            }
            Err(e) if e.kind() == std::io::ErrorKind::WouldBlock => {
                std::thread::sleep(Duration::from_millis(100));
            }
            Err(e) => return Err(e.to_string()),
        }
    }
    Ok(None)
}

/// Serves one loopback request, returning the handoff token if it carried one
/// along with the expected state.
fn handle_connection(mut stream: TcpStream, state: &str) -> Option<String> {
    // Accepted sockets inherit the listener's non-blocking mode on macOS.
    let _ = stream.set_nonblocking(false);
    let _ = stream.set_read_timeout(Some(Duration::from_secs(5)));

    let mut buf = Vec::new();
    let mut chunk = [0u8; 1024];
    while !buf.windows(4).any(|w| w == b"\r\n\r\n") && buf.len() < 16 * 1024 {
        match stream.read(&mut chunk) {
            Ok(0) | Err(_) => break,
            Ok(n) => buf.extend_from_slice(&chunk[..n]),
        }
    }

    let handoff = handoff_from_request(&String::from_utf8_lossy(&buf), state);
    let response = match handoff {
        Some(_) => format!(
            "HTTP/1.1 200 OK\r\nContent-Type: text/html; charset=utf-8\r\n\
             Content-Length: {}\r\nCache-Control: no-store\r\nConnection: close\r\n\r\n{}",
            SIGNED_IN_PAGE.len(),
            SIGNED_IN_PAGE
        ),
        None => "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".into(),
    };
    let _ = stream.write_all(response.as_bytes());
    let _ = stream.flush();
    handoff
}

/// Extracts the handoff token from a raw `GET /callback?handoff=..&state=..`
/// request. A request whose state isn't `expected_state` came from something
/// other than the server's redirect (any local process or web page can reach
/// the loopback port), so it yields None and the app keeps waiting.
pub fn handoff_from_request(request: &str, expected_state: &str) -> Option<String> {
    let mut parts = request.lines().next()?.split_whitespace();
    if parts.next()? != "GET" {
        return None;
    }
    let target = url::Url::parse(&format!("http://127.0.0.1{}", parts.next()?)).ok()?;
    if target.path() != "/callback" {
        return None;
    }
    let param = |name: &str| {
        target
            .query_pairs()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v.into_owned())
    };
    let state = param("state")?;
    if expected_state.is_empty() || !constant_time_eq(state.as_bytes(), expected_state.as_bytes()) {
        return None;
    }
    param("handoff").filter(|v| !v.is_empty())
}

fn constant_time_eq(a: &[u8], b: &[u8]) -> bool {
    a.len() == b.len() && a.iter().zip(b).fold(0u8, |acc, (x, y)| acc | (x ^ y)) == 0
}

/// Removes the server's "user asked to start over" marker from a login URL,
/// returning whether it was there.
pub fn take_user_retry(url: &mut url::Url) -> bool {
    let pairs: Vec<(String, String)> = url.query_pairs().into_owned().collect();
    if !pairs.iter().any(|(k, _)| k == RETRY_PARAM) {
        return false;
    }
    let rest: Vec<_> = pairs
        .into_iter()
        .filter(|(k, _)| k != RETRY_PARAM)
        .collect();
    if rest.is_empty() {
        url.set_query(None);
    } else {
        url.query_pairs_mut().clear().extend_pairs(rest);
    }
    true
}

/// 32 random bytes, base64url-encoded: a PKCE verifier or a loopback state.
fn random_token() -> Result<String, String> {
    let mut bytes = [0u8; 32];
    getrandom::fill(&mut bytes).map_err(|e| e.to_string())?;
    Ok(URL_SAFE_NO_PAD.encode(bytes))
}

/// `BASE64URL(SHA256(verifier))`, the PKCE S256 transform.
pub fn challenge_for(verifier: &str) -> String {
    URL_SAFE_NO_PAD.encode(Sha256::digest(verifier.as_bytes()))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn challenge_matches_rfc7636_example() {
        assert_eq!(
            challenge_for("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"),
            "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
        );
    }

    #[test]
    fn recognizes_only_the_servers_login_page() {
        let server = Some("https://glyph.example");
        let url = |s: &str| url::Url::parse(s).unwrap();
        assert!(is_server_login(
            &url("https://glyph.example/auth/login"),
            server
        ));
        assert!(is_server_login(
            &url("https://glyph.example/auth/login?next=%2Fp"),
            server
        ));
        assert!(!is_server_login(
            &url("https://glyph.example/auth/callback"),
            server
        ));
        assert!(!is_server_login(
            &url("https://idp.example/auth/login"),
            server
        ));
        assert!(!is_server_login(
            &url("http://glyph.example/auth/login"),
            server
        ));
        assert!(!is_server_login(
            &url("https://glyph.example/auth/login"),
            None
        ));
    }

    #[test]
    fn parses_handoff_from_callback_request() {
        let state = "s7a7e";
        let req =
            "GET /callback?handoff=abc.def-ghi&state=s7a7e HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n";
        assert_eq!(
            handoff_from_request(req, state).as_deref(),
            Some("abc.def-ghi")
        );
        assert_eq!(
            handoff_from_request("GET /favicon.ico HTTP/1.1\r\n\r\n", state),
            None
        );
        assert_eq!(
            handoff_from_request("GET /callback?state=s7a7e HTTP/1.1\r\n\r\n", state),
            None
        );
        assert_eq!(
            handoff_from_request(
                "POST /callback?handoff=x&state=s7a7e HTTP/1.1\r\n\r\n",
                state
            ),
            None
        );
        assert_eq!(handoff_from_request("", state), None);
    }

    #[test]
    fn ignores_callback_without_the_right_state() {
        let state = "s7a7e";
        for req in [
            "GET /callback?handoff=x HTTP/1.1\r\n\r\n",
            "GET /callback?handoff=x&state= HTTP/1.1\r\n\r\n",
            "GET /callback?handoff=x&state=other HTTP/1.1\r\n\r\n",
            "GET /callback?handoff=x&state=s7a7 HTTP/1.1\r\n\r\n",
        ] {
            assert_eq!(handoff_from_request(req, state), None, "{req}");
        }
        // An empty expected state never matches, even an empty one.
        assert_eq!(
            handoff_from_request("GET /callback?handoff=x&state= HTTP/1.1\r\n\r\n", ""),
            None
        );
    }

    #[test]
    fn forged_callback_does_not_end_the_wait() {
        let listener = TcpListener::bind(("127.0.0.1", 0)).unwrap();
        listener.set_nonblocking(true).unwrap();
        let port = listener.local_addr().unwrap().port();
        let generation = GENERATION.fetch_add(1, Ordering::SeqCst) + 1;

        let send = move |target: &'static str| {
            std::thread::spawn(move || {
                let mut s = TcpStream::connect(("127.0.0.1", port)).unwrap();
                write!(s, "GET {target} HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n").unwrap();
                let mut response = String::new();
                let _ = s.read_to_string(&mut response);
                response
            })
        };
        let waiter =
            std::thread::spawn(move || wait_for_handoff(&listener, generation, "right").unwrap());

        // Each request is answered before the next is sent, so the forged one
        // is served (and rejected) while the sign-in is still waiting.
        assert!(send("/callback?handoff=forged&state=wrong")
            .join()
            .unwrap()
            .starts_with("HTTP/1.1 404"));
        assert!(send("/favicon.ico")
            .join()
            .unwrap()
            .starts_with("HTTP/1.1 404"));
        assert!(send("/callback?handoff=real&state=right")
            .join()
            .unwrap()
            .starts_with("HTTP/1.1 200"));
        assert_eq!(waiter.join().unwrap().as_deref(), Some("real"));
    }

    #[test]
    fn user_retry_marker_is_detected_and_removed() {
        let mut url = url::Url::parse("https://glyph.example/auth/login?desktop_retry=1").unwrap();
        assert!(take_user_retry(&mut url));
        assert_eq!(url.as_str(), "https://glyph.example/auth/login");

        let mut url =
            url::Url::parse("https://glyph.example/auth/login?next=%2Fp&desktop_retry=1").unwrap();
        assert!(take_user_retry(&mut url));
        assert_eq!(url.as_str(), "https://glyph.example/auth/login?next=%2Fp");

        let mut url = url::Url::parse("https://glyph.example/auth/login?next=%2Fp").unwrap();
        assert!(!take_user_retry(&mut url));
        assert_eq!(url.as_str(), "https://glyph.example/auth/login?next=%2Fp");
    }
}
