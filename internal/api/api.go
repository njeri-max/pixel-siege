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

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/hub"
)

const (
	outboxSize   = 64
	writeTimeout = 5 * time.Second
	pingEvery    = 20 * time.Second
)

type Server struct {
	Canvas *canvas.Canvas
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
	mux.HandleFunc("GET /api/canvas", s.getCanvas)
	mux.HandleFunc("GET /ws", s.socket)
	if s.WebDir != "" {
		mux.Handle("GET /", http.FileServer(http.Dir(s.WebDir)))
	}
	return mux
}

func (s *Server) getCanvas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Accept-Encoding")
	snap := s.Canvas.Snapshot()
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

	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		client.Send(s.handle(data).message())
	}
}

func (s *Server) handle(data []byte) Reply {
	var req Request
	if err := json.Unmarshal(data, &req); err != nil {
		return Reply{T: "err", Msg: "malformed message"}
	}
	if req.T != "place" {
		return Reply{T: "err", ID: req.ID, Msg: "unknown message type"}
	}
	ev, err := s.Canvas.Place(req.X, req.Y, req.Team, s.Hub.Publish)
	if err != nil {
		return Reply{T: "err", ID: req.ID, Msg: err.Error()}
	}
	return Reply{T: "ack", ID: req.ID, Seq: ev.Seq}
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
			slog.Info("dropping slow client")
			conn.Close(websocket.StatusPolicyViolation, "too slow, reconnect")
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

// AnnounceOnline tells everyone how many players are connected.
func (s *Server) AnnounceOnline(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Hub.Broadcast(Reply{T: "online", N: s.Hub.Online()}.message())
		}
	}
}
