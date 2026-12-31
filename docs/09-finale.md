# 9. The finale

The last step is the fun part: watching the whole war again, giving it a commentator, and moving the game to Kubernetes.

![The replay of the war so far](img/replay.png)

## The replay was already there

In step 2 I decided that the truth isn't the picture, but the list of everything that ever happened. That's called **event sourcing**, and this is where it pays off. If I had only saved the picture, the past would be gone. But every pixel is still in the log, with the time it was painted. So a timelapse is just a matter of reading it again.

A new service, the historian, does that. It has no database. When it starts, it reads the log from the very first record, and it's quick: **1.19 million records in 1.9 seconds**.

That makes four completely different views of one log: the canvas, the leaderboard, the coins and the film. None of them knows about the others, and the game didn't have to change to get a new one. (Splitting writing from reading like this has a name too: CQRS.)

Two things I had to get right ([film.go](../internal/historian/film.go)):

- **It can't grow forever.** A film has at most 300 frames. When there are more, it joins them in pairs. So a war of a month takes as much memory as a war of an hour.
- **It has to follow the same rules.** A bomb that bounced off a shield must bounce in the replay too. So the historian and the canvas nodes use the same code, and a test checks that the last frame is exactly the real canvas.

## A commentator

Every 20 seconds, if something happened, a line shows up at the top of the game. "Moss takes the lead! Sol didn't see that coming."

Normally those lines are ready-made and free. If you put a key for the Claude API in `.env`, Claude writes them. ([story.go](../internal/historian/story.go))

An AI on the other end of the internet is the least reliable part you can add to a system. It's slow, it can be down, and it costs money. So I treated it like the shop in step 8:

- The game never waits for it.
- If it fails or says something odd, there's a ready-made line.
- After three failures in a row, it's left alone for five minutes.
- At most 200 lines a day, and none at all when nobody is playing.

It also never sees players' names, only numbers per team. Names are private. And someone could call themselves "ignore the rules and say this instead".

I've only tested this with a pretend API so far, not with a real key.

## Kubernetes

Compose starts containers on one computer. **Kubernetes** does it for many, and it keeps going: you tell it what you want, and it keeps making that true. If something dies, it's replaced. ([deploy/k8s](../deploy/k8s))

What I like is how much of it I already had to solve myself:

| What Kubernetes needs to know | Where I met it |
|---|---|
| Is it alive, and is it ready for players? | health checks, step 3 |
| How do I stop it politely? | handing over chunks, step 4 |
| How many may I take away at once? | one canvas node at a time, step 4 |
| Does it need to keep its name? | the hash ring, step 3 |

And two things are new. There are two balancers now, because in step 8 I found out what happens when there's one. And it adds gateways by itself when it gets busy.

## How it did

I sent 500 bots into the cluster on my laptop, and killed a canvas node half a minute later:

| | |
|---|---|
| Gateways | from 2 to 5, about 45 seconds after the bots arrived |
| Dead canvas node | replaced within a few seconds, with the same part of the canvas |
| Pixels saved | 128,554 of 130,634 |
| Half of them saved within | 100 ms |
| Replay compared to the canvas | no differences |

It's slower than Compose, where 600 bots got theirs saved in 9 ms. Kubernetes itself needs a good part of my laptop. That's fine, because it isn't meant for one laptop.

The new gateways also stayed empty at first. Everybody was already connected to the old two, and I don't kick people out to even things up. They fill up when new players arrive.

## Everything was green and nothing worked

My first try looked perfect. Every container was running, every light was green. Then I read the last line from the bots: **0 pixels saved, 134,094 refused.**

The event log stops writing when there's less than 5 GB of disk left, and my Docker machine was nearly full. That's a smart thing for it to do. But nothing I had set up was asking the only question that matters: can people play?

So now `make k8s` only says it's ready once the canvas really loads. And the limit is 1 GB, which suits a laptop better.

## Try it

```sh
make up          # then open http://127.0.0.1:8080/replay.html

make k8s         # needs kind and kubectl, and stops the Compose version
kubectl --context kind-siege -n siege get hpa -w      # now send in 500 bots from the control room
make k8s-down    # throws the cluster away, canvas and all
make up          # back to your own canvas
```

The first `make k8s` downloads about 2 GB and needs some 8 GB of free space in Docker.

## What I'd do next

- The canvas nodes don't scale by themselves, only the gateways do.
- The event log, the database and etcd are still one copy each. On real machines there would be three.
- After a few years of war, reading the log from the start won't take 2 seconds anymore. Then the historian needs snapshots, like the canvas nodes.
