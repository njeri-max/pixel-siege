package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/limit"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

func start(t *testing.T) (*httptest.Server, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	h, batch := hub.New(), &hub.Batch{}
	w := world.New(eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}, world.Hooks{Pixel: batch.Add})
	signer, _ := auth.NewSigner(auth.RandomKey())
	s := &Server{Hub: h, World: w, Auth: signer, Limits: limit.NewMemory(), Ink: limit.Bucket{Max: 5, Rate: .001}}
	go w.Run(ctx)
	w.OwnAll(ctx, 1)
	for !s.World.Ready() {
		time.Sleep(time.Millisecond)
	}
	go func() {
		for ; ctx.Err() == nil; time.Sleep(5 * time.Millisecond) {
			if b := batch.Take(); b != nil {
				h.Broadcast(hub.Message{Binary: true, Data: b})
			}
		}
	}()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, ctx
}

// join returns the header of a new player.
func join(t *testing.T, url, name string) http.Header {
	t.Helper()
	resp, err := http.Post(url+"/api/join", "application/json", strings.NewReader(`{"name":"`+name+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatal("join:", resp.Status)
	}
	c := resp.Cookies()[0]
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode {
		t.Error("the cookie is not protected")
	}
	return http.Header{"Cookie": {c.Name + "=" + c.Value}}
}

// dial connects, as a player if given a tag, and waits for the greeting.
func dial(t *testing.T, ctx context.Context, url string, tag http.Header) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, url+"/ws", &websocket.DialOptions{HTTPHeader: tag})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	if tag != nil {
		if r := reply(t, ctx, c); r.T != "hello" || r.Ink == nil {
			t.Fatalf("greeting = %+v", r)
		}
	}
	return c
}

// read returns the next frame of the wanted kind.
func read(t *testing.T, ctx context.Context, c *websocket.Conn, want websocket.MessageType) []byte {
	t.Helper()
	for {
		kind, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if kind == want {
			return data
		}
	}
}

func reply(t *testing.T, ctx context.Context, c *websocket.Conn) (r Reply) {
	t.Helper()
	json.Unmarshal(read(t, ctx, c, websocket.MessageText), &r)
	return r
}

func TestPixelReachesOtherPlayerAndSnapshot(t *testing.T) {
	ts, ctx := start(t)
	alice, bob := dial(t, ctx, ts.URL, join(t, ts.URL, "Alice")), dial(t, ctx, ts.URL, nil) // bob only watches

	// A reply proves the server has finished registering bob.
	bob.Write(ctx, websocket.MessageText, []byte(`{"t":"anything"}`))
	reply(t, ctx, bob)
	alice.Write(ctx, websocket.MessageText, []byte(`{"t":"place","id":"a1","x":300,"y":7,"team":2}`))

	var ack Reply
	json.Unmarshal(read(t, ctx, alice, websocket.MessageText), &ack)
	if ack.T != "ack" || ack.ID != "a1" || ack.Seq == 0 {
		t.Fatalf("ack = %+v", ack)
	}
	if got := read(t, ctx, bob, websocket.MessageBinary); string(got) != "\x01\x2c\x00\x07\x02" {
		t.Fatalf("bob got %v", got)
	}
	resp, err := http.Get(ts.URL + "/api/canvas") // Go's client undoes the gzip
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if len(body) != canvas.Size*canvas.Size || body[7*canvas.Size+300] != 2 {
		t.Fatalf("snapshot wrong, len %d", len(body))
	}
}

func TestBadMessagesGetErrorsNotDisconnects(t *testing.T) {
	ts, ctx := start(t)
	c := dial(t, ctx, ts.URL, join(t, ts.URL, "Clumsy"))
	for _, msg := range []string{`nope`, `{"t":"dance"}`, `{"t":"place","x":-1,"team":1}`, `{"t":"place","team":9}`} {
		c.Write(ctx, websocket.MessageText, []byte(msg))
		var r Reply
		json.Unmarshal(read(t, ctx, c, websocket.MessageText), &r)
		if r.T != "err" || r.Msg == "" {
			t.Errorf("%s -> %+v", msg, r)
		}
	}
}

func TestWatchersCannotPaint(t *testing.T) {
	ts, ctx := start(t)
	forged := http.Header{"Cookie": {"siege=not.a.token"}}
	for _, tag := range []http.Header{nil, forged} {
		c, _, err := websocket.Dial(ctx, ts.URL+"/ws", &websocket.DialOptions{HTTPHeader: tag})
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		c.Write(ctx, websocket.MessageText, []byte(`{"t":"place","id":"1","x":1,"y":1,"team":1}`))
		if r := reply(t, ctx, c); r.T != "err" || r.Msg != "join first" {
			t.Errorf("%+v", r)
		}
	}
}

func TestInkIsSharedByAllOfAPlayersTabs(t *testing.T) {
	ts, ctx := start(t)
	paint := func(tag http.Header) (acked int) {
		a, b := dial(t, ctx, ts.URL, tag), dial(t, ctx, ts.URL, tag)
		for i := range 10 {
			for _, c := range []*websocket.Conn{a, b} {
				c.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"t":"place","id":"%d","x":%d,"y":1,"team":1}`, i, i))
				if r := reply(t, ctx, c); r.T == "ack" {
					acked++
				} else if r.Msg != OutOfInk || *r.Ink != 0 {
					t.Errorf("%+v", r)
				}
			}
		}
		return acked
	}
	if n := paint(join(t, ts.URL, "Greedy")); n != 5 {
		t.Errorf("two tabs painted %d, want 5", n)
	}
	if n := paint(join(t, ts.URL, "Someone")); n != 5 {
		t.Errorf("another player painted %d, want 5", n)
	}
}

// stuck is a canvas that never answers.
type stuck struct{ Backend }

func (stuck) Ready() bool                                                         { return true }
func (stuck) Place(context.Context, string, int, int, uint8, func(uint64, error)) {}

func TestAFullGatewaySaysSoAtOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	signer, _ := auth.NewSigner(auth.RandomKey())
	s := &Server{Hub: hub.New(), World: stuck{}, Auth: signer, Limits: limit.NewMemory(), Ink: Ink, MaxPlayers: 2, MaxWaiting: 3}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	c := dial(t, ctx, ts.URL, join(t, ts.URL, "Early"))
	dial(t, ctx, ts.URL, join(t, ts.URL, "Second"))
	if _, resp, err := websocket.Dial(ctx, ts.URL+"/ws", nil); err == nil || resp == nil || resp.StatusCode != 503 || resp.Header.Get("Retry-After") == "" {
		t.Errorf("the third player should be told to come back later: %v", resp)
	}
	for i := range 4 {
		c.Write(ctx, websocket.MessageText, fmt.Appendf(nil, `{"t":"place","id":"%d","x":1,"y":1,"team":1}`, i))
	}
	if r := reply(t, ctx, c); r.ID != "3" || r.T != "err" { // the first three are still waiting
		t.Errorf("%+v", r)
	}
}

func TestRenamingKeepsYourID(t *testing.T) {
	ts, _ := start(t)
	send := func(method, path, body string, tag http.Header) (p auth.Player, resp *http.Response) {
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if tag != nil {
			req.Header = tag
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		json.NewDecoder(resp.Body).Decode(&p)
		return p, resp
	}
	if _, resp := send("GET", "/api/me", "", nil); resp.StatusCode != 401 {
		t.Error("a stranger got", resp.Status)
	}
	if _, resp := send("POST", "/api/join", `{"name":"<script>"}`, nil); resp.StatusCode != 400 {
		t.Error("a bad name got", resp.Status)
	}
	tag := join(t, ts.URL, "Before")
	was, _ := send("GET", "/api/me", "", tag)
	now, _ := send("POST", "/api/join", `{"name":"After"}`, tag)
	if was.Name != "Before" || now.Name != "After" || was.ID != now.ID || was.ID == "" {
		t.Errorf("%+v became %+v", was, now)
	}
}

func TestRefusesPlayersWhileRecovering(t *testing.T) {
	s := &Server{Hub: hub.New(), World: world.New(eventlog.NewMemory(canvas.NumChunks), &snapshot.Memory{}, world.Hooks{})}
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 503, "/api/canvas": 503, "/ws": 503} {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", path, rec.Code, want)
		}
	}
}
