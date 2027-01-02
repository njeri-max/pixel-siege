// Package coord is the shared notebook, kept in etcd, where canvas nodes sign in
// and write down which chunks they own.
//
// Everything a node writes hangs on its lease. A node that stops renewing the
// lease, for whatever reason, is crossed out of the notebook automatically.
package coord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"go.etcd.io/etcd/api/v3/v3rpc/rpctypes"
	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/njeri-max/pixel-siege/internal/canvas"
)

const timeout = 2 * time.Second

// Claim says who owns a chunk.
type Claim struct {
	Node  string `json:"node"`
	Addr  string `json:"addr"`
	Lease int64  `json:"-"`
	// Epoch is the etcd revision at which the claim was made. Revisions only ever
	// go up, so a later claim always has a higher epoch.
	Epoch uint64 `json:"-"`
}

// State is the whole notebook at one moment.
type State struct {
	Revision uint64
	Members  map[string]string // name -> address
	Claims   [canvas.NumChunks]Claim
}

type Client struct {
	etcd   *clientv3.Client
	prefix string
}

func Connect(endpoints []string, prefix string) (*Client, error) {
	c, err := clientv3.New(clientv3.Config{Endpoints: endpoints, DialTimeout: timeout,
		DialKeepAliveTime: 2 * time.Second, DialKeepAliveTimeout: 2 * time.Second})
	if err != nil {
		return nil, err
	}
	return &Client{etcd: c, prefix: strings.TrimSuffix(prefix, "/") + "/"}, nil
}

func (c *Client) Close() { c.etcd.Close() }

func (c *Client) member(name string) string { return c.prefix + "members/" + name }
func (c *Client) claim(id int) string       { return fmt.Sprintf("%sclaims/%02d", c.prefix, id) }

// tidy keys live outside the watched part, as only claimants need them.
func (c *Client) tidy(id int) string {
	return fmt.Sprintf("tidy/%s%02d", strings.TrimPrefix(c.prefix, "/"), id)
}

// Bans also live outside the watched part. They are here because this is the one
// small store that every gateway already talks to and that survives a restart.
const bans = "bans/"

func (c *Client) ban(player string) string {
	return bans + strings.TrimPrefix(c.prefix, "/") + player
}

// Ban keeps a player from painting until Unban. why is a note for moderators.
func (c *Client) Ban(ctx context.Context, player, why string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := c.etcd.Put(ctx, c.ban(player), why)
	return err
}

// Unban reports whether the player was banned at all.
func (c *Client) Unban(ctx context.Context, player string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.etcd.Delete(ctx, c.ban(player))
	return err == nil && resp.Deleted > 0, err
}

// Bans returns everyone who is banned, and why.
func (c *Client) Bans(ctx context.Context) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.etcd.Get(ctx, c.ban(""), clientv3.WithPrefix())
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, kv := range resp.Kvs {
		out[strings.TrimPrefix(string(kv.Key), c.ban(""))] = string(kv.Value)
	}
	return out, nil
}

// Read returns the current state.
func (c *Client) Read(ctx context.Context) (State, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := c.etcd.Get(ctx, c.prefix, clientv3.WithPrefix())
	if err != nil {
		return State{}, err
	}
	s := State{Revision: uint64(resp.Header.Revision), Members: map[string]string{}}
	for _, kv := range resp.Kvs {
		key := strings.TrimPrefix(string(kv.Key), c.prefix)
		if name, ok := strings.CutPrefix(key, "members/"); ok {
			s.Members[name] = string(kv.Value)
			continue
		}
		id, err := strconv.Atoi(strings.TrimPrefix(key, "claims/"))
		var cl Claim
		if err != nil || id < 0 || id >= canvas.NumChunks || json.Unmarshal(kv.Value, &cl) != nil {
			slog.Error("ignoring unknown key", "key", string(kv.Key))
			continue
		}
		cl.Epoch, cl.Lease = uint64(kv.ModRevision), kv.Lease
		s.Claims[id] = cl
	}
	return s, nil
}

// Follow calls fn with the current state, and again whenever it may have changed.
//
// It rereads everything each time rather than applying changes one by one. There
// is little to read, and a missed change then fixes itself. If etcd is down,
// everyone simply carries on with the last state they saw.
func (c *Client) Follow(ctx context.Context, fn func(State)) {
	watch := c.etcd.Watch(ctx, c.prefix, clientv3.WithPrefix())
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	down := false
	for {
		s, err := c.Read(ctx)
		if ctx.Err() != nil {
			return
		}
		if (err != nil) != down {
			down = err != nil
			slog.Warn("etcd connection changed", "down", down, "err", err)
		}
		if err == nil {
			fn(s)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case _, ok := <-watch:
			if !ok {
				watch = c.etcd.Watch(ctx, c.prefix, clientv3.WithPrefix())
			}
			time.Sleep(10 * time.Millisecond) // changes come in bursts: read them once
			for more := true; more; {
				select {
				case _, more = <-watch:
				default:
					more = false
				}
			}
		}
	}
}

// Lease is one node's membership.
type Lease struct {
	c          *Client
	ID         clientv3.LeaseID
	name, addr string
	ttl        time.Duration
}

// ErrLost means the lease ran out and others may have taken our chunks.
var ErrLost = errors.New("lease ran out")

// Join signs a node in. Its name must be unique among running nodes.
func (c *Client) Join(ctx context.Context, name, addr string, ttl time.Duration) (*Lease, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	g, err := c.etcd.Grant(ctx, int64(ttl/time.Second))
	if err != nil {
		return nil, err
	}
	_, err = c.etcd.Put(ctx, c.member(name), addr, clientv3.WithLease(g.ID))
	return &Lease{c: c, ID: g.ID, name: name, addr: addr, ttl: ttl}, err
}

// Keep renews the lease until ctx ends or etcd says it is gone.
//
// If etcd cannot be reached, the node keeps going. Nobody can claim its chunks
// without etcd either, and epochs in the log protect the canvas in any case.
func (l *Lease) Keep(ctx context.Context) error {
	t := time.NewTicker(l.ttl / 4)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
		rctx, cancel := context.WithTimeout(ctx, l.ttl/2)
		_, err := l.c.etcd.KeepAliveOnce(rctx, l.ID)
		cancel()
		if errors.Is(err, rpctypes.ErrLeaseNotFound) {
			return ErrLost
		}
	}
}

// Claim takes a chunk if nothing about it has changed since seen was read. clean
// is the epoch of its last owner to leave tidily.
func (l *Lease) Claim(ctx context.Context, id int, seen Claim) (epoch, clean uint64, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	key := l.c.claim(id)
	value, _ := json.Marshal(Claim{Node: l.name, Addr: l.addr})
	resp, err := l.c.etcd.Txn(ctx).
		If(clientv3.Compare(clientv3.ModRevision(key), "=", int64(seen.Epoch))).
		Then(clientv3.OpPut(key, string(value), clientv3.WithLease(l.ID)), clientv3.OpGet(l.c.tidy(id))).
		Commit()
	if err != nil || !resp.Succeeded {
		return 0, 0, false, err
	}
	if kvs := resp.Responses[1].GetResponseRange().Kvs; len(kvs) == 1 {
		clean, _ = strconv.ParseUint(string(kvs[0].Value), 10, 64)
	}
	return uint64(resp.Header.Revision), clean, true, nil
}

// Release gives a chunk back. tidy means players have been told about every pixel.
func (l *Lease) Release(ctx context.Context, id int, epoch uint64, tidy bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	key := l.c.claim(id)
	ops := []clientv3.Op{clientv3.OpDelete(key)}
	if tidy {
		ops = append(ops, clientv3.OpPut(l.c.tidy(id), strconv.FormatUint(epoch, 10)))
	}
	_, err := l.c.etcd.Txn(ctx).If(clientv3.Compare(clientv3.ModRevision(key), "=", int64(epoch))).Then(ops...).Commit()
	return err
}

// SignOut tells everyone we are leaving, while keeping our claims for now.
func (l *Lease) SignOut(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	_, err := l.c.etcd.Delete(ctx, l.c.member(l.name))
	return err
}

// Revoke ends the lease and removes whatever still hangs on it.
func (l *Lease) Revoke(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	l.c.etcd.Revoke(ctx, l.ID)
}
