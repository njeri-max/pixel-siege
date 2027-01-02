package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/limit"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

// purchases keeps one player from burying the shop in requests.
var purchases = limit.Bucket{Max: 20, Rate: 2}

type shieldView struct {
	X    uint32 `json:"x"`
	Y    uint32 `json:"y"`
	R    uint32 `json:"r"`
	Team uint32 `json:"team"`
	Left int64  `json:"left"` // milliseconds
}

// shopWindow is what everyone can see: what is for sale, and which shields are up.
type shopWindow struct {
	Open    bool                 `json:"open"`
	Items   map[string]item.Info `json:"items"`
	Shields []shieldView         `json:"shields"`
}

func (s *Server) loadShop(ctx context.Context) (shopWindow, error) {
	w := shopWindow{Items: item.Catalog, Shields: []shieldView{}}
	if s.Shop == nil {
		return w, nil
	}
	got, err := s.Shop.GetShields(ctx, &pb.GetShieldsRequest{})
	if err != nil {
		slog.Warn("shop is closed", "err", err)
		return w, nil // closed is an answer too, and the game goes on
	}
	w.Open = true
	for _, x := range got.Shields {
		w.Shields = append(w.Shields, shieldView{x.X, x.Y, x.R, x.Team, x.LeftMs})
	}
	return w, nil
}

func (s *Server) getShop(w http.ResponseWriter, r *http.Request) {
	view, err := s.shops.Get(r.Context())
	if err != nil {
		http.Error(w, "the shop is closed", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, "no-cache", view)
}

// buy passes an order to the shop. The browser makes up the order's id, so that it
// can send the same order again when it does not hear back.
func (s *Server) buy(w http.ResponseWriter, r *http.Request) {
	p, ok := s.Auth.From(r)
	if !ok {
		http.Error(w, "join first", http.StatusUnauthorized)
		return
	}
	if s.banned(p.ID) {
		http.Error(w, Banned, http.StatusForbidden)
		return
	}
	if s.Shop == nil {
		http.Error(w, "there is no shop here", http.StatusNotFound)
		return
	}
	if !s.Limits.Take(r.Context(), "buy:"+p.ID, purchases, 1).OK {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "one thing at a time", http.StatusTooManyRequests)
		return
	}
	var req struct {
		ID, Item   string
		X, Y, Team uint32
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	ctx, journey := telemetry.Begin(ctx, "buy", attribute.String("item", req.Item))
	got, err := s.Shop.Buy(ctx, &pb.BuyRequest{Player: p.ID, Id: req.ID, Item: req.Item, X: req.X, Y: req.Y, Team: req.Team})
	telemetry.End(journey, err)
	if err != nil {
		code := map[codes.Code]int{codes.InvalidArgument: 400, codes.FailedPrecondition: 402, codes.AlreadyExists: 409}[status.Code(err)]
		if code == 0 {
			slog.Warn("could not buy", "err", err)
			http.Error(w, "the shop is closed for a moment, try again", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, status.Convert(err).Message(), code)
		return
	}
	writeJSON(w, "no-store", map[string]any{"status": got.Status, "coins": got.Coins})
}
