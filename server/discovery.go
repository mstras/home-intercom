package main

// Network discovery of speakers the intercom can announce to:
//   - Chromecast / Google Nest / Cast groups via mDNS (_googlecast._tcp)
//   - UPnP / DLNA / Sonos renderers via SSDP (MediaRenderer)
//
// Adapted from ui-airconnect. Everything is sent from ephemeral ports so it
// never competes with other services for 1900/5353 on the host network.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Speaker is a playback-only endpoint found on the network.
type Speaker struct {
	ID           string    `json:"id"` // "cast:<uuid>" or "upnp:<udn>"
	Name         string    `json:"name"`
	Kind         string    `json:"kind"` // cast | upnp | sonos
	IP           string    `json:"ip"`
	Port         int       `json:"port,omitempty"`
	Model        string    `json:"model,omitempty"`
	Manufacturer string    `json:"manufacturer,omitempty"`
	IsGroup      bool      `json:"is_group,omitempty"`
	LastSeen     time.Time `json:"last_seen"`

	// UPnP control endpoints (absolute URLs).
	AVTransport string `json:"-"`
	Rendering   string `json:"-"`
	// Sonos player id (RINCON_...), used for the S2 audio-clip API.
	SonosPlayer string `json:"-"`
}

type Discovery struct {
	interval time.Duration

	mu       sync.RWMutex
	speakers map[string]*Speaker
	lastScan time.Time
	scanning bool

	trigger chan struct{}
	OnScan  func()

	static []StaticSpeaker
}

// StaticSpeaker is a speaker configured by hand (STATIC_SPEAKERS), for
// speakers multicast discovery can't see, e.g. on another VLAN.
//
//	[{"kind":"cast","name":"Garage","ip":"192.168.60.20"},
//	 {"kind":"upnp","location":"http://192.168.60.21:1400/xml/device_description.xml"}]
type StaticSpeaker struct {
	Kind     string `json:"kind"` // cast | upnp (Sonos is detected from the description)
	Name     string `json:"name,omitempty"`
	IP       string `json:"ip,omitempty"`
	Port     int    `json:"port,omitempty"`
	Location string `json:"location,omitempty"`
	Model    string `json:"model,omitempty"`
	Group    bool   `json:"group,omitempty"`
}

func ParseStaticSpeakers(raw string) ([]StaticSpeaker, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var list []StaticSpeaker
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, fmt.Errorf("STATIC_SPEAKERS: %w", err)
	}
	for i, s := range list {
		switch s.Kind {
		case "cast":
			if net.ParseIP(s.IP) == nil {
				return nil, fmt.Errorf("STATIC_SPEAKERS[%d]: cast speakers need an \"ip\"", i)
			}
		case "upnp", "sonos", "dlna":
			if _, err := url.ParseRequestURI(s.Location); err != nil {
				return nil, fmt.Errorf("STATIC_SPEAKERS[%d]: upnp speakers need a \"location\" (device description URL)", i)
			}
		default:
			return nil, fmt.Errorf("STATIC_SPEAKERS[%d]: kind must be \"cast\" or \"upnp\"", i)
		}
	}
	return list, nil
}

// SetStatic registers hand-configured speakers. Cast ones appear at once;
// UPnP ones after their description has been fetched (at every scan).
func (d *Discovery) SetStatic(list []StaticSpeaker) {
	d.mu.Lock()
	d.static = list
	d.mu.Unlock()
}

func (d *Discovery) loadStatic(ctx context.Context) {
	d.mu.RLock()
	list := d.static
	d.mu.RUnlock()
	if len(list) == 0 {
		return
	}
	client := &http.Client{Timeout: 3 * time.Second}
	never := time.Now().Add(100 * 365 * 24 * time.Hour)
	var found []*Speaker
	for _, st := range list {
		switch st.Kind {
		case "cast":
			port := st.Port
			if port == 0 {
				port = 8009
			}
			name := st.Name
			if name == "" {
				name = st.IP
			}
			id := fmt.Sprintf("cast:static:%s:%d", st.IP, port)
			model := st.Model
			if model == "" {
				model = "Cast device"
			}
			found = append(found, &Speaker{ID: id, Name: name, Kind: "cast", IP: st.IP, Port: port,
				Manufacturer: "Google Cast", Model: model, IsGroup: st.Group, LastSeen: never})
		default:
			sp := fetchUPnP(ctx, client, st.Location, "")
			if sp == nil {
				log.Printf("static speaker %s: no usable UPnP description", st.Location)
				continue
			}
			if st.Name != "" {
				sp.Name = st.Name
			}
			sp.LastSeen = never
			found = append(found, sp)
		}
	}
	d.mu.Lock()
	for _, sp := range found {
		d.speakers[sp.ID] = sp
	}
	d.mu.Unlock()
}

func NewDiscovery(interval time.Duration) *Discovery {
	return &Discovery{
		interval: interval,
		speakers: map[string]*Speaker{},
		trigger:  make(chan struct{}, 1),
	}
}

func (d *Discovery) Enabled() bool { return d.interval > 0 }

// Trigger requests an immediate scan (non-blocking).
func (d *Discovery) Trigger() {
	select {
	case d.trigger <- struct{}{}:
	default:
	}
}

func (d *Discovery) Run(ctx context.Context) {
	if !d.Enabled() {
		d.loadStatic(ctx)
		if d.OnScan != nil {
			d.OnScan()
		}
		return
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-d.trigger:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
		d.scan(ctx)
		if d.OnScan != nil {
			d.OnScan()
		}
		timer.Reset(d.interval)
	}
}

// Speakers returns copies of all known speakers, sorted by name.
func (d *Discovery) Speakers() []Speaker {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make([]Speaker, 0, len(d.speakers))
	for _, s := range d.speakers {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out
}

func (d *Discovery) Speaker(id string) (Speaker, bool) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	s, ok := d.speakers[id]
	if !ok {
		return Speaker{}, false
	}
	return *s, true
}

// Add inserts or replaces a speaker (used for manually configured speakers and tests).
func (d *Discovery) Add(s Speaker) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s.LastSeen.IsZero() {
		s.LastSeen = time.Now().Add(100 * 365 * 24 * time.Hour) // never expires
	}
	d.speakers[s.ID] = &s
}

func (d *Discovery) Status() (scanning bool, last time.Time) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.scanning, d.lastScan
}

func (d *Discovery) scan(ctx context.Context) {
	d.mu.Lock()
	d.scanning = true
	d.mu.Unlock()

	d.loadStatic(ctx)
	srcs := multicastSources()
	now := time.Now()

	var wg sync.WaitGroup
	var cast []mdnsInstance
	var upnp []*Speaker
	wg.Add(2)
	go func() { defer wg.Done(); cast = mdnsBrowse(ctx, "_googlecast._tcp.local", srcs, 3*time.Second) }()
	go func() { defer wg.Done(); upnp = ssdpDiscover(ctx, srcs, 3*time.Second) }()
	wg.Wait()

	d.mu.Lock()
	defer d.mu.Unlock()
	d.scanning = false
	d.lastScan = now

	for _, in := range cast {
		name := in.TXT["fn"]
		if name == "" {
			name = in.Instance
		}
		id := in.TXT["id"]
		if id == "" {
			id = in.Instance
		}
		port := in.Port
		if port == 0 {
			port = 8009
		}
		model := in.TXT["md"]
		d.speakers["cast:"+id] = &Speaker{
			ID: "cast:" + id, Name: name, Kind: "cast", IP: in.IP, Port: port,
			Model: model, Manufacturer: "Google Cast", LastSeen: now,
			IsGroup: strings.Contains(strings.ToLower(model), "group"),
		}
	}
	for _, s := range upnp {
		s.LastSeen = now
		d.speakers[s.ID] = s
	}

	ttl := 3 * d.interval
	if ttl < 3*time.Minute {
		ttl = 3 * time.Minute
	}
	for k, v := range d.speakers {
		if now.Sub(v.LastSeen) > ttl {
			delete(d.speakers, k)
		}
	}
	log.Printf("discovery: %d cast, %d upnp speakers", len(cast), len(upnp))
}

// multicastSources returns one IPv4 address per usable interface. Binding a
// socket to an interface address makes Linux send multicast out of that
// interface. Container plumbing (veth, docker0, br-xxxx) is skipped.
func multicastSources() []net.IP {
	ifs, err := net.Interfaces()
	if err != nil {
		return []net.IP{nil}
	}
	var out []net.IP
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagMulticast == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		n := ifc.Name
		if strings.HasPrefix(n, "veth") || strings.HasPrefix(n, "docker") || strings.HasPrefix(n, "br-") {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLinkLocalUnicast() {
				out = append(out, ipn.IP.To4())
				break
			}
		}
	}
	if len(out) == 0 {
		return []net.IP{nil}
	}
	return out
}

func localIPs() map[string]bool {
	m := map[string]bool{}
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
			m[ipn.IP.To4().String()] = true
		}
	}
	return m
}

// ---------------------------------------------------------------- mDNS --

type mdnsInstance struct {
	Instance string
	IP       string
	Port     int
	TXT      map[string]string
}

var mdnsGroup = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

func mdnsBrowse(ctx context.Context, service string, srcs []net.IP, wait time.Duration) []mdnsInstance {
	query := buildQuery(service, dnsTypePTR)
	suffix := "." + strings.ToLower(service)

	type acc struct {
		full string
		from string
		srv  *dnsRR
		txt  map[string]string
	}
	var mu sync.Mutex
	instances := map[string]*acc{}
	hosts := map[string]string{} // A records: host -> IP
	// get returns the accumulator for an instance (caller holds mu).
	get := func(full string, from net.IP) *acc {
		k := strings.ToLower(full)
		if instances[k] == nil {
			instances[k] = &acc{full: full, from: from.String()}
		}
		return instances[k]
	}

	var wg sync.WaitGroup
	for _, src := range srcs {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: src})
		if err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			deadline := time.Now().Add(wait)
			if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
				deadline = dl
			}
			_ = conn.SetDeadline(deadline)
			_, _ = conn.WriteToUDP(query, mdnsGroup)
			resend := time.AfterFunc(wait/3, func() { _, _ = conn.WriteToUDP(query, mdnsGroup) })
			defer resend.Stop()

			buf := make([]byte, 9000)
			for {
				n, from, err := conn.ReadFromUDP(buf)
				if err != nil {
					return
				}
				rrs, _ := parseDNS(buf[:n])
				mu.Lock()
				for _, rr := range rrs {
					lname := strings.ToLower(rr.Name)
					switch rr.Type {
					case dnsTypePTR:
						if lname == strings.ToLower(service) && rr.Target != "" {
							get(rr.Target, from.IP)
						}
					case dnsTypeSRV:
						if strings.HasSuffix(lname, suffix) {
							r := rr
							get(rr.Name, from.IP).srv = &r
						}
					case dnsTypeTXT:
						if strings.HasSuffix(lname, suffix) {
							get(rr.Name, from.IP).txt = rr.TXT
						}
					case dnsTypeA:
						if rr.IP != nil {
							hosts[strings.ToLower(rr.Name)] = rr.IP.String()
						}
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	out := make([]mdnsInstance, 0, len(instances))
	for _, a := range instances {
		name := a.full
		if len(name) > len(suffix) && strings.EqualFold(name[len(name)-len(suffix):], suffix) {
			name = name[:len(name)-len(suffix)]
		}
		in := mdnsInstance{
			Instance: name,
			IP:       a.from,
			TXT:      a.txt,
		}
		if in.TXT == nil {
			in.TXT = map[string]string{}
		}
		if a.srv != nil {
			in.Port = int(a.srv.Port)
			if ip, ok := hosts[strings.ToLower(a.srv.Target)]; ok {
				in.IP = ip
			}
		}
		out = append(out, in)
	}
	return out
}

// ---------------------------------------------------------------- SSDP --

var ssdpGroup = &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}

const ssdpSearch = "M-SEARCH * HTTP/1.1\r\n" +
	"HOST: 239.255.255.250:1900\r\n" +
	"MAN: \"ssdp:discover\"\r\n" +
	"MX: 2\r\n" +
	"ST: urn:schemas-upnp-org:device:MediaRenderer:1\r\n\r\n"

type upnpService struct {
	ServiceType string `xml:"serviceType"`
	ControlURL  string `xml:"controlURL"`
}

type upnpDevice struct {
	DeviceType   string        `xml:"deviceType"`
	FriendlyName string        `xml:"friendlyName"`
	Manufacturer string        `xml:"manufacturer"`
	ModelName    string        `xml:"modelName"`
	UDN          string        `xml:"UDN"`
	Services     []upnpService `xml:"serviceList>service"`
	Devices      []upnpDevice  `xml:"deviceList>device"`
}

type upnpDesc struct {
	URLBase string     `xml:"URLBase"`
	Device  upnpDevice `xml:"device"`
}

// findService walks the device tree for a service whose type contains want.
func (d *upnpDevice) findService(want string) string {
	for _, s := range d.Services {
		if strings.Contains(s.ServiceType, want) {
			return s.ControlURL
		}
	}
	for i := range d.Devices {
		if u := d.Devices[i].findService(want); u != "" {
			return u
		}
	}
	return ""
}

// speakerFromDesc builds a Speaker from a UPnP device description.
func speakerFromDesc(desc *upnpDesc, location, usn string) *Speaker {
	base, err := url.Parse(location)
	if err != nil {
		return nil
	}
	if desc.URLBase != "" {
		if b, err := url.Parse(desc.URLBase); err == nil {
			base = b
		}
	}
	resolve := func(p string) string {
		if p == "" {
			return ""
		}
		u, err := url.Parse(p)
		if err != nil {
			return ""
		}
		return base.ResolveReference(u).String()
	}
	dev := &desc.Device
	id := dev.UDN
	if id == "" {
		id, _, _ = strings.Cut(usn, "::")
	}
	if id == "" {
		return nil
	}
	av := resolve(dev.findService("service:AVTransport"))
	if av == "" {
		return nil // cannot play anything without AVTransport
	}
	host, _ := url.Parse(location)
	s := &Speaker{
		ID: "upnp:" + id, Name: strings.TrimSpace(dev.FriendlyName), Kind: "upnp", IP: host.Hostname(),
		Model: dev.ModelName, Manufacturer: dev.Manufacturer,
		AVTransport: av, Rendering: resolve(dev.findService("service:RenderingControl")),
	}
	if strings.Contains(strings.ToLower(dev.Manufacturer), "sonos") {
		s.Kind = "sonos"
		s.SonosPlayer = strings.TrimPrefix(id, "uuid:")
		// Sonos names look like "192.168.1.20 - Kitchen - RINCON_xxx"; the
		// room name sits in the middle.
		if parts := strings.Split(s.Name, " - "); len(parts) >= 2 {
			s.Name = strings.TrimSpace(parts[1])
		}
	}
	return s
}

// fetchUPnP downloads a device description and builds a Speaker from it.
func fetchUPnP(ctx context.Context, client *http.Client, loc, usn string) *Speaker {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	var desc upnpDesc
	if err := xml.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&desc); err != nil {
		return nil
	}
	return speakerFromDesc(&desc, loc, usn)
}

func ssdpDiscover(ctx context.Context, srcs []net.IP, wait time.Duration) []*Speaker {
	var mu sync.Mutex
	locations := map[string]string{} // location -> USN

	var wg sync.WaitGroup
	for _, src := range srcs {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: src})
		if err != nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(wait))
			_, _ = conn.WriteToUDP([]byte(ssdpSearch), ssdpGroup)
			resend := time.AfterFunc(wait/3, func() { _, _ = conn.WriteToUDP([]byte(ssdpSearch), ssdpGroup) })
			defer resend.Stop()
			buf := make([]byte, 4096)
			for {
				n, _, err := conn.ReadFromUDP(buf)
				if err != nil {
					return
				}
				resp, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(buf[:n])), nil)
				if err != nil {
					continue
				}
				if loc := resp.Header.Get("Location"); loc != "" {
					mu.Lock()
					locations[loc] = resp.Header.Get("Usn")
					mu.Unlock()
				}
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()

	client := &http.Client{Timeout: 3 * time.Second}
	var out []*Speaker
	seen := map[string]bool{}
	for loc, usn := range locations {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := fetchUPnP(ctx, client, loc, usn)
			if s == nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if seen[s.ID] {
				return
			}
			seen[s.ID] = true
			out = append(out, s)
		}()
	}
	wg.Wait()
	return out
}
