# 1. A game you can play

The first version is as small as I could make it: one Go program holds the canvas in memory and talks to browsers over WebSockets. `make run` still plays this version.

## What I had to figure out

**Two people paint the same pixel. Who wins?** Whoever got there last, but everyone has to agree on who that was. I cut the canvas into 64 squares called chunks. Each has its own lock and its own counter, and updates go out in the same order they were applied. People painting in different chunks never wait for each other. ([canvas.go](../internal/canvas/canvas.go))

**Every pixel goes to every player.** That gets out of hand fast. 200 players painting 10 pixels a second is 400,000 messages a second. Collecting them and sending one bundle every 50 ms brings it down to 4,000. You wait up to 50 ms longer and don't notice. ([hub.go](../internal/hub/hub.go))

**One player on terrible Wi-Fi.** They read slower than the game writes, so their queue grows until the server runs out of memory and everyone goes down with them. Now each queue has a limit. Fill it and you're disconnected, then you rejoin with a fresh canvas. That's backpressure.

**Joining halfway through.** If you download the canvas and *then* start listening, you miss whatever happened in between. So the browser does it backwards: listen first, hold on to updates, download the canvas, then apply what it was holding. ([net.ts](../web/src/net.ts))

**When the server comes back, everyone comes back.** All at once, which can knock it over again. Browsers wait a bit longer after each failed try, plus a random amount, so they trickle in.

## How it did

200 bots painting 10 pixels a second each, for 20 seconds: 39,768 sent, 39,768 confirmed. Half of them within 0.16 ms and 99% within 1.2 ms. The bots were on the same laptop, so there was no real network in the way.

## Try it

Run `make run`, paint something, then stop it with Ctrl-C and start it again.

Everything is gone. The only copy of the canvas was in that one program's memory, which is what [step 2](02-durable.md) is about.
