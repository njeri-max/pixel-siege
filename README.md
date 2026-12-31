# Pixel Siege

A live multiplayer territory game, built to teach system design. Four teams fight
over a shared canvas of one million pixels.

The project grows in milestones. Each one fixes a real weakness in the version
before it, and comes with a short lesson and an experiment to try.

| # | Milestone | Concepts | Status |
|---|---|---|---|
| 1 | [Playable game](docs/01-playable.md) | WebSockets, fan-out, batching, backpressure, write ordering | Done |
| 2 | Durable | Event log, snapshots, crash recovery | Next |
| 3 | Scaled out | Sharding, consistent hashing, gRPC, load balancing | Planned |
| 4 | Self-healing | Leases, failover, fencing | Planned |
| 5 | Fast and fair | Caching, rate limiting, auth, leaderboards | Planned |
| 6 | Shop | Transactions, sagas, outbox, idempotency | Planned |
| 7 | Observable | Metrics, tracing, SLOs | Planned |
| 8 | Chaos | Fault injection, circuit breakers, load shedding | Planned |
| 9 | Finale | Timelapse, AI commentator, Kubernetes | Planned |

## Play

You need Go 1.26+ and Node 22+.

```sh
make run     # then open http://127.0.0.1:8080
make bots    # in a second terminal: 40 bots join the fight
```

Drag to paint, scroll to zoom, hold Space and drag to move. Open two windows on
different teams to see updates travel between them.

## Develop

```sh
make test                 # vet and race-checked tests
cd web && npm run dev     # UI with hot reload, using the server on :8080
```

The server listens on localhost only. Pass `-addr :8080` to let other devices join.
