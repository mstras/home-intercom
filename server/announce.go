package main

// Announcements: resolve targets (speakers, devices, groups, "all"), then
// play one clip everywhere at once. Each speaker plays one clip at a time;
// a second announcement to the same speaker waits its turn.

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

type Announcer struct {
	disc      *Discovery
	store     *Store
	hub       *Hub
	mediaBase string // http://<lan-ip>:<port>, reachable by speakers
	defVolume int

	mu    sync.Mutex
	locks map[string]*sync.Mutex

	// OnUpdate is called whenever a history entry's results change.
	OnUpdate func(HistoryEntry)
}

func (a *Announcer) speakerLock(id string) *sync.Mutex {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.locks == nil {
		a.locks = map[string]*sync.Mutex{}
	}
	if a.locks[id] == nil {
		a.locks[id] = &sync.Mutex{}
	}
	return a.locks[id]
}

// displayName prefers the user's alias.
func (a *Announcer) displayName(sp Speaker) string {
	if p := a.store.SpeakerPref(sp.ID); p.Alias != "" {
		return p.Alias
	}
	return sp.Name
}

type resolved struct {
	speakers []Speaker
	devices  []DeviceRec
	labels   []string
}

// Resolve expands target ids or names. exclude is the sender's own device.
// Accepted forms: "all", "all-speakers", "all-devices", "group:<id>",
// "device:<id>", a speaker id ("cast:..", "upnp:.."), or any speaker
// alias/name, device name or group name (case-insensitive).
func (a *Announcer) Resolve(targets []string, exclude string) (resolved, []string) {
	var out resolved
	var unknown []string
	seenS, seenD := map[string]bool{}, map[string]bool{}
	speakers := a.disc.Speakers()
	devices := a.store.Devices()
	groups := a.store.Groups()

	addS := func(sp Speaker) {
		if !seenS[sp.ID] {
			seenS[sp.ID] = true
			out.speakers = append(out.speakers, sp)
		}
	}
	addD := func(d DeviceRec) {
		if d.ID != exclude && !seenD[d.ID] {
			seenD[d.ID] = true
			out.devices = append(out.devices, d)
		}
	}
	allSpeakers := func() {
		for _, sp := range speakers {
			if !a.store.SpeakerPref(sp.ID).Hidden && !sp.IsGroup {
				addS(sp)
			}
		}
	}
	allDevices := func() {
		for _, d := range devices {
			addD(d)
		}
	}

	var expand func(t string, depth int) bool
	expand = func(t string, depth int) bool {
		t = strings.TrimSpace(t)
		lt := strings.ToLower(t)
		switch {
		case t == "":
			return true
		case lt == "all" || lt == "everywhere" || lt == "everyone":
			allSpeakers()
			allDevices()
			return true
		case lt == "all-speakers":
			allSpeakers()
			return true
		case lt == "all-devices":
			allDevices()
			return true
		case strings.HasPrefix(t, "group:") && depth == 0:
			for _, g := range groups {
				if g.ID == strings.TrimPrefix(t, "group:") {
					for _, m := range g.Members {
						expand(m, depth+1)
					}
					return true
				}
			}
			return false
		case strings.HasPrefix(t, "device:"):
			for _, d := range devices {
				if d.ID == strings.TrimPrefix(t, "device:") {
					addD(d)
					return true
				}
			}
			return false
		}
		for _, sp := range speakers {
			if sp.ID == t {
				addS(sp)
				return true
			}
		}
		// Names, for automations ("Kitchen", "Downstairs").
		for _, g := range groups {
			if depth == 0 && strings.EqualFold(g.Name, t) {
				for _, m := range g.Members {
					expand(m, depth+1)
				}
				return true
			}
		}
		for _, sp := range speakers {
			if strings.EqualFold(a.displayName(sp), t) || strings.EqualFold(sp.Name, t) {
				addS(sp)
				return true
			}
		}
		for _, d := range devices {
			if strings.EqualFold(d.Name, t) {
				addD(d)
				return true
			}
		}
		return false
	}

	for _, t := range targets {
		if !expand(t, 0) {
			unknown = append(unknown, t)
			continue
		}
		out.labels = append(out.labels, a.targetLabel(t, groups, devices, speakers))
	}
	return out, unknown
}

func (a *Announcer) targetLabel(t string, groups []Group, devices []DeviceRec, speakers []Speaker) string {
	switch strings.ToLower(t) {
	case "all", "everywhere", "everyone":
		return "Everywhere"
	case "all-speakers":
		return "All speakers"
	case "all-devices":
		return "All devices"
	}
	if id, ok := strings.CutPrefix(t, "group:"); ok {
		for _, g := range groups {
			if g.ID == id {
				return g.Name
			}
		}
	}
	if id, ok := strings.CutPrefix(t, "device:"); ok {
		for _, d := range devices {
			if d.ID == id {
				return d.Name
			}
		}
	}
	for _, sp := range speakers {
		if sp.ID == t {
			return a.displayName(sp)
		}
	}
	return t
}

type AnnounceRequest struct {
	Clip    Clip
	From    string // display name of the sender
	FromID  string // sender device id (excluded from delivery)
	Kind    string
	Text    string
	Chime   string
	Volume  int
	Targets []string
}

// Announce starts delivery and returns the history entry immediately.
// done is closed when every target has finished.
func (a *Announcer) Announce(req AnnounceRequest) (HistoryEntry, <-chan struct{}, error) {
	res, unknown := a.Resolve(req.Targets, req.FromID)
	if len(unknown) > 0 {
		return HistoryEntry{}, nil, fmt.Errorf("unknown target(s): %s", strings.Join(unknown, ", "))
	}
	if len(res.speakers)+len(res.devices) == 0 {
		return HistoryEntry{}, nil, fmt.Errorf("no speakers or devices to announce to")
	}
	h := HistoryEntry{
		ID: newClipID()[:16], Time: time.Now(), From: req.From, Kind: req.Kind, Text: req.Text,
		Chime: req.Chime, ClipID: req.Clip.ID, Seconds: req.Clip.Seconds, Targets: res.labels,
	}
	for _, sp := range res.speakers {
		h.Results = append(h.Results, DeliveryResult{Target: sp.ID, Name: a.displayName(sp), Status: "pending"})
	}
	for _, d := range res.devices {
		h.Results = append(h.Results, DeliveryResult{Target: "device:" + d.ID, Name: d.Name, Status: "pending"})
	}
	if err := a.store.AddHistory(h); err != nil {
		log.Printf("history: %v", err)
	}

	set := func(target, status, errMsg string) {
		upd, ok := a.store.UpdateHistory(h.ID, func(e *HistoryEntry) {
			done := true
			for i := range e.Results {
				if e.Results[i].Target == target {
					e.Results[i].Status, e.Results[i].Error = status, errMsg
				}
				if e.Results[i].Status == "pending" {
					done = false
				}
			}
			e.Complete = done
		})
		if ok && a.OnUpdate != nil {
			a.OnUpdate(upd)
		}
	}

	clipPath := "/clips/" + req.Clip.ID + ".mp3"
	title := "Intercom"
	if req.From != "" {
		title = "Intercom · " + req.From
	}
	done := make(chan struct{})
	var wg sync.WaitGroup

	for _, d := range res.devices {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := "Voice message"
			if req.Text != "" {
				body = req.Text
			} else if req.Kind == "chime" {
				body = "Chime"
			}
			status := a.hub.DeliverAnnouncement(d.ID, map[string]any{
				"t": "announce", "id": h.ID, "clip": clipPath, "from": req.From, "text": req.Text, "kind": req.Kind,
			}, "Announcement from "+orDefault(req.From, "Intercom"), body)
			set("device:"+d.ID, status, "")
		}()
	}
	for _, sp := range res.speakers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			vol := req.Volume
			if vol <= 0 {
				vol = a.store.SpeakerPref(sp.ID).Volume
			}
			if vol <= 0 {
				vol = a.defVolume
			}
			lock := a.speakerLock(sp.ID)
			lock.Lock()
			defer lock.Unlock()
			ctx, cancel := context.WithTimeout(context.Background(), req.Clip.Duration+90*time.Second)
			defer cancel()
			err := a.playOn(ctx, sp, a.mediaBase+clipPath, title, vol, req.Clip.Duration)
			if err != nil {
				log.Printf("announce on %s (%s): %v", sp.Name, sp.Kind, err)
				set(sp.ID, "error", err.Error())
				return
			}
			set(sp.ID, "played", "")
		}()
	}
	go func() { wg.Wait(); close(done) }()
	return h, done, nil
}

func (a *Announcer) playOn(ctx context.Context, sp Speaker, url, title string, vol int, dur time.Duration) error {
	switch sp.Kind {
	case "cast":
		return castPlay(ctx, sp, url, title, vol, dur)
	case "sonos":
		err := sonosClip(ctx, sp, url, vol, dur)
		if err == nil {
			return nil
		}
		log.Printf("sonos audioClip on %s failed (%v); falling back to UPnP", sp.Name, err)
		return upnpPlay(ctx, sp, url, title, vol, dur)
	case "upnp":
		return upnpPlay(ctx, sp, url, title, vol, dur)
	}
	return fmt.Errorf("unsupported speaker kind %q", sp.Kind)
}

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
