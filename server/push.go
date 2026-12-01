package main

// Web Push without dependencies: VAPID (RFC 8292) JWTs signed with ES256,
// and aes128gcm payload encryption (RFC 8291). This is how a phone that has
// the PWA installed but closed still hears about an incoming call.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var errPushGone = errors.New("push subscription expired")

type Pusher struct {
	key     *ecdsa.PrivateKey
	pub     []byte // uncompressed P-256 point
	subject string
	client  *http.Client
}

// NewPusher loads the VAPID key from the store, creating one on first run.
func NewPusher(st *Store, subject string) (*Pusher, error) {
	var key *ecdsa.PrivateKey
	if enc := st.VAPIDPrivate(); enc != "" {
		der, err := base64.StdEncoding.DecodeString(enc)
		if err == nil {
			if k, err := x509.ParsePKCS8PrivateKey(der); err == nil {
				key, _ = k.(*ecdsa.PrivateKey)
			}
		}
	}
	if key == nil {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			return nil, err
		}
		if err := st.SetVAPIDPrivate(base64.StdEncoding.EncodeToString(der)); err != nil {
			return nil, err
		}
		key = k
	}
	epub, err := key.PublicKey.ECDH()
	if err != nil {
		return nil, err
	}
	if subject == "" {
		subject = "mailto:intercom@localhost"
	}
	return &Pusher{key: key, pub: epub.Bytes(), subject: subject, client: &http.Client{Timeout: 15 * time.Second}}, nil
}

// PublicKey is the applicationServerKey for PushManager.subscribe.
func (p *Pusher) PublicKey() string { return base64.RawURLEncoding.EncodeToString(p.pub) }

func (p *Pusher) vapidJWT(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding.EncodeToString
	header := b64([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, _ := json.Marshal(map[string]any{
		"aud": u.Scheme + "://" + u.Host,
		"exp": time.Now().Add(12 * time.Hour).Unix(),
		"sub": p.subject,
	})
	signing := header + "." + b64(claims)
	h := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, h[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + b64(sig), nil
}

func hmacSHA256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

func decodeB64(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	s = strings.NewReplacer("+", "-", "/", "_").Replace(s)
	return base64.RawURLEncoding.DecodeString(s)
}

// encryptPush implements RFC 8291 with a single aes128gcm record.
func encryptPush(sub *PushSub, plaintext []byte, salt []byte, asPriv *ecdh.PrivateKey) ([]byte, error) {
	uaPubBytes, err := decodeB64(sub.Keys.P256dh)
	if err != nil {
		return nil, fmt.Errorf("p256dh: %w", err)
	}
	authSecret, err := decodeB64(sub.Keys.Auth)
	if err != nil {
		return nil, fmt.Errorf("auth: %w", err)
	}
	uaPub, err := ecdh.P256().NewPublicKey(uaPubBytes)
	if err != nil {
		return nil, fmt.Errorf("p256dh: %w", err)
	}
	if asPriv == nil {
		if asPriv, err = ecdh.P256().GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
	}
	if salt == nil {
		salt = make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, err
		}
	}
	asPub := asPriv.PublicKey().Bytes()
	shared, err := asPriv.ECDH(uaPub)
	if err != nil {
		return nil, err
	}

	// IKM = HKDF(auth_secret, ecdh_secret, "WebPush: info\0" || ua_pub || as_pub, 32)
	prkKey := hmacSHA256(authSecret, shared)
	keyInfo := append(append(append([]byte("WebPush: info\x00"), uaPubBytes...), asPub...), 0x01)
	ikm := hmacSHA256(prkKey, keyInfo)

	prk := hmacSHA256(salt, ikm)
	cek := hmacSHA256(prk, []byte("Content-Encoding: aes128gcm\x00\x01"))[:16]
	nonce := hmacSHA256(prk, []byte("Content-Encoding: nonce\x00\x01"))[:12]

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	record := append(append([]byte(nil), plaintext...), 0x02) // last-record delimiter
	ct := gcm.Seal(nil, nonce, record, nil)

	var out bytes.Buffer
	out.Write(salt)
	_ = binary.Write(&out, binary.BigEndian, uint32(4096))
	out.WriteByte(byte(len(asPub)))
	out.Write(asPub)
	out.Write(ct)
	return out.Bytes(), nil
}

// Send delivers a JSON payload. errPushGone means the subscription should be dropped.
func (p *Pusher) Send(sub *PushSub, payload any, ttl time.Duration, urgent bool) error {
	if sub == nil || sub.Endpoint == "" {
		return errors.New("no subscription")
	}
	plain, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	body, err := encryptPush(sub, plain, nil, nil)
	if err != nil {
		return err
	}
	jwt, err := p.vapidJWT(sub.Endpoint)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, sub.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", fmt.Sprint(int(ttl.Seconds())))
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+p.PublicKey())
	if urgent {
		req.Header.Set("Urgency", "high")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return errPushGone
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("push: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}
