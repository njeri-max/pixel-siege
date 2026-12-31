# 2. It remembers

In step 1 a restart wiped the canvas. Now a pixel is saved before the game says "got it", and a server that crashes puts itself back together.

## What I had to figure out

**What's the real canvas?** Not the one in memory. The real thing is a list of every pixel ever painted, in order, kept in Redpanda (it speaks the same language as Kafka). The canvas in memory is just what you get when you play that list from the start. ([world.go](../internal/world/world.go))

The part I like: the server never paints its own canvas directly. It adds a pixel to the list, then paints when it reads that pixel back. So normal play and crash recovery are the same code, and recovery gets tested every second of every day.

**Replaying everything gets slower every day.** So every 10 seconds the changed chunks are saved as snapshots, along with how far through the list they were. After a crash you load the snapshot and replay only what came after. If a snapshot is damaged, that chunk just replays from the beginning. ([snapshot.go](../internal/snapshot/snapshot.go))

**Waiting for the disk is slow.** One pixel at a time would make a brush stroke crawl. So you can have 64 pixels on their way at once, and pixels that arrive close together share one trip to the disk.

**An error doesn't mean it failed.** If the connection drops right after a pixel is saved, you see an error for something that worked. There's no way around that on a network. For pixels it doesn't matter, because it shows up anyway. For money it would matter a lot, so this comes back when I build the shop.

## The bug I'm glad I caught

I had everything set up to save to disk before confirming. Or so I thought. Then the crash test killed Redpanda, and the server stopped with this:

> consumed to offset 37 but was reset to offset 36

Redpanda had forgotten a pixel it had already handed out. It turns out the image comes set up for speed: it says "saved" while the data is still in memory. Nothing looks wrong until something crashes. Both shortcuts are now switched off in the [Compose file](../deploy/compose.yml), and four more crashes in a row lost nothing.

"Saved" means whatever the settings say it means. Now I check.

## How it did

These numbers are from when there was still a single server:

| | |
|---|---|
| Killed the server 3 times while painting | 0 of 7,493 saved pixels lost |
| Killed Redpanda while painting, 4 runs | 0 lost, 5,777 to 5,935 saved each run |
| Back up after a crash | about 0.07 seconds |
| 200 bots | 1,983 pixels a second, half within 4.7 ms, 99% within 171 ms |

Slower than step 1, where 99% took 1.2 ms. Part of that is the price of really saving things, and part is running in containers. I changed both at once, so I can't say how much is which.

## Try it

`make up`, paint something, then look at the list yourself:

```sh
docker exec pixel-siege-redpanda-1 rpk topic consume pixels -n 5
```

Those are the first five pixels ever painted on your canvas.

## Still missing

- One server does everything. [Step 3](03-scaled-out.md) splits it up.
- There's only one Redpanda, so if its disk dies, the canvas goes with it. In real life you'd run three.
- I kill programs, not the power. That doesn't prove the disk itself is honest.
