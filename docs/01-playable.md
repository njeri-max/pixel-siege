# 1. A playable game

One Go process holds the canvas in memory and talks to browsers over WebSockets.

```
browser --place--> server --(lock chunk, apply, queue)--> batch --every 50 ms--> all browsers
```

## Ideas in this version

**Write ordering.** If two players hit the same pixel, everyone must agree on who
won. The canvas is split into 64 chunks, each with its own lock and sequence
number. Updates are queued for broadcast while the lock is held, so every player
sees a chunk's changes in the order they happened. Players on different chunks
never wait for each other. See [canvas.go](../internal/canvas/canvas.go).

**Fan-out and batching.** Each pixel goes to every player. With 200 players placing
10 pixels a second, that is 2,000 x 200 = 400,000 messages a second. Sending one
batch every 50 ms makes it 20 x 200 = 4,000. The price is up to 50 ms of delay.
Pixels are 5-byte binary records, not JSON. See [hub.go](../internal/hub/hub.go).

**Backpressure.** A player on bad Wi-Fi reads slower than the game writes. Without
a limit, their queue would grow until the server ran out of memory. Each queue is
bounded, and a player who fills it is disconnected and rejoins with a fresh copy.

**Joining without gaps.** A new player needs the current canvas and every later
change. Fetching the canvas first would lose changes made before the subscription
starts. The client subscribes first, holds incoming updates, loads the canvas,
then replays them. See [net.ts](../web/src/net.ts).

**Optimistic UI.** Your pixel appears at once and is rolled back if refused.

**Backoff with jitter.** After an outage, clients wait longer between attempts, by
a random amount, so they don't all return at the same instant.

## Measured

200 bots at 10 pixels a second for 20 seconds, on an 8 GB Apple silicon laptop with
bots and server on the same machine: 39,768 sent, 39,768 acknowledged, no
disconnects, p50 0.16 ms, p99 1.2 ms. No real network is involved, so treat this
as a baseline to compare later milestones with.

## Try it

1. Run `make run` and `make bots`, and paint something.
2. Stop the server with Ctrl-C, then start it again.
3. The browser reconnects by itself, but **the canvas is empty**.

The only copy of the world was in one process's memory. Milestone 2 fixes that.

## Known gaps

- State is lost on restart (milestone 2).
- One process is a single point of failure (milestones 3 and 4).
- The ink limit exists only in the browser, so a script can ignore it, as the bots
  do (milestone 5).
