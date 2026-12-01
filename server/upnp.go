package main

// Playback on UPnP/DLNA renderers (AVTransport + RenderingControl) and on
// Sonos. Sonos S2 speakers get the local "audioClip" API, which plays the
// clip on top of whatever is playing, ducks it, and resumes afterwards. If
// that fails (S1 hardware, older firmware) Sonos falls back to plain UPnP.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

var upnpClient = &http.Client{Timeout: 6 * time.Second}

func soapCall(ctx context.Context, controlURL, service, action string, args [][2]string) (map[string]string, error) {
	var body strings.Builder
	body.WriteString(`<?xml version="1.0" encoding="utf-8"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>`)
	fmt.Fprintf(&body, `<u:%s xmlns:u="%s">`, action, service)
	for _, a := range args {
		fmt.Fprintf(&body, "<%s>%s</%s>", a[0], html.EscapeString(a[1]), a[0])
	}
	fmt.Fprintf(&body, `</u:%s></s:Body></s:Envelope>`, action)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, controlURL, strings.NewReader(body.String()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPACTION", fmt.Sprintf(`"%s#%s"`, service, action))
	resp, err := upnpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		code := ""
		if i := bytes.Index(raw, []byte("<errorCode>")); i >= 0 {
			rest := raw[i+11:]
			if j := bytes.IndexByte(rest, '<'); j >= 0 {
				code = string(rest[:j])
			}
		}
		return nil, fmt.Errorf("%s: HTTP %d (UPnP error %s)", action, resp.StatusCode, code)
	}
	return parseSOAPResponse(raw), nil
}

// parseSOAPResponse returns the leaf elements of the response body.
func parseSOAPResponse(raw []byte) map[string]string {
	out := map[string]string{}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	var cur string
	for {
		tok, err := dec.Token()
		if err != nil {
			return out
		}
		switch t := tok.(type) {
		case xml.StartElement:
			cur = t.Name.Local
		case xml.CharData:
			if cur != "" {
				out[cur] += string(t)
			}
		case xml.EndElement:
			cur = ""
		}
	}
}

const (
	svcAVTransport = "urn:schemas-upnp-org:service:AVTransport:1"
	svcRendering   = "urn:schemas-upnp-org:service:RenderingControl:1"
)

func didlFor(mediaURL, title string) string {
	return `<DIDL-Lite xmlns="urn:schemas-upnp-org:metadata-1-0/DIDL-Lite/" xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:upnp="urn:schemas-upnp-org:metadata-1-0/upnp/">` +
		`<item id="intercom" parentID="0" restricted="1"><dc:title>` + html.EscapeString(title) + `</dc:title>` +
		`<upnp:class>object.item.audioItem.musicTrack</upnp:class>` +
		`<res protocolInfo="http-get:*:audio/mpeg:*">` + html.EscapeString(mediaURL) + `</res></item></DIDL-Lite>`
}

// upnpPlay plays a clip on a UPnP renderer, then restores the previous
// source and volume on a best-effort basis.
func upnpPlay(ctx context.Context, sp Speaker, mediaURL, title string, volume int, duration time.Duration) error {
	inst := [2]string{"InstanceID", "0"}

	// Snapshot what was playing so it can be put back.
	var prevURI, prevMeta, prevState string
	if mi, err := soapCall(ctx, sp.AVTransport, svcAVTransport, "GetMediaInfo", [][2]string{inst}); err == nil {
		prevURI, prevMeta = mi["CurrentURI"], mi["CurrentURIMetaData"]
	}
	if ti, err := soapCall(ctx, sp.AVTransport, svcAVTransport, "GetTransportInfo", [][2]string{inst}); err == nil {
		prevState = ti["CurrentTransportState"]
	}

	prevVol := -1
	if volume > 0 && sp.Rendering != "" {
		if r, err := soapCall(ctx, sp.Rendering, svcRendering, "GetVolume", [][2]string{inst, {"Channel", "Master"}}); err == nil {
			prevVol, _ = strconv.Atoi(strings.TrimSpace(r["CurrentVolume"]))
		}
		if _, err := soapCall(ctx, sp.Rendering, svcRendering, "SetVolume", [][2]string{inst, {"Channel", "Master"}, {"DesiredVolume", strconv.Itoa(volume)}}); err != nil {
			prevVol = -1
		}
	}

	if _, err := soapCall(ctx, sp.AVTransport, svcAVTransport, "SetAVTransportURI", [][2]string{inst, {"CurrentURI", mediaURL}, {"CurrentURIMetaData", didlFor(mediaURL, title)}}); err != nil {
		return err
	}
	if _, err := soapCall(ctx, sp.AVTransport, svcAVTransport, "Play", [][2]string{inst, {"Speed", "1"}}); err != nil {
		return err
	}

	// Wait until the renderer stops, or the clip length plus slack.
	deadline := time.Now().Add(duration + 6*time.Second)
	time.Sleep(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ti, err := soapCall(ctx, sp.AVTransport, svcAVTransport, "GetTransportInfo", [][2]string{inst})
		if err == nil {
			if s := ti["CurrentTransportState"]; s == "STOPPED" || s == "NO_MEDIA_PRESENT" {
				break
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(700 * time.Millisecond):
		}
	}

	rctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if prevVol >= 0 {
		_, _ = soapCall(rctx, sp.Rendering, svcRendering, "SetVolume", [][2]string{inst, {"Channel", "Master"}, {"DesiredVolume", strconv.Itoa(prevVol)}})
	}
	if prevURI != "" && prevURI != mediaURL {
		if _, err := soapCall(rctx, sp.AVTransport, svcAVTransport, "SetAVTransportURI", [][2]string{inst, {"CurrentURI", prevURI}, {"CurrentURIMetaData", prevMeta}}); err == nil && prevState == "PLAYING" {
			_, _ = soapCall(rctx, sp.AVTransport, svcAVTransport, "Play", [][2]string{inst, {"Speed", "1"}})
		}
	}
	return nil
}

// sonosAPIKey is the public key Sonos' own apps (and Home Assistant) use for
// the local control API.
const sonosAPIKey = "123e4567-e89b-12d3-a456-426655440000"

// sonosClip plays a clip with the S2 audioClip API. Sonos mixes it over the
// current audio and resumes on its own, so no snapshot/restore is needed.
func sonosClip(ctx context.Context, sp Speaker, mediaURL string, volume int, duration time.Duration) error {
	if sp.SonosPlayer == "" {
		return errors.New("no Sonos player id")
	}
	h := http.Header{}
	h.Set("X-Sonos-Api-Key", sonosAPIKey)
	h.Set("Sec-WebSocket-Protocol", "v1.api.smartspeaker.audio")
	dctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	ws, err := wsDial(dctx, "wss://"+sp.IP+":1443/websocket/api", h, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec
	if err != nil {
		return fmt.Errorf("sonos websocket: %w", err)
	}
	defer ws.Close()

	body := map[string]any{
		"name": "Intercom", "appId": "com.strasserco.intercom",
		"streamUrl": mediaURL, "clipType": "CUSTOM", "priority": "HIGH",
	}
	if volume > 0 {
		body["volume"] = volume
	}
	msg, _ := json.Marshal([]any{
		map[string]any{"namespace": "audioClip:1", "command": "loadAudioClip", "playerId": sp.SonosPlayer, "cmdId": "1"},
		body,
	})
	if err := ws.WriteText(msg); err != nil {
		return err
	}
	_ = ws.SetReadDeadline(time.Now().Add(6 * time.Second))
	for {
		_, data, err := ws.Read()
		if err != nil {
			return fmt.Errorf("sonos: %w", err)
		}
		var resp []map[string]any
		if json.Unmarshal(data, &resp) != nil || len(resp) == 0 {
			continue
		}
		if r, _ := resp[0]["response"].(string); r != "loadAudioClip" {
			continue
		}
		if ok, _ := resp[0]["success"].(bool); !ok {
			reason := ""
			if len(resp) > 1 {
				b, _ := json.Marshal(resp[1])
				reason = string(b)
			}
			return fmt.Errorf("sonos audioClip refused: %s", reason)
		}
		break
	}
	// The clip plays asynchronously; hold the slot for its length so a
	// second announcement doesn't stomp on it.
	select {
	case <-time.After(duration + time.Second):
	case <-ctx.Done():
	}
	return nil
}
