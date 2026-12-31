//go:build integration

// Package test breaks a running system and checks that no acknowledged pixel is
// lost. It needs `make infra` and is run with `make crash`.
package test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/canvas"
)

const (
	broker  = "127.0.0.1:19092"
	storage = "127.0.0.1:8333"
)

type game struct {
	t          *testing.T
	bin, addr  string
	topic      string
	cmd        *exec.Cmd
	mu         sync.Mutex
	next       int
	acked      map[int]uint8 // pixel index -> team
	unanswered int
	refused    int
}

func newGame(t *testing.T) *game {
	t.Helper()
	for _, addr := range []string{broker, storage} {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("%v (run `make infra` first)", err)
		}
		c.Close()
	}
	bin := filepath.Join(t.TempDir(), "server")
	if out, err := exec.Command("go", "build", "-o", bin, "../cmd/server").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// A new topic and bucket per run: every pixel starts blank, so finding it
	// painted later can only mean that it survived.
	g := &game{t: t, bin: bin, addr: l.Addr().String(), acked: map[int]uint8{},
		topic: "crash-" + strconv.FormatInt(time.Now().UnixNano(), 36)}
	t.Cleanup(func() {
		if g.cmd != nil {
			g.kill()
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
	return g
}

// start launches the server and returns how long it took to become ready.
func (g *game) start() time.Duration {
	g.t.Helper()
	g.cmd = exec.Command(g.bin, "-addr", g.addr, "-brokers", broker, "-topic", g.topic,
		"-s3", storage, "-bucket", g.topic, "-snapshot-every", "1s", "-web", "")
	g.cmd.Stderr = os.Stderr
	if err := g.cmd.Start(); err != nil {
		g.t.Fatal(err)
	}
	begin := time.Now()
	for time.Since(begin) < 40*time.Second {
		if resp, err := http.Get("http://" + g.addr + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return time.Since(begin)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	g.t.Fatal("server never became ready")
	return 0
}

func (g *game) kill() {
	g.cmd.Process.Kill() // SIGKILL: no chance to clean up
	g.cmd.Wait()
	g.cmd = nil
}

// paint writes to never-used pixels until ctx ends or the server dies.
func (g *game) paint(ctx context.Context) {
	conn, _, err := websocket.Dial(ctx, "ws://"+g.addr+"/ws", nil)
	if err != nil {
		g.t.Error(err)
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

// verify checks that every acknowledged pixel is on the canvas.
func (g *game) verify() {
	g.t.Helper()
	resp, err := http.Get("http://" + g.addr + "/api/canvas")
	if err != nil {
		g.t.Fatal(err)
	}
	defer resp.Body.Close()
	px, err := io.ReadAll(resp.Body)
	if err != nil || len(px) != canvas.Size*canvas.Size {
		g.t.Fatalf("canvas: %d bytes, %v", len(px), err)
	}
	lost := 0
	for i, team := range g.acked {
		if px[i] != team {
			lost++
		}
	}
	if lost > 0 || len(g.acked) == 0 {
		g.t.Fatalf("lost %d of %d acknowledged pixels", lost, len(g.acked))
	}
}

func (g *game) summary(what string) string {
	return fmt.Sprintf("%s: %d acknowledged, 0 lost (%d unanswered, %d refused)", what, len(g.acked), g.unanswered, g.refused)
}

func TestServerCrash(t *testing.T) {
	g := newGame(t)
	g.start()
	for round := range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { g.paint(ctx); close(done) }()
		time.Sleep(2500 * time.Millisecond) // long enough to have snapshots and newer log entries
		g.kill()
		<-done
		cancel()
		took := g.start()
		g.verify()
		t.Log(g.summary(fmt.Sprintf("kill %d, back in %v", round+1, took.Round(time.Millisecond))))
	}
}

func TestEventLogCrash(t *testing.T) {
	compose := func(args ...string) {
		t.Helper()
		out, err := exec.Command("docker-compose", append([]string{"-f", "../deploy/compose.yml"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker-compose %v: %v\n%s", args, err, out)
		}
	}
	g := newGame(t)
	g.start()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() { g.paint(ctx); close(done) }()
	time.Sleep(2 * time.Second)
	t.Cleanup(func() { exec.Command("docker-compose", "-f", "../deploy/compose.yml", "start", "redpanda").Run() })
	compose("kill", "-s", "SIGKILL", "redpanda")
	g.mu.Lock()
	before := len(g.acked)
	g.mu.Unlock()
	if resp, err := http.Get("http://" + g.addr + "/api/canvas"); err != nil || resp.StatusCode != 200 {
		t.Errorf("canvas must stay viewable while the log is down: %v", err)
	} else {
		resp.Body.Close()
	}
	time.Sleep(2 * time.Second)
	compose("start", "redpanda")

	for end := time.Now().Add(40 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		g.mu.Lock()
		resumed := len(g.acked) > before+500
		g.mu.Unlock()
		if resumed {
			break
		}
		if time.Now().After(end) {
			t.Fatal("placing never resumed")
		}
	}
	cancel()
	<-done
	g.kill()
	g.start() // rebuild purely from what the broker kept
	g.verify()
	t.Log(g.summary("event log killed"))
}
