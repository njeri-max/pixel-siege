# Pixel Siege

A live multiplayer territory game, built to teach system design. Four teams fight
over a shared canvas of one million pixels.

The project grows in milestones. Each one fixes a real weakness in the version
before it, and comes with a short lesson and an experiment to try.

| # | Milestone | Concepts | Status |
|---|---|---|---|
| 1 | [Playable game](docs/01-playable.md) | WebSockets, fan-out, batching, backpressure, write ordering | Done |
| 2 | [Durable](docs/02-durable.md) | Event log, snapshots, crash recovery, group commit | Done |
| 3 | Scaled out | Sharding, consistent hashing, gRPC, load balancing | Next |
| 4 | Self-healing | Leases, failover, fencing | Planned |
| 5 | Fast and fair | Caching, rate limiting, auth, leaderboards | Planned |
| 6 | Shop | Transactions, sagas, outbox, idempotency | Planned |
| 7 | Observable | Metrics, tracing, SLOs | Planned |
| 8 | Chaos | Fault injection, circuit breakers, load shedding | Planned |
| 9 | Finale | Timelapse, AI commentator, Kubernetes | Planned |

## Play

**The full system** needs Docker and docker-compose. On a Mac, Colima works:
`colima start --cpu 4 --memory 3`.

```sh
make up      # then open http://127.0.0.1:8080
make down    # stop it; your canvas is kept
```

**Without Docker** you need Go 1.26+ and Node 22+. The canvas is lost on exit.

```sh
make run
```

**Bring in opponents** with `make bots` in a second terminal (needs Go).

Drag to paint, scroll to zoom, hold Space and drag to move. Open two windows on
different teams to see updates travel between them.

## Develop

```sh
make test                 # vet and race-checked tests
make crash                # kill the server and event log mid-game, count lost pixels
cd web && npm run dev     # UI with hot reload, using the server on :8080
```

Everything listens on localhost only.
