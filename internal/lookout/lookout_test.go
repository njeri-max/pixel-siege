package lookout

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOneMessagePerChange(t *testing.T) {
	var broken, mute error
	var sent []string
	l := &Lookout{Site: "x", After: 3, Look: func(context.Context) error { return broken },
		Tell: func(_ context.Context, s string) error {
			if mute == nil {
				sent = append(sent, s)
			}
			return mute
		}}
	look := func(n int) {
		for range n {
			l.Once(context.Background())
		}
	}
	look(3)
	broken = errors.New("no answer")
	look(2) // a hiccup
	broken = nil
	look(1)
	if len(sent) != 0 {
		t.Fatalf("too eager: %q", sent)
	}
	broken, mute = errors.New("no answer"), errors.New("offline")
	look(3)
	mute = nil // the message could not be sent at first
	look(5)
	if len(sent) != 1 || !strings.Contains(sent[0], "is down") {
		t.Fatalf("%q", sent)
	}
	broken = nil
	look(3)
	if len(sent) != 2 || !strings.Contains(sent[1], "is back") {
		t.Fatalf("%q", sent)
	}
}

func TestVisitorAndMessenger(t *testing.T) {
	code := 200
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "localhost" {
			t.Errorf("host = %q", r.Host)
		}
		if r.URL.Path == "/api/canvas" {
			w.WriteHeader(code)
		}
	}))
	defer site.Close()
	look := Visitor("localhost", site.Listener.Addr().String())
	if err := look(context.Background()); err != nil {
		t.Error(err)
	}
	code = 503
	if err := look(context.Background()); err == nil || !strings.Contains(err.Error(), "/api/canvas answers 503") {
		t.Errorf("err = %v", err)
	}
	// With any other address a certificate nobody signed is a problem.
	if err := Visitor("example.com", site.Listener.Addr().String())(context.Background()); err == nil {
		t.Error("believed a bad certificate")
	}

	var got string
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	}))
	if err := Messenger(hook.URL)(context.Background(), "hello"); err != nil || got != "hello" {
		t.Errorf("got %q, %v", got, err)
	}
	hook.Close()
	if err := Messenger(hook.URL+"/secret")(context.Background(), "hello"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("err = %v", err)
	}
}
