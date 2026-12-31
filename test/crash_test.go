//go:build integration

// Package test breaks a running system and checks that no acknowledged pixel is
// lost. It needs `make infra` and is run with `make crash`.
package test

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/ring"
)

const (
	broker  = "127.0.0.1:19092"
	storage = "127.0.0.1:8333"
	redis   = "127.0.0.1:6379"
)

var names = []string{"canvas-1", "canvas-2", "canvas-3"}

// game is three canvas nodes and a gateway, run as ordinary processes so that
// they are easy to kill. The infrastructure runs in containers.
type game struct {
	t     *testing.T
	bin   string
	topic string
	nodes string
	addrs map[string]string
	procs map[string]*exec.Cmd

	mu         sync.Mutex
	next       int
	acked      map[int]uint8 // pixel index -> team
	owners     []string
	ackedBy    map[string]int
	unanswered int
	refused    int
}

func newGame(t *testing.T) *game {
	t.Helper()
	for _, addr := range []string{broker, storage, redis} {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("%v (run `make infra` first)", err)
		}
		c.Close()
	}
	// A new topic and bucket per run: every pixel starts blank, so finding it
	// painted later can only mean that it survived.
	g := &game{t: t, bin: t.TempDir(), topic: "crash-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		addrs: map[string]string{}, procs: map[string]*exec.Cmd{}, acked: map[int]uint8{},
		ackedBy: map[string]int{}, owners: ring.Assign(names, canvas.NumChunks)}
	if out, err := exec.Command("go", "build", "-o", g.bin, "../cmd/...").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, n := range append([]string{"gateway"}, names...) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		g.addrs[n] = l.Addr().String()
		l.Close()
	}
	var list []string
	for _, n := range names {
		list = append(list, n+"="+g.addrs[n])
	}
	g.nodes = strings.Join(list, ",")
	t.Cleanup(func() {
		for name := range g.procs {
			g.kill(name)
		}
		c, err := kgo.NewClient(kgo.SeedBrokers(broker))
		if err != nil {
			return
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		kadm.NewClient(c).DeleteTopics(ctx, g.topic)
	})
	for _, n := range names {
		g.start(n)
	}
	g.start("gateway")
	g.waitReady()
	return g
}

func (g *game) start(name string) {
	g.t.Helper()
	cmd := exec.Command(filepath.Join(g.bin, "canvas"), "-name", name, "-nodes", g.nodes, "-addr", g.addrs[name],
		"-brokers", broker, "-topic", g.topic, "-s3", storage, "-bucket", g.topic, "-redis", redis, "-snapshot-every", "1s")
	if name == "gateway" {
		// All games share one Redis, but they never run at the same time.
		cmd = exec.Command(filepath.Join(g.bin, "gateway"), "-addr", g.addrs[name], "-nodes", g.nodes, "-redis", redis, "-web", "")
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		g.t.Fatal(err)
	}
	g.procs[name] = cmd
}

// waitReady returns how long it took until every chunk was online.
func (g *game) waitReady() time.Duration {
	g.t.Helper()
	begin := time.Now()
	g.eventually("the canvas to be ready", func() bool {
		resp, err := http.Get(g.url("/readyz"))
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	return time.Since(begin)
}

func (g *game) url(path string) string { return "http://" + g.addrs["gateway"] + path }

func (g *game) eventually(what string, ok func() bool) {
	g.t.Helper()
	for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			g.t.Fatal("timed out waiting for ", what)
		}
	}
}

func (g *game) kill(name string) {
	g.procs[name].Process.Kill() // SIGKILL: no chance to clean up
	g.procs[name].Wait()
	delete(g.procs, name)
}

// paint starts painting in the background. The returned function stops it.
func (g *game) paint() (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			g.paintOnce(ctx)
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return func() { cancel(); <-done }
}

// paintOnce writes to never-used pixels until ctx ends or the connection drops.
func (g *game) paintOnce(ctx context.Context) {
	conn, _, err := websocket.Dial(ctx, g.url("/ws"), nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	read := make(chan struct{})
	pending := map[int]uint8{}
	go func() {
		defer close(read)
		for {
			kind, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var r api.Reply
			if kind != websocket.MessageText || json.Unmarshal(data, &r) != nil || r.ID == "" {
				continue
			}
			i, _ := strconv.Atoi(r.ID)
			g.mu.Lock()
			if r.T == "ack" {
				g.acked[i] = pending[i]
				g.ackedBy[g.owners[canvas.ChunkOf(i%canvas.Size, i/canvas.Size)]]++
			} else {
				g.refused++
			}
			delete(pending, i)
			g.mu.Unlock()
		}
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for ctx.Err() == nil {
		<-tick.C
		g.mu.Lock()
		// 7919 is coprime with the canvas area, so this visits scattered pixels
		// without ever repeating one.
		i := g.next * 7919 % (canvas.Size * canvas.Size)
		team := uint8(g.next%canvas.Teams + 1)
		g.next++
		pending[i] = team
		g.mu.Unlock()
		b, _ := json.Marshal(api.Request{T: "place", ID: strconv.Itoa(i), X: i % canvas.Size, Y: i / canvas.Size, Team: team})
		wctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := conn.Write(wctx, websocket.MessageText, b)
		cancel()
		if err != nil {
			break
		}
	}
	select { // give replies already on their way time to arrive
	case <-read:
	case <-time.After(time.Second):
		conn.CloseNow()
		<-read
	}
	g.mu.Lock()
	g.unanswered += len(pending)
	g.mu.Unlock()
}

func (g *game) canvas() ([]byte, error) {
	resp, err := http.Get(g.url("/api/canvas"))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	px, err := io.ReadAll(resp.Body)
	if err == nil && len(px) != canvas.Size*canvas.Size {
		err = fmt.Errorf("HTTP %d with %d bytes", resp.StatusCode, len(px))
	}
	return px, err
}

// viewer is a player who only watches. It follows the same steps as the browser,
// so it shows whether people really see the true canvas.
type viewer struct {
	mu      sync.Mutex
	px      []byte
	reloads int
}

func (g *game) watch() *viewer {
	v := &viewer{}
	ctx, cancel := context.WithCancel(context.Background())
	g.t.Cleanup(cancel)
	go func() {
		for ; ctx.Err() == nil; time.Sleep(50 * time.Millisecond) {
			conn, _, err := websocket.Dial(ctx, g.url("/ws"), nil)
			if err != nil {
				continue
			}
			conn.SetReadLimit(1 << 20)
			// Connected first, so updates queue up while the canvas loads.
			px, err := g.canvas()
			if err != nil {
				conn.CloseNow()
				continue
			}
			v.mu.Lock()
			v.px = px
			v.reloads++
			v.mu.Unlock()
			for {
				kind, b, err := conn.Read(ctx)
				if err != nil {
					break
				}
				if kind != websocket.MessageBinary {
					continue
				}
				v.mu.Lock()
				for ; len(b) >= hub.UpdateSize; b = b[hub.UpdateSize:] {
					x, y := int(binary.BigEndian.Uint16(b)), int(binary.BigEndian.Uint16(b[2:]))
					v.px[y*canvas.Size+x] = b[4]
				}
				v.mu.Unlock()
			}
			conn.CloseNow()
		}
	}()
	g.eventually("the viewer to join", func() bool { v.mu.Lock(); defer v.mu.Unlock(); return v.px != nil })
	return v
}

// verify checks that every acknowledged pixel is on the canvas, and that the
// viewer ends up seeing exactly that canvas.
func (g *game) verify(v *viewer, what string) {
	g.t.Helper()
	var px []byte
	g.eventually("the whole canvas", func() (ok bool) {
		var err error
		px, err = g.canvas()
		return err == nil
	})
	lost := 0
	for i, team := range g.acked { // painting has stopped, so no lock is needed
		if px[i] != team {
			lost++
		}
	}
	if lost > 0 || len(g.acked) == 0 {
		g.t.Fatalf("lost %d of %d acknowledged pixels", lost, len(g.acked))
	}
	g.eventually("the viewer to see the true canvas", func() bool {
		px, err := g.canvas()
		v.mu.Lock()
		defer v.mu.Unlock()
		return err == nil && bytes.Equal(px, v.px)
	})
	g.t.Logf("%s: %d acknowledged, 0 lost (%d unanswered, %d refused), viewer correct after %d loads",
		what, len(g.acked), g.unanswered, g.refused, v.reloads)
}

func (g *game) ackedCounts() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return maps.Clone(g.ackedBy)
}

func TestCanvasNodeCrash(t *testing.T) {
	g := newGame(t)
	v := g.watch()
	for _, victim := range names {
		stop := g.paint()
		time.Sleep(1500 * time.Millisecond)
		g.kill(victim)
		time.Sleep(200 * time.Millisecond)
		before := g.ackedCounts()
		time.Sleep(time.Second)
		after := g.ackedCounts()
		for _, n := range names {
			if worked := after[n] > before[n]; worked == (n == victim) {
				t.Errorf("%s down: %s acknowledged %d pixels", victim, n, after[n]-before[n])
			}
		}
		g.start(victim)
		took := g.waitReady()
		time.Sleep(300 * time.Millisecond)
		stop()
		g.verify(v, fmt.Sprintf("killed %s, back in %v", victim, took.Round(time.Millisecond)))
	}
}

func TestGatewayCrash(t *testing.T) {
	g := newGame(t)
	v := g.watch()
	stop := g.paint()
	time.Sleep(time.Second)
	g.kill("gateway")
	time.Sleep(300 * time.Millisecond)
	g.start("gateway")
	g.waitReady()
	time.Sleep(time.Second)
	stop()
	g.verify(v, "killed the gateway")
}

func compose(t *testing.T, args ...string) {
	t.Helper()
	out, err := exec.Command("docker-compose", append([]string{"-f", "../deploy/compose.yml"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker-compose %v: %v\n%s", args, err, out)
	}
}

// outage kills a container under load and checks that everything recovers.
func outage(t *testing.T, service string, placingWorks bool) {
	g := newGame(t)
	v := g.watch()
	stop := g.paint()
	defer func() { stop() }()
	time.Sleep(1500 * time.Millisecond)
	t.Cleanup(func() { exec.Command("docker-compose", "-f", "../deploy/compose.yml", "start", service).Run() })
	compose(t, "kill", "-s", "SIGKILL", service)
	total := func() (n int) {
		for _, c := range g.ackedCounts() {
			n += c
		}
		return n
	}
	before := total()
	time.Sleep(1500 * time.Millisecond)
	if worked := total() > before; worked != placingWorks {
		t.Errorf("%s down: placing worked = %v, want %v", service, worked, placingWorks)
	}
	if _, err := g.canvas(); err != nil {
		t.Errorf("%s down: the canvas must stay viewable: %v", service, err)
	}
	compose(t, "start", service)
	back := total()
	g.eventually("placing to work again", func() bool { return total() > back+500 })
	stop()
	stop = func() {}
	for _, n := range names { // rebuild purely from what was stored
		g.kill(n)
		g.start(n)
	}
	g.waitReady()
	g.verify(v, "killed "+service)
}

func TestEventLogCrash(t *testing.T) { outage(t, "redpanda", false) }
func TestRedisCrash(t *testing.T)    { outage(t, "redis", true) }
