package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/fleet"
)

// Fleet sees all servers and passes on orders.
type Fleet interface {
	List(ctx context.Context) ([]fleet.Server, error)
	Send(ctx context.Context, o fleet.Order) error
}

type fleetView struct {
	Servers []fleet.Server           `json:"servers"`
	Owners  [canvas.NumChunks]string `json:"owners"`
}

func (s *Server) loadFleet(ctx context.Context) (v fleetView, err error) {
	v.Servers, err = s.Fleet.List(ctx)
	if s.Owners != nil {
		v.Owners = s.Owners()
	}
	return v, err
}

func (s *Server) getFleet(w http.ResponseWriter, r *http.Request) {
	v, err := s.fleets.Get(r.Context())
	if err != nil {
		http.Error(w, "nobody is answering", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, "no-store", v)
}

// chaos breaks something. There is no login for this, as the game only listens on
// this computer; do not switch the control room on anywhere else. The header keeps
// other websites from pressing the buttons through your browser: they are not
// allowed to send it.
func (s *Server) chaos(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Control-Room") != "yes" {
		http.Error(w, "use the control room", http.StatusForbidden)
		return
	}
	var o fleet.Order
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&o); err != nil {
		http.Error(w, "malformed request", http.StatusBadRequest)
		return
	}
	if err := o.Check(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := s.Fleet.Send(r.Context(), o); err != nil {
		slog.Warn("order not sent", "err", err)
		http.Error(w, "could not pass that on", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
