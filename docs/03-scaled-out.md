# 3. More than one server

One server was holding every connection, the whole canvas and all the saving. Now that's split into two jobs, and each has several copies.

```
browsers --> balancer --> gateways (2) ==gRPC==> canvas nodes (3) --> event log
                             ^                        |
                             +-------- Redis <--------+
                                    live updates
```

- **Gateways** talk to browsers. They remember nothing, so any gateway will do.
- **Canvas nodes** each look after some of the 64 chunks.

## What I had to figure out

**Which node has which chunk?** The obvious way is chunk number modulo number of nodes. It works until a node leaves. Going from 3 nodes to 2, that moves 42 of the 64 chunks. With consistent hashing, only 20 move, and those are the ones the missing node had. Nobody has to ask around either: give everyone the same list of nodes and they all work out the same answer. ([ring.go](../internal/ring/ring.go))

Plain consistent hashing can be lopsided, so no node may take more than its fair share plus 15%. My three nodes ended up with 25, 19 and 20.

**How do gateways and nodes talk?** With gRPC. The messages are written down in [one small file](../proto/siege.proto) and the Go code is generated from it, so both sides always agree. Each gateway keeps one stream open to each node and sends everybody's pixels down it, which keeps them in order. ([cluster.go](../internal/cluster/cluster.go))

**You're on gateway 1 and I'm on gateway 2. How do you see my pixel?** The canvas node shouts it into Redis and every gateway is listening. But Redis pub/sub doesn't keep anything. Look away for a second and you've missed it, and you won't even know. So every message has a number. If a gateway hears 7 and then 9, it knows it missed 8, and it has its players reload the canvas. ([bus.go](../internal/bus/bus.go))

**Sharing out players.** The balancer sends you to the gateway with the fewest connections. Counting requests wouldn't work, because one player can stay connected for hours. If a gateway dies, new players go to the other one.

**A frozen node is worse than a dead one.** A dead one hangs up. A frozen one leaves you waiting. So gateways check their connections every few seconds and give up on nodes that don't answer.

## The bug this time

The first run failed before I'd killed anything. A brand new event log exists a moment before it's ready to use, and one node was quick enough to ask in that gap, get an error and quit. Now nodes wait until all 64 parts of the log really answer.

## How it did

I killed things while the game was running, one at a time:

| What I killed | Saved pixels lost | What players noticed |
|---|---|---|
| Each canvas node in turn | 0 of 8,022 | about a third of the canvas can't be painted until it's back |
| The gateway | 0 of 1,978 | a quick reconnect |
| The event log | 0 of 5,806 | you can look but not paint |
| Redis | 0 of 3,907 | painting works, but the canvas looks frozen |

In every case a watching player ended up with exactly the right canvas. That one matters to me, because "saved correctly but shown wrong" is still broken.

With 200 bots on the full system: 1,979 pixels a second, half confirmed within 18 ms and 99% within 255 ms. The nine containers used about 425 MB between them.

**Yes, that's slower than one server.** Everything is sharing one laptop, so I get all the extra hops and none of the extra machines. Splitting up doesn't make a small game faster. It gives a big one somewhere to grow, and means one crash doesn't take everything down.

## Try it

```sh
make up
make bots
docker kill pixel-siege-gateway-1     # half the bots drop, then move to the other one
docker start pixel-siege-gateway-1
docker kill pixel-siege-canvas-2      # some places can't be painted...
```

Back when I wrote this step, they stayed that way until I started the node again. Now they come back by themselves after about 3 seconds. That's [step 4](04-self-healing.md).

## Still missing

- When a node dies, its chunks just wait for it. The other two have room and should take over. That's [step 4](04-self-healing.md).
- For the same reason, new players can't join while a node is down.
- The list of nodes is typed into a config file. They should find each other.
- One balancer and one Redis. I'm fine with that for a laptop.
