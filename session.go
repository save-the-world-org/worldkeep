package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"time"
)

// A session is the person's Infrared token, sealed (AES-GCM) into their own
// cookie. The hub keeps no token: not on its volume, not in its records, not
// in its logs. A token reaches the hub only with the request it is for.
//
// Signing in is pasting a token today, ideally one limited to one org
// (Infrared's "Limit to one org" on the You page). Infrared's sign-in serves
// the install's own tools alone, so a hub cannot send a person to it yet
// (README, Platform gaps); an authenticator that does would set the same
// session.

type session struct {
	Token   string    `json:"t"`
	User    string    `json:"u"`
	Name    string    `json:"n"`
	Expires time.Time `json:"e"`
}

const sessionCookie = "worldkeep"
const sessionFor = 12 * time.Hour

type sealer struct{ aead cipher.AEAD }

func newSealer(key string) (*sealer, error) {
	if len(key) < 32 {
		return nil, errors.New("HUB_SESSION_KEY must be 32 characters or more")
	}
	k := sha256.Sum256([]byte(key))
	b, err := aes.NewCipher(k[:])
	if err != nil {
		return nil, err
	}
	g, err := cipher.NewGCM(b)
	if err != nil {
		return nil, err
	}
	return &sealer{g}, nil
}

func (s *sealer) seal(v session) (string, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, []byte(sessionCookie))), nil
}

func (s *sealer) open(c string) (session, bool) {
	var v session
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(raw) < s.aead.NonceSize() {
		return v, false
	}
	plain, err := s.aead.Open(nil, raw[:s.aead.NonceSize()], raw[s.aead.NonceSize():], []byte(sessionCookie))
	if err != nil || json.Unmarshal(plain, &v) != nil || time.Now().After(v.Expires) || v.Token == "" {
		return session{}, false
	}
	return v, true
}

func (s *sealer) set(w http.ResponseWriter, v session) error {
	c, err := s.seal(v)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: c, Path: "/", Expires: v.Expires, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	return nil
}

func (s *sealer) get(r *http.Request) (session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, false
	}
	return s.open(c.Value)
}

func clearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: "", Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
}
