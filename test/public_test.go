//go:build public

// The public game, from the outside. Start it first, then:
//
//	deploy/public/siege up
//	SITE=https://localhost:443 go test -tags public -count=1 -v -run Public ./test
//
// It bans its own player and makes a backup and restores it, so do not run it on a
// game that people are playing.
package test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

var insecure = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func siege(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("../deploy/public/siege", args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("siege %v: %v\n%s", args, err, out)
	}
	t.Logf("siege %s: %s", strings.Join(args, " "), out)
	return string(out)
}

func TestPublic(t *testing.T) {
	site := os.Getenv("SITE")
	if site == "" {
		t.Fatal("SITE is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, err := insecure.Get(site + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	canvas := func() []byte {
		t.Helper()
		for {
			if resp, b := get("/api/canvas"); resp.StatusCode == 200 {
				return b
			}
			if ctx.Err() != nil {
				t.Fatal("the canvas does not load")
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	canvas()

	resp, _ := get("/")
	for _, h := range []string{"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Referrer-Policy"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("no %s", h)
		}
	}
	for _, path := range []string{"/control.html", "/api/fleet", "/metrics"} {
		if resp, _ := get(path); resp.StatusCode != 404 {
			t.Errorf("%s: %s, want 404", path, resp.Status)
		}
	}
	post := func(path, body string, tag string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", site+path, strings.NewReader(body))
		req.Header.Set("Cookie", tag)
		resp, err := insecure.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	if resp, _ := post("/api/chaos", "{}", ""); resp.StatusCode < 400 {
		t.Errorf("chaos: %s", resp.Status)
	}
	if resp, _ := post("/api/join", `{"name":"fuck you"}`, ""); resp.StatusCode != 400 {
		t.Errorf("rude name: %s", resp.Status)
	}
	if resp, _ := post("/api/join", `{"name":"`+strings.Repeat("x", 1<<20)+`"}`, ""); resp.StatusCode < 400 {
		t.Errorf("huge request: %s", resp.Status)
	}

	type player struct {
		id, tag string
		ws      *websocket.Conn
	}
	join := func(name string) *player {
		t.Helper()
		resp, body := post("/api/join", `{"name":"`+name+`"}`, "")
		if resp.StatusCode != 200 {
			t.Fatal("join:", resp.Status, body)
		}
		c := resp.Cookies()[0]
		if !c.Secure || !c.HttpOnly {
			t.Error("the cookie is not protected")
		}
		p := &player{tag: c.Name + "=" + c.Value}
		var me struct{ ID string }
		json.Unmarshal([]byte(body), &me)
		p.id = me.ID
		return p
	}
	connect := func(p *player) {
		t.Helper()
		var err error
		p.ws, _, err = websocket.Dial(ctx, strings.Replace(site, "http", "ws", 1)+"/ws", &websocket.DialOptions{HTTPClient: &http.Client{Transport: insecure.Transport},
			HTTPHeader: http.Header{"Cookie": {p.tag}}})
		if err != nil {
			t.Fatal(err)
		}
		p.ws.SetReadLimit(1 << 20)
	}
	paint := func(p *player, x, y, team int) string { // the error, if any
		t.Helper()
		id := fmt.Sprint(time.Now().UnixNano())
		p.ws.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"t":"place","id":"%s","x":%d,"y":%d,"team":%d}`, id, x, y, team))
		for {
			_, b, err := p.ws.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var r struct{ T, ID, Msg string }
			if json.Unmarshal(b, &r) == nil && r.ID == id {
				return r.Msg
			}
		}
	}
	good, bad := join("Good"), join("Vandal")
	connect(good)
	connect(bad)
	x, y := int(time.Now().Unix()%900), int(time.Now().UnixNano()/1000%900)
	for i := range 20 {
		if msg := paint(good, x+i, y, 2); msg != "" {
			t.Fatal(msg)
		}
	}
	before := canvas()
	for i := range 40 { // half over the good player's work, half next to it
		if msg := paint(bad, x+i%20, y+i/20, 1); msg != "" {
			t.Fatal(msg)
		}
	}
	if bytes.Equal(canvas(), before) {
		t.Fatal("the vandal did nothing")
	}
	out := siege(t, "mod", "who", fmt.Sprint(x+10), fmt.Sprint(y), "3")
	if !regexp.MustCompile(bad.id + `\s+\d+ pixels\s+Vandal`).MatchString(out) {
		t.Errorf("who did not find %s", bad.id)
	}
	siege(t, "mod", "kick", bad.id)
	if msg := paint(bad, x, y, 1); !strings.Contains(msg, "moderator") {
		t.Errorf("the vandal can still paint: %q", msg)
	}
	if !bytes.Equal(canvas(), before) {
		t.Error("the vandalism is still there")
	}
	if msg := paint(good, x, y+5, 2); msg != "" {
		t.Error("the good player cannot paint:", msg)
	}

	saved := canvas()
	file := regexp.MustCompile(`backups/\S+\.tar\.gz`).FindString(siege(t, "backup"))
	if !bytes.Equal(canvas(), saved) {
		t.Error("the backup changed the canvas")
	}
	connect(good)
	paint(good, x, y+6, 3)
	if bytes.Equal(canvas(), saved) {
		t.Fatal("painting after the backup did nothing")
	}
	siege(t, "restore", file, "--yes")
	if !bytes.Equal(canvas(), saved) {
		t.Error("the restored canvas differs from the backup")
	}
	connect(bad)
	if msg := paint(bad, x, y, 1); !strings.Contains(msg, "moderator") {
		t.Errorf("the ban did not survive: %q", msg)
	}
	connect(good)
	if msg := paint(good, x, y+7, 2); msg != "" {
		t.Error("cannot paint after restoring:", msg)
	}
}
