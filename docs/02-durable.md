# 2. Durable

In milestone 1 a restart erased the world. Now every pixel is stored before it is
acknowledged, and a crashed server rebuilds itself.

```
place --> event log --> server reads it back --> canvas in memory --> players
              |                                        |
              |                                        +-- every 10 s --> snapshots
              +------------- replay after a crash <---------- start from ---+
```

## Ideas in this version

**The log is the truth.** Redpanda, a Kafka-compatible event log, keeps every pixel
ever placed, in order. The canvas in memory is only a *view* of that log. The server
never paints its own canvas directly: it appends a pixel, then paints when it reads
that pixel back. Normal play and crash recovery are therefore the same code, so
recovery is exercised constantly instead of only on bad days.
See [world.go](../internal/world/world.go).

**When to say yes.** The server acknowledges a pixel only after Redpanda has flushed it
to disk (`fsync`). That was not true at first. The Redpanda image is set up for speed: it
skips the flush and acknowledges writes that are still in memory. Nothing looked wrong
until the crash test killed the broker, and the server stopped with *"consumed to offset
37 but was reset to offset 36"*. The broker had forgotten a pixel it had already
delivered. The [Compose file](../deploy/compose.yml) now turns both shortcuts off. The
lesson: "saved" depends on configuration, and only breaking things shows what you have.

**An error means "unknown".** If the connection drops after the log stored a pixel
but before it replied, the player sees an error for a pixel that was saved. No
network protocol can remove this case. Here it is harmless, because the pixel
appears when the server reads the log. For purchases in milestone 6 it would not be.

**One partition per chunk.** A log is ordered only within a partition. Giving each of
the 64 chunks its own keeps order where it matters, and lets milestone 3 hand
different chunks to different servers.

**Snapshots.** Replaying the whole war gets slower every day. Changed chunks are saved
to object storage every 10 seconds with their log position, so recovery replays only
what came after. Snapshots are a shortcut, not the truth: a damaged one fails its
checksum and that chunk replays from the start.
See [snapshot.go](../internal/snapshot/snapshot.go).

**Idempotent replay.** Each event has a sequence number and a chunk ignores numbers it
has already seen, so reading an event twice changes nothing.

**Pipelining and group commit.** Waiting for the disk after every pixel would make a
brush stroke crawl. Up to 64 pixels per player can be in flight, and pixels arriving
within 2 ms share one disk write.

**Refusing to guess.** If a snapshot is ahead of the log, someone has mixed data from
two worlds. The server stops with a clear error rather than quietly losing pixels.

## Measured

On an 8 GB Apple silicon laptop, with bots and all services on the same machine:

| Test | Result |
|---|---|
| Kill the server 3 times under load | 7,493 acknowledged pixels, 0 lost |
| Kill the event log under load, 4 runs | 5,777 to 5,935 acknowledged per run, 0 lost |
| Server back after a kill | about 0.07 s, replaying up to 2,498 events |
| 200 bots, 10 pixels a second each, 20 s | 1,983 pixels a second, p50 4.7 ms, p99 171 ms |
| Memory for all three containers | about 315 MB |

Milestone 1 managed a p99 of 1.2 ms under the same load. The difference is the price of
durability, plus running in containers. The two setups differ in both ways, so this does
not separate them.

## Try it

```sh
make up      # open http://127.0.0.1:8080 and paint
docker kill pixel-siege-server-1 && docker start pixel-siege-server-1
```

Your painting is still there. To look at the truth itself:

```sh
docker exec pixel-siege-redpanda-1 rpk topic consume pixels -n 5
```

`make crash` does this under load and counts lost pixels.

## Known gaps

- One server still does everything, so players wait while it restarts (milestones 3
  and 4).
- There is one Redpanda broker, so losing its disk loses the world. Production would
  run three and keep a copy of each record on all of them.
- The crash test kills processes, not the machine's power, so it does not prove the
  disk itself keeps its promises.
