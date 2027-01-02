package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/limit"
)

// empty is a canvas that always has something to show and never saves.
type empty struct{ stuck }

func (empty) Snapshot(context.Context) ([]byte, error) { return []byte{0}, nil }

func TestStrictLimitsPerNetwork(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	signer, _ := auth.NewSigner(auth.RandomKey())
	two := limit.Bucket{Max: 2, Rate: .001}
	s := &Server{Hub: hub.New(), World: empty{}, Auth: signer, Limits: limit.NewMemory(), Ink: Ink, BehindProxy: true,
		WebDir: t.TempDir(), Strict: &Strict{Joins: two, Canvas: two, Sockets: 2}}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	ask := func(method, path, from string) int {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"name":"Nova"}`))
		req.Header.Set("X-Forwarded-For", from)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range [][2]string{{"POST", "/api/join"}, {"GET", "/api/canvas"}} {
		// Three addresses, but the last two IPv6 ones are the same home.
		got := []int{ask(c[0], c[1], "2001:db8::1"), ask(c[0], c[1], "2001:db8::2"), ask(c[0], c[1], "2001:db8::3"), ask(c[0], c[1], "192.0.2.1")}
		if got[0] != 200 || got[1] != 200 || got[2] != 429 || got[3] != 200 {
			t.Errorf("%v: %v", c, got)
		}
	}
	open := func(from string) (*websocket.Conn, int) {
		c, resp, err := websocket.Dial(ctx, ts.URL+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"X-Forwarded-For": {from}}})
		if err != nil {
			return nil, resp.StatusCode
		}
		return c, 101
	}
	first, _ := open("192.0.2.1")
	second, _ := open("192.0.2.1")
	if _, code := open("192.0.2.1"); code != 429 {
		t.Errorf("third game from one network: %d", code)
	}
	other, code := open("192.0.2.2")
	if code != 101 {
		t.Fatalf("another network: %d", code)
	}
	defer other.CloseNow()
	defer second.CloseNow()
	first.CloseNow()
	for c := (*websocket.Conn)(nil); c == nil; time.Sleep(5 * time.Millisecond) { // the place comes free
		if ctx.Err() != nil {
			t.Fatal("a closed game still counts")
		}
		if c, _ = open("192.0.2.1"); c != nil {
			defer c.CloseNow()
		}
	}
	for _, path := range []string{"/control.html", "/api/fleet"} {
		if code := ask("GET", path, "192.0.2.9"); code != 404 {
			t.Errorf("%s: %d, want 404", path, code)
		}
	}
}

func TestBannedPlayersStopAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var banned atomic.Bool
	signer, _ := auth.NewSigner(auth.RandomKey())
	s := &Server{Hub: hub.New(), World: empty{}, Auth: signer, Limits: limit.NewMemory(), Ink: Ink, Banned: func(string) bool { return banned.Load() }}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	tag := join(t, ts.URL, "Vandal")
	c := dial(t, ctx, ts.URL, tag)
	banned.Store(true) // while they are connected
	c.Write(ctx, websocket.MessageText, []byte(`{"t":"place","id":"1","x":1,"y":1,"team":1}`))
	if r := reply(t, ctx, c); r.T != "err" || r.Msg != Banned {
		t.Errorf("paint: %+v", r)
	}
	for _, path := range []string{"/api/join", "/api/buy"} {
		req, _ := http.NewRequest("POST", ts.URL+path, strings.NewReader(`{"name":"Again"}`))
		req.Header = tag.Clone()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Errorf("%s: %s", path, resp.Status)
		}
	}
}
