// Package api exposes the game over HTTP and WebSocket.
package api

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/njeri-max/pixel-siege/internal/hub"
)

const (
	outboxSize   = 256
	maxInFlight  = 64 // pixels one player may have waiting on the log
	writeTimeout = 5 * time.Second
	pingEvery    = 20 * time.Second
)

// Backend is whatever holds the canvas: one local world, or a cluster of nodes.
type Backend interface {
	// Ready reports whether players can be let in.
	Ready() bool
	// Place saves a pixel. done is called once, possibly later, and must not block.
	Place(x, y int, team uint8, done func(seq uint64, err error))
	// Snapshot returns the whole canvas in row-major order, one byte per pixel.
	Snapshot(ctx context.Context) ([]byte, error)
}

type Server struct {
	World  Backend
	Hub    *hub.Hub
	WebDir string // built frontend; empty disables static files
}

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
	T   string `json:"t"` // ack, err or online
	ID  string `json:"id,omitempty"`
	Seq uint64 `json:"seq,omitempty"`
	Msg string `json:"msg,omitempty"`
	N   int    `json:"n,omitempty"`
}

func (r Reply) message() hub.Message {
	b, _ := json.Marshal(r) // strings and numbers only: cannot fail
	return hub.Message{Data: b}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("GET /readyz", s.whenReady(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ready") }))
	mux.HandleFunc("GET /api/canvas", s.whenReady(s.getCanvas))
	mux.HandleFunc("GET /ws", s.whenReady(s.socket))
	if s.WebDir != "" {
		mux.Handle("GET /", http.FileServer(http.Dir(s.WebDir)))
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

func (s *Server) getCanvas(w http.ResponseWriter, r *http.Request) {
	snap, err := s.World.Snapshot(r.Context())
	if err != nil {
		slog.Warn("canvas not available", "err", err)
		w.Header().Set("Retry-After", "1")
		http.Error(w, "part of the canvas is offline, try again", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Accept-Encoding")
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		w.Write(snap)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	defer gz.Close()
	gz.Write(snap)
}

func (s *Server) socket(w http.ResponseWriter, r *http.Request) {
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
		s.handle(data, func(r Reply) {
			client.Send(r.message())
			<-slots
		})
	}
}

// handle calls reply exactly once, possibly later and from another goroutine.
func (s *Server) handle(data []byte, reply func(Reply)) {
	var req Request
	if err := json.Unmarshal(data, &req); err != nil {
		reply(Reply{T: "err", Msg: "malformed message"})
		return
	}
	if req.T != "place" {
		reply(Reply{T: "err", ID: req.ID, Msg: "unknown message type"})
		return
	}
	s.World.Place(req.X, req.Y, req.Team, func(seq uint64, err error) {
		if err != nil {
			reply(Reply{T: "err", ID: req.ID, Msg: err.Error()})
			return
		}
		reply(Reply{T: "ack", ID: req.ID, Seq: seq})
	})
}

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
