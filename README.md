# 🏰 Pixel Siege

A multiplayer pixel war that I built so I can break it.

![Picking a name and a team, painting a heart, dropping a bomb, putting up a shield, then crashing a server while everyone keeps playing](docs/img/play.gif)

That's the real game, with 250 bots as the other players.

# 💡 The idea?

I wanted to learn system design by building something, not by staring at diagrams of boxes and arrows. So I picked a game: four teams, one shared canvas with a million pixels, everyone painting over everyone else, live.

It sounds simple until you ask the annoying questions. What if two people paint the same pixel? What if the server dies mid-battle? What if there are too many players for one machine? Every answer turned out to be a system design concept, and I add them one at a time.

My rule is that nothing gets added until the game needs it. And once it's in, I kill it on purpose and see what happens.

# 🎮 Play it

There's no website to play it on yet, so you start your own copy. It's free, and everything stays on your computer.

**1. Get Docker.** I use Colima on my Mac:

```sh
brew install colima docker docker-compose
colima start --cpu 4 --memory 3
```

On Windows or Linux, [Docker Desktop](https://docs.docker.com/get-started/get-docker/) is the easy way. On Windows, do the next step inside [WSL](https://learn.microsoft.com/windows/wsl/install). You'll also need `git` and `make`, and `docker-compose version` should print a version. I've only played it on a Mac myself.

**2. Get the game and start it.**

```sh
git clone https://github.com/njeri-max/pixel-siege.git
cd pixel-siege
make up
```

The first time takes a few minutes and needs about 10 GB of free space. After that it's quick.

**3. Open http://127.0.0.1:8080** and pick a name.

# 🖌 How it works

You're on one of four teams, and the team with the most pixels is winning.

- **Drag** to paint. You have 60 drops of ink, and 12 come back every second.
- **Scroll** to zoom, and hold **Space** to move around.
- **Every 10 pixels earn a coin.** A bomb (15 coins) paints a big circle. A shield (25 coins) keeps other teams out for a minute.

Open a second window (a private one, so you're someone else) and fight yourself.

Then open the [control room](http://127.0.0.1:8080/control.html), send in 500 bots and crash a server while they play.

![The control room, with 2,000 bots playing and a gateway that has just crashed](docs/img/control-room.png)

And when the battle is over, [watch the replay](http://127.0.0.1:8080/replay.html).

It runs on Kubernetes as well: `make k8s`, if you have kind and kubectl. `make k8s-down` removes it again.

There's a commentator too. Put an `ANTHROPIC_API_KEY` in `.env` and Claude does the talking, which costs a little money per line. Without one, the lines are ready-made.

No Docker? With Go and Node installed, `make run` gives you a small version that forgets everything when you close it.

Some more things you can run:

```sh
make bots    # playing alone is boring, so this brings 40 bots (needs Go)
make watch   # dashboards and traces on http://127.0.0.1:3000
make down    # stops everything, your canvas is kept
make up CANVAS=5   # more servers, even while people are playing
```

# 🗺 How it grew

| | Step | What it's really about |
|---|---|---|
| ✅ | [A game you can play](docs/01-playable.md) | WebSockets, batching, backpressure |
| ✅ | [It remembers](docs/02-durable.md) | event log, snapshots, crash recovery |
| ✅ | [More than one server](docs/03-scaled-out.md) | sharding, consistent hashing, gRPC, load balancing |
| ✅ | [It heals itself](docs/04-self-healing.md) | leases, failover, fencing |
| ✅ | [Fast and fair](docs/05-fast-and-fair.md) | caching, rate limiting, logins, leaderboards |
| ✅ | [A shop with bombs and shields](docs/06-shop.md) | transactions, sagas, idempotency |
| ✅ | [Seeing inside it](docs/07-seeing-inside.md) | metrics, tracing, dashboards |
| ✅ | [A control room for breaking things](docs/08-control-room.md) | fault injection, circuit breakers, load shedding |
| ✅ | [The finale](docs/09-finale.md) | event sourcing, an AI you can't rely on, Kubernetes |
| ✅ | [Ready for strangers](docs/10-going-public.md) | HTTPS, abuse limits, moderation, backups, alerts |

Each step has its own page with what I added, why, what went wrong and something to try yourself.

# 🧩 What happens when you paint a pixel

```
your browser
     |
  balancer          shares players between the gateways
     |
 gateways (2)       check who you are and how much ink you have
     |
canvas nodes (3+)   each looks after its own part of the canvas
     |
 event log          every pixel ever painted, in order
     |
scores, shop,       read the log: the leaderboard, the coins,
historian           and the replay with its commentary
```

Your pixel only counts once the event log has it on disk. Then the canvas node tells every gateway, and the gateways tell everyone playing.

The canvas nodes also keep an eye on each other. If one goes quiet for 3 seconds, the rest split its part between them.

# 💥 Does it survive?

`make crash` starts the game, keeps painting while it kills something, then checks that every pixel it was promised is still there. The last run on my laptop:

| What I did | Saved pixels lost |
|---|---|
| Killed two of the three canvas nodes and left them dead | 0 of 3,649 |
| Froze a node, let the others replace it, then woke it up | 0 of 3,956 |
| Asked a node to stop politely | 0 of 1,376 |
| Killed the gateway | 0 of 1,974 |
| Killed the event log | 0 of 2,470 |
| Killed Redis | 0 of 3,822 |
| Killed etcd, which keeps track of who owns what | 0 of 4,082 |
| Told a node to crash while the shop was hanging | 0 of 12,447 |
| Killed the historian and a canvas node | 0 of 3,815 |

It also kills the leaderboard over and over, wipes it, and checks that it still matches the event log to the pixel.

Then it goes shopping while the shop keeps crashing, and checks that nobody paid twice, paid for nothing, or got a free bomb.

With 2,000 bots, my laptop saves 8,000 to 9,700 pixels a second. That's more than it can do comfortably, so some take longer than I'd like. It turns people away when it's full instead of falling over.

And it has a pretend player watching the whole time, to check that what people see on screen is the real canvas and not a stale one.

# 🔭 Not there yet

- There are no passwords, so someone determined can keep joining under new names. I can ban them and undo what they painted, but they can come back.
- There's only one balancer, so if that goes, nobody gets in until it's back.
- There's no public link to play on yet. The [version for the internet](docs/10-going-public.md) is ready and tested, but so far only on my laptop.
