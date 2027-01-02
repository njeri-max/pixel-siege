# 10. Ready for strangers

Everything so far assumed that only I can reach the game. That's a cosy assumption. Before I let strangers in, I went through it asking one question: what's the worst someone could do here?

This is a second way to start the game, made for the internet. It isn't online yet. I built and tested it on my laptop first.

```sh
deploy/public/siege up
```

It has its own data and its own passwords, so my game from `make up` stays out of it.

## What could go wrong, and what I did

| Someone could... | So now |
|---|---|
| open the control room and crash my servers | it doesn't exist here, and neither do the bots |
| walk into the database | only the front door has open ports, and the passwords are random |
| listen in on café wifi | everything goes over HTTPS |
| fill the game with fake players | limits per network, for joining, for open games and for loading the canvas |
| pick a nasty name | a word filter, and a moderator for the rest |
| paint something awful | ban them, and undo what they did |
| be me, deleting the wrong thing | backups |
| do nothing at all, while it's down and I don't notice | a message on my phone |

The settings are in [deploy/public](../deploy/public). It's only a thin layer on top of the normal setup, so I can't forget to update one of the two.

## Undo was nearly free

This is my favourite part. Somebody paints over half the canvas. How do I get the old picture back?

I don't have to have saved it, because the event log still has every pixel, and who painted it. So I read the log and ask what each pixel would be if this player had never come. ([ledger.go](../internal/guard/ledger.go))

Then I don't erase anything. The repair is one more thing that happened, so it goes at the end of the log like everything else. Every server, the replay and the next backup all agree on it without knowing anything new. If someone else has already painted over the mess, their pixels stay.

```sh
deploy/public/siege mod who 475 739       # who painted here?
deploy/public/siege mod kick 94492f2f7e79641b       # ban them and put everything back
deploy/public/siege mod undo 94492f2f7e79641b 1h    # or only undo the last hour
```

There's no admin page for this, on purpose. A page needs a login, and a login can be broken into. This only works on the server itself.

## Banning someone with a tag that can't be taken back

In step 5 I gave players a signed name tag that any gateway can check by itself. The price was that I can't take one back. So there's a short list of banned players in etcd, and every gateway keeps a copy that's at most two seconds old. Checking a pixel still costs nothing.

It's not a wall. Someone who clears their cookies is a new player. The limits make that slow and annoying, and `kick` is quicker than painting.

## A backup you haven't restored is just a hope

```sh
deploy/public/siege backup
deploy/public/siege restore backups/siege-20270102-172249.tar.gz
```

The log, the coins and the notebook in etcd have to match each other. If etcd came back empty, it would start counting its claims from the beginning again, and then the log would ignore every new pixel as outdated. So I save them together, with the game paused. On my laptop that's a break of 16 seconds.

The test makes a backup, keeps painting, restores it, and checks that the canvas is the same to the last pixel and that the banned player is still banned. ([public_test.go](../test/public_test.go))

It keeps the last seven. They contain the passwords, so they shouldn't lie around, but do keep a copy on another computer. A backup on the same disk doesn't help when the disk dies.

## Who watches the watcher?

A small program visits the game every 15 seconds, like a player would, and sends a message after three failures in a row. One more when it's back. ([lookout.go](../internal/lookout/lookout.go))

But it lives on the same server. If that goes, it goes too. So a real launch also needs someone looking from the outside, and there are free services for that.

## Putting it online

I haven't done this part yet. This is the list for when I do:

1. A server with about 4 GB of memory and Docker, and a web address that points to it. Use an IPv4 address only: Docker can make all IPv6 visitors look like one and the same person, and then they share one limit.
2. Close everything except ports 80, 443 and the one for SSH.
3. Run `deploy/public/siege up` once. Then in `.env.public`, set `SITE` to the address, `BIND=0.0.0.0` so others can reach it, and `ALERT_URL` for the messages. Run it again. The certificate comes by itself.
4. A backup every night, with `crontab -e`:

   ```
   0 4 * * * /home/me/pixel-siege/deploy/public/siege backup
   ```

5. Something from outside that checks `https://the-address/api/canvas`.

## Try it

```sh
deploy/public/siege up      # then open https://localhost
deploy/public/siege down    # stops it, the data stays
```

Your browser will complain about the certificate, because nobody can vouch for "localhost". That's normal here, and it would be a real warning anywhere else. If port 443 is taken, change `HTTPS_PORT` in `.env.public`.

With less than 6 GB of memory for Docker, run `make down` first. Your own canvas is kept.

## What it still can't do

- A real flood from thousands of computers. That needs a service in front of it that's bigger than the flood.
- Rude names in other languages, or rude pictures. That takes a human.
- Stay up when the server dies. It's still one machine.
