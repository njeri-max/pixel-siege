package historian

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/record"
	"github.com/njeri-max/pixel-siege/internal/snapshot"
	"github.com/njeri-max/pixel-siege/internal/world"
)

// play downloads the film like a browser and returns the canvas after the last frame.
func play(t *testing.T, f *Film) (times []int64, px []uint8) {
	t.Helper()
	w := httptest.NewRecorder()
	f.ServeHTTP(w, httptest.NewRequest("GET", "/api/timelapse", nil))
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	z, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	n := int(binary.BigEndian.Uint32(b))
	b = b[4:]
	for range n {
		times = append(times, int64(binary.BigEndian.Uint64(b)))
		b = b[8:]
	}
	if len(b) != n*Side*Side {
		t.Fatalf("%d frames but %d bytes", n, len(b))
	}
	px = make([]uint8, Side*Side)
	for i, c := range b {
		if c != same {
			px[i%len(px)] = c
		}
	}
	return times, px
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("timed out waiting for ", what)
		}
	}
}

func (f *Film) caught() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.ready }

// The film must end with exactly the canvas that players see, even after bombs,
// shields, a deposed owner, clocks that disagree and frames being joined.
func TestFilmEndsWithTheRealCanvas(t *testing.T) {
	log := eventlog.NewMemory(canvas.NumChunks)
	add := func(id int, r record.Record) { log.Append(id, r.Encode(), func(int64, error) {}) }
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	for id := range canvas.NumChunks {
		x0, y0 := canvas.Corner(id)
		epoch := uint64(1)
		add(id, record.Record{Claim: true, Epoch: epoch})
		for i := range 1500 {
			r := record.Record{X: x0 + rand.IntN(canvas.ChunkSize)/4*4, Y: y0 + rand.IntN(canvas.ChunkSize)/4*4,
				Team: uint8(1 + rand.IntN(canvas.Teams)), Epoch: epoch,
				At: start + int64(i)*7_000 + rand.Int64N(20_000)} // so it sometimes goes back
			switch {
			case i%200 == 50:
				epoch++
				r = record.Record{Claim: true, Epoch: epoch, At: r.At}
			case i%200 < 60 && i > 200 && i%200 > 50:
				r.Epoch-- // from the owner before, too late
			case i%40 == 0:
				r.Item, r.Order, r.R = item.Bomb, string(rune('a'+i/40)), 12
			case i%75 == 0:
				r.Item, r.Order, r.R, r.Lasts = item.Shield, "s"+string(rune('a'+i/75)), 25, 60_000
			}
			add(id, r)
		}
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	film := &Film{Log: log}
	go film.Run(ctx)
	eventually(t, "the film", film.caught)
	times, px := play(t, film)
	if len(times) > maxFrames || len(times) < maxFrames/2-1 {
		t.Errorf("%d frames", len(times))
	}
	for i := 1; i < len(times); i++ {
		if times[i] <= times[i-1] {
			t.Fatal("frames are out of order")
		}
	}

	w := world.New(log, &snapshot.Memory{}, world.Hooks{})
	go w.Run(ctx)
	if err := w.OwnAll(ctx, 99); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the canvas", w.Ready)
	real, wrong := w.Canvas.Snapshot(), 0
	for i, c := range px {
		if real[i/Side*step*canvas.Size+i%Side*step] != c {
			wrong++
		}
	}
	if wrong > 0 {
		t.Errorf("%d pixels differ from the real canvas", wrong)
	}
	if _, news := film.Facts(); news {
		t.Error("old battles were told as news")
	}
}

func TestNewsIsToldOnce(t *testing.T) {
	log := eventlog.NewMemory(canvas.NumChunks)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	film := &Film{Log: log}
	go film.Run(ctx)
	eventually(t, "the film", film.caught)
	log.Append(0, record.Record{Item: item.Bomb, Order: "o", R: 12, X: 40, Y: 40, Team: 2, At: 1}.Encode(), func(int64, error) {})
	var x Facts
	eventually(t, "news", func() (ok bool) { x, ok = film.Facts(); return ok })
	if x.Bombs != 1 || x.Painted < 400 || x.Share[2] <= 0 || x.leader() != 2 {
		t.Errorf("%+v", x)
	}
	if _, again := film.Facts(); again {
		t.Error("told twice")
	}
	if line := Canned(x, 1); !strings.Contains(line, "Tide") {
		t.Error("a new leader is the biggest news:", line)
	}
}

// fake is a stand-in for the Claude API that gives one answer.
func fake(t *testing.T, code int, stop, text string, asked *map[string]any) Claude {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if asked != nil {
			json.NewDecoder(r.Body).Decode(asked)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "model": "test",
			"content": []any{map[string]any{"type": "text", "text": text}}, "stop_reason": stop,
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1}})
	}))
	t.Cleanup(s.Close)
	return Claude{anthropic.NewClient(option.WithBaseURL(s.URL), option.WithAPIKey("test"), option.WithMaxRetries(0)), "claude-opus-5-6"}
}

func TestClaude(t *testing.T) {
	x := Facts{Painted: 10}
	x.Share[3] = 12.5
	var asked map[string]any
	line, err := fake(t, 200, "end_turn", " Moss storms\nahead! ", &asked).Write(context.Background(), x, []string{"Before."})
	if err != nil || line != "Moss storms ahead!" {
		t.Errorf("%q %v", line, err)
	}
	sent, _ := json.Marshal(asked)
	for _, want := range []string{"Moss holds 12.5%", "Before.", `"effort":"low"`, `"fallbacks":"default"`, `"model":"claude-opus-5-6"`} {
		if !strings.Contains(string(sent), want) {
			t.Errorf("%s is missing from %s", want, sent)
		}
	}
	for name, c := range map[string]Claude{
		"an error":  fake(t, 400, "", "", nil),
		"a refusal": fake(t, 200, "refusal", "No.", nil),
		"an essay":  fake(t, 200, "end_turn", strings.Repeat("la ", 100), nil),
		"nothing":   fake(t, 200, "end_turn", "", nil),
	} {
		if line, err := c.Write(context.Background(), x, nil); err == nil {
			t.Errorf("%s was shown to players as %q", name, line)
		}
	}
}

// Whatever goes wrong with the AI, there is always a line, and it stops asking.
func TestTellerFallsBack(t *testing.T) {
	log := eventlog.NewMemory(canvas.NumChunks)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	film := &Film{Log: log}
	go film.Run(ctx)
	eventually(t, "the film", film.caught)
	asked := make(chan bool, 100)
	bad := fake(t, 500, "", "", nil)
	teller := &Teller{Film: film, Every: 5 * time.Millisecond, PerDay: 100, Write: func(ctx context.Context, x Facts, e []string) (string, error) {
		asked <- true
		return bad.Write(ctx, x, e)
	}}
	go teller.Run(ctx)
	told := map[int64]bool{}
	n := 0
	eventually(t, "ten lines", func() bool {
		log.Append(0, record.Record{X: n % 100, Y: 1, Team: 1, At: int64(n)}.Encode(), func(int64, error) {})
		n++
		w := httptest.NewRecorder()
		teller.ServeHTTP(w, nil)
		var l Line
		json.NewDecoder(w.Body).Decode(&l)
		if l.At != 0 && (l.By != "script" || l.Text == "") {
			t.Fatalf("%+v", l)
		}
		told[l.At] = true
		return len(told) > 10
	})
	if len(asked) != 3 {
		t.Errorf("asked %d times although it kept failing", len(asked))
	}
}
