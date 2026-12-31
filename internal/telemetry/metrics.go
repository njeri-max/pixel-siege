package telemetry

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// How a pixel ended. The first is what we want and the next three are our fault.
// The rest are the rules of the game, and say nothing about how healthy we are.
const (
	Saved    = "saved"
	Offline  = "offline"
	Failed   = "failed"
	Busy     = "busy" // turned away because we have too much to do
	Shielded = "shielded"
	OutOfInk = "out_of_ink"
	Invalid  = "invalid"
)

// The bucket at 0.25 is the promise we make: see deploy/watch/rules.yml.
var seconds = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5}

func counter(name, help string, labels ...string) *prometheus.CounterVec {
	return promauto.NewCounterVec(prometheus.CounterOpts{Name: name, Help: help}, labels)
}

var (
	Pixels = counter("siege_pixels_total", "Pixels players tried to paint, by how it ended.", "result")

	PixelSeconds = promauto.NewHistogram(prometheus.HistogramOpts{Name: "siege_pixel_seconds",
		Help: "Time from receiving a pixel to knowing it is saved.", Buckets: seconds})
	LogSeconds = promauto.NewHistogram(prometheus.HistogramOpts{Name: "siege_log_write_seconds",
		Help: "Time for the event log to confirm a write.", Buckets: seconds})

	Players = promauto.NewGauge(prometheus.GaugeOpts{Name: "siege_players", Help: "Players connected to this gateway."})
	Chunks  = promauto.NewGauge(prometheus.GaugeOpts{Name: "siege_chunks", Help: "Chunks this canvas node looks after."})
	Reloads = promauto.NewCounter(prometheus.CounterOpts{Name: "siege_reloads_total",
		Help: "Times this gateway made its players load the canvas again."})

	CanvasRequests = promauto.NewCounter(prometheus.CounterOpts{Name: "siege_canvas_requests_total", Help: "Players who asked for the canvas."})
	CanvasLoads    = promauto.NewCounter(prometheus.CounterOpts{Name: "siege_canvas_loads_total", Help: "Times it was really fetched."})

	Snapshots = counter("siege_snapshots_total", "Snapshots saved, by result.", "result")
	LocalInk  = promauto.NewCounter(prometheus.CounterOpts{Name: "siege_ink_local_total", Help: "Ink counted locally because Redis was away."})

	TurnedAway = promauto.NewCounter(prometheus.CounterOpts{Name: "siege_turned_away_total", Help: "Connections refused because the gateway was full."})
	ShopOpen   = promauto.NewGauge(prometheus.GaugeOpts{Name: "siege_shop_breaker_open", Help: "1 while this gateway has stopped asking the shop."})

	Behind = promauto.NewGauge(prometheus.GaugeOpts{Name: "siege_behind",
		Help: "Records in the event log that this service has not counted yet."})
	Orders     = counter("siege_orders_total", "Settled orders.", "item", "status")
	Deliveries = counter("siege_deliveries_total", "Attempts to deliver an item.", "result")
)

func init() { // show zero rather than nothing before the first one happens
	for _, r := range []string{Saved, Offline, Failed, Busy, Shielded, OutOfInk, Invalid} {
		Pixels.WithLabelValues(r)
	}
	for _, i := range []string{"bomb", "shield"} {
		Orders.WithLabelValues(i, "done")
		Orders.WithLabelValues(i, "refunded")
	}
}
