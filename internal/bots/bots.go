// Package bots plays the game badly but tirelessly.
package bots

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/canvas"
)

type stats struct {
	sent, acked, dry, failed, disconnects atomic.Int64

	mu  sync.Mutex
	lat []time.Duration
}

// Swarm is a crowd of bots.
type Swarm struct {
	URL  string // of the game's WebSocket
	Bots int
	Rate float64 // pixels per second per bot
	// Tag makes a name tag without asking the server, if we are trusted with the
	// key. Otherwise the bots join like everyone else.
	Tag func(name string) http.Header
}

// Run plays until ctx ends and returns a summary.
func (s Swarm) Run(ctx context.Context) string {
	var st stats
	var wg sync.WaitGroup
	begin := time.Now()
	for i := range s.Bots {
		wg.Go(func() {
			name := fmt.Sprintf("Bot %d", i+1)
			var tag http.Header
			if s.Tag != nil {
				tag = s.Tag(name)
				sleep(ctx, rand.N(time.Duration(s.Bots)*time.Millisecond)) // arrive over a few seconds
			} else {
				tag = join(ctx, s.URL, name)
			}
			for ctx.Err() == nil {
				err := play(ctx, s.URL, tag, uint8(i%canvas.Teams+1), s.Rate, &st)
				if err != nil && ctx.Err() == nil {
					st.disconnects.Add(1)
					sleep(ctx, time.Second+rand.N(time.Second))
				}
			}
		})
	}
	wg.Wait()

	secs := time.Since(begin).Seconds()
	slices.Sort(st.lat)
	pct := func(p float64) time.Duration {
		if len(st.lat) == 0 {
			return 0
		}
		return st.lat[int(p*float64(len(st.lat)-1))].Round(10 * time.Microsecond)
	}
	return fmt.Sprintf("bots=%d sent=%d acked=%d out-of-ink=%d rejected=%d disconnects=%d throughput=%.0f/s p50=%v p99=%v",
		s.Bots, st.sent.Load(), st.acked.Load(), st.dry.Load(), st.failed.Load(), st.disconnects.Load(),
		float64(st.acked.Load())/secs, pct(.5), pct(.99))
}

// join gets a bot its name tag, waiting politely if the server is busy.
func join(ctx context.Context, url, name string) http.Header {
	url = "http" + strings.TrimSuffix(strings.TrimPrefix(url, "ws"), "/ws") + "/api/join"
	body, _ := json.Marshal(map[string]string{"name": name})
	for ; ctx.Err() == nil; sleep(ctx, time.Second+rand.N(time.Second)) {
		req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
		if err != nil {
			continue
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			continue
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK && len(resp.Cookies()) > 0 {
			c := resp.Cookies()[0]
			return http.Header{"Cookie": {c.Name + "=" + c.Value}}
		}
	}
	return nil
}

// play runs one bot. It starts in its team's corner and paints blobs on its way to
// somewhere random, so sooner or later it runs into the others.
func play(ctx context.Context, url string, tag http.Header, team uint8, rate float64, st *stats) error {
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: tag})
	if err != nil {
		return err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(4 << 20)

	var mu sync.Mutex
	inflight := map[string]time.Time{}
	errc := make(chan error, 1)
	go func() {
		for {
			kind, msg, err := conn.Reader(ctx)
			var data []byte
			if err == nil && kind == websocket.MessageText {
				data, err = io.ReadAll(msg)
			} else if err == nil { // bots do not look at the canvas
				_, err = io.Copy(io.Discard, msg)
			}
			if err != nil {
				errc <- err
				return
			}
			var r api.Reply
			if json.Unmarshal(data, &r) != nil || (r.T != "ack" && r.T != "err") {
				continue
			}
			mu.Lock()
			at, ok := inflight[r.ID]
			delete(inflight, r.ID)
			mu.Unlock()
			if r.Msg == api.OutOfInk {
				st.dry.Add(1)
			} else if r.T == "err" {
				st.failed.Add(1)
			} else if ok {
				st.acked.Add(1)
				st.mu.Lock()
				st.lat = append(st.lat, time.Since(at))
				st.mu.Unlock()
			}
		}
	}()

	const q, stride = canvas.Size / 4, 45
	x, y := q+q*2*int((team-1)%2), q+q*2*int((team-1)/2)
	toX, toY := rand.IntN(canvas.Size), rand.IntN(canvas.Size)
	gap := time.Duration(float64(time.Second) / rate)
	sleep(ctx, rand.N(gap)) // avoid every bot firing at the same instant
	tick := time.NewTicker(gap)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			return err
		case <-tick.C:
		}
		if n%25 == 0 { // move the blob
			if max(toX-x, x-toX, toY-y, y-toY) < stride {
				toX, toY = rand.IntN(canvas.Size), rand.IntN(canvas.Size)
			}
			x = min(max(x+min(max(toX-x, -stride), stride)+rand.IntN(41)-20, 0), canvas.Size-1)
			y = min(max(y+min(max(toY-y, -stride), stride)+rand.IntN(41)-20, 0), canvas.Size-1)
		}
		req := api.Request{T: "place", ID: fmt.Sprint(n), Team: team,
			X: min(max(x+rand.IntN(9)-4, 0), canvas.Size-1),
			Y: min(max(y+rand.IntN(9)-4, 0), canvas.Size-1)}
		b, _ := json.Marshal(req)
		mu.Lock()
		inflight[req.ID] = time.Now()
		mu.Unlock()
		if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
			return err
		}
		st.sent.Add(1)
	}
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
