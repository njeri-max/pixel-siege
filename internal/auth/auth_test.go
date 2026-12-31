package auth

import (
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func signer(t *testing.T) *Signer {
	s, err := NewSigner(RandomKey())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestTagWorksOnAnotherGateway(t *testing.T) {
	key := RandomKey()
	a, _ := NewSigner(key)
	b, _ := NewSigner(key)
	want := Player{ID: NewID(), Name: "Njeri"}
	token, err := a.Sign(want, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b.Check(token); err != nil || got != want {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestForgedTagsAreRefused(t *testing.T) {
	s, p := signer(t), Player{ID: "x", Name: "Mallory"}
	other, _ := signer(t).Sign(p, time.Now())
	expired, _ := s.Sign(p, time.Now().Add(-lifetime-time.Minute))
	good, _ := s.Sign(p, time.Now())
	parts := strings.Split(good, ".")
	swapped, _ := s.Sign(Player{ID: "victim", Name: "V"}, time.Now())
	valid := claims{"x", jwt.RegisteredClaims{Issuer: issuer, Subject: "x", ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))}}
	unsigned, _ := jwt.NewWithClaims(jwt.SigningMethodNone, valid).SignedString(jwt.UnsafeAllowNoneSignatureType)
	for name, token := range map[string]string{
		"another key": other, "expired": expired, "unsigned": unsigned, "empty": "",
		"edited": parts[0] + "." + strings.Split(swapped, ".")[1] + "." + parts[2],
	} {
		if _, err := s.Check(token); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewSigner("short"); err == nil {
		t.Error("a short key must be refused")
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{"  Pixel   Pat ": "Pixel Pat", "Zoë": "Zoë", "a": "", "<b>hi</b>": "",
		"seventeen letters": "", "a\nb": "a b", "": ""} {
		if got, err := CleanName(in); got != want || (err == nil) != (want != "") {
			t.Errorf("%q -> %q, %v", in, got, err)
		}
	}
}
