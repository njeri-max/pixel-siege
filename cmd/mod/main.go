// Command mod is for moderators: find out who painted something, ban them, and undo
// what they did. It only runs on the server itself, so there is no admin page that
// anyone could break into.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"github.com/njeri-max/pixel-siege/internal/auth"
	"github.com/njeri-max/pixel-siege/internal/bus"
	"github.com/njeri-max/pixel-siege/internal/canvas"
	"github.com/njeri-max/pixel-siege/internal/cluster"
	"github.com/njeri-max/pixel-siege/internal/coord"
	"github.com/njeri-max/pixel-siege/internal/eventlog"
	"github.com/njeri-max/pixel-siege/internal/guard"
	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/pb"
	"github.com/njeri-max/pixel-siege/internal/scores"
)

const usage = `usage:
  mod who X Y [RADIUS]     who painted around here (radius 10 unless you say so)
  mod ban ID [REASON]      stop a player from painting, and hide their name
  mod unban ID             let them back in
  mod bans                 everyone who is banned
  mod undo ID [1h]         put back what a player painted, all of it or since a while ago
  mod kick ID [1h]         ban and undo in one go
`

var (
	brokers = flag.String("brokers", "127.0.0.1:19092", "comma-separated Kafka brokers")
	topic   = flag.String("topic", "pixels", "event log topic")
	etcd    = flag.String("etcd", "127.0.0.1:2379", "comma-separated etcd endpoints")
	prefix  = flag.String("prefix", "/siege", "etcd key prefix")
	redis   = flag.String("redis", "127.0.0.1:6379", "Redis address")
	board   = flag.String("scores", "scores:", "Redis key prefix of the leaderboards")
)

func main() {
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := run(ctx, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "mod:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("what should I do?\n%s", usage)
	}
	what, args := args[0], args[1:]
	needsID := what == "ban" || what == "unban" || what == "undo" || what == "kick"
	if needsID && (len(args) == 0 || args[0] == "") {
		return fmt.Errorf("%s whom? `mod who X Y` finds their ID", what)
	}
	since := int64(0)
	if (what == "undo" || what == "kick") && len(args) > 1 {
		d, err := time.ParseDuration(args[1])
		if err != nil || d <= 0 {
			return fmt.Errorf("%q is not a length of time; try 30m or 2h", args[1])
		}
		since = time.Now().Add(-d).UnixMilli()
	}
	notes, err := coord.Connect(strings.Split(*etcd, ","), *prefix)
	if err != nil {
		return err
	}
	defer notes.Close()

	switch what {
	case "who":
		return who(ctx, args)
	case "ban":
		return ban(ctx, notes, args[0], strings.Join(args[1:], " "))
	case "unban":
		ok, err := notes.Unban(ctx, args[0])
		if err == nil && !ok {
			return fmt.Errorf("%s was not banned", args[0])
		}
		return err
	case "bans":
		list, err := notes.Bans(ctx)
		for id, why := range list {
			fmt.Println(id, why)
		}
		if len(list) == 0 && err == nil {
			fmt.Println("nobody is banned")
		}
		return err
	case "undo":
		return undo(ctx, notes, args[0], since)
	case "kick":
		if err := ban(ctx, notes, args[0], "kicked"); err != nil {
			return err
		}
		// Every gateway has to know before we clean up, or they would carry on.
		time.Sleep(guard.Every + time.Second)
		return undo(ctx, notes, args[0], since)
	}
	return fmt.Errorf("I don't know %q\n%s", what, usage)
}

func ban(ctx context.Context, notes *coord.Client, id, why string) error {
	if err := notes.Ban(ctx, id, strings.TrimSpace(time.Now().UTC().Format("2006-01-02 15:04 ")+why)); err != nil {
		return err
	}
	fmt.Println("banned", id)
	rdb := bus.Connect(*redis)
	defer rdb.Close()
	if err := (scores.Board{Redis: rdb, Prefix: *board}).Named(ctx, id, "(banned)"); err != nil {
		return fmt.Errorf("they are banned, but their name is still on the leaderboard: %w", err)
	}
	return nil
}

func load(ctx context.Context, l *guard.Ledger) error {
	log, err := eventlog.OpenKafka(ctx, strings.Split(*brokers, ","), *topic, canvas.NumChunks)
	if err != nil {
		return err
	}
	defer log.Close()
	return l.Load(ctx, log)
}

func who(ctx context.Context, args []string) error {
	n := []int{0, 0, 10}
	if len(args) < 2 || len(args) > 3 {
		return fmt.Errorf("I need X and Y\n%s", usage)
	}
	for i, a := range args {
		v, err := strconv.Atoi(a)
		if err != nil || v < 0 {
			return fmt.Errorf("%q is not a position", a)
		}
		n[i] = v
	}
	l := &guard.Ledger{}
	if err := load(ctx, l); err != nil {
		return err
	}
	list := l.Who(n[0], n[1], n[2])
	if len(list) == 0 {
		fmt.Println("nobody we know of")
		return nil
	}
	rdb := bus.Connect(*redis)
	defer rdb.Close()
	names := scores.Board{Redis: rdb, Prefix: *board}
	for _, p := range list[:min(len(list), 20)] {
		fmt.Printf("%s  %6d pixels  %s\n", p.ID, p.Pixels, names.Name(ctx, p.ID))
	}
	return nil
}

func undo(ctx context.Context, notes *coord.Client, id string, since int64) error {
	l := &guard.Ledger{Vandal: id, Since: since}
	if err := load(ctx, l); err != nil {
		return err
	}
	repairs := l.Repairs()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := cluster.New(ctx)
	go notes.Follow(ctx, c.Update)
	order, pixels := "undo-"+auth.NewID(), 0
	for _, r := range repairs {
		req := &pb.UseRequest{Order: fmt.Sprintf("%s-%d", order, r.Team), Item: item.Repair, Chunk: uint32(r.Chunk), Team: uint32(r.Team),
			X: uint32(r.Points[0].X), Y: uint32(r.Points[0].Y), Cells: canvas.PackCells(r.Points)}
		for { // repeating is safe: an order counts once
			try, done := context.WithTimeout(ctx, 5*time.Second)
			_, err := c.Use(try, req)
			done()
			if err == nil {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("gave up after %d pixels, run it again: %w", pixels, err)
			case <-time.After(200 * time.Millisecond):
			}
		}
		pixels += len(r.Points)
	}
	fmt.Printf("put back %d pixels\n", pixels)
	return nil
}
