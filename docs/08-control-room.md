# 8. A control room for breaking things

Until now I broke things by typing `docker kill`. That's fun for me and boring for anyone watching. So now there's a page with buttons.

![The control room: 2,000 bots are playing, one gateway has just crashed, and the other one is full](img/control-room.png)

Open http://127.0.0.1:8080/control.html, send in some bots, and crash something.

## Not everything breaks by dying

A dead server is actually the easy case, because everyone notices. A server that's *slow* is much nastier. It still answers, so nobody replaces it, and everyone who needs it ends up standing in line.

So each server has a few ways to misbehave:

| Button | What it does |
|---|---|
| Crash | stops on the spot, without saying goodbye |
| Slow | makes every answer take longer |
| Fail | makes some of the answers an error |
| Heal | back to normal |

The trouble is created inside the services themselves ([fleet.go](../internal/fleet/fleet.go)). That's called **fault injection**.

The obvious way to build a crash button is to let the web server control Docker. I didn't want that, because whoever gets into that web server then owns the whole computer. Instead, the button puts a message on Redis, and each server decides to follow it. The worst an order can do is crash the game.

## When to stop asking

Say the shop hangs. Every player who opens the shop waits a full second for nothing, and all those waiting requests pile up.

A **circuit breaker** works like the one in your house. After 5 failures in a row it opens, and from then on nobody even tries. You're told right away that the shop is closed. Two seconds later it lets a single request through to check. If that one works, everything's back to normal. ([breaker.go](../internal/breaker/breaker.go))

| With the shop hanging | How long you wait |
|---|---|
| Before the breaker opens | 1 second |
| After | 1 to 2 ms |

It also helps the shop. It's hard to get back on your feet with a crowd at the door.

## When to say no

What if there are simply too many players? If you let everyone in, the game gets slow for all of them, and then it falls over for all of them.

So each gateway takes about 1,500 players and tells the rest to come back later. It does the same when too many pixels are waiting to be saved. This is **load shedding**. Turning some people away sounds rude, but the alternative is that nobody gets to play.

You can see it in the picture above. 2,000 bots were playing and I crashed one of the two gateways. The other one filled up to 1,502, turned the rest away, and kept saving 7,300 pixels a second. (The 2 extra got in at the same moment. I can live with that.)

## What the bots found

I was sure my own code would be the first to give up with 2,000 players. It wasn't. It was the balancer in front of it.

It had 128 MB of memory, ran out, got killed, restarted, and everyone came running back at once, which killed it again. Eight times in a row. All my clever servers were perfectly healthy, and nobody could reach them.

It needs up to 280 MB with that many players, so now it may use 384. Right after that, the bots themselves ran out of memory. Now they get by on less, because they no longer store updates they never look at.

After that, with 2,000 bots on my laptop: between 8,000 and 9,700 pixels saved a second. About 91% of them made it within 250 ms. That's below the 99% I promised in step 7, so 2,000 is more than this laptop can really handle, but it bends instead of breaking.

## Try it

1. Send in 500 bots.
2. Crash Canvas B, and watch its squares change colour.
3. Make the shop slow, then open the game and try to buy a bomb. Painting shouldn't notice a thing.
4. Send in 2,000 bots and crash a gateway.

## Please don't put this on the internet

There's no login on the control room. That's fine here, because the game only listens on my own computer. Anywhere else, start the gateways without `-control` and the buttons stop working.

## Still missing

- There's only one balancer. If it goes, nobody can play until it's back, as I found out.
- The servers don't add more of themselves when it gets busy. That's for the finale.
