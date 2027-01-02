// Package api exposes the game over HTTP and WebSocket.
package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/cache"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/hub"
	"github.com/njeri-max/pixel-siege/internal/limit"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/scores"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
	"github.com/njeri-max/pixel-siege/internal/world"
)

const (
	outboxSize   = 256
	maxInFlight  = 64 // pixels one player may have waiting on the log
	writeTimeout = 5 * time.Second
	pingEvery    = 20 * time.Second
	boardRows    = 10
)

// Ink is how much a player may paint.
var Ink = limit.Bucket{Max: 60, Rate: 12}

// joins limits new players per network address. It is generous, because a whole
// school or office can share one address.
var joins = limit.Bucket{Max: 500, Rate: 20}

// Backend is whatever holds the canvas: one local world, or a cluster of nodes.
type Backend interface {
	// Ready reports whether players can be let in.
	Ready() bool
	// Place saves a pixel. done is called once, possibly later, and must not block.
	Place(ctx context.Context, player string, x, y int, team uint8, done func(seq uint64, err error))
	// Snapshot returns the whole canvas in row-major order, one byte per pixel.
	Snapshot(ctx context.Context) ([]byte, error)
}

// Scores answers questions about the leaderboards.
type Scores interface {
	Named(ctx context.Context, id, name string) error
	Top(ctx context.Context, n int) (scores.Table, error)
	Mine(ctx context.Context, id string) (scores.Mine, error)
}

type Server struct {
	World  Backend
	Hub    *hub.Hub
	Auth   *auth.Signer
	Limits limit.Limiter
	Ink    limit.Bucket
	Scores Scores        // nil when nobody is counting
	Follow float64       // share of pixels to trace, from 0 to 1
	Shop   pb.ShopClient // nil when there is no shop
	WebDir string        // built frontend; empty disables static files
	// BehindProxy means only our own balancer can reach us, so the address it
	// reports can be believed. Otherwise anyone could make one up.
	BehindProxy bool

	// Limits on how much this gateway takes on. Beyond them it says no at once,
	// so that the people already playing do not suffer. 0 means no limit.
	MaxPlayers int
	MaxWaiting int64 // pixels on their way to being saved

	// Strict adds the limits per network address that a game on the internet needs.
	Strict *Strict
	// Banned reports whether a player may no longer paint. nil means nobody is.
	Banned func(player string) bool

	Fleet  Fleet                           // nil hides the control room
	Owners func() [canvas.NumChunks]string // who looks after each chunk

	Stats    Stats
	sockets  perAddress
	waiting  atomic.Int64
	canvases cache.Latest[picture]
	fleets   cache.Stale[fleetView]
	tables   cache.Stale[scores.Table]
	shops    cache.Stale[shopWindow]
}

// Stats counts since the start, for the control room.
type Stats struct {
	Saved, Fast, Bad atomic.Int64 // Fast is the part of Saved within the promise
}

// promise is what we aim for: see deploy/watch/rules.yml.
const promise = 250 * time.Millisecond

// picture is the whole canvas, compressed once for everyone who gets it.
type picture struct{ raw, gz []byte }

// Request is what a player sends. ID is echoed so replies can be matched.
type Request struct {
	T    string `json:"t"`
	ID   string `json:"id"`
	X    int    `json:"x"`
	Y    int    `json:"y"`
	Team uint8  `json:"team"`
}

// Reply is a control message to a player. Pixels travel as binary frames.
type Reply struct {
	T   string `json:"t"` // hello, ack, err or online
	ID  string `json:"id,omitempty"`
	Seq uint64 `json:"seq,omitempty"`
	Msg string `json:"msg,omitempty"`
	N   int    `json:"n,omitempty"`
	Ink *int   `json:"ink,omitempty"` // what is left, so browsers show the true number
}

func (r Reply) message() hub.Message {
	b, _ := json.Marshal(r) // strings and numbers only: cannot fail
	return hub.Message{Data: b}
}

func (s *Server) Handler() http.Handler {
	s.sockets.max = math.MaxInt
	if s.Strict != nil {
		s.sockets.max = s.Strict.Sockets
	}
	s.canvases.Load, s.canvases.Timeout = s.loadCanvas, 5*time.Second
	s.tables.Load, s.tables.Timeout, s.tables.Fresh, s.tables.TooOld = s.loadTable, 2*time.Second, time.Second, 5*time.Second
	s.shops.Load, s.shops.Timeout, s.shops.Fresh, s.shops.TooOld = s.loadShop, 2*time.Second, 500*time.Millisecond, 2*time.Second
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /readyz", s.whenReady(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ready") }))
	mux.HandleFunc("GET /api/canvas", s.whenReady(s.perVisitor(s.getCanvas)))
	mux.HandleFunc("POST /api/join", s.join)
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("GET /api/scores", s.getScores)
	mux.HandleFunc("GET /api/shop", s.getShop)
	mux.HandleFunc("POST /api/buy", s.buy)
	if s.Fleet != nil {
		s.fleets.Load, s.fleets.Timeout, s.fleets.Fresh, s.fleets.TooOld = s.loadFleet, time.Second, 400*time.Millisecond, time.Second
		mux.HandleFunc("GET /api/fleet", s.getFleet)
		mux.HandleFunc("POST /api/chaos", s.chaos)
	}
	mux.HandleFunc("GET /ws", s.whenReady(s.socket))
	if s.Fleet == nil { // without its servers the page would only be confusing
		mux.HandleFunc("GET /control.html", http.NotFound)
	}
	if s.WebDir != "" {
		mux.Handle("GET /", static(s.WebDir))
	}
	return mux
}

// whenReady refuses requests while the world is still being recovered. An honest
// "try again" is better than showing a half-loaded canvas.
func (s *Server) whenReady(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.World.Ready() {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "recovering the world", http.StatusServiceUnavailable)
			return
		}
		next(w, r)
	}
}

// static lets browsers keep files for a year if their name contains a hash of
// their content, since any change gives them a new name. The page that points to
// them is always checked.
func static(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})
}

func (s *Server) loadCanvas(ctx context.Context) (picture, error) {
	telemetry.CanvasLoads.Inc()
	raw, err := s.World.Snapshot(ctx)
	if err != nil {
		return picture{}, err
	}
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	gz.Write(raw) // writing to memory cannot fail
	gz.Close()
	return picture{raw, buf.Bytes()}, nil
}

// getCanvas may not be cached by anyone. See cache.Latest for what we do instead.
func (s *Server) getCanvas(w http.ResponseWriter, r *http.Request) {
	telemetry.CanvasRequests.Inc()
	pic, err := s.canvases.Get(r.Context())
	if err != nil {
		slog.Warn("canvas not available", "err", err)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "part of the canvas is offline, try again", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Accept-Encoding")
	body := pic.raw
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Header().Set("Content-Encoding", "gzip")
		body = pic.gz
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Write(body)
}

func (s *Server) loadTable(ctx context.Context) (scores.Table, error) {
	if s.Scores == nil {
		return scores.Table{Today: []scores.Row{}, Ever: []scores.Row{}}, nil
	}
	return s.Scores.Top(ctx, boardRows)
}

// getScores is the same for everyone and may be a little old, so it can be cached
// here, in browsers, and in anything in between.
func (s *Server) getScores(w http.ResponseWriter, r *http.Request) {
	t, err := s.tables.Get(r.Context())
	if err != nil {
		slog.Warn("scores not available", "err", err)
		http.Error(w, "no scores right now", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, "public, max-age=1, stale-while-revalidate=4", t)
}

func writeJSON(w http.ResponseWriter, caching string, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", caching)
	json.NewEncoder(w).Encode(v)
}

// join gives a new player a name tag. Someone who already has one keeps their ID,
// so this is also how you change your name.
func (s *Server) join(w http.ResponseWriter, r *http.Request) {
	bucket := joins
	if s.Strict != nil {
		bucket = s.Strict.Joins
	}
	if res := s.Limits.Take(r.Context(), "join:"+s.address(r), bucket, 1); !res.OK {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(res.Wait.Seconds()))))
		http.Error(w, "too many new players from your network, try again soon", http.StatusTooManyRequests)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	name, err := auth.CleanName(req.Name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p, ok := s.Auth.From(r)
	if !ok {
		p.ID = auth.NewID()
	} else if s.banned(p.ID) {
		http.Error(w, Banned, http.StatusForbidden)
		return
	}
	p.Name = name
	if err := s.Auth.Give(w, r, p); err != nil {
		slog.Error("could not sign a token", "err", err)
		http.Error(w, "could not join", http.StatusInternalServerError)
		return
	}
	s.remember(r.Context(), p)
	writeJSON(w, "no-store", p)
}

// remember stores the player's name for the leaderboard, which can do without.
func (s *Server) remember(ctx context.Context, p auth.Player) {
	if s.Scores == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := s.Scores.Named(ctx, p.ID, p.Name); err != nil {
		slog.Warn("name not stored", "err", err)
	}
}

func (s *Server) address(r *http.Request) string {
	if s.BehindProxy {
		// Our balancer replaces whatever the visitor put here.
		if a := r.Header.Get("X-Forwarded-For"); a != "" {
			return network(a)
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return network(host)
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p, ok := s.Auth.From(r)
	if !ok {
		w.Header().Set("Cache-Control", "no-store")
		http.Error(w, "join first", http.StatusUnauthorized)
		return
	}
	reply := struct {
		auth.Player
		scores.Mine
		Coins *int64 `json:"coins,omitempty"` // missing while the shop is closed
	}{Player: p}
	if s.Shop != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if w, err := s.Shop.GetWallet(ctx, &pb.GetWalletRequest{Player: p.ID}); err == nil {
			reply.Coins = &w.Coins
		}
	}
	if s.Scores != nil {
		var err error
		if reply.Mine, err = s.Scores.Mine(r.Context(), p.ID); err != nil {
			slog.Warn("score not available", "err", err) // who you are matters more
		}
	}
	writeJSON(w, "private, no-store", reply)
}

// socket lets anyone watch. Only players with a valid name tag may paint.
func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
	if s.MaxPlayers > 0 && s.Hub.Online() >= s.MaxPlayers {
		telemetry.TurnedAway.Inc()
		w.Header().Set("Retry-After", "5")
		http.Error(w, "the battlefield is full, try again soon", http.StatusServiceUnavailable)
		return
	}
	from := s.address(r)
	if !s.sockets.enter(from) {
		telemetry.TurnedAway.Inc()
		http.Error(w, "too many open games from your network", http.StatusTooManyRequests)
		return
	}
	defer s.sockets.leave(from)
	conn, err := websocket.Accept(w, r, nil) // rejects cross-origin browsers
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1024)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	client := s.Hub.Join(outboxSize)
	defer s.Hub.Leave(client)

	go func() {
		defer cancel()
		writeLoop(ctx, conn, client)
	}()

	p := &painter{s: s}
	if p.Player, p.ok = s.Auth.From(r); p.ok {
		if !s.banned(p.ID) {
			s.remember(ctx, p.Player) // again, in case Redis has been wiped since they joined
		}
		left := s.Limits.Take(ctx, "ink:"+p.ID, s.Ink, 0)
		client.Send(Reply{T: "hello", Ink: whole(left)}.message())
	}

	// Placing waits for the disk, so pixels are pipelined: many can be in flight
	// at once. At the limit we stop reading, which slows the sender down.
	slots := make(chan struct{}, maxInFlight)
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return
		}
		p.handle(ctx, data, func(r Reply) {
			client.Send(r.message())
			<-slots
		})
	}
}

// painter is one connection. A player with several of them has one supply of ink.
type painter struct {
	auth.Player
	ok  bool
	s   *Server
	dry time.Time // no use asking for ink before this moment
}

func whole(r limit.Result) *int { n := int(r.Left); return &n }

// handle calls reply exactly once, possibly later and from another goroutine.
func (p *painter) handle(ctx context.Context, data []byte, reply func(Reply)) {
	var req Request
	refuse := func(msg string, ink *int) { reply(Reply{T: "err", ID: req.ID, Msg: msg, Ink: ink}) }
	if err := json.Unmarshal(data, &req); err != nil {
		refuse("malformed message", nil)
		return
	}
	if req.T != "place" {
		refuse("unknown message type", nil)
		return
	}
	if !p.ok {
		refuse("join first", nil)
		return
	}
	if p.s.banned(p.ID) {
		refuse(Banned, nil)
		return
	}
	if err := canvas.Validate(req.X, req.Y, req.Team); err != nil { // mistakes cost nothing
		telemetry.Pixels.WithLabelValues(telemetry.Invalid).Inc()
		refuse(err.Error(), nil)
		return
	}
	// If pixels come in faster than they can be saved, a queue only makes everyone
	// slow. This costs no ink.
	if p.s.MaxWaiting > 0 && p.s.waiting.Load() >= p.s.MaxWaiting {
		telemetry.Pixels.WithLabelValues(telemetry.Busy).Inc()
		p.s.Stats.Bad.Add(1)
		refuse("too busy, try again", nil)
		return
	}
	// Remembering that the bucket is empty lets us turn a flood away without
	// asking Redis about every message in it.
	none := 0
	began := time.Now()
	if began.Before(p.dry) {
		telemetry.Pixels.WithLabelValues(telemetry.OutOfInk).Inc()
		refuse(OutOfInk, &none)
		return
	}
	// Following every pixel would cost more than painting it, so we pick a few.
	pctx, journey := ctx, trace.SpanFromContext(context.Background())
	if rand.Float64() < p.s.Follow {
		pctx, journey = telemetry.Begin(ctx, "paint", attribute.Int("x", req.X), attribute.Int("y", req.Y))
	}
	_, asking := telemetry.Step(pctx, "check ink")
	got := p.s.Limits.Take(ctx, "ink:"+p.ID, p.s.Ink, 1)
	asking.End()
	if !got.OK {
		telemetry.Pixels.WithLabelValues(telemetry.OutOfInk).Inc()
		journey.End()
		p.dry = time.Now().Add(got.Wait)
		refuse(OutOfInk, whole(got))
		return
	}
	ink := whole(got)
	p.s.waiting.Add(1)
	p.s.World.Place(pctx, p.ID, req.X, req.Y, req.Team, func(seq uint64, err error) {
		p.s.waiting.Add(-1)
		result, took := outcome(err), time.Since(began)
		telemetry.Pixels.WithLabelValues(result).Inc()
		switch {
		case result == telemetry.Saved:
			p.s.Stats.Saved.Add(1)
			if took <= promise {
				p.s.Stats.Fast.Add(1)
			}
		case result != telemetry.Shielded:
			p.s.Stats.Bad.Add(1)
		}
		telemetry.End(journey, err)
		if err != nil {
			refuse(err.Error(), ink)
			return
		}
		telemetry.PixelSeconds.Observe(took.Seconds())
		reply(Reply{T: "ack", ID: req.ID, Seq: seq, Ink: ink})
	})
}

// outcome sorts a reply for the metrics. Errors cross the network as text.
func outcome(err error) string {
	switch {
	case err == nil:
		return telemetry.Saved
	case err.Error() == world.ErrShielded.Error():
		return telemetry.Shielded
	case err.Error() == world.ErrNotDurable.Error():
		return telemetry.Failed
	}
	return telemetry.Offline
}

// OutOfInk is what a player hears when they paint faster than their ink refills.
const OutOfInk = "out of ink"

// writeLoop is the only goroutine that writes to the connection.
func writeLoop(ctx context.Context, conn *websocket.Conn, c *hub.Client) {
	ping := time.NewTicker(pingEvery)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.Done:
			conn.Close(websocket.StatusTryAgainLater, "fell behind, reconnect for a fresh canvas")
			return
		case <-ping.C:
			if err := withTimeout(ctx, conn.Ping); err != nil {
				return
			}
		case m := <-c.Out:
			kind := websocket.MessageText
			if m.Binary {
				kind = websocket.MessageBinary
			}
			err := withTimeout(ctx, func(ctx context.Context) error {
				return conn.Write(ctx, kind, m.Data)
			})
			if err != nil {
				return
			}
		}
	}
}

func withTimeout(ctx context.Context, f func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return f(ctx)
}

// Announce tells this server's players how many people are online.
func (s *Server) Announce(n int) { s.Hub.Broadcast(Reply{T: "online", N: n}.message()) }
