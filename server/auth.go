package main

// Optional login for the intercom: a sign-in page plus an HMAC-signed
// session cookie. Enabled when INTERCOM_PASSWORD (or _FILE) is set.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie     = "intercom_session"
	maxFailures       = 5
	lockoutWindow     = 5 * time.Minute
	defaultSessionTTL = 12 * time.Hour
	rememberTTL       = 180 * 24 * time.Hour
)

//go:embed login.html
var loginHTML string

var loginTmpl = template.Must(template.New("login").Parse(loginHTML))

type Auth struct {
	Enabled  bool
	username string
	password string
	key      []byte // HMAC key; derived from the secret and the password

	// apiToken, when set, lets automations (Home Assistant, scripts) call
	// /api/* with "Authorization: Bearer <token>" instead of a session.
	apiToken string

	mu       sync.Mutex
	failures map[string]*failure
}

type failure struct {
	count int
	first time.Time
}

// NewAuth reads INTERCOM_USERNAME, INTERCOM_PASSWORD / INTERCOM_PASSWORD_FILE
// and INTERCOM_SECRET. With no password, auth is disabled.
func NewAuth(secretPath string) *Auth {
	a := &Auth{failures: map[string]*failure{}, apiToken: readSecretEnv("API_TOKEN")}
	pw := os.Getenv("INTERCOM_PASSWORD")
	if f := strings.TrimSpace(os.Getenv("INTERCOM_PASSWORD_FILE")); f != "" {
		b, err := os.ReadFile(f)
		if err != nil {
			log.Printf("auth: cannot read INTERCOM_PASSWORD_FILE: %v", err)
		} else {
			pw = strings.TrimRight(string(b), "\r\n")
		}
	}
	if pw == "" {
		return a
	}
	a.Enabled = true
	a.username = envStr("INTERCOM_USERNAME", "admin")
	a.password = pw

	secret := []byte(os.Getenv("INTERCOM_SECRET"))
	if len(secret) == 0 {
		secret = loadOrCreateSecret(secretPath)
	}
	// Mixing in the password means changing it signs everyone out.
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(a.username + "\x00" + pw))
	a.key = m.Sum(nil)
	return a
}

// loadOrCreateSecret keeps the signing secret in /config so sessions survive
// restarts. If that is not possible, a random per-process secret is used.
func loadOrCreateSecret(path string) []byte {
	if b, err := os.ReadFile(path); err == nil && len(b) >= 32 {
		return b
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	enc := []byte(hex.EncodeToString(b))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err == nil {
		if err := os.WriteFile(path, enc, 0o600); err != nil {
			log.Printf("auth: could not persist session secret (%v); sessions end on restart", err)
		}
	}
	return enc
}

func (a *Auth) sign(payload string) string {
	m := hmac.New(sha256.New, a.key)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (a *Auth) newToken(ttl time.Duration) string {
	payload := base64.RawURLEncoding.EncodeToString([]byte(a.username)) + "." +
		strconv.FormatInt(time.Now().Add(ttl).Unix(), 10)
	return payload + "." + a.sign(payload)
}

// User returns the signed-in user, or "" if the request has no valid session.
func (a *Auth) User(r *http.Request) string {
	if !a.Enabled {
		return ""
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(c.Value, '.')
	if i < 0 {
		return ""
	}
	payload, sig := c.Value[:i], c.Value[i+1:]
	if !hmac.Equal([]byte(sig), []byte(a.sign(payload))) {
		return ""
	}
	userB64, expStr, ok := strings.Cut(payload, ".")
	if !ok {
		return ""
	}
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return ""
	}
	user, err := base64.RawURLEncoding.DecodeString(userB64)
	if err != nil || string(user) != a.username {
		return ""
	}
	return string(user)
}

func (a *Auth) checkCredentials(user, pass string) bool {
	u := subtle.ConstantTimeCompare([]byte(user), []byte(a.username))
	// Hash first so the comparison does not leak the password length.
	h1, h2 := sha256.Sum256([]byte(pass)), sha256.Sum256([]byte(a.password))
	p := subtle.ConstantTimeCompare(h1[:], h2[:])
	return u&p == 1
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// locked reports whether ip has too many recent failures, and for how long.
func (a *Auth) locked(ip string) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.failures[ip]
	if f == nil {
		return 0
	}
	if left := lockoutWindow - time.Since(f.first); left <= 0 {
		delete(a.failures, ip)
		return 0
	} else if f.count >= maxFailures {
		return left
	}
	return 0
}

func (a *Auth) recordFailure(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.failures[ip]
	if f == nil || time.Since(f.first) > lockoutWindow {
		f = &failure{first: time.Now()}
		a.failures[ip] = f
	}
	f.count++
}

func (a *Auth) clearFailures(ip string) {
	a.mu.Lock()
	delete(a.failures, ip)
	a.mu.Unlock()
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// sameOrigin rejects cross-site form/API posts (CSRF). Requests without an
// Origin header (curl, older clients) fall back to SameSite=Strict cookies.
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" || o == "null" {
		return o == ""
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	host := r.Host
	if fh := r.Header.Get("X-Forwarded-Host"); fh != "" {
		host = fh
	}
	return strings.EqualFold(u.Host, host)
}

// safeNext only allows local redirect targets (no open redirects).
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.HasPrefix(next, "/\\") || strings.HasPrefix(next, "/login") {
		return "/"
	}
	return next
}

type loginPage struct {
	Error    string
	Username string
	Next     string
}

func (a *Auth) renderLogin(w http.ResponseWriter, code int, p loginPage) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = loginTmpl.Execute(w, p)
}

func (a *Auth) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if !a.Enabled || a.User(r) != "" {
		http.Redirect(w, r, safeNext(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}
	a.renderLogin(w, http.StatusOK, loginPage{Next: r.URL.Query().Get("next")})
}

func (a *Auth) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !a.Enabled {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	_ = r.ParseForm()
	user := strings.TrimSpace(r.PostFormValue("username"))
	next := r.PostFormValue("next")
	ip := clientIP(r)

	if left := a.locked(ip); left > 0 {
		a.renderLogin(w, http.StatusTooManyRequests, loginPage{
			Error:    fmt.Sprintf("Too many failed attempts. Try again in %d minutes.", int(left.Minutes())+1),
			Username: user, Next: next,
		})
		return
	}
	if !a.checkCredentials(user, r.PostFormValue("password")) {
		a.recordFailure(ip)
		log.Printf("auth: failed sign-in for %q from %s", user, ip)
		a.renderLogin(w, http.StatusUnauthorized, loginPage{
			Error: "Incorrect username or password.", Username: user, Next: next,
		})
		return
	}
	a.clearFailures(ip)

	ttl := defaultSessionTTL
	c := &http.Cookie{
		Name: sessionCookie, Path: "/", HttpOnly: true, Secure: isHTTPS(r),
		SameSite: http.SameSiteStrictMode,
	}
	if r.PostFormValue("remember") != "" {
		ttl = rememberTTL
		c.MaxAge = int(ttl.Seconds())
	}
	c.Value = a.newToken(ttl)
	http.SetCookie(w, c)
	log.Printf("auth: %s signed in from %s", user, ip)
	http.Redirect(w, r, safeNext(next), http.StatusSeeOther)
}

func (a *Auth) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "cross-origin request rejected", http.StatusForbidden)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Path: "/", MaxAge: -1, HttpOnly: true,
		Secure: isHTTPS(r), SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// readSecretEnv reads NAME, or the file named by NAME_FILE (Docker secrets).
func readSecretEnv(name string) string {
	if f := strings.TrimSpace(os.Getenv(name + "_FILE")); f != "" {
		if b, err := os.ReadFile(f); err == nil {
			return strings.TrimSpace(string(b))
		}
		log.Printf("auth: cannot read %s_FILE", name)
	}
	return strings.TrimSpace(os.Getenv(name))
}

// TokenAuth reports whether the request carries the API bearer token.
func (a *Auth) TokenAuth(r *http.Request) bool {
	if a.apiToken == "" {
		return false
	}
	h := r.Header.Get("Authorization")
	tok, ok := strings.CutPrefix(h, "Bearer ")
	if !ok {
		return false
	}
	t1, t2 := sha256.Sum256([]byte(strings.TrimSpace(tok))), sha256.Sum256([]byte(a.apiToken))
	return subtle.ConstantTimeCompare(t1[:], t2[:]) == 1
}

// Require wraps a handler: API requests get 401 JSON, pages redirect to login.
func (a *Auth) Require(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Enabled || a.User(r) != "" {
			h.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") && a.TokenAuth(r) {
			h.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "authentication required"})
			return
		}
		target := "/login"
		if r.URL.Path != "/" {
			target += "?next=" + url.QueryEscape(r.URL.RequestURI())
		}
		http.Redirect(w, r, target, http.StatusSeeOther)
	})
}
