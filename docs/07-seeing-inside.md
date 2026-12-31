# 7. Seeing inside it

By now there are 13 containers, and when something was slow, all I could do was read logs and guess. This step doesn't add anything to the game. It lets me see it.

![The dashboard while a canvas node dies and comes back](img/dashboard.png)

## Two different questions

**"How is it going?"** That's what metrics are for. Every service counts things: pixels saved, pixels refused, how long they took. Prometheus comes by every 5 seconds and writes the numbers down, and Grafana draws them. They're cheap, because a counter costs the same whether it counts ten pixels or ten million.

**"What happened to this one?"** That's a trace. It follows a single pixel or purchase through every service it touches. A trace costs a lot more, so I only follow 1 in 100 pixels (and every purchase).

This is a real one, a bomb on its way:

```
gateway   buy ........................ 47 ms
shop        pay and write outbox ..... 10 ms
shop        deliver ..................  8 ms
canvas        save and read back .....  3 ms
shop        settle ...................  5 ms
```

To make this work, a small ID travels along with the request. The interesting part is the outbox. The delivery might happen later, or even in another shop if the first one crashed. So the ID is saved in the database with the order, and the trace carries on from there. ([telemetry.go](../internal/telemetry/telemetry.go))

Look at the numbers again, though. The parts add up to 23 ms, but the whole thing took 47. Where's the rest? The bomb had landed, and my shop just hadn't looked yet. It only checked now and then. I would never have found that by reading the code.

## Averages lie

If 99 pixels take 5 ms and one takes 2 seconds, the average is 25 ms, and that describes nobody. So I look at percentiles instead: half of the pixels were faster than this, 99% were faster than that. The 99% line is where people get annoyed.

## A promise, and a budget for breaking it

"Is it healthy?" is a vague question. So I wrote down a promise (the official name is SLO):

> 99% of the pixels people paint are saved within 250 ms.

Running out of ink doesn't count against it. That's the game working as it should. ([rules.yml](../deploy/watch/rules.yml))

I like what's hiding in the other 1%. It's allowed to go wrong! That's the **error budget**. If there's plenty left, I can try risky things. If it's gone, I should stop adding features and fix what's broken.

It also makes for better alerts. "A server died" isn't worth waking up for, since the others take over. "We're burning through the budget 14 times too fast" is. It has to be true over the last 5 minutes *and* the last minute, so a short hiccup doesn't set it off, and it goes quiet soon after things are fine again.

## How it did

I sent 200 bots for 50 seconds and killed a canvas node halfway through:

| | |
|---|---|
| Saved | 92,691 pixels |
| Refused while the others took over | 3,651 |
| Promise kept | 96.2%, so no, not kept |
| Alert | stayed quiet, as it should for one short outage |

One dead server used up nearly four times the whole hour's budget, because it happened in a run of less than a minute. In a real day of playing it would be a small dip.

And 800 requests for the canvas turned into 20 real loads, thanks to step 5.

## Try it

```sh
make up
make watch      # http://127.0.0.1:3000 dashboard, :16686 traces, :9090/alerts alerts
make bots
docker kill pixel-siege-canvas-2      # watch "Who looks after the canvas"
docker start pixel-siege-canvas-2
```

For a trace, buy a bomb, open http://127.0.0.1:16686, pick "gateway" and the operation "buy".

It's a separate command because it needs about 350 MB of memory. The game doesn't care whether it's running.

## Still missing

- Logs are still spread over all the containers. The next step would be to collect them and put the trace ID on every line.
- Alerts only show up on a page. Nobody gets a message.
