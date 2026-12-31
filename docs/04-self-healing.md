# 4. It heals itself

At the end of step 3, killing a canvas node left a hole in the canvas until I started it again. Now the others notice, share out its chunks and carry on. I can also add nodes in the middle of a battle and they pick up their share.

## What I had to figure out

**How do you know a server is dead?** You don't, really. You only know it's gone quiet. So every node signs in to etcd, a small database made for this kind of thing, and has to say "still here" every so often. That's a lease. Miss it for 3 seconds and etcd crosses you out, along with every chunk you'd claimed. ([coord.go](../internal/coord/coord.go))

Three seconds is a choice. Shorter means faster recovery, but also throwing out nodes that were only slow for a moment.

**Who takes over?** Each node works out what it should own (the ring from step 3), looks at what's written in etcd, and closes the gap: claims what's free, gives back what isn't its own any more. Then it does that again, forever. A node joining, leaving or dying isn't a special case, it's just another gap to close. ([keeper.go](../internal/keeper/keeper.go))

**The zombie.** This is the one I find most interesting. A node freezes. Everyone gives up on it and another node takes its chunks. Then it wakes up with a handful of pixels it was about to save. As far as it knows, no time has passed and it's still in charge.

Checking "am I still the owner?" before saving doesn't help, because it could freeze right after checking. So nobody has to trust it. Every claim gets a number that only goes up, and a new owner writes its number into the event log before doing anything else. Anyone reading the log skips pixels that come later with a lower number. The zombie can write whatever it likes, it just doesn't count. This is called fencing. ([world.go](../internal/world/world.go))

It also changed when I say "saved". A node now waits until it reads its own pixel back from the log and sees that it counted.

**Leaving politely.** When a node is asked to stop, like during an update, there's no reason for anyone to wait 3 seconds. It uploads its chunks while still taking pixels, finishes what it started, tells the players, and only then lets go.

**What if etcd dies?** Then nobody can claim anything, but nobody loses anything either. Everyone keeps the chunks they have and the game goes on. You just can't survive a second failure until it's back.

## The bugs this time

There were a few, and I wouldn't have found most of them without breaking things.

- **One frozen node froze everybody.** Players queued up behind pixels that were never going to be answered. Now a gateway waits one second at most, and once a node has gone silent it says no straight away.
- **Handing over was slow.** Nodes stopped taking pixels and *then* uploaded their chunks. Doing the upload first fixed it.
- **One crash reloaded everyone several times.** Each new owner asked for a reload. Now requests that come close together count as one.
- **A node that came back was ignored for 7 seconds.** I was sure it was Docker's network. It wasn't. gRPC looks up some optional settings in DNS before it connects, and that lookup was hanging. I don't use those settings, so I turned it off, and it went down to about a quarter of a second.
- **My own test was wrong.** It froze a node before that node owned anything, then complained that nobody replaced it.

## How it did

| What I did, while people were painting | Saved pixels lost | What players noticed |
|---|---|---|
| Killed a node for good | 0 of 6,830 | part of the canvas refused paint for about 3 seconds |
| Killed a second one, leaving a single node | (same run) | another 3 seconds |
| Froze a node until it was replaced, then woke it | 0 of 2,681 | about 3 seconds |
| Asked a node to stop | 0 of 3,420 | under half a second |
| Killed the gateway | 0 of 1,993 | a quick reconnect |
| Killed the event log | 0 of 2,202 | you can look but not paint |
| Killed Redis | 0 of 4,253 | other people's changes stop appearing |
| Killed etcd | 0 of 4,198 | nothing at all |

On the full system with 200 bots: 1,961 pixels a second, half confirmed within 14 ms and 99% within 70 ms. Then I killed a node for good, scaled up to five, and kept painting. Each bot reconnected once.

## Try it

```sh
make up
make bots
docker kill pixel-siege-canvas-2     # wait 3 seconds, then paint anywhere
make up CANVAS=5                     # more nodes, still playing
docker logs pixel-siege-canvas-1     # see it claim and hand over chunks
```

And the zombie:

```sh
docker pause pixel-siege-canvas-1
sleep 5
docker unpause pixel-siege-canvas-1
docker logs --tail 5 pixel-siege-canvas-1    # "lease ran out", then a fresh start
```

## Still missing

- One etcd, one Redpanda, one Redis. In real life you'd run three of the first two, so that they survive losing a machine as well.
- If etcd's data is wiped but the event log isn't, claim numbers start from the bottom again and new owners get fenced off. `make down` keeps both, so it doesn't come up by accident.
- When a node crashes, everybody reloads the whole canvas, not only the part that moved. Fine for now.
