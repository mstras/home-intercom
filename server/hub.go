package main

// Realtime hub. Every phone, tablet and room station keeps one WebSocket
// open. The hub tracks who is online, routes calls (ring / accept /
// decline / hang up), relays WebRTC offers, answers and ICE candidates
// between the two ends of a call, and delivers announcements to devices.
// Audio for calls never touches the server: it flows peer to peer.

import (
	"encoding/json"
	"log"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"
)

const (
	ringTimeout     = 40 * time.Second
	reconnectGrace  = 30 * time.Second
	wsPingInterval  = 25 * time.Second
	wsReadTimeout   = 70 * time.Second
	clientSendQueue = 64
)

var deviceIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

type hubClient struct {
	id   string
	conn *WSConn
	send chan []byte
	once sync.Once
}

func (c *hubClient) close() {
	c.once.Do(func() { close(c.send); c.conn.Close() })
}

type Call struct {
	ID        string    `json:"id"`
	From      string    `json:"from"`
	To        string    `json:"to"`
	State     string    `json:"state"` // ringing | active
	Started   time.Time `json:"started"`
	Pushed    bool      `json:"-"`
	goneSince map[string]time.Time
}

type Hub struct {
	store  *Store
	pusher *Pusher

	mu      sync.Mutex
	clients map[string]*hubClient
	calls   map[string]*Call

	// OnChange is called when presence or call state changes.
	OnChange func()
}

func NewHub(store *Store, pusher *Pusher) *Hub {
	return &Hub{store: store, pusher: pusher, clients: map[string]*hubClient{}, calls: map[string]*Call{}}
}

type wsMsg struct {
	T          string          `json:"t"`
	To         string          `json:"to,omitempty"`
	CallID     string          `json:"callId,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
	Name       string          `json:"name,omitempty"`
	Station    bool            `json:"station,omitempty"`
	AutoAnswer bool            `json:"autoAnswer,omitempty"`
	Platform   string          `json:"platform,omitempty"`
}

func (h *Hub) Online(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.clients[id] != nil
}

func (h *Hub) busyLocked(id string) bool {
	for _, c := range h.calls {
		if (c.From == id || c.To == id) && c.State == "active" {
			return true
		}
	}
	return false
}

type PresenceDevice struct {
	DeviceRec
	Online bool `json:"online"`
	Busy   bool `json:"busy"`
	Push   bool `json:"push"`
}

func (h *Hub) Presence() []PresenceDevice {
	devs := h.store.Devices()
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]PresenceDevice, 0, len(devs))
	for _, d := range devs {
		p := PresenceDevice{DeviceRec: d, Online: h.clients[d.ID] != nil, Busy: h.busyLocked(d.ID), Push: d.Push != nil}
		p.DeviceRec.Push = nil // never send subscriptions to clients
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Online && !out[j].Online })
	return out
}

func (h *Hub) sendTo(id string, v any) bool {
	b, _ := json.Marshal(v)
	h.mu.Lock()
	c := h.clients[id]
	h.mu.Unlock()
	if c == nil {
		return false
	}
	return c.enqueue(b)
}

func (c *hubClient) enqueue(b []byte) (ok bool) {
	defer func() {
		if recover() != nil { // send on closed channel
			ok = false
		}
	}()
	select {
	case c.send <- b:
		return true
	default:
		return false
	}
}

// Broadcast sends a message to every connected device.
func (h *Hub) Broadcast(v any) {
	b, _ := json.Marshal(v)
	h.mu.Lock()
	cs := make([]*hubClient, 0, len(h.clients))
	for _, c := range h.clients {
		cs = append(cs, c)
	}
	h.mu.Unlock()
	for _, c := range cs {
		c.enqueue(b)
	}
}

func (h *Hub) changed() {
	h.Broadcast(map[string]any{"t": "presence", "devices": h.Presence()})
	if h.OnChange != nil {
		h.OnChange()
	}
}

// ServeWS handles /ws?device=<id>.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("device")
	if !deviceIDRe.MatchString(id) {
		http.Error(w, "bad device id", http.StatusBadRequest)
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		return
	}
	c := &hubClient{id: id, conn: conn, send: make(chan []byte, clientSendQueue)}

	h.mu.Lock()
	old := h.clients[id]
	h.clients[id] = c
	h.mu.Unlock()
	if old != nil {
		old.close() // same device reconnected (or opened a second tab)
	}

	go h.writeLoop(c)
	h.readLoop(c)

	h.mu.Lock()
	if h.clients[id] == c {
		delete(h.clients, id)
		for _, call := range h.calls {
			if call.From == id || call.To == id {
				if call.goneSince == nil {
					call.goneSince = map[string]time.Time{}
				}
				call.goneSince[id] = time.Now()
			}
		}
	}
	h.mu.Unlock()
	c.close()
	h.store.SeenDevice(id)
	h.changed()
}

func (h *Hub) writeLoop(c *hubClient) {
	t := time.NewTicker(wsPingInterval)
	defer t.Stop()
	for {
		select {
		case b, ok := <-c.send:
			if !ok {
				return
			}
			if err := c.conn.WriteText(b); err != nil {
				c.conn.Close()
				return
			}
		case <-t.C:
			if err := c.conn.Ping(); err != nil {
				c.conn.Close()
				return
			}
		}
	}
}

func (h *Hub) readLoop(c *hubClient) {
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(wsReadTimeout))
		op, data, err := c.conn.Read()
		if err != nil {
			return
		}
		if op != wsText {
			continue
		}
		var m wsMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		h.handle(c, m)
	}
}

func (h *Hub) handle(c *hubClient, m wsMsg) {
	switch m.T {
	case "hello":
		_ = h.store.TouchDevice(c.id, m.Name, m.Platform, m.Station, m.AutoAnswer)
		h.mu.Lock()
		var resend []*Call
		for _, call := range h.calls {
			delete(call.goneSince, c.id)
			if call.To == c.id && call.State == "ringing" {
				resend = append(resend, call)
			}
		}
		h.mu.Unlock()
		h.sendTo(c.id, map[string]any{"t": "welcome", "id": c.id})
		for _, call := range resend {
			h.ring(call)
		}
		h.changed()

	case "ping":
		h.sendTo(c.id, map[string]any{"t": "pong"})

	case "call":
		h.startCall(c.id, m.To, m.CallID)

	case "accept":
		h.mu.Lock()
		call := h.calls[m.CallID]
		ok := call != nil && call.To == c.id && call.State == "ringing"
		if ok {
			call.State = "active"
		}
		h.mu.Unlock()
		if !ok {
			h.sendTo(c.id, map[string]any{"t": "call-ended", "callId": m.CallID, "reason": "gone"})
			return
		}
		h.sendTo(call.From, map[string]any{"t": "accepted", "callId": call.ID})
		h.changed()

	case "decline", "hangup":
		h.mu.Lock()
		call := h.calls[m.CallID]
		if call == nil || (call.From != c.id && call.To != c.id) {
			h.mu.Unlock()
			return
		}
		delete(h.calls, call.ID)
		h.mu.Unlock()
		other := call.From
		if other == c.id {
			other = call.To
		}
		reason := "hangup"
		if m.T == "decline" {
			reason = "declined"
		}
		h.sendTo(other, map[string]any{"t": "call-ended", "callId": call.ID, "reason": reason})
		h.changed()

	case "signal":
		h.mu.Lock()
		call := h.calls[m.CallID]
		h.mu.Unlock()
		if call == nil || (call.From != c.id && call.To != c.id) {
			return
		}
		other := call.From
		if other == c.id {
			other = call.To
		}
		h.sendTo(other, map[string]any{"t": "signal", "callId": call.ID, "data": m.Data})
	}
}

func (h *Hub) startCall(from, to, callID string) {
	fail := func(reason string) {
		h.sendTo(from, map[string]any{"t": "call-failed", "callId": callID, "reason": reason})
	}
	if !deviceIDRe.MatchString(callID) || to == from {
		fail("invalid")
		return
	}
	target, ok := h.store.Device(to)
	if !ok {
		fail("unknown")
		return
	}
	h.mu.Lock()
	if h.busyLocked(to) || h.busyLocked(from) {
		h.mu.Unlock()
		fail("busy")
		return
	}
	online := h.clients[to] != nil
	if !online && target.Push == nil {
		h.mu.Unlock()
		fail("offline")
		return
	}
	call := &Call{ID: callID, From: from, To: to, State: "ringing", Started: time.Now()}
	h.calls[callID] = call
	h.mu.Unlock()

	h.sendTo(from, map[string]any{"t": "ringing", "callId": callID, "online": online})
	h.ring(call)
	h.changed()
}

// ring alerts the callee: over the socket if connected, by Web Push if not.
func (h *Hub) ring(call *Call) {
	caller, _ := h.store.Device(call.From)
	target, _ := h.store.Device(call.To)
	msg := map[string]any{
		"t": "ring", "callId": call.ID, "from": call.From, "fromName": caller.Name,
		"dropIn": target.AutoAnswer,
	}
	if h.sendTo(call.To, msg) {
		return
	}
	h.mu.Lock()
	already := call.Pushed
	call.Pushed = true
	h.mu.Unlock()
	if already || target.Push == nil || h.pusher == nil {
		return
	}
	go func() {
		err := h.pusher.Send(target.Push, map[string]any{
			"type": "call", "callId": call.ID, "from": caller.Name,
			"title": "Intercom call", "body": caller.Name + " is calling",
		}, ringTimeout, true)
		if err == errPushGone {
			_ = h.store.SetPush(target.ID, nil)
		} else if err != nil {
			log.Printf("push to %s: %v", target.Name, err)
		}
	}()
}

// Sweep ends unanswered calls and calls whose participants vanished.
func (h *Hub) Sweep() {
	now := time.Now()
	type end struct {
		call   *Call
		reason string
	}
	var ends []end
	h.mu.Lock()
	for id, c := range h.calls {
		reason := ""
		switch {
		case c.State == "ringing" && now.Sub(c.Started) > ringTimeout:
			reason = "no-answer"
		case c.State == "ringing" && h.clients[c.From] == nil:
			reason = "cancelled"
		default:
			for _, t := range c.goneSince {
				if now.Sub(t) > reconnectGrace {
					reason = "disconnected"
				}
			}
		}
		if reason != "" {
			delete(h.calls, id)
			ends = append(ends, end{c, reason})
		}
	}
	h.mu.Unlock()
	for _, e := range ends {
		h.sendTo(e.call.From, map[string]any{"t": "call-ended", "callId": e.call.ID, "reason": e.reason})
		h.sendTo(e.call.To, map[string]any{"t": "call-ended", "callId": e.call.ID, "reason": e.reason})
	}
	if len(ends) > 0 {
		h.changed()
	}
}

// DeliverAnnouncement plays a clip on a device: live over the socket if it
// is connected, otherwise as a push notification the user can tap.
func (h *Hub) DeliverAnnouncement(deviceID string, msg map[string]any, pushTitle, pushBody string) string {
	if h.sendTo(deviceID, msg) {
		return "delivered"
	}
	d, ok := h.store.Device(deviceID)
	if !ok || d.Push == nil || h.pusher == nil {
		return "offline"
	}
	err := h.pusher.Send(d.Push, map[string]any{
		"type": "announce", "title": pushTitle, "body": pushBody, "clip": msg["clip"], "id": msg["id"],
	}, 10*time.Minute, false)
	if err == errPushGone {
		_ = h.store.SetPush(deviceID, nil)
		return "offline"
	}
	if err != nil {
		log.Printf("push to %s: %v", d.Name, err)
		return "offline"
	}
	return "pushed"
}
