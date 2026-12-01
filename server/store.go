package main

// Small JSON state file in /config: groups, speaker preferences, known
// devices (with their push subscriptions), announcement history and the
// VAPID key pair for Web Push.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Group struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Members []string `json:"members"` // target ids: speaker ids or "device:<id>"
}

type SpeakerPref struct {
	Alias  string `json:"alias,omitempty"`
	Volume int    `json:"volume,omitempty"` // 1-100; 0 = server default
	Hidden bool   `json:"hidden,omitempty"`
}

type PushSub struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

type DeviceRec struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Station    bool      `json:"station"`     // room station (always-on tablet)
	AutoAnswer bool      `json:"auto_answer"` // calls connect without a tap ("drop in")
	Platform   string    `json:"platform,omitempty"`
	Push       *PushSub  `json:"push,omitempty"`
	LastSeen   time.Time `json:"last_seen"`
}

type DeliveryResult struct {
	Target string `json:"target"`
	Name   string `json:"name"`
	Status string `json:"status"` // pending | played | delivered | pushed | offline | error
	Error  string `json:"error,omitempty"`
}

type HistoryEntry struct {
	ID       string           `json:"id"`
	Time     time.Time        `json:"time"`
	From     string           `json:"from"`
	Kind     string           `json:"kind"` // voice | tts | chime
	Text     string           `json:"text,omitempty"`
	Chime    string           `json:"chime,omitempty"`
	ClipID   string           `json:"clip_id"`
	Seconds  float64          `json:"seconds"`
	Targets  []string         `json:"targets"` // display names
	Results  []DeliveryResult `json:"results"`
	Complete bool             `json:"complete"`
}

type stateFile struct {
	Groups   []Group                `json:"groups"`
	Speakers map[string]SpeakerPref `json:"speakers"`
	Devices  map[string]*DeviceRec  `json:"devices"`
	History  []HistoryEntry         `json:"history"`
	VAPID    struct {
		Private string `json:"private"` // base64 PKCS#8
	} `json:"vapid"`
}

type Store struct {
	path string
	mu   sync.RWMutex
	s    stateFile
}

const maxHistory = 50

func OpenStore(dir string) (*Store, error) {
	st := &Store{path: filepath.Join(dir, "intercom.json")}
	st.s.Speakers = map[string]SpeakerPref{}
	st.s.Devices = map[string]*DeviceRec{}
	b, err := os.ReadFile(st.path)
	if err == nil {
		if err := json.Unmarshal(b, &st.s); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if st.s.Speakers == nil {
		st.s.Speakers = map[string]SpeakerPref{}
	}
	if st.s.Devices == nil {
		st.s.Devices = map[string]*DeviceRec{}
	}
	return st, nil
}

// saveLocked writes atomically. Caller holds mu (read or write).
func (st *Store) saveLocked() error {
	b, err := json.MarshalIndent(&st.s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(st.path), 0o755); err != nil {
		return err
	}
	tmp := st.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, st.path)
}

func (st *Store) update(fn func(s *stateFile)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	fn(&st.s)
	return st.saveLocked()
}

// ---- groups ----

func (st *Store) Groups() []Group {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]Group, len(st.s.Groups)) // never nil: clients expect []
	for i, g := range st.s.Groups {
		g.Members = append([]string(nil), g.Members...)
		out[i] = g
	}
	return out
}

func (st *Store) SetGroups(gs []Group) error {
	clean := make([]Group, 0, len(gs))
	seen := map[string]bool{}
	for _, g := range gs {
		g.Name = strings.TrimSpace(g.Name)
		if g.Name == "" {
			continue
		}
		if g.ID == "" || seen[g.ID] {
			g.ID = newClipID()[:12]
		}
		seen[g.ID] = true
		var m []string
		dup := map[string]bool{}
		for _, id := range g.Members {
			if id != "" && !dup[id] && !strings.HasPrefix(id, "group:") {
				dup[id] = true
				m = append(m, id)
			}
		}
		g.Members = m
		clean = append(clean, g)
	}
	return st.update(func(s *stateFile) { s.Groups = clean })
}

// ---- speakers ----

func (st *Store) SpeakerPref(id string) SpeakerPref {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s.Speakers[id]
}

func (st *Store) SetSpeakerPref(id string, p SpeakerPref) error {
	p.Alias = strings.TrimSpace(p.Alias)
	p.Volume = max(0, min(100, p.Volume))
	return st.update(func(s *stateFile) {
		if p == (SpeakerPref{}) {
			delete(s.Speakers, id)
		} else {
			s.Speakers[id] = p
		}
	})
}

// ---- devices ----

func (st *Store) Device(id string) (DeviceRec, bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	d, ok := st.s.Devices[id]
	if !ok {
		return DeviceRec{}, false
	}
	return *d, true
}

func (st *Store) Devices() []DeviceRec {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]DeviceRec, 0, len(st.s.Devices))
	for _, d := range st.s.Devices {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

// TouchDevice creates or updates a device's profile.
func (st *Store) TouchDevice(id, name, platform string, station, autoAnswer bool) error {
	return st.update(func(s *stateFile) {
		d := s.Devices[id]
		if d == nil {
			d = &DeviceRec{ID: id}
			s.Devices[id] = d
		}
		if name = strings.TrimSpace(name); name != "" {
			d.Name = name
		}
		if d.Name == "" {
			d.Name = "Unnamed device"
		}
		d.Station, d.AutoAnswer, d.Platform = station, autoAnswer, platform
		d.LastSeen = time.Now()
	})
}

func (st *Store) SeenDevice(id string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if d := st.s.Devices[id]; d != nil {
		d.LastSeen = time.Now()
		_ = st.saveLocked()
	}
}

func (st *Store) SetPush(id string, sub *PushSub) error {
	return st.update(func(s *stateFile) {
		if d := s.Devices[id]; d != nil {
			d.Push = sub
		}
	})
}

func (st *Store) DeleteDevice(id string) error {
	return st.update(func(s *stateFile) {
		delete(s.Devices, id)
		for i := range s.Groups {
			s.Groups[i].Members = removeString(s.Groups[i].Members, "device:"+id)
		}
	})
}

func removeString(list []string, v string) []string {
	out := list[:0]
	for _, x := range list {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// ---- history ----

func (st *Store) AddHistory(h HistoryEntry) error {
	h.Results = append([]DeliveryResult(nil), h.Results...) // the caller keeps its own copy
	return st.update(func(s *stateFile) {
		s.History = append([]HistoryEntry{h}, s.History...)
		if len(s.History) > maxHistory {
			s.History = s.History[:maxHistory]
		}
	})
}

func (st *Store) UpdateHistory(id string, fn func(h *HistoryEntry)) (HistoryEntry, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := range st.s.History {
		if st.s.History[i].ID == id {
			fn(&st.s.History[i])
			_ = st.saveLocked()
			h := st.s.History[i]
			h.Results = append([]DeliveryResult(nil), h.Results...)
			return h, true
		}
	}
	return HistoryEntry{}, false
}

func (st *Store) History() []HistoryEntry {
	st.mu.RLock()
	defer st.mu.RUnlock()
	out := make([]HistoryEntry, len(st.s.History))
	for i, h := range st.s.History {
		h.Results = append([]DeliveryResult(nil), h.Results...)
		out[i] = h
	}
	return out
}

// ---- vapid ----

func (st *Store) VAPIDPrivate() string {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.s.VAPID.Private
}

func (st *Store) SetVAPIDPrivate(k string) error {
	return st.update(func(s *stateFile) { s.VAPID.Private = k })
}
