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
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/njeri-max/pixel-siege/internal/api"
	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/ring"
)

const (
	broker  = "127.0.0.1:19092"
	storage = "127.0.0.1:8333"
	redis   = "127.0.0.1:6379"
	etcd    = "127.0.0.1:2379"
)

var names = []string{"canvas-1", "canvas-2", "canvas-3"}

// game is three canvas nodes and a gateway, run as ordinary processes so that
// they are easy to kill. The infrastructure runs in containers.
type game struct {
	t     *testing.T
	bin   string
	topic string
	addrs map[string]string
	procs map[string]*exec.Cmd
	key   string      // signs name tags
	ink   string      // plenty, as these tests want to paint fast
	tag   http.Header // of the player who paints

	mu         sync.Mutex
	next       int
	acked      map[int]uint8         // pixel index -> team
	ackedOn    [canvas.NumChunks]int // chunk -> pixels acknowledged
	unanswered int
	refused    int
}

var (
	buildOnce sync.Once
	binDir    string
	buildErr  error
)

// programs builds everything, once for all tests.
func programs(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		if binDir, buildErr = os.MkdirTemp("", "siege-test-"); buildErr != nil {
			return
		}
		if out, err := exec.Command("go", "build", "-o", binDir, "../cmd/...").CombinedOutput(); err != nil {
			buildErr = fmt.Errorf("build: %v\n%s", err, out)
		}
	})
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	return binDir
}

func TestMain(m *testing.M) {
	code := m.Run()
	if binDir != "" {
		os.RemoveAll(binDir)
	}
	os.Exit(code)
}

func newGame(t *testing.T) *game {
	t.Helper()
	for _, addr := range []string{broker, storage, redis, etcd} {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Fatalf("%v (run `make infra` first)", err)
		}
		c.Close()
	}
	// A new topic and bucket per run: every pixel starts blank, so finding it
	// painted later can only mean that it survived.
	g := &game{t: t, bin: programs(t), topic: "crash-" + strconv.FormatInt(time.Now().UnixNano(), 36),
		key: auth.RandomKey(), ink: "1000000", addrs: map[string]string{}, procs: map[string]*exec.Cmd{}, acked: map[int]uint8{}}
	for _, n := range append([]string{"gateway", "gateway-2", "shop", "shop-2", "historian"}, names...) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		g.addrs[n] = l.Addr().String()
		l.Close()
	}
	t.Cleanup(func() {
		for name := range g.procs {
			g.kill(name)
		}
		c, err := kgo.NewClient(kgo.SeedBrokers(broker))
		if err != nil {
			return
		}
		defer c.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		kadm.NewClient(c).DeleteTopics(ctx, g.topic)
		g.tidy(ctx)
	})
	for _, n := range names {
		g.start(n)
	}
	g.start("gateway")
	g.settled()
	return g
}

// tidy removes what a game stored. Every bucket reserves space even when nearly
// empty, so leaving them behind fills the storage after a few dozen games.
func (g *game) tidy(ctx context.Context) {
	rdb := bus.Connect(redis)
	defer rdb.Close()
	if keys, err := rdb.Keys(ctx, g.topic+":*").Result(); err == nil && len(keys) > 0 {
		rdb.Del(ctx, keys...)
	}
	c, err := minio.New(storage, &minio.Options{Creds: credentials.NewStaticV4(os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY"), "")})
	if err != nil {
		g.t.Error(err)
		return
	}
	for o := range c.ListObjects(ctx, g.topic, minio.ListObjectsOptions{Recursive: true}) {
		c.RemoveObject(ctx, g.topic, o.Key, minio.RemoveObjectOptions{})
	}
	if err := c.RemoveBucket(ctx, g.topic); err != nil {
		g.t.Error("could not remove the test's bucket:", err)
	}
}

// settled waits until the running nodes have shared out the chunks exactly as the
// ring says and the gateway can reach all of them. Faults are only interesting
// once every node owns something.
func (g *game) settled() {
	g.t.Helper()
	notes, err := coord.Connect([]string{etcd}, "/"+g.topic)
	if err != nil {
		g.t.Fatal(err)
	}
	defer notes.Close()
	var running []string
	for name := range g.procs {
		if slices.Contains(names, name) {
			running = append(running, name)
		}
	}
	want := ring.Assign(running, canvas.NumChunks)
	g.eventually("chunks to be shared out", func() bool {
		s, err := notes.Read(context.Background())
		if err != nil {
			return false
		}
		for id, cl := range s.Claims {
			if cl.Node != want[id] {
				return false
			}
		}
		return true
	})
	g.waitReady()
	g.eventually("the canvas to load", func() bool { _, err := g.canvas(); return err == nil })
}

func (g *game) start(name string) {
	g.t.Helper()
	cmd := exec.Command(filepath.Join(g.bin, "canvas"), "-name", name, "-addr", g.addrs[name], "-advertise", g.addrs[name],
		"-brokers", broker, "-topic", g.topic, "-s3", storage, "-bucket", g.topic, "-redis", redis,
		"-etcd", etcd, "-prefix", "/"+g.topic, "-snapshot-every", "1s")
	switch name {
	case "gateway", "gateway-2":
		// All games share one Redis, but they never run at the same time.
		cmd = exec.Command(filepath.Join(g.bin, "gateway"), "-addr", g.addrs[name], "-etcd", etcd,
			"-prefix", "/"+g.topic, "-redis", redis, "-web", "", "-scores", g.topic+":", "-ink", g.ink, "-ink-rate", g.ink, "-shop", g.addrs["shop"], "-control", "-name", name)
		cmd.Env = append(os.Environ(), "TOKEN_KEY="+g.key)
	case "shop", "shop-2":
		cmd = exec.Command(filepath.Join(g.bin, "shop"), "-addr", g.addrs[name], "-brokers", broker, "-topic", g.topic,
			"-etcd", etcd, "-prefix", "/"+g.topic, "-schema", g.topic, "-give-up", "4s", "-name", name, "-redis", redis)
		cmd.Env = append(os.Environ(), "DATABASE_URL="+database())
	case "historian":
		cmd = exec.Command(filepath.Join(g.bin, "historian"), "-addr", g.addrs[name], "-name", name, "-brokers", broker, "-topic", g.topic, "-redis", redis, "-every", "300ms")
		cmd.Env = append(os.Environ(), "ANTHROPIC_API_KEY=") // tests must not spend money
	case "scores", "scores-2":
		cmd = exec.Command(filepath.Join(g.bin, "scores"), "-brokers", broker, "-topic", g.topic, "-redis", redis, "-scores", g.topic+":")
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
	if g.tag == nil {
		if g.tag = g.join("Painter"); g.tag == nil {
			return
		}
	}
	conn, _, err := websocket.Dial(ctx, g.url("/ws"), &websocket.DialOptions{HTTPHeader: g.tag})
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
				g.ackedOn[canvas.ChunkOf(i%canvas.Size, i/canvas.Size)]++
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

// join returns the header of a new player, or nil if the game is not up.
func (g *game) join(name string) http.Header {
	resp, err := http.Post(g.url("/api/join"), "application/json", strings.NewReader(`{"name":"`+name+`"}`))
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if len(resp.Cookies()) == 0 {
		return nil
	}
	return http.Header{"Cookie": {resp.Cookies()[0].Name + "=" + resp.Cookies()[0].Value}}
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

func (g *game) counts() [canvas.NumChunks]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ackedOn
}

func (g *game) total() (n int) {
	for _, c := range g.counts() {
		n += c
	}
	return n
}

// healed waits until every chunk has accepted a new pixel and returns how long
// that took. Something must be painting.
func (g *game) healed() time.Duration {
	g.t.Helper()
	begin := time.Now()
	time.Sleep(300 * time.Millisecond) // let answers from before the fault arrive
	before := g.counts()
	g.eventually("every chunk to accept pixels", func() bool {
		for id, n := range g.counts() {
			if n == before[id] {
				return false
			}
		}
		return true
	})
	return time.Since(begin).Round(10 * time.Millisecond)
}

func (v *viewer) loads() int { v.mu.Lock(); defer v.mu.Unlock(); return v.reloads }

// A node dies and stays dead. The others must take over, and share again when it
// returns.
func TestCanvasNodeCrash(t *testing.T) {
	g := newGame(t)
	v := g.watch()
	stop := g.paint()
	g.healed()
	g.kill("canvas-2")
	after := g.healed()
	g.kill("canvas-3") // now one node has everything
	again := g.healed()
	g.start("canvas-2")
	g.start("canvas-3")
	g.settled()
	back := g.healed()
	stop()
	g.verify(v, fmt.Sprintf("3 nodes to 2 healed in %v, to 1 in %v, back to 3 (last chunk after %v)", after, again, back))
}

// A node freezes for long enough to be replaced, then wakes up with pixels still
// in its hands, believing nothing has happened.
func TestFrozenNode(t *testing.T) {
	g := newGame(t)
	v := g.watch()
	stop := g.paint()
	g.healed()
	frozen := g.procs["canvas-1"]
	frozen.Process.Signal(syscall.SIGSTOP)
	after := g.healed()
	frozen.Process.Signal(syscall.SIGCONT)
	exited := make(chan struct{})
	go func() { frozen.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Error("a deposed node should notice and stop")
	}
	delete(g.procs, "canvas-1")
	time.Sleep(500 * time.Millisecond)
	stop()
	g.verify(v, fmt.Sprintf("frozen node replaced in %v", after))
}

// A node is asked to stop, as in an upgrade. Players should barely notice.
func TestPoliteShutdown(t *testing.T) {
	g := newGame(t)
	v := g.watch()
	stop := g.paint()
	g.healed()
	loads := v.loads()
	g.procs["canvas-1"].Process.Signal(syscall.SIGTERM)
	after := g.healed()
	if err := g.procs["canvas-1"].Wait(); err != nil {
		t.Error("exit:", err)
	}
	delete(g.procs, "canvas-1")
	stop()
	if n := v.loads(); n != loads {
		t.Errorf("the viewer had to reload %d times", n-loads)
	}
	if after > 2*time.Second {
		t.Errorf("handover took %v", after)
	}
	g.verify(v, fmt.Sprintf("handed over in %v", after))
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
	before := g.total()
	time.Sleep(1500 * time.Millisecond)
	if worked := g.total() > before; worked != placingWorks {
		t.Errorf("%s down: placing worked = %v, want %v", service, worked, placingWorks)
	}
	if _, err := g.canvas(); err != nil {
		t.Errorf("%s down: the canvas must stay viewable: %v", service, err)
	}
	compose(t, "start", service)
	back := g.total()
	g.eventually("placing to work again", func() bool { return g.total() > back+500 })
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
func TestEtcdCrash(t *testing.T)     { outage(t, "etcd", true) }
