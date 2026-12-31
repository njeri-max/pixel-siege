package historian

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/njeri-max/pixel-siege/internal/breaker"
	"github.com/njeri-max/pixel-siege/internal/canvas"
)

var teams = [canvas.Teams + 1]string{"nobody", "Ember", "Tide", "Moss", "Sol"}

// Facts is what happened since the last time someone asked. There are no players in
// it: their names are private, and anyone could choose a name that is really an
// instruction to the AI.
type Facts struct {
	Share   [canvas.Teams + 1]float64 // percent of the canvas each team holds; 0 is empty
	Change  [canvas.Teams + 1]float64 // percentage points since last time
	Painted int
	Bombs   int
}

// Facts returns the news and starts a new page. ok is false if nothing happened.
func (f *Film) Facts() (x Facts, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.ready || f.painted == 0 {
		return x, false
	}
	const all = Side * Side
	for t, n := range f.held {
		x.Share[t] = 100 * float64(n) / all
		x.Change[t] = 100 * float64(n-f.before[t]) / all
	}
	x.Painted, x.Bombs = f.painted, f.bombs
	f.painted, f.bombs, f.before = 0, 0, f.held
	return x, true
}

func (x Facts) best(v [canvas.Teams + 1]float64, sign float64) int {
	t := 1
	for i := 2; i <= canvas.Teams; i++ {
		if sign*v[i] > sign*v[t] {
			t = i
		}
	}
	return t
}

func (x Facts) leader() int { return x.best(x.Share, 1) }

func (x Facts) String() string {
	var b strings.Builder
	for t := 1; t <= canvas.Teams; t++ {
		fmt.Fprintf(&b, "Team %s holds %.1f%% of the canvas (%+.2f points).\n", teams[t], x.Share[t], x.Change[t])
	}
	fmt.Fprintf(&b, "Empty: %.1f%%. Pixels painted: %d. Bombs that landed: %d.", x.Share[0], x.Painted, x.Bombs)
	return b.String()
}

// Canned picks a line that fits. It costs nothing and never fails.
func Canned(x Facts, was int) string {
	up, down, lead := x.best(x.Change, 1), x.best(x.Change, -1), x.leader()
	pick := func(lines ...string) string { return lines[rand.N(len(lines))] }
	switch {
	case was != 0 && lead != was:
		return pick(
			fmt.Sprintf("%s takes the lead! %s didn't see that coming.", teams[lead], teams[was]),
			fmt.Sprintf("New name at the top: %s, with %.1f%% of the canvas.", teams[lead], x.Share[lead]))
	case x.Bombs > 0:
		return pick(
			fmt.Sprintf("Boom! Bombs landed: %d. Mind the paint.", x.Bombs),
			fmt.Sprintf("Somebody went shopping. Bombs landed: %d.", x.Bombs))
	case x.Change[up] >= .05 && x.Change[down] <= -.05:
		return pick(
			fmt.Sprintf("%s is pushing forward, and %s is paying for it.", teams[up], teams[down]),
			fmt.Sprintf("%s is losing ground. %s says thank you.", teams[down], teams[up]))
	case x.Change[up] >= .05:
		return pick(
			fmt.Sprintf("%s is grabbing land while it's still free.", teams[up]),
			fmt.Sprintf("%s is spreading out. Anyone going to stop them?", teams[up]))
	}
	return pick(
		fmt.Sprintf("A quiet moment. %s still leads with %.1f%%.", teams[lead], x.Share[lead]),
		"A few pixels here, a few there. Somebody's planning something.")
}

const system = `You are the live commentator of Pixel Siege, a friendly game in which four teams paint over each other on one big shared canvas.

You get the numbers for the last few moments. Reply with the one line to show to the players: a single sentence of at most 20 words, with the energy of a sports commentator. Use everyday words and stick to what the numbers say. Point out what matters most, such as a lead changing, a big push or a bomb, rather than listing numbers. Do not repeat your earlier lines. No emoji, quotation marks or formatting.`

const maxLine = 180 // characters

// Claude asks the Claude API for a line.
type Claude struct {
	Client anthropic.Client
	Model  string
}

func (c Claude) Write(ctx context.Context, x Facts, earlier []string) (string, error) {
	ask := x.String()
	if len(earlier) > 0 {
		ask += "\n\nYour earlier lines:\n" + strings.Join(earlier, "\n")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	m, err := c.Client.Beta.Messages.New(ctx, anthropic.BetaMessageNewParams{
		Model:        c.Model,
		MaxTokens:    2000, // the line is short, but thinking counts too
		OutputConfig: anthropic.BetaOutputConfigParam{Effort: anthropic.BetaOutputConfigEffortLow},
		System:       []anthropic.BetaTextBlockParam{{Text: system}},
		Messages:     []anthropic.BetaMessageParam{anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(ask))},
		// If this model declines, let another one have a go.
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
	}, option.WithMaxRetries(1))
	if err != nil {
		return "", err
	}
	if m.StopReason != anthropic.BetaStopReasonEndTurn {
		return "", fmt.Errorf("stopped because of %q", m.StopReason)
	}
	var text strings.Builder
	for _, b := range m.Content {
		if t, ok := b.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(t.Text)
		}
	}
	line := strings.Join(strings.Fields(text.String()), " ")
	if line == "" || utf8.RuneCountInString(line) > maxLine {
		return "", errors.New("that is not one short line")
	}
	return line, nil
}

// Line is what players see.
type Line struct {
	Text string `json:"text"`
	By   string `json:"by"` // "claude" or "script"
	At   int64  `json:"at"` // Unix milliseconds
}

// Teller comments on a film.
type Teller struct {
	Film   *Film
	Every  time.Duration
	Write  func(ctx context.Context, x Facts, earlier []string) (string, error) // nil: canned lines only
	PerDay int                                                                  // most lines to ask Write for in 24 hours, as they cost money

	mu   sync.Mutex
	line Line
}

func (t *Teller) Run(ctx context.Context) {
	guard := &breaker.Breaker{Failures: 3, Rest: 5 * time.Minute}
	var earlier []string
	leader, asked, day := 0, 0, time.Now()
	tick := time.NewTicker(t.Every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		x, ok := t.Film.Facts()
		if !ok {
			continue // nobody is playing, so say nothing and spend nothing
		}
		if time.Since(day) > 24*time.Hour {
			asked, day = 0, time.Now()
		}
		l := Line{Text: Canned(x, leader), By: "script"}
		leader = x.leader()
		if t.Write != nil && asked < t.PerDay && guard.Allow() {
			asked++
			text, err := t.Write(ctx, x, earlier)
			guard.Done(err == nil)
			if err != nil {
				slog.Warn("no line from Claude, using a canned one", "err", err)
			} else {
				l = Line{Text: text, By: "claude"}
			}
		}
		earlier = append(earlier, l.Text)
		earlier = earlier[max(0, len(earlier)-3):]
		l.At = time.Now().UnixMilli()
		t.mu.Lock()
		t.line = l
		t.mu.Unlock()
	}
}

func (t *Teller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t.mu.Lock()
	l := t.line
	t.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(l)
}
