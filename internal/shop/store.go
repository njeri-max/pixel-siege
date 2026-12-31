// Package shop sells bombs and shields.
//
// A purchase changes two systems: coins in Postgres and pixels in the event log.
// No transaction spans both, so it is done as a saga: a chain of steps that each
// either succeed or can be made up for.
//
//  1. Take the coins and write down what must be delivered, in one transaction.
//  2. Deliver, and repeat until there is an answer. Repeating is harmless.
//  3. If it turns out to have had no effect, give the coins back.
package shop

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/njeri-max/pixel-siege/internal/item"
	"github.com/njeri-max/pixel-siege/internal/tally"
	"github.com/njeri-max/pixel-siege/internal/telemetry"
)

//go:embed schema.sql
var schema string

var (
	ErrPoor     = errors.New("not enough coins")
	ErrMismatch = errors.New("this order id was already used for something else")
)

const (
	pending  = "pending"
	done     = "done"
	refunded = "refunded"
)

// Store keeps wallets and orders in Postgres.
type Store struct{ db *pgxpool.Pool }

// Open connects and creates the tables. Several shops may start at once, so they
// take turns.
func Open(ctx context.Context, url, space string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	cfg.MaxConns = 10
	cfg.ConnConfig.RuntimeParams["search_path"] = space
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	err = pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(7777)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+pgx.Identifier{space}.Sanitize()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db}, nil
}

func (s *Store) Close() { s.db.Close() }

// --- Earning: see package tally ---

func (s *Store) Load(ctx context.Context) (map[int]tally.Position, error) {
	rows, err := s.db.Query(ctx, "SELECT partition, next, epoch FROM positions")
	if err != nil {
		return nil, err
	}
	at := map[int]tally.Position{}
	var id int
	var p tally.Position
	_, err = pgx.ForEachRow(rows, []any{&id, &p.Next, &p.Epoch}, func() error { at[id] = p; return nil })
	return at, err
}

func (s *Store) Save(ctx context.Context, b *tally.Batch) (ok bool, err error) {
	if len(b.From) == 0 {
		return true, nil
	}
	moved := errors.New("moved")
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		before, after := true, true
		for _, id := range slices.Sorted(maps.Keys(b.From)) { // in order, or two shops could wait for each other
			var p tally.Position
			if _, err := tx.Exec(ctx, "INSERT INTO positions VALUES ($1, 0, 0) ON CONFLICT DO NOTHING", id); err != nil {
				return err
			}
			err := tx.QueryRow(ctx, "SELECT next, epoch FROM positions WHERE partition = $1 FOR UPDATE", id).Scan(&p.Next, &p.Epoch)
			if err != nil {
				return err
			}
			before, after = before && p == b.From[id], after && p == b.To[id]
		}
		if !before {
			if after {
				return nil // counted already
			}
			return moved
		}
		for id, p := range b.To {
			if _, err := tx.Exec(ctx, "UPDATE positions SET next = $2, epoch = $3 WHERE partition = $1", id, p.Next, p.Epoch); err != nil {
				return err
			}
		}
		players := slices.Sorted(maps.Keys(b.Pixels))
		pixels := make([]int, len(players))
		for i, p := range players {
			pixels[i] = b.Pixels[p]
		}
		_, err := tx.Exec(ctx, `INSERT INTO wallets (player, pixels) SELECT * FROM unnest($1::text[], $2::bigint[])
			ON CONFLICT (player) DO UPDATE SET pixels = wallets.pixels + excluded.pixels`, players, pixels)
		return err
	})
	if errors.Is(err, moved) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) Coins(ctx context.Context, player string) (coins int64, err error) {
	err = s.db.QueryRow(ctx, "SELECT pixels / $2 - spent FROM wallets WHERE player = $1", player, item.PixelsPerCoin).Scan(&coins)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return coins, err
}

// --- Spending ---

// Order is one purchase.
type Order struct {
	ID, Player, Item string
	X, Y, Team       int
}

// Buy takes the coins and queues the delivery. Called again with the same order,
// it changes nothing.
func (s *Store) Buy(ctx context.Context, o Order) error {
	info, ok := item.Catalog[o.Item]
	if !ok {
		return fmt.Errorf("we do not sell %q", o.Item)
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO wallets (player) VALUES ($1) ON CONFLICT DO NOTHING", o.Player); err != nil {
			return err
		}
		// If the same order is being placed right now, this waits for it to finish.
		tag, err := tx.Exec(ctx, `INSERT INTO orders (id, player, item, x, y, r, team, lasts, price, trace)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) ON CONFLICT DO NOTHING`,
			o.ID, o.Player, o.Item, o.X, o.Y, info.Radius, o.Team, info.Lasts.Milliseconds(), info.Price, telemetry.Pack(ctx))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var was Order
			err := tx.QueryRow(ctx, "SELECT id, player, item, x, y, team FROM orders WHERE id = $1", o.ID).
				Scan(&was.ID, &was.Player, &was.Item, &was.X, &was.Y, &was.Team)
			if err == nil && was != o {
				err = ErrMismatch
			}
			return err
		}
		// Checking and paying are one statement. Reading the balance first would let
		// two purchases at the same moment both see enough for one.
		tag, err = tx.Exec(ctx, "UPDATE wallets SET spent = spent + $2 WHERE player = $1 AND pixels / $3 - spent >= $2",
			o.Player, info.Price, item.PixelsPerCoin)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrPoor // and the order disappears with the transaction
		}
		if _, err := tx.Exec(ctx, "INSERT INTO ledger (order_id, kind, coins) VALUES ($1, 'paid', $2)", o.ID, info.Price); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO outbox (order_id, chunk) SELECT $1, unnest($2::int[])", o.ID, item.Chunks(o.X, o.Y, info.Radius))
		return err
	})
}

func (s *Store) Status(ctx context.Context, id string) (status string, err error) {
	err = s.db.QueryRow(ctx, "SELECT status FROM orders WHERE id = $1", id).Scan(&status)
	return status, err
}

// Delivery is one row of the outbox, with all it takes to deliver it.
type Delivery struct {
	Order
	Chunk, R, Tries int
	Lasts           int64
	Age             time.Duration
	Trace           string
}

// Take hands out deliveries that are due. Nobody else gets them for a while, and
// if we crash they simply become due again. SKIP LOCKED lets several shops work
// through the same outbox without waiting for each other.
func (s *Store) Take(ctx context.Context, n int, lease time.Duration) ([]Delivery, error) {
	rows, err := s.db.Query(ctx, `
		UPDATE outbox b SET tries = tries + 1, due = now() + $2
		FROM orders o
		WHERE o.id = b.order_id AND (b.order_id, b.chunk) IN (
			SELECT order_id, chunk FROM outbox WHERE landed IS NULL AND due <= now()
			ORDER BY due LIMIT $1 FOR UPDATE SKIP LOCKED)
		RETURNING o.id, o.player, o.item, o.x, o.y, o.team, b.chunk, o.r, b.tries, o.lasts, now() - o.made, o.trace`, n, lease)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (d Delivery, err error) {
		err = row.Scan(&d.ID, &d.Player, &d.Item, &d.X, &d.Y, &d.Team, &d.Chunk, &d.R, &d.Tries, &d.Lasts, &d.Age, &d.Trace)
		return d, err
	})
}

// Later puts a delivery back.
func (s *Store) Later(ctx context.Context, d Delivery, wait time.Duration) error {
	_, err := s.db.Exec(ctx, "UPDATE outbox SET due = now() + $3 WHERE order_id = $1 AND chunk = $2 AND landed IS NULL", d.ID, d.Chunk, wait)
	return err
}

// Settle notes the answer for one part. With the last part, the order is done if
// any of them had an effect. Otherwise the coins go back.
func (s *Store) Settle(ctx context.Context, d Delivery, landed bool) error {
	settled := ""
	err := pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		var status string
		var price int64
		// The lock means that of two parts settling at once, one is really the last.
		err := tx.QueryRow(ctx, "SELECT status, price FROM orders WHERE id = $1 FOR UPDATE", d.ID).Scan(&status, &price)
		if err != nil || status != pending {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE outbox SET landed = $3 WHERE order_id = $1 AND chunk = $2 AND landed IS NULL", d.ID, d.Chunk, landed)
		if err != nil {
			return err
		}
		var open int
		var any bool
		err = tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE landed IS NULL), coalesce(bool_or(landed), false)
			FROM outbox WHERE order_id = $1`, d.ID).Scan(&open, &any)
		if err != nil || open > 0 {
			return err
		}
		status = done
		if !any {
			status = refunded
			if _, err := tx.Exec(ctx, "INSERT INTO ledger (order_id, kind, coins) VALUES ($1, 'refunded', $2)", d.ID, price); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE wallets SET spent = spent - $2 WHERE player = $1", d.Player, price); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, "UPDATE orders SET status = $2, settled = now() WHERE id = $1", d.ID, status)
		settled = status
		return err
	})
	if err == nil && settled != "" {
		telemetry.Orders.WithLabelValues(d.Item, settled).Inc()
	}
	return err
}

// Shield is one that is still up.
type Shield struct {
	X, Y, R, Team int
	Left          time.Duration
}

func (s *Store) Shields(ctx context.Context) ([]Shield, error) {
	rows, err := s.db.Query(ctx, `SELECT x, y, r, team, settled + lasts * interval '1 millisecond' - now() FROM orders
		WHERE item = 'shield' AND status = 'done' AND settled > now() - interval '1 hour'
		AND settled + lasts * interval '1 millisecond' > now()`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Shield])
}
