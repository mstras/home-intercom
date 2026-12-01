package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func newTestApp(t *testing.T, password string) *App {
	t.Helper()
	t.Setenv("INTERCOM_PASSWORD", password)
	t.Setenv("INTERCOM_USERNAME", "michael")
	t.Setenv("INTERCOM_SECRET", "")
	dir := t.TempDir()
	app, err := newApp(config{ConfigDir: dir, MediaBase: "http://127.0.0.1:8090", ICEServers: []byte("[]")})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func do(h http.Handler, method, target string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	var req *http.Request
	if form != nil {
		req = httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAuthDisabledWithoutPassword(t *testing.T) {
	app := newTestApp(t, "")
	h := app.routes()
	if rec := do(h, "GET", "/api/config", nil); rec.Code != 200 {
		t.Fatalf("status without auth = %d", rec.Code)
	}
}

func TestLoginFlow(t *testing.T) {
	app := newTestApp(t, "s3cret")
	h := app.routes()

	// Unauthenticated: pages redirect, API is 401.
	if rec := do(h, "GET", "/", nil); rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
		t.Fatalf("GET / = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	if rec := do(h, "GET", "/api/config", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /api/config = %d", rec.Code)
	}
	if rec := do(h, "GET", "/healthz", nil); strings.Contains(rec.Body.String(), "services") {
		t.Error("healthz leaks service details when signed out")
	}
	if rec := do(h, "GET", "/login", nil); rec.Code != 200 || !strings.Contains(rec.Body.String(), "Sign in") {
		t.Fatalf("login page = %d", rec.Code)
	}

	// Wrong password shows an inline error.
	rec := do(h, "POST", "/login", url.Values{"username": {"michael"}, "password": {"nope"}})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "Incorrect username or password") {
		t.Fatalf("bad login = %d", rec.Code)
	}

	// Correct password sets a cookie and honours a safe ?next.
	rec = do(h, "POST", "/login", url.Values{"username": {"michael"}, "password": {"s3cret"}, "next": {"/api/config"}})
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/api/config" {
		t.Fatalf("good login = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected cookie %+v", cookies)
	}
	rec = do(h, "GET", "/api/config", nil, cookies[0])
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"user":"michael"`) {
		t.Fatalf("authed status = %d %s", rec.Code, rec.Body.String()[:80])
	}

	// Tampered cookie is rejected.
	bad := *cookies[0]
	bad.Value = strings.Replace(bad.Value, ".", ".9", 1)
	if rec := do(h, "GET", "/api/config", nil, &bad); rec.Code != http.StatusUnauthorized {
		t.Errorf("tampered cookie accepted")
	}

	// Logout clears the cookie.
	rec = do(h, "POST", "/logout", url.Values{}, cookies[0])
	if c := rec.Result().Cookies(); len(c) != 1 || c[0].MaxAge >= 0 {
		t.Errorf("logout did not clear cookie: %+v", c)
	}
}

func TestCrossOriginRejected(t *testing.T) {
	app := newTestApp(t, "pw")
	req := httptest.NewRequest("POST", "/login", strings.NewReader("username=michael&password=pw"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	rec := httptest.NewRecorder()
	app.routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin login = %d", rec.Code)
	}
}

func TestLockout(t *testing.T) {
	app := newTestApp(t, "pw")
	h := app.routes()
	for i := 0; i < maxFailures; i++ {
		do(h, "POST", "/login", url.Values{"username": {"michael"}, "password": {"x"}})
	}
	rec := do(h, "POST", "/login", url.Values{"username": {"michael"}, "password": {"pw"}})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected lockout, got %d", rec.Code)
	}
}

func TestTokenExpiryAndPasswordChange(t *testing.T) {
	app := newTestApp(t, "one")
	expired := &http.Cookie{Name: sessionCookie, Value: app.auth.newToken(-time.Minute)}
	if app.auth.User(reqWith(expired)) != "" {
		t.Error("expired token accepted")
	}
	valid := &http.Cookie{Name: sessionCookie, Value: app.auth.newToken(time.Hour)}
	if app.auth.User(reqWith(valid)) != "michael" {
		t.Fatal("valid token rejected")
	}
	// Same secret file, new password: old sessions are invalid.
	t.Setenv("INTERCOM_PASSWORD", "two")
	if NewAuth(app.cfg.ConfigDir+"/.session-secret").User(reqWith(valid)) != "" {
		t.Error("session survived a password change")
	}
}

func reqWith(c *http.Cookie) *http.Request {
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(c)
	return r
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                 "/",
		"/":                "/",
		"/api/config":      "/api/config",
		"//evil.com":       "/",
		"/\\evil.com":      "/",
		"https://evil.com": "/",
		"/login":           "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}
