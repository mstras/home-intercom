package main

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// RFC 8291 section 5 test vector.
func TestPushEncryptionRFC8291(t *testing.T) {
	b64 := base64.RawURLEncoding
	asPrivBytes, _ := b64.DecodeString("yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw")
	asPriv, err := ecdh.P256().NewPrivateKey(asPrivBytes)
	if err != nil {
		t.Fatal(err)
	}
	salt, _ := b64.DecodeString("DGv6ra1nlYgDCS1FRnbzlw")
	sub := &PushSub{}
	sub.Keys.P256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	sub.Keys.Auth = "BTBZMqHH6r4Tts7J_aSIgg"
	got, err := encryptPush(sub, []byte("When I grow up, I want to be a watermelon"), salt, asPriv)
	if err != nil {
		t.Fatal(err)
	}
	want := "DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPTpK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN"
	if b64.EncodeToString(got) != want {
		t.Fatalf("ciphertext mismatch\n got %s\nwant %s", b64.EncodeToString(got), want)
	}
}

func TestVAPIDJWT(t *testing.T) {
	st, _ := OpenStore(t.TempDir())
	p, err := NewPusher(st, "mailto:test@example.com")
	if err != nil {
		t.Fatal(err)
	}
	jwt, err := p.vapidJWT("https://fcm.googleapis.com/fcm/send/abc")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("jwt parts = %d", len(parts))
	}
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	if !strings.Contains(string(claims), `"aud":"https://fcm.googleapis.com"`) {
		t.Errorf("claims = %s", claims)
	}
	if sig, _ := base64.RawURLEncoding.DecodeString(parts[2]); len(sig) != 64 {
		t.Errorf("signature length %d", len(sig))
	}
	// Key persists across restarts.
	p2, _ := NewPusher(st, "")
	if p2.PublicKey() != p.PublicKey() || len(p.pub) != 65 {
		t.Error("VAPID key not persisted")
	}
}

func TestCastMessageRoundTrip(t *testing.T) {
	in := castMessage{Source: "sender-0", Destination: "receiver-0", Namespace: castNSReceiver, Payload: strings.Repeat("x", 300)}
	out, err := decodeCastMessage(encodeCastMessage(in))
	if err != nil || out != in {
		t.Fatalf("round trip: %v %+v", err, out)
	}
}

// fakeCast is a minimal Cast device: a TLS server that speaks enough of the
// receiver and media namespaces for castPlay.
func fakeCast(t *testing.T) (ip string, port int, log func() []map[string]any) {
	t.Helper()
	cert, err := loadOrCreateCert("", "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var mu sync.Mutex
	var got []map[string]any
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		volume := 0.3
		write := func(src, dst, ns string, p map[string]any) {
			b, _ := json.Marshal(p)
			msg := encodeCastMessage(castMessage{Source: src, Destination: dst, Namespace: ns, Payload: string(b)})
			_, _ = conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(msg))), msg...))
		}
		status := func(id any, app bool) map[string]any {
			st := map[string]any{"volume": map[string]any{"level": volume, "muted": false}}
			if app {
				st["applications"] = []any{map[string]any{"appId": castDefaultMediaReceiver, "transportId": "t-1", "sessionId": "s-1"}}
			}
			return map[string]any{"type": "RECEIVER_STATUS", "requestId": id, "status": st}
		}
		var hdr [4]byte
		for {
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				return
			}
			buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			m, _ := decodeCastMessage(buf)
			var p map[string]any
			_ = json.Unmarshal([]byte(m.Payload), &p)
			p["_ns"], p["_dst"] = m.Namespace, m.Destination
			mu.Lock()
			got = append(got, p)
			mu.Unlock()
			id := p["requestId"]
			switch p["type"] {
			case "GET_STATUS":
				write("receiver-0", m.Source, castNSReceiver, status(id, false))
			case "SET_VOLUME":
				volume = p["volume"].(map[string]any)["level"].(float64)
				write("receiver-0", m.Source, castNSReceiver, status(id, false))
			case "LAUNCH":
				write("receiver-0", m.Source, castNSReceiver, status(id, true))
			case "STOP":
				write("receiver-0", m.Source, castNSReceiver, status(id, false))
			case "LOAD":
				write("t-1", m.Source, castNSMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": id, "status": []any{map[string]any{"playerState": "BUFFERING"}}})
				go func() {
					time.Sleep(100 * time.Millisecond)
					write("t-1", m.Source, castNSMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": 0, "status": []any{map[string]any{"playerState": "PLAYING"}}})
					time.Sleep(200 * time.Millisecond)
					write("t-1", m.Source, castNSMedia, map[string]any{"type": "MEDIA_STATUS", "requestId": 0, "status": []any{map[string]any{"playerState": "IDLE", "idleReason": "FINISHED"}}})
				}()
			}
		}
	}()
	addr := ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port, func() []map[string]any { mu.Lock(); defer mu.Unlock(); return append([]map[string]any(nil), got...) }
}

func TestCastPlay(t *testing.T) {
	ip, port, log := fakeCast(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	start := time.Now()
	err := castPlay(ctx, Speaker{IP: ip, Port: port}, "http://10.0.0.5:8090/clips/abc.mp3", "Intercom", 60, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 3*time.Second {
		t.Error("castPlay did not return when playback finished")
	}
	var types []string
	var lastVol float64
	var loadURL string
	for _, m := range log() {
		types = append(types, m["type"].(string))
		if m["type"] == "SET_VOLUME" {
			lastVol = m["volume"].(map[string]any)["level"].(float64)
		}
		if m["type"] == "LOAD" {
			loadURL = m["media"].(map[string]any)["contentId"].(string)
			if m["_dst"] != "t-1" {
				t.Errorf("LOAD sent to %v, want transport t-1", m["_dst"])
			}
		}
	}
	want := "CONNECT GET_STATUS SET_VOLUME LAUNCH CONNECT LOAD STOP SET_VOLUME"
	if strings.Join(types, " ") != want {
		t.Errorf("message sequence\n got %s\nwant %s", strings.Join(types, " "), want)
	}
	if lastVol != 0.3 {
		t.Errorf("volume not restored: %v", lastVol)
	}
	if loadURL != "http://10.0.0.5:8090/clips/abc.mp3" {
		t.Errorf("load url %q", loadURL)
	}
}

func TestUPnPPlay(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	state, volume := "PLAYING", "20"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action := strings.Trim(strings.SplitN(r.Header.Get("SOAPACTION"), "#", 2)[1], `"`)
		body, _ := io.ReadAll(r.Body)
		args := parseSOAPResponse(body)
		mu.Lock()
		defer mu.Unlock()
		resp := ""
		switch action {
		case "GetMediaInfo":
			resp = "<CurrentURI>x-rincon-queue:old</CurrentURI><CurrentURIMetaData></CurrentURIMetaData>"
		case "GetTransportInfo":
			resp = "<CurrentTransportState>" + state + "</CurrentTransportState>"
			if strings.HasPrefix(state, "CLIP") {
				state = "STOPPED" // clip finished
			}
		case "GetVolume":
			resp = "<CurrentVolume>" + volume + "</CurrentVolume>"
		case "SetVolume":
			volume = args["DesiredVolume"]
			calls = append(calls, "SetVolume="+volume)
		case "SetAVTransportURI":
			calls = append(calls, "SetURI="+args["CurrentURI"])
			if strings.Contains(args["CurrentURI"], "clips") {
				if !strings.Contains(args["CurrentURIMetaData"], "DIDL-Lite") {
					t.Error("missing DIDL metadata")
				}
				state = "CLIP"
			}
		case "Play":
			calls = append(calls, "Play")
		}
		w.Header().Set("Content-Type", "text/xml")
		io.WriteString(w, `<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><u:`+action+`Response>`+resp+`</u:`+action+`Response></s:Body></s:Envelope>`)
	}))
	defer srv.Close()
	sp := Speaker{AVTransport: srv.URL + "/av", Rendering: srv.URL + "/rc"}
	if err := upnpPlay(context.Background(), sp, "http://10.0.0.5/clips/x.mp3", "Intercom", 45, 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(calls, " ")
	want := "SetVolume=45 SetURI=http://10.0.0.5/clips/x.mp3 Play SetVolume=20 SetURI=x-rincon-queue:old Play"
	if got != want {
		t.Errorf("calls\n got %s\nwant %s", got, want)
	}
}

func TestSonosDescription(t *testing.T) {
	raw := `<?xml version="1.0"?><root xmlns="urn:schemas-upnp-org:device-1-0"><device>
<deviceType>urn:schemas-upnp-org:device:ZonePlayer:1</deviceType>
<friendlyName>192.168.50.40 - Kitchen - RINCON_48A6B8000001</friendlyName>
<manufacturer>Sonos, Inc.</manufacturer><modelName>Sonos One</modelName>
<UDN>uuid:RINCON_48A6B800000101400</UDN>
<deviceList><device><deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
<UDN>uuid:RINCON_48A6B800000101400_MR</UDN><serviceList>
<service><serviceType>urn:schemas-upnp-org:service:RenderingControl:1</serviceType><controlURL>/MediaRenderer/RenderingControl/Control</controlURL></service>
<service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>/MediaRenderer/AVTransport/Control</controlURL></service>
</serviceList></device></deviceList></device></root>`
	var d upnpDesc
	if err := xml.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	s := speakerFromDesc(&d, "http://192.168.50.40:1400/xml/device_description.xml", "")
	if s == nil {
		t.Fatal("nil speaker")
	}
	if s.Kind != "sonos" || s.Name != "Kitchen" || s.SonosPlayer != "RINCON_48A6B800000101400" {
		t.Errorf("speaker = %+v", s)
	}
	if s.AVTransport != "http://192.168.50.40:1400/MediaRenderer/AVTransport/Control" {
		t.Errorf("av = %s", s.AVTransport)
	}
}

func testApp(t *testing.T) *App {
	t.Helper()
	t.Setenv("INTERCOM_PASSWORD", "")
	app, err := newApp(config{ConfigDir: t.TempDir(), MediaBase: "http://127.0.0.1:1", ICEServers: []byte("[]")})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

func TestResolveTargets(t *testing.T) {
	app := testApp(t)
	app.disc.Add(Speaker{ID: "cast:k", Name: "Kitchen speaker", Kind: "cast"})
	app.disc.Add(Speaker{ID: "cast:grp", Name: "Downstairs group", Kind: "cast", IsGroup: true})
	app.disc.Add(Speaker{ID: "upnp:o", Name: "Office", Kind: "sonos"})
	_ = app.store.TouchDevice("phone-aaaaaaaa", "Michael's iPhone", "ios", false, false)
	_ = app.store.TouchDevice("tablet-bbbbbbbb", "Kitchen iPad", "ios", true, true)
	_ = app.store.SetSpeakerPref("cast:k", SpeakerPref{Alias: "Kitchen"})
	_ = app.store.SetGroups([]Group{{Name: "Downstairs", Members: []string{"cast:k", "device:tablet-bbbbbbbb"}}})

	r, unknown := app.announcer.Resolve([]string{"all"}, "phone-aaaaaaaa")
	if len(unknown) > 0 || len(r.speakers) != 2 || len(r.devices) != 1 {
		t.Errorf("all: %d speakers %d devices %v (cast groups and the sender must be skipped)", len(r.speakers), len(r.devices), unknown)
	}
	r, unknown = app.announcer.Resolve([]string{"downstairs", "office"}, "")
	if len(unknown) > 0 || len(r.speakers) != 2 || len(r.devices) != 1 {
		t.Errorf("by name: %+v %v", r, unknown)
	}
	r, _ = app.announcer.Resolve([]string{"Kitchen", "cast:grp"}, "")
	if len(r.speakers) != 2 {
		t.Errorf("alias + explicit group: %+v", r.speakers)
	}
	if _, unknown = app.announcer.Resolve([]string{"Garage"}, ""); len(unknown) != 1 {
		t.Errorf("unknown target not reported")
	}
}

func TestMediaBuild(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	m, err := NewMedia(t.TempDir(), TTSConfig{})
	if err != nil {
		t.Fatal(err)
	}
	m.PrepareChimes(context.Background())
	c, err := m.Build(context.Background(), "", "dingdong")
	if err != nil {
		t.Fatal(err)
	}
	if c.Duration < 2*time.Second || c.Duration > 4*time.Second {
		t.Errorf("chime duration %v", c.Duration)
	}
	// A 1-second "recording" with a chime in front.
	voice := filepath.Join(t.TempDir(), "voice.webm")
	if out, err := exec.Command("ffmpeg", "-loglevel", "error", "-f", "lavfi", "-i", "sine=f=300:d=1", "-c:a", "libopus", voice).CombinedOutput(); err != nil {
		t.Skipf("cannot make opus test input: %v %s", err, out)
	}
	f, _ := exec.Command("cat", voice).Output()
	c2, err := m.BuildFromReader(context.Background(), bytes.NewReader(f), "chime")
	if err != nil {
		t.Fatal(err)
	}
	if c2.Duration < 2*time.Second {
		t.Errorf("voice+chime duration %v", c2.Duration)
	}
	if m.ClipPath(c2.ID) == "" || m.ClipPath("../etc/passwd") != "" {
		t.Error("ClipPath validation")
	}
}

// wsClient is a test helper around the client side of the WebSocket code.
type wsClient struct {
	t  *testing.T
	ws *WSConn
}

func dialHub(t *testing.T, srv *httptest.Server, id, name string, autoAnswer bool) *wsClient {
	t.Helper()
	ws, err := wsDial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws?device="+id, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &wsClient{t, ws}
	c.send(map[string]any{"t": "hello", "name": name, "autoAnswer": autoAnswer, "platform": "test"})
	c.expect("welcome")
	return c
}

func (c *wsClient) send(v any) {
	b, _ := json.Marshal(v)
	if err := c.ws.WriteText(b); err != nil {
		c.t.Fatal(err)
	}
}

// expect reads until a message of the given type arrives (skipping presence etc).
func (c *wsClient) expect(typ string) map[string]any {
	c.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_ = c.ws.SetReadDeadline(deadline)
		_, data, err := c.ws.Read()
		if err != nil {
			c.t.Fatalf("waiting for %s: %v", typ, err)
		}
		var m map[string]any
		_ = json.Unmarshal(data, &m)
		if m["t"] == typ {
			return m
		}
	}
}

func TestCallFlowOverWebSocket(t *testing.T) {
	app := testApp(t)
	srv := httptest.NewServer(app.routes())
	defer srv.Close()

	a := dialHub(t, srv, "device-aaaaaaaa", "Phone A", false)
	b := dialHub(t, srv, "device-bbbbbbbb", "Kitchen station", true)

	a.send(map[string]any{"t": "call", "to": "device-bbbbbbbb", "callId": "call-12345678"})
	a.expect("ringing")
	ring := b.expect("ring")
	if ring["fromName"] != "Phone A" || ring["dropIn"] != true {
		t.Errorf("ring = %v", ring)
	}
	b.send(map[string]any{"t": "accept", "callId": "call-12345678"})
	a.expect("accepted")

	a.send(map[string]any{"t": "signal", "callId": "call-12345678", "data": map[string]any{"sdp": "v=0 offer"}})
	sig := b.expect("signal")
	if sig["data"].(map[string]any)["sdp"] != "v=0 offer" {
		t.Errorf("signal = %v", sig)
	}
	// A third device can't inject signals into someone else's call.
	c := dialHub(t, srv, "device-cccccccc", "Intruder", false)
	c.send(map[string]any{"t": "call", "to": "device-bbbbbbbb", "callId": "call-87654321"})
	if f := c.expect("call-failed"); f["reason"] != "busy" {
		t.Errorf("expected busy, got %v", f)
	}

	b.send(map[string]any{"t": "hangup", "callId": "call-12345678"})
	if e := a.expect("call-ended"); e["reason"] != "hangup" {
		t.Errorf("end = %v", e)
	}
}

func TestAnnounceChimeToDevice(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	app := testApp(t)
	app.media.PrepareChimes(context.Background())
	srv := httptest.NewServer(app.routes())
	defer srv.Close()
	st := dialHub(t, srv, "station-12345678", "Kitchen iPad", true)

	body, _ := json.Marshal(map[string]any{"targets": []string{"Kitchen iPad"}, "chime": "doorbell", "from_name": "Front door"})
	resp, err := http.Post(srv.URL+"/api/announce", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("announce = %d %s", resp.StatusCode, b)
	}
	m := st.expect("announce")
	clip := m["clip"].(string)
	if m["from"] != "Front door" || !strings.HasPrefix(clip, "/clips/") {
		t.Errorf("announce msg = %v", m)
	}
	r2, err := http.Get(srv.URL + clip)
	if err != nil || r2.StatusCode != 200 || r2.Header.Get("Content-Type") != "audio/mpeg" {
		t.Fatalf("clip fetch: %v %v", err, r2.Status)
	}
	// Multipart upload path with an unknown target fails fast.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("targets", "Garage")
	fw, _ := mw.CreateFormFile("audio", "a.webm")
	fw.Write(make([]byte, 500))
	mw.Close()
	r3, _ := http.Post(srv.URL+"/api/announce", mw.FormDataContentType(), &buf)
	if r3.StatusCode != http.StatusBadRequest {
		t.Errorf("unknown target = %d", r3.StatusCode)
	}
}

func TestAPITokenAndCSRF(t *testing.T) {
	t.Setenv("INTERCOM_PASSWORD", "pw")
	t.Setenv("API_TOKEN", "tok-123")
	app, err := newApp(config{ConfigDir: t.TempDir(), MediaBase: "http://x", ICEServers: []byte("[]")})
	if err != nil {
		t.Fatal(err)
	}
	h := app.routes()
	req := httptest.NewRequest("GET", "/api/targets", nil)
	req.Header.Set("Authorization", "Bearer tok-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("token auth = %d", rec.Code)
	}
	req = httptest.NewRequest("GET", "/api/targets", nil)
	req.Header.Set("Authorization", "Bearer nope")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Errorf("bad token = %d", rec.Code)
	}
	// Signed-in browser, cross-site PUT: rejected.
	cookie := &http.Cookie{Name: sessionCookie, Value: app.auth.newToken(time.Hour)}
	req = httptest.NewRequest("PUT", "/api/groups", strings.NewReader("[]"))
	req.AddCookie(cookie)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site PUT = %d", rec.Code)
	}
}

func TestStaticSpeakers(t *testing.T) {
	desc := `<?xml version="1.0"?><root><device><friendlyName>10.0.0.9 - Garage - RINCON_X</friendlyName><manufacturer>Sonos, Inc.</manufacturer>
<UDN>uuid:RINCON_X01400</UDN><serviceList><service><serviceType>urn:schemas-upnp-org:service:AVTransport:1</serviceType><controlURL>/AV</controlURL></service></serviceList></device></root>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, desc) }))
	defer srv.Close()

	if _, err := ParseStaticSpeakers(`[{"kind":"cast"}]`); err == nil {
		t.Error("cast without ip accepted")
	}
	if _, err := ParseStaticSpeakers(`[{"kind":"zigbee","ip":"1.2.3.4"}]`); err == nil {
		t.Error("unknown kind accepted")
	}
	list, err := ParseStaticSpeakers(`[{"kind":"cast","name":"Patio","ip":"10.0.0.8"},{"kind":"upnp","location":"` + srv.URL + `/desc.xml","name":"Garage Sonos"}]`)
	if err != nil {
		t.Fatal(err)
	}
	d := NewDiscovery(0) // discovery off: static speakers still load
	d.SetStatic(list)
	d.Run(context.Background())
	sp := d.Speakers()
	if len(sp) != 2 {
		t.Fatalf("speakers = %+v", sp)
	}
	if sp[0].Name != "Garage Sonos" || sp[0].Kind != "sonos" || sp[0].AVTransport != srv.URL+"/AV" {
		t.Errorf("upnp static = %+v", sp[0])
	}
	if sp[1].Name != "Patio" || sp[1].Port != 8009 || sp[1].ID != "cast:static:10.0.0.8:8009" {
		t.Errorf("cast static = %+v", sp[1])
	}
}
