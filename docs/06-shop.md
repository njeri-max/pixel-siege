# 6. A shop with bombs and shields

Every 10 pixels you paint earn a coin. A bomb (15 coins) paints a whole circle at once. A shield (25 coins) keeps other teams out of an area for a minute.

![A shield and a fresh bomb crater, with 5 coins left](img/shop.png)

It looks like the smallest step so far. It was the hardest one, because now there's something to cheat with, and something to lose.

## The problem

Buying a bomb changes two things: your coins, which are in Postgres, and the canvas, which is in the event log. What if the shop crashes right between the two?

- Coins first, then crash: you paid for nothing.
- Bomb first, then crash: free bomb.

Inside one database this is easy. You use a transaction, and either everything happens or nothing does. But there's no transaction that covers two different systems.

## The way out: a saga

You split it into steps, and make sure every step can either be repeated or made up for. ([store.go](../internal/shop/store.go))

**1. Pay and write a note.** In one transaction, the shop takes your coins *and* writes "deliver a bomb to this spot" in a table. That table is called an outbox. Since they're saved together, there's never a payment without a note, or a note without a payment.

**2. Deliver until it works.** The shop goes through its notes and sends them to the canvas. Crashed? The note is still there. No answer? Send it again.

But sending again could mean two bombs. So every bomb carries its order number, and the canvas ignores an order it has already seen. That's called idempotent: doing it five times is the same as doing it once.

**3. No effect? Money back.** If your bomb hits an enemy shield it bounces off, and you get your coins back. Undoing an earlier step like this is called a compensation.

## The nasty one: when can you give a refund?

Say the canvas doesn't answer for 15 seconds. Can the shop refund you? No! The bomb might only be *slow*. If it goes off after the refund, it was free.

I solved it by sending a "cancel" with the same order number to the same place. Bomb and cancel both end up in the event log, and in a log one of them is always first. If it's the bomb, it's too late to cancel and you got what you paid for. If it's the cancel, the bomb is ignored when it finally shows up, and the refund is safe. ([items.go](../internal/world/items.go))

## You click ten times

Your browser makes up the order number, not the server. So if it doesn't hear back, it sends the same order again, and the shop says "I know that one, it's done". Ten clicks on one order still cost one bomb. This is how payment companies do it too, they call it an idempotency key.

## Spending what you don't have

You have 15 coins and buy two bombs in the same instant. If the shop first reads "15, that's enough" and then subtracts, both can read 15. So checking and paying is one single statement.

And just in case I ever get that wrong, the database itself has a rule that you can't be in debt. It would rather refuse than break it.

## Shields and time

A shield lasts a minute. A minute by which clock?

If I used the clock on the wall, replaying the log tomorrow would find all the shields expired, let every blocked bomb through, and give me a different canvas than the one people played on. So the time comes from the log. Every pixel has the time it was painted written on it, and that's the only clock that counts. Same log, same canvas, always.

## Why Postgres now?

The leaderboard lives in Redis, and if it gets lost I count again. Orders can't be worked out again from anything. They need to be safe on disk, with transactions and rules. That's what a classic database is for.

## What went wrong

- **The build ran out of memory.** With the shop there are more libraries, and compiling them all at once was too much for my little 3 GB Docker machine. Now it does two at a time, and keeps the result so it doesn't have to do it every time.
- **One slow order held up the others.** My first version sent out a round of deliveries and waited for all of them. One frozen canvas node would have made everybody wait. Now nobody waits for anybody.

## How it did

I ordered 16 bombs, more than I could afford, and while they were going out I killed the shop twice, killed a canvas node, and ran a second shop next to the first.

| | |
|---|---|
| Orders that ended up stuck | 0 |
| Paid without a bomb, or a bomb without paying | 0 |
| Coins compared to the event log | exactly right |

## Try it

```sh
make up
```

Paint until you have 15 coins, buy a bomb, and stop the shop just before you click:

```sh
docker stop pixel-siege-shop-1     # the shop closes, painting still works
docker start pixel-siege-shop-1
```

To see the saga while it's working, kill the canvas and buy a bomb straight away. When I started it again after a second, the bomb went off 3 seconds late. When I left it dead for 16 seconds, I got my coins back.

```sh
docker kill pixel-siege-canvas-1 pixel-siege-canvas-2 pixel-siege-canvas-3
docker start pixel-siege-canvas-1 pixel-siege-canvas-2 pixel-siege-canvas-3
docker exec pixel-siege-postgres-1 psql -U siege -c "select item, status, price, settled - made as took from shop.orders order by made desc limit 5"
```

## Still missing

- A bomb on the border of several chunks lands in each one separately. If one part is shielded, you still pay for the whole bomb.
- If two teams fight over the same spot in the millisecond a shield goes up, a pixel can be refused and still count for your score.
- One Postgres. In real life you'd have a second one ready to take over.
