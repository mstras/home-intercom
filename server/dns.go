package main

// Minimal DNS message encoding/decoding: just enough for mDNS service
// browsing (PTR / SRV / TXT / A records). Kept dependency-free on purpose.

import (
	"encoding/binary"
	"errors"
	"net"
	"strings"
)

const (
	dnsTypeA   = 1
	dnsTypePTR = 12
	dnsTypeTXT = 16
	dnsTypeSRV = 33
)

var errDNSShort = errors.New("dns: message too short")

type dnsRR struct {
	Name string
	Type uint16
	// Decoded payloads, depending on Type.
	Target string            // PTR target, SRV target
	Port   uint16            // SRV
	TXT    map[string]string // TXT key/values (keys lower-cased)
	IP     net.IP            // A
}

// buildQuery builds a standard query for a single question. ID 0 and a
// non-5353 source port make it a "legacy unicast" mDNS query (RFC 6762 §6.7),
// so responders reply directly to us and we never need to bind port 5353
// (which AirConnect's own mDNS responder is using on the host).
func buildQuery(name string, qtype uint16) []byte {
	b := make([]byte, 12, 64)
	binary.BigEndian.PutUint16(b[4:], 1) // QDCOUNT
	for _, label := range strings.Split(strings.TrimSuffix(name, "."), ".") {
		b = append(b, byte(len(label)))
		b = append(b, label...)
	}
	b = append(b, 0)
	b = binary.BigEndian.AppendUint16(b, qtype)
	b = binary.BigEndian.AppendUint16(b, 1) // class IN
	return b
}

// readName decodes a (possibly compressed) domain name starting at off and
// returns the name and the offset just past it in the original stream.
func readName(msg []byte, off int) (string, int, error) {
	var labels []string
	next := -1
	for jumps := 0; jumps < 32; {
		if off >= len(msg) {
			return "", 0, errDNSShort
		}
		l := int(msg[off])
		switch {
		case l == 0:
			if next < 0 {
				next = off + 1
			}
			return strings.Join(labels, "."), next, nil
		case l&0xC0 == 0xC0:
			if off+1 >= len(msg) {
				return "", 0, errDNSShort
			}
			if next < 0 {
				next = off + 2
			}
			off = int(binary.BigEndian.Uint16(msg[off:]) & 0x3FFF)
			jumps++
		default:
			if off+1+l > len(msg) {
				return "", 0, errDNSShort
			}
			labels = append(labels, string(msg[off+1:off+1+l]))
			off += 1 + l
		}
	}
	return "", 0, errors.New("dns: too many compression pointers")
}

// parseDNS returns every resource record (answers, authority, additional).
func parseDNS(msg []byte) ([]dnsRR, error) {
	if len(msg) < 12 {
		return nil, errDNSShort
	}
	qd := int(binary.BigEndian.Uint16(msg[4:]))
	total := int(binary.BigEndian.Uint16(msg[6:])) +
		int(binary.BigEndian.Uint16(msg[8:])) +
		int(binary.BigEndian.Uint16(msg[10:]))
	off := 12
	for i := 0; i < qd; i++ {
		_, n, err := readName(msg, off)
		if err != nil {
			return nil, err
		}
		off = n + 4
	}
	rrs := make([]dnsRR, 0, total)
	for i := 0; i < total; i++ {
		name, n, err := readName(msg, off)
		if err != nil {
			return rrs, err
		}
		if n+10 > len(msg) {
			return rrs, errDNSShort
		}
		rr := dnsRR{Name: name, Type: binary.BigEndian.Uint16(msg[n:])}
		rdlen := int(binary.BigEndian.Uint16(msg[n+8:]))
		start := n + 10
		end := start + rdlen
		if end > len(msg) {
			return rrs, errDNSShort
		}
		data := msg[start:end]
		switch rr.Type {
		case dnsTypeA:
			if len(data) == 4 {
				rr.IP = net.IPv4(data[0], data[1], data[2], data[3])
			}
		case dnsTypePTR:
			rr.Target, _, _ = readName(msg, start)
		case dnsTypeSRV:
			if len(data) >= 7 {
				rr.Port = binary.BigEndian.Uint16(data[4:])
				rr.Target, _, _ = readName(msg, start+6)
			}
		case dnsTypeTXT:
			rr.TXT = map[string]string{}
			for j := 0; j < len(data); {
				l := int(data[j])
				if j+1+l > len(data) {
					break
				}
				kv := string(data[j+1 : j+1+l])
				if k, v, ok := strings.Cut(kv, "="); ok {
					rr.TXT[strings.ToLower(k)] = v
				} else if kv != "" {
					rr.TXT[strings.ToLower(kv)] = ""
				}
				j += 1 + l
			}
		}
		rrs = append(rrs, rr)
		off = end
	}
	return rrs, nil
}
