package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/hub"
)

func start(t *testing.T) (*httptest.Server, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	s := &Server{Canvas: canvas.New(), Hub: hub.New()}
	go s.Hub.Run(ctx, 5*time.Millisecond)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts, ctx
}

func dial(t *testing.T, ctx context.Context, url string) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(ctx, url+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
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

func TestPixelReachesOtherPlayerAndSnapshot(t *testing.T) {
	ts, ctx := start(t)
	alice, bob := dial(t, ctx, ts.URL), dial(t, ctx, ts.URL)

	// A reply proves the server has finished registering each player.
	for _, c := range []*websocket.Conn{alice, bob} {
		c.Write(ctx, websocket.MessageText, []byte(`{"t":"hello"}`))
		read(t, ctx, c, websocket.MessageText)
	}
	alice.Write(ctx, websocket.MessageText, []byte(`{"t":"place","id":"a1","x":300,"y":7,"team":2}`))

	var ack Reply
	json.Unmarshal(read(t, ctx, alice, websocket.MessageText), &ack)
	if ack.T != "ack" || ack.ID != "a1" || ack.Seq != 1 {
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
	c := dial(t, ctx, ts.URL)
	for _, msg := range []string{`nope`, `{"t":"dance"}`, `{"t":"place","x":-1,"team":1}`, `{"t":"place","team":9}`} {
		c.Write(ctx, websocket.MessageText, []byte(msg))
		var r Reply
		json.Unmarshal(read(t, ctx, c, websocket.MessageText), &r)
		if r.T != "err" || r.Msg == "" {
			t.Errorf("%s -> %+v", msg, r)
		}
	}
}
