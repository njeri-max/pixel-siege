// Package auth gives players a signed name tag.
//
// The tag says who you are and is signed with a key only the gateways have. Any
// gateway can check one by itself, with no session table and no lookup. The price
// is that a tag cannot be taken back before it expires. What we can do is keep a
// short list of the players who are banned: see internal/guard.
package auth

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	goaway "github.com/TwiN/go-away"
	"github.com/golang-jwt/jwt/v5"
)

const (
	cookie   = "siege"
	issuer   = "pixel-siege"
	lifetime = 30 * 24 * time.Hour
	minKey   = 32 // bytes; a short key could be guessed offline from one tag
)

var (
	ErrBadName  = errors.New("names are 2 to 16 letters, numbers, spaces, - or _")
	ErrRudeName = errors.New("that name is a bit rude, pick another one")
)

type Player struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type claims struct {
	Name string `json:"name"`
	jwt.RegisteredClaims
}

// Signer makes and checks tags.
type Signer struct{ key []byte }

func NewSigner(key string) (*Signer, error) {
	if len(key) < minKey {
		return nil, errors.New("the token key must be at least 32 characters")
	}
	return &Signer{[]byte(key)}, nil
}

// RandomKey returns a key for a server that runs alone.
func RandomKey() string { return randomHex(32) }

func NewID() string { return randomHex(8) }

func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

// CleanName tidies a name and checks that it is allowed.
func CleanName(s string) (string, error) {
	s = strings.Join(strings.Fields(s), " ")
	if n := utf8.RuneCountInString(s); n < 2 || n > 16 {
		return "", ErrBadName
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune(" -_", r) {
			return "", ErrBadName
		}
	}
	// A word list only knows the usual suspects, and only in English. The rest is up
	// to a moderator.
	if goaway.IsProfane(s) {
		return "", ErrRudeName
	}
	return s, nil
}

func (s *Signer) Sign(p Player, now time.Time) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims{p.Name, jwt.RegisteredClaims{
		Issuer: issuer, Subject: p.ID, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(lifetime)),
	}}).SignedString(s.key)
}

func (s *Signer) Check(token string) (Player, error) {
	var c claims
	// Naming the one accepted method matters: otherwise a tag could ask to be
	// checked with a weaker one, or with none.
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return s.key, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(issuer), jwt.WithExpirationRequired())
	if err != nil {
		return Player{}, err
	}
	if c.Subject == "" {
		return Player{}, errors.New("token has no player")
	}
	return Player{ID: c.Subject, Name: c.Name}, nil
}

// Give puts the tag in a cookie that page scripts cannot read and other sites
// cannot send.
func (s *Signer) Give(w http.ResponseWriter, r *http.Request, p Player) error {
	token, err := s.Sign(p, time.Now())
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: token, Path: "/", MaxAge: int(lifetime.Seconds()),
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"})
	return nil
}

// Header returns a tag as a request header, for bots that run on our side.
func (s *Signer) Header(p Player) (http.Header, error) {
	token, err := s.Sign(p, time.Now())
	return http.Header{"Cookie": {cookie + "=" + token}}, err
}

// From returns the player who sent a request, if their tag is valid.
func (s *Signer) From(r *http.Request) (Player, bool) {
	c, err := r.Cookie(cookie)
	if err != nil {
		return Player{}, false
	}
	p, err := s.Check(c.Value)
	return p, err == nil
}
