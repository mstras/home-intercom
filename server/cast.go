package main

// Minimal Google Cast v2 sender: enough to launch the Default Media
// Receiver, play one audio URL, wait for it to finish and put the volume
// back. The CastMessage protobuf has six fields, so it is encoded by hand
// instead of pulling in a protobuf dependency.

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"time"
)

const (
	castNSConnection = "urn:x-cast:com.google.cast.tp.connection"
	castNSHeartbeat  = "urn:x-cast:com.google.cast.tp.heartbeat"
	castNSReceiver   = "urn:x-cast:com.google.cast.receiver"
	castNSMedia      = "urn:x-cast:com.google.cast.media"

	castDefaultMediaReceiver = "CC1AD845"
	castSender               = "sender-intercom"
	castReceiver             = "receiver-0"
)

type castMessage struct {
	Source, Destination, Namespace, Payload string
}

// encodeCastMessage serialises a CastMessage (protocol CASTV2_1_0, STRING payload).
func encodeCastMessage(m castMessage) []byte {
	var b []byte
	b = append(b, 0x08, 0x00) // 1: protocol_version = 0
	str := func(tag byte, s string) {
		b = append(b, tag)
		b = binary.AppendUvarint(b, uint64(len(s)))
		b = append(b, s...)
	}
	str(0x12, m.Source)       // 2: source_id
	str(0x1a, m.Destination)  // 3: destination_id
	str(0x22, m.Namespace)    // 4: namespace
	b = append(b, 0x28, 0x00) // 5: payload_type = STRING
	str(0x32, m.Payload)      // 6: payload_utf8
	return b
}

func decodeCastMessage(b []byte) (castMessage, error) {
	var m castMessage
	for len(b) > 0 {
		key, n := binary.Uvarint(b)
		if n <= 0 {
			return m, errors.New("cast: bad field key")
		}
		b = b[n:]
		field, wire := key>>3, key&7
		switch wire {
		case 0:
			_, n := binary.Uvarint(b)
			if n <= 0 {
				return m, errors.New("cast: bad varint")
			}
			b = b[n:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || uint64(len(b)-n) < l {
				return m, errors.New("cast: bad length")
			}
			v := string(b[n : n+int(l)])
			b = b[n+int(l):]
			switch field {
			case 2:
				m.Source = v
			case 3:
				m.Destination = v
			case 4:
				m.Namespace = v
			case 6:
				m.Payload = v
			}
		default:
			return m, fmt.Errorf("cast: unsupported wire type %d", wire)
		}
	}
	return m, nil
}

type castConn struct {
	conn  net.Conn
	reqID int

	mu      sync.Mutex
	waiters map[int]chan map[string]any
	media   chan map[string]any // MEDIA_STATUS broadcasts
	err     error
	done    chan struct{}
}

func castDial(ctx context.Context, ip string, port int) (*castConn, error) {
	d := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 5 * time.Second},
		// Cast devices present self-signed certificates.
		Config: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
	}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
	if err != nil {
		return nil, err
	}
	c := &castConn{conn: conn, waiters: map[int]chan map[string]any{}, media: make(chan map[string]any, 16), done: make(chan struct{})}
	go c.readLoop()
	if err := c.send(castReceiver, castNSConnection, map[string]any{"type": "CONNECT"}); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *castConn) Close() { c.conn.Close() }

func (c *castConn) send(dest, ns string, payload map[string]any) error {
	p, _ := json.Marshal(payload)
	msg := encodeCastMessage(castMessage{Source: castSender, Destination: dest, Namespace: ns, Payload: string(p)})
	frame := binary.BigEndian.AppendUint32(nil, uint32(len(msg)))
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := c.conn.Write(append(frame, msg...))
	return err
}

// request sends a message with a requestId and waits for the matching reply.
func (c *castConn) request(ctx context.Context, dest, ns string, payload map[string]any) (map[string]any, error) {
	c.mu.Lock()
	c.reqID++
	id := c.reqID
	ch := make(chan map[string]any, 1)
	c.waiters[id] = ch
	c.mu.Unlock()
	defer func() { c.mu.Lock(); delete(c.waiters, id); c.mu.Unlock() }()

	payload["requestId"] = id
	if err := c.send(dest, ns, payload); err != nil {
		return nil, err
	}
	select {
	case r := <-ch:
		if t, _ := r["type"].(string); t == "LAUNCH_ERROR" || t == "LOAD_FAILED" || t == "INVALID_REQUEST" || t == "LOAD_CANCELLED" {
			return r, fmt.Errorf("cast: %s %v", t, r["reason"])
		}
		return r, nil
	case <-c.done:
		return nil, c.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *castConn) readLoop() {
	defer close(c.done)
	var hdr [4]byte
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		if _, err := io.ReadFull(c.conn, hdr[:]); err != nil {
			c.err = err
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n > 1<<20 {
			c.err = errors.New("cast: oversized message")
			return
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(c.conn, buf); err != nil {
			c.err = err
			return
		}
		m, err := decodeCastMessage(buf)
		if err != nil {
			continue
		}
		var p map[string]any
		if json.Unmarshal([]byte(m.Payload), &p) != nil {
			continue
		}
		typ, _ := p["type"].(string)
		if m.Namespace == castNSHeartbeat && typ == "PING" {
			_ = c.send(m.Source, castNSHeartbeat, map[string]any{"type": "PONG"})
			continue
		}
		if id, ok := p["requestId"].(float64); ok && id > 0 {
			c.mu.Lock()
			ch := c.waiters[int(id)]
			c.mu.Unlock()
			if ch != nil {
				select {
				case ch <- p:
				default:
				}
			}
		}
		if m.Namespace == castNSMedia && typ == "MEDIA_STATUS" {
			select {
			case c.media <- p:
			default:
			}
		}
	}
}

type castStatus struct {
	Volume   float64
	Muted    bool
	AppID    string
	Session  string
	Idle     bool // only the backdrop / nothing is running
	DispName string
}

func parseReceiverStatus(p map[string]any) castStatus {
	var s castStatus
	st, _ := p["status"].(map[string]any)
	if vol, ok := st["volume"].(map[string]any); ok {
		s.Volume, _ = vol["level"].(float64)
		s.Muted, _ = vol["muted"].(bool)
	}
	s.Idle = true
	apps, _ := st["applications"].([]any)
	for _, a := range apps {
		app, _ := a.(map[string]any)
		s.AppID, _ = app["appId"].(string)
		s.Session, _ = app["sessionId"].(string)
		s.DispName, _ = app["displayName"].(string)
		if idle, _ := app["isIdleScreen"].(bool); !idle {
			s.Idle = false
		}
	}
	return s
}

// castPlay plays url on a Cast device (or Cast group) and blocks until it
// finishes. volume is 0-100; 0 leaves the volume alone. The previous volume
// is restored afterwards. Whatever was casting before is stopped: Cast has no
// way to duck or resume another app's session.
func castPlay(ctx context.Context, sp Speaker, mediaURL string, title string, volume int, duration time.Duration) error {
	c, err := castDial(ctx, sp.IP, sp.Port)
	if err != nil {
		return err
	}
	defer c.Close()

	r, err := c.request(ctx, castReceiver, castNSReceiver, map[string]any{"type": "GET_STATUS"})
	if err != nil {
		return fmt.Errorf("status: %w", err)
	}
	before := parseReceiverStatus(r)

	if volume > 0 {
		lvl := float64(volume) / 100
		if _, err := c.request(ctx, castReceiver, castNSReceiver, map[string]any{
			"type": "SET_VOLUME", "volume": map[string]any{"level": lvl, "muted": false},
		}); err != nil {
			return fmt.Errorf("set volume: %w", err)
		}
		defer func() {
			rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = c.request(rctx, castReceiver, castNSReceiver, map[string]any{
				"type": "SET_VOLUME", "volume": map[string]any{"level": before.Volume, "muted": before.Muted},
			})
		}()
	}

	r, err = c.request(ctx, castReceiver, castNSReceiver, map[string]any{"type": "LAUNCH", "appId": castDefaultMediaReceiver})
	if err != nil {
		return fmt.Errorf("launch: %w", err)
	}
	var transport, session string
	st, _ := r["status"].(map[string]any)
	apps, _ := st["applications"].([]any)
	for _, a := range apps {
		app, _ := a.(map[string]any)
		if id, _ := app["appId"].(string); id == castDefaultMediaReceiver {
			transport, _ = app["transportId"].(string)
			session, _ = app["sessionId"].(string)
		}
	}
	if transport == "" {
		return errors.New("launch: no transport id")
	}
	if err := c.send(transport, castNSConnection, map[string]any{"type": "CONNECT"}); err != nil {
		return err
	}
	_, err = c.request(ctx, transport, castNSMedia, map[string]any{
		"type":     "LOAD",
		"autoplay": true,
		"media": map[string]any{
			"contentId":   mediaURL,
			"contentType": "audio/mpeg",
			"streamType":  "BUFFERED",
			"metadata":    map[string]any{"metadataType": 0, "title": title},
		},
	})
	if err != nil {
		return fmt.Errorf("load: %w", err)
	}

	// Wait for the clip to finish (IDLE/FINISHED) or for its length plus slack.
	deadline := time.NewTimer(duration + 8*time.Second)
	defer deadline.Stop()
	started := false
wait:
	for {
		select {
		case p := <-c.media:
			sts, _ := p["status"].([]any)
			for _, s := range sts {
				m, _ := s.(map[string]any)
				state, _ := m["playerState"].(string)
				if state == "PLAYING" || state == "BUFFERING" {
					started = true
				}
				if state == "IDLE" && started {
					break wait
				}
			}
		case <-deadline.C:
			break wait
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if session != "" {
		sctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		_, _ = c.request(sctx, castReceiver, castNSReceiver, map[string]any{"type": "STOP", "sessionId": session})
	}
	return nil
}
