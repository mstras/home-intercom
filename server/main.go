// Command home-intercom is a whole-home intercom server: push-to-talk and
// text-to-speech announcements to Chromecast / Nest / Sonos / DLNA speakers,
// live WebRTC calls between phones, tablets and room stations, chimes, and
// an HTTP API for Home Assistant and other automations.
//
// Usage:
//
//	home-intercom serve        run the server (default)
//	home-intercom healthcheck  exit 0 if the server answers /healthz
package main

import (
	"context"
	"crypto/tls"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev" // set with -ldflags "-X main.version=..."

//go:embed web
var webFS embed.FS

type config struct {
	Bind        string
	Port        int
	TLSPort     int
	TLSCert     string
	TLSKey      string
	ConfigDir   string
	Interval    time.Duration
	MediaBase   string
	DefVolume   int
	ICEServers  json.RawMessage
	PushSubject string
	TTS         TTSConfig
	Static      []StaticSpeaker
}

func loadConfig() config {
	c := config{
		Bind:        os.Getenv("INTERCOM_BIND"),
		Port:        envInt("INTERCOM_PORT", 8090),
		TLSPort:     envInt("INTERCOM_TLS_PORT", 0),
		TLSCert:     envStr("TLS_CERT", ""),
		TLSKey:      envStr("TLS_KEY", ""),
		ConfigDir:   envStr("CONFIG_DIR", "/config"),
		Interval:    time.Duration(envInt("DISCOVERY_INTERVAL", 60)) * time.Second,
		MediaBase:   strings.TrimRight(envStr("MEDIA_BASE_URL", ""), "/"),
		DefVolume:   envInt("DEFAULT_VOLUME", 0),
		PushSubject: envStr("PUSH_SUBJECT", ""),
		TTS: TTSConfig{
			URL: envStr("TTS_URL", ""), Model: envStr("TTS_MODEL", "tts-1"), Voice: envStr("TTS_VOICE", "alloy"),
			APIKey: readSecretEnv("TTS_API_KEY"), Espeak: envStr("ESPEAK_VOICE", "en-us"),
		},
	}
	ice := envStr("ICE_SERVERS", `[{"urls":"stun:stun.l.google.com:19302"}]`)
	var probe []map[string]any
	if json.Unmarshal([]byte(ice), &probe) != nil {
		log.Printf("ICE_SERVERS is not a JSON array; ignoring it")
		ice = "[]"
	}
	c.ICEServers = json.RawMessage(ice)
	if st, err := ParseStaticSpeakers(os.Getenv("STATIC_SPEAKERS")); err != nil {
		log.Printf("%v; ignoring it", err)
	} else {
		c.Static = st
	}
	if c.Interval > 0 && c.Interval < 15*time.Second {
		c.Interval = 15 * time.Second
	}
	if c.MediaBase == "" {
		ip := "127.0.0.1"
		if srcs := multicastSources(); len(srcs) > 0 && srcs[0] != nil {
			ip = srcs[0].String()
		}
		c.MediaBase = "http://" + net.JoinHostPort(ip, strconv.Itoa(c.Port))
	}
	return c
}

func envStr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv(k))); err == nil {
		return v
	}
	return def
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("[intercom] ")
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		if err := serve(loadConfig()); err != nil {
			log.Fatal(err)
		}
	case "healthcheck":
		c := loadConfig()
		resp, err := (&http.Client{Timeout: 4 * time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/healthz", c.Port))
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
	case "version", "-v", "--version":
		fmt.Println(version)
	default:
		fmt.Fprintf(os.Stderr, "usage: %s [serve|healthcheck|version]\n", os.Args[0])
		os.Exit(2)
	}
}

type App struct {
	cfg       config
	auth      *Auth
	store     *Store
	disc      *Discovery
	media     *Media
	hub       *Hub
	pusher    *Pusher
	announcer *Announcer
}

func newApp(c config) (*App, error) {
	if err := os.MkdirAll(c.ConfigDir, 0o755); err != nil {
		return nil, err
	}
	st, err := OpenStore(c.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	media, err := NewMedia(c.ConfigDir, c.TTS)
	if err != nil {
		return nil, err
	}
	pusher, err := NewPusher(st, c.PushSubject)
	if err != nil {
		log.Printf("web push disabled: %v", err)
	}
	a := &App{
		cfg: c, auth: NewAuth(c.ConfigDir + "/.session-secret"), store: st,
		disc: NewDiscovery(c.Interval), media: media, pusher: pusher,
	}
	a.disc.SetStatic(c.Static)
	a.hub = NewHub(st, pusher)
	a.announcer = &Announcer{disc: a.disc, store: st, hub: a.hub, mediaBase: c.MediaBase, defVolume: c.DefVolume}
	a.announcer.OnUpdate = func(h HistoryEntry) { a.hub.Broadcast(map[string]any{"t": "history", "entry": h}) }
	a.disc.OnScan = func() { a.hub.Broadcast(map[string]any{"t": "targets-changed"}) }
	return a, nil
}

func serve(c config) error {
	app, err := newApp(c)
	if err != nil {
		return err
	}
	if app.auth.Enabled {
		log.Printf("sign-in required (user %q)", app.auth.username)
	} else {
		log.Printf("WARNING: no INTERCOM_PASSWORD set; anyone on the network can use the intercom")
	}
	if app.auth.apiToken != "" {
		log.Printf("API token enabled for /api/*")
	}
	if eng := app.media.TTSEngine(); eng != "" {
		log.Printf("text-to-speech: %s", eng)
	} else {
		log.Printf("text-to-speech unavailable (install espeak-ng or set TTS_URL)")
	}
	log.Printf("speakers will fetch audio from %s", c.MediaBase)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go app.media.PrepareChimes(ctx)
	go app.disc.Run(ctx)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				app.hub.Sweep()
			}
		}
	}()

	handler := app.routes()
	servers := []*http.Server{{
		Addr: net.JoinHostPort(c.Bind, strconv.Itoa(c.Port)), Handler: handler, ReadHeaderTimeout: 10 * time.Second,
	}}
	if c.TLSPort > 0 {
		cert, err := loadOrCreateCert(c.TLSCert, c.TLSKey, c.ConfigDir+"/tls")
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		servers = append(servers, &http.Server{
			Addr: net.JoinHostPort(c.Bind, strconv.Itoa(c.TLSPort)), Handler: handler, ReadHeaderTimeout: 10 * time.Second,
			TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		})
	}
	errc := make(chan error, len(servers))
	for i, s := range servers {
		go func() {
			var err error
			if i == 0 {
				log.Printf("listening on http://%s", s.Addr)
				err = s.ListenAndServe()
			} else {
				log.Printf("listening on https://%s", s.Addr)
				err = s.ListenAndServeTLS("", "")
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(sctx)
	}
	return nil
}

func (a *App) routes() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(webFS, "web")
	files := http.FileServerFS(static)
	req := a.auth.Require
	api := func(h http.HandlerFunc) http.Handler { return req(a.csrf(h)) }

	// Public: what the login page and the service worker need, and the clips
	// speakers fetch (unguessable 128-bit ids).
	for _, p := range []string{"/manifest.webmanifest", "/sw.js", "/icon.svg", "/icon-192.png", "/icon-512.png"} {
		mux.Handle("GET "+p, noCache(files))
	}
	mux.HandleFunc("GET /clips/{file}", a.handleClip)
	mux.HandleFunc("GET /login", a.auth.handleLoginPage)
	mux.HandleFunc("POST /login", a.auth.handleLogin)
	mux.HandleFunc("POST /logout", a.auth.handleLogout)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"healthy": true})
	})

	mux.Handle("GET /", req(noCache(files)))
	mux.Handle("GET /ws", req(http.HandlerFunc(a.hub.ServeWS)))
	mux.Handle("GET /api/config", api(a.handleConfig))
	mux.Handle("GET /api/targets", api(a.handleTargets))
	mux.Handle("POST /api/scan", api(a.handleScan))
	mux.Handle("POST /api/announce", api(a.handleAnnounce))
	mux.Handle("GET /api/history", api(a.handleHistory))
	mux.Handle("PUT /api/groups", api(a.handlePutGroups))
	mux.Handle("PUT /api/speakers/{id}", api(a.handlePutSpeaker))
	mux.Handle("DELETE /api/devices/{id}", api(a.handleDeleteDevice))
	mux.Handle("POST /api/devices/{id}/push", api(a.handlePushSubscribe))
	mux.Handle("DELETE /api/devices/{id}/push", api(a.handlePushUnsubscribe))
	mux.Handle("POST /api/devices/{id}/push/test", api(a.handlePushTest))
	return securityHeaders(mux)
}

func noCache(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		h.ServeHTTP(w, r)
	})
}

// csrf rejects cross-site state changes from cookie-authenticated browsers.
// Bearer-token requests (automations) don't carry ambient credentials.
func (a *App) csrf(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !a.auth.TokenAuth(r) && !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request rejected"})
			return
		}
		h(w, r)
	})
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Permissions-Policy", "microphone=(self), camera=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:; media-src 'self' blob:; connect-src 'self'; frame-ancestors 'none'; form-action 'self'")
		h.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, err string) {
	writeJSON(w, code, map[string]string{"error": err})
}

// ----------------------------------------------------------------- API --

func (a *App) handleClip(w http.ResponseWriter, r *http.Request) {
	id, ok := strings.CutSuffix(r.PathValue("file"), ".mp3")
	p := a.media.ClipPath(id)
	if !ok || p == "" {
		http.NotFound(w, r)
		return
	}
	if _, err := os.Stat(p); err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	// Cast receivers load media cross-origin.
	w.Header().Set("Access-Control-Allow-Origin", "*")
	http.ServeFile(w, r, p)
}

func (a *App) handleConfig(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"version":    version,
		"auth":       a.auth.Enabled,
		"iceServers": a.cfg.ICEServers,
		"chimes":     chimeNames(),
		"tts":        a.media.TTSEngine(),
		"mediaBase":  a.cfg.MediaBase,
		"secure":     isHTTPS(r),
		"user":       a.auth.User(r),
	}
	if a.pusher != nil {
		out["vapidPublicKey"] = a.pusher.PublicKey()
	}
	writeJSON(w, http.StatusOK, out)
}

type speakerView struct {
	Speaker
	Alias  string `json:"alias,omitempty"`
	Volume int    `json:"volume,omitempty"`
	Hidden bool   `json:"hidden,omitempty"`
	Label  string `json:"label"`
}

func (a *App) handleTargets(w http.ResponseWriter, r *http.Request) {
	speakers := []speakerView{}
	for _, sp := range a.disc.Speakers() {
		p := a.store.SpeakerPref(sp.ID)
		speakers = append(speakers, speakerView{Speaker: sp, Alias: p.Alias, Volume: p.Volume, Hidden: p.Hidden, Label: orDefault(p.Alias, sp.Name)})
	}
	scanning, last := a.disc.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"speakers": speakers,
		"devices":  a.hub.Presence(),
		"groups":   a.store.Groups(),
		"scan":     map[string]any{"scanning": scanning, "last": last, "enabled": a.disc.Enabled()},
	})
}

func (a *App) handleScan(w http.ResponseWriter, r *http.Request) {
	a.disc.Trigger()
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "scanning"})
}

func (a *App) handleHistory(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.store.History())
}

// handleAnnounce accepts either multipart/form-data with an "audio" file
// (push-to-talk), or JSON:
//
//	{"targets": ["all"|"group:<id>"|speaker id|name...], "text": "...",
//	 "chime": "dingdong", "volume": 40, "voice": "...", "from": "<device id>",
//	 "from_name": "Home Assistant", "wait": false}
func (a *App) handleAnnounce(w http.ResponseWriter, r *http.Request) {
	var (
		targets          []string
		text, chime      string
		voice, fromID    string
		fromName         string
		volume           int
		wait             bool
		audio            io.Reader
		closeAudio       func()
		hasText, isVoice bool
	)
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch ct {
	case "multipart/form-data":
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			errJSON(w, http.StatusBadRequest, "bad form: "+err.Error())
			return
		}
		for _, t := range r.MultipartForm.Value["targets"] {
			targets = append(targets, strings.Split(t, ",")...)
		}
		text, chime, voice = r.FormValue("text"), r.FormValue("chime"), r.FormValue("voice")
		fromID, fromName = r.FormValue("from"), r.FormValue("from_name")
		volume, _ = strconv.Atoi(r.FormValue("volume"))
		wait = r.FormValue("wait") == "true"
		if f, _, err := r.FormFile("audio"); err == nil {
			audio, closeAudio, isVoice = f, func() { f.Close() }, true
		}
	default:
		var body struct {
			Targets  []string `json:"targets"`
			Text     string   `json:"text"`
			Chime    string   `json:"chime"`
			Volume   int      `json:"volume"`
			Voice    string   `json:"voice"`
			From     string   `json:"from"`
			FromName string   `json:"from_name"`
			Wait     bool     `json:"wait"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			errJSON(w, http.StatusBadRequest, "bad JSON: "+err.Error())
			return
		}
		targets, text, chime, volume = body.Targets, body.Text, body.Chime, body.Volume
		voice, fromID, fromName, wait = body.Voice, body.From, body.FromName, body.Wait
	}
	if closeAudio != nil {
		defer closeAudio()
	}
	hasText = strings.TrimSpace(text) != ""
	if len(targets) == 0 {
		targets = []string{"all"}
	}
	if fromID != "" {
		if d, ok := a.store.Device(fromID); ok {
			fromName = d.Name
		}
	}
	if fromName == "" && a.auth.TokenAuth(r) {
		fromName = "Automation"
	}

	// Resolve first so a typo fails fast, before any audio work.
	if _, unknown := a.announcer.Resolve(targets, fromID); len(unknown) > 0 {
		errJSON(w, http.StatusBadRequest, "unknown target(s): "+strings.Join(unknown, ", "))
		return
	}

	var clip Clip
	var err error
	kind := "chime"
	switch {
	case isVoice:
		kind = "voice"
		clip, err = a.media.BuildFromReader(r.Context(), audio, chime)
	case hasText:
		kind = "tts"
		clip, err = a.media.BuildFromText(r.Context(), text, chime, voice)
	case chime != "":
		clip, err = a.media.Build(r.Context(), "", chime)
	default:
		errJSON(w, http.StatusBadRequest, "send audio, text or a chime")
		return
	}
	if err != nil {
		errJSON(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	entry, done, err := a.announcer.Announce(AnnounceRequest{
		Clip: clip, From: fromName, FromID: fromID, Kind: kind, Text: strings.TrimSpace(text),
		Chime: chime, Volume: volume, Targets: targets,
	})
	if err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if wait {
		select {
		case <-done:
		case <-time.After(clip.Duration + 2*time.Minute):
		case <-r.Context().Done():
		}
		for _, h := range a.store.History() {
			if h.ID == entry.ID {
				entry = h
			}
		}
	}
	a.hub.Broadcast(map[string]any{"t": "history", "entry": entry})
	writeJSON(w, http.StatusAccepted, entry)
}

func (a *App) handlePutGroups(w http.ResponseWriter, r *http.Request) {
	var gs []Group
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&gs); err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.SetGroups(gs); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.hub.Broadcast(map[string]any{"t": "targets-changed"})
	writeJSON(w, http.StatusOK, a.store.Groups())
}

func (a *App) handlePutSpeaker(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := a.disc.Speaker(id); !ok {
		errJSON(w, http.StatusNotFound, "unknown speaker")
		return
	}
	var p SpeakerPref
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&p); err != nil {
		errJSON(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := a.store.SetSpeakerPref(id, p); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.hub.Broadcast(map[string]any{"t": "targets-changed"})
	writeJSON(w, http.StatusOK, a.store.SpeakerPref(id))
}

func (a *App) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if a.hub.Online(id) {
		errJSON(w, http.StatusConflict, "device is online; close the app on it first")
		return
	}
	if err := a.store.DeleteDevice(id); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.hub.changed()
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := a.store.Device(id); !ok {
		errJSON(w, http.StatusNotFound, "unknown device; connect first")
		return
	}
	var sub PushSub
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&sub); err != nil || !strings.HasPrefix(sub.Endpoint, "https://") || sub.Keys.P256dh == "" || sub.Keys.Auth == "" {
		errJSON(w, http.StatusBadRequest, "invalid push subscription")
		return
	}
	if err := a.store.SetPush(id, &sub); err != nil {
		errJSON(w, http.StatusInternalServerError, err.Error())
		return
	}
	a.hub.changed()
	writeJSON(w, http.StatusOK, map[string]bool{"subscribed": true})
}

func (a *App) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	_ = a.store.SetPush(r.PathValue("id"), nil)
	a.hub.changed()
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) handlePushTest(w http.ResponseWriter, r *http.Request) {
	d, ok := a.store.Device(r.PathValue("id"))
	if !ok || d.Push == nil || a.pusher == nil {
		errJSON(w, http.StatusNotFound, "this device has no push subscription")
		return
	}
	err := a.pusher.Send(d.Push, map[string]any{"type": "test", "title": "Home Intercom", "body": "Notifications are working on " + d.Name}, time.Minute, true)
	if err == errPushGone {
		_ = a.store.SetPush(d.ID, nil)
	}
	if err != nil {
		errJSON(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"sent": true})
}
