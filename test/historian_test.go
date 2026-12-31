//go:build integration

package test

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/historian"
)

// The historian keeps nothing. Killed in the middle of a battle in which a canvas
// node dies too, it must come back with a film that ends exactly like the canvas.
func TestHistorian(t *testing.T) {
	g := newGame(t)
	g.start("historian")
	get := func(path string) []byte {
		resp, err := http.Get("http://" + g.addrs["historian"] + path) // unpacks gzip by itself
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			return nil
		}
		return b
	}
	v := g.watch()
	stop := g.paint()
	g.healed()
	g.eventually("a line of commentary", func() bool {
		var l historian.Line
		json.Unmarshal(get("/api/story"), &l)
		return l.Text != "" && l.By == "script"
	})
	g.kill("historian")
	g.kill("canvas-2")
	g.healed()
	g.start("historian")
	stop()
	wrong, frames := 0, 0
	g.eventually("the film to match the canvas", func() bool {
		film := get("/api/timelapse")
		px, err := g.canvas()
		if len(film) < 4 || err != nil {
			return false
		}
		frames = int(binary.BigEndian.Uint32(film))
		film = film[4+8*frames:]
		end := make([]byte, historian.Side*historian.Side)
		for i, c := range film {
			if c != 255 {
				end[i%len(end)] = c
			}
		}
		wrong = 0
		const step = canvas.Size / historian.Side
		for i, c := range end {
			if px[i/historian.Side*step*canvas.Size+i%historian.Side*step] != c {
				wrong++
			}
		}
		return wrong == 0 && frames > 0
	})
	g.verify(v, "the historian came back with the right film")
}
