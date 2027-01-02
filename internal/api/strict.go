package api

import (
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"sync"

	"github.com/njeri-max/pixel-siege/internal/limit"
)

// Banned is what a banned player hears.
const Banned = "a moderator has stopped you from playing"

// Strict limits what one network address may do.
type Strict struct {
	Joins   limit.Bucket // new players and new names
	Canvas  limit.Bucket // downloads of the whole canvas, the biggest thing we send
	Sockets int          // open games per gateway
}

// Public still leaves room for a classroom behind one address.
var Public = Strict{Joins: limit.Bucket{Max: 40, Rate: .2}, Canvas: limit.Bucket{Max: 60, Rate: 2}, Sockets: 40}

func (s *Server) banned(player string) bool { return s.Banned != nil && s.Banned(player) }

func (s *Server) perVisitor(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Strict != nil {
			if res := s.Limits.Take(r.Context(), "canvas:"+s.address(r), s.Strict.Canvas, 1); !res.OK {
				w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(res.Wait.Seconds()))))
				http.Error(w, "slow down a little", http.StatusTooManyRequests)
				return
			}
		}
		next(w, r)
	}
}

// network turns an address into what one home or office has. With IPv6 that is a
// whole /64, and whoever has it can use a new address for every request.
func network(address string) string {
	a, err := netip.ParseAddr(address)
	if err != nil {
		return address
	}
	if a = a.Unmap(); a.Is6() {
		p, _ := a.WithZone("").Prefix(64)
		return p.String()
	}
	return a.String()
}

// perAddress counts open connections. It only lives in this process: a dead
// gateway's connections are gone too, so there is nothing to clean up elsewhere.
type perAddress struct {
	max  int
	mu   sync.Mutex
	open map[string]int
}

func (p *perAddress) enter(a string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open[a] >= p.max {
		return false
	}
	if p.open == nil {
		p.open = map[string]int{}
	}
	p.open[a]++
	return true
}

func (p *perAddress) leave(a string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.open[a]--; p.open[a] <= 0 {
		delete(p.open, a)
	}
}
