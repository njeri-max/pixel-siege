# 🏰 Pixel Siege

A multiplayer pixel war that I'm building so I can break it.

![Four teams fighting for the canvas, with 122 players online](docs/img/battle.png)

# 💡 The idea?

I wanted to learn system design by building something, not by staring at diagrams of boxes and arrows. So I picked a game: four teams, one shared canvas with a million pixels, everyone painting over everyone else, live.

It sounds simple until you ask the annoying questions. What if two people paint the same pixel? What if the server dies mid-battle? What if there are too many players for one machine? Every answer turned out to be a system design concept, and I add them one at a time.

My rule is that nothing gets added until the game needs it. And once it's in, I kill it on purpose and see what happens.

# 🎮 Play it

You'll need Docker and docker-compose. On a Mac I use Colima: `colima start --cpu 4 --memory 3`

```sh
make up      # open http://127.0.0.1:8080
make bots    # playing alone is boring, so this brings 40 bots (needs Go)
make down    # stops everything, your canvas is kept
```

Drag to paint, scroll to zoom, hold Space to move around. Open two windows on different teams and fight yourself.

No Docker? With Go and Node installed, `make run` gives you a small version that forgets everything when you close it.

# 🗺 How far I've got

| | Step | What it's really about |
|---|---|---|
| ✅ | [A game you can play](docs/01-playable.md) | WebSockets, batching, backpressure |
| ✅ | [It remembers](docs/02-durable.md) | event log, snapshots, crash recovery |
| ✅ | [More than one server](docs/03-scaled-out.md) | sharding, consistent hashing, gRPC, load balancing |
| ⏳ | It heals itself | leases, failover, fencing |
| | Fast and fair | caching, rate limiting, logins, leaderboards |
| | A shop with bombs and shields | transactions, sagas, idempotency |
| | Seeing inside it | metrics, tracing, dashboards |
| | A control room for breaking things | fault injection, circuit breakers, load shedding |
| | The finale | timelapse, an AI commentator, Kubernetes |

Each step has its own page with what I added, why, what went wrong and something to try yourself.

# 🧩 What happens when you paint a pixel

```
your browser
     |
  balancer          shares players between the gateways
     |
 gateways (2)       hold your connection, remember nothing
     |
canvas nodes (3)    each looks after its own part of the canvas
     |
 event log          every pixel ever painted, in order
```

Your pixel only counts once the event log has it on disk. Then the canvas node tells every gateway, and the gateways tell everyone playing.

# 💥 Does it survive?

`make crash` starts the game, keeps painting while it kills something, then checks that every pixel it was promised is still there. The last run on my laptop:

| What I killed | Saved pixels lost |
|---|---|
| Each of the 3 canvas nodes, one after the other | 0 of 8,022 |
| The gateway | 0 of 1,978 |
| The event log | 0 of 5,806 |
| Redis | 0 of 3,907 |

It also has a pretend player watching the whole time, to check that what people see on screen is the real canvas and not a stale one.

# 🔭 Not there yet

- If a canvas node dies, its part of the canvas can't be painted until it's back. The next step fixes that.
- The ink limit is only in the browser, so the bots happily ignore it.
- It runs on one laptop. There's no public link to play on yet.
