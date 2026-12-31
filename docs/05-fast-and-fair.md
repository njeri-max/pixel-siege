# 5. Fast and fair

Until now anyone could paint as much as they liked. The ink bar was only in the browser, and a bot doesn't have to run my browser code. In this step players get a name, the ink becomes real, there's a leaderboard, and a crowd can show up all at once without knocking the game over.

## Who are you?

You pick a name and the server gives you a name tag: a small text saying who you are, signed with a secret key. It's called a JWT. Your browser sends it along every time you connect. ([auth.go](../internal/auth/auth.go))

The nice part is the signature. Change one letter in the tag and it stops matching, and you can't make a new one without the key. So any gateway can check you on its own, without looking anything up. That fits gateways that remember nothing.

The catch: I can't take a tag back. It works until it runs out after 30 days. If I ever need to kick someone out, I'll need a list of banned players to check.

Without a tag you can still watch. You just can't paint. Knowing *who* someone is and deciding *what they may do* are two separate things (authentication and authorization).

There are no passwords. It's a name tag, not an account.

## The ink: a token bucket

Everybody has a bucket that holds 60 drops. A pixel costs one, and 12 drip back every second. So you can do a quick burst, but you can't keep flooding. ([limit.go](../internal/limit/limit.go))

Nothing actually drips. When you paint, the server looks at when you last did and works out how much would have come back. That's just two numbers per player.

**Where does the bucket live?** If every gateway kept its own, you'd open a second connection, land on the other gateway, and get double ink. So it lives in Redis, where all gateways share it.

**Two pixels at the same moment.** Gateway A reads "1 left". Gateway B reads "1 left". Both say yes. That's a race condition. The fix is to send Redis a small script that reads and writes in one go, because Redis never runs anything else halfway through a script.

**What if Redis dies?** I had to choose: nobody paints, or the limit gets a bit loose. I went for loose. Each gateway counts by itself until Redis is back. For ink that's fine. For money it wouldn't be, so the shop in the next step can't work like this.

## The leaderboard: a second look at the same log

I didn't touch the painting code to count scores. Every pixel is already in the event log, so a new little service reads the log and counts. If it dies, the game doesn't notice. Writing in one shape and reading from another is called CQRS. ([scores.go](../internal/scores/scores.go))

**Counting exactly once.** Say it counts 100 pixels, saves the score, and crashes before it notes down "I got to number 100". It restarts and counts them again. Do it the other way round and they're never counted. Neither order works.

So I store the score and the position together, in one step. Either both happened or neither did. And before adding anything, it checks that the position is still where it left it. If a reply gets lost it can safely ask again, and I can even run two copies at the same time.

**It can lose everything.** The scores are only worked out from the log, so if Redis is wiped, it reads the log from the start and gets the same numbers back.

**How many people painted today?** Keeping a list of everybody takes more memory the more people play. A HyperLogLog gives you the answer to within about 1% and never needs more than 12 KB. The number shows up when you hover over "Top painters".

**No names in the log.** The log is forever, so if I put names in there I could never delete one. It only has a random ID. The names are kept next to the scores.

## Two caches, because "a bit old" isn't always OK

**The leaderboard can be a second old.** Nobody will notice. So the gateway keeps the answer for a second. When it gets old, one request fetches a new one and everybody else gets the old one straight away. If Redis is down, you keep seeing the last one.

There has to be a limit to that, though. My first version handed out the old answer no matter how old it was, so after a quiet hour the first visitor would have got a leaderboard from an hour ago. Now anything over five seconds is worth waiting for.

**The canvas can't be old at all.** When you join, your browser starts listening for changes and *then* loads the canvas. If it got a copy from one second earlier, the changes in between would be missing, and they'd stay missing. No error, just a wrong picture.

But the canvas is also where a crowd hurts most. When a server dies, everybody reconnects and loads it at the same moment (a cache stampede).

So people share the work, not an old answer. If a load is already running when you arrive, you can't use it, because it started before you asked. You wait for the next one, together with everyone else who's waiting. However big the crowd, that's two loads per gateway at most. ([cache.go](../internal/cache/cache.go))

**And the files.** The JavaScript has a hash of its content in its name, so browsers may keep it for a year. A new version has a new name.

## What went wrong

- **The scores service died without a word.** The first time it caught up on my real log, 333,000 pixels, it read so far ahead that it ran out of memory. It restarted, carried on from its saved position, and the count was right, so I only noticed because "counting" was in the logs twice. Now it reads in smaller bites and stays around 28 MB.
- **My tests had filled up the storage.** Every crash test makes its own bucket and none of them cleaned up. After 52 of them there was no space for snapshots any more. Nothing was lost, since the log has everything, but starting up would have become slower and slower. They clean up now.
- **Midnight.** Pixels painted just after midnight could be left off the new day's board. Now they count for the day they were painted, not the day they were read.

## How it did

200 people loading the canvas at the same moment, on my laptop:

| | Got the canvas | Half of them had it within |
|---|---|---|
| Before | almost nobody, it gave up after 3 seconds | - |
| Now | all 200 | 0.12 to 0.17 seconds |

Five greedy bots, each trying 200 pixels a second for 10 seconds:

| | |
|---|---|
| Sent | 9,977 |
| Got through | 895, which is 179 each (the limit is 60 + 12 × 10 = 180) |

A normal battle with 200 bots: 1,962 pixels a second, half confirmed within 7 ms and 99% within 35 ms.

I also killed the scores service five times while people were painting, ran two of them at once, killed a canvas node, and then wiped the scores. The board matched the log exactly every time.

## Try it

```sh
make up
go run ./cmd/swarm -bots 5 -rate 200 -for 10s     # greedy bots, look at "out-of-ink"
```

Join the game, then open it in a second tab and paint in both. It's the same ink.

Now wipe the leaderboard and watch it come back:

```sh
docker exec pixel-siege-redis-1 valkey-cli flushall
docker logs --tail 3 pixel-siege-scores-1
```

The old names turn into "Player 3f2a" until those people come back, because names are the one thing that isn't in the log.

## Still missing

- Anyone can join again under a new name and get fresh ink. I limit new players per network, but that only slows it down. Real games have the same problem, which is why they ask for your phone number.
- If part of the canvas is down when you paint, you still pay the ink.
- Every pixel asks Redis about ink before the next one from the same player is looked at. At 12 a second nobody can tell, but it does cap how fast a single connection can go.
- Pixels from before this step have no owner, so they aren't on anyone's score.
