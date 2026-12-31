-- How far the event log has been counted. In the same database as the coins, so
-- that both change in one transaction.
CREATE TABLE IF NOT EXISTS positions (
  partition int PRIMARY KEY,
  next      bigint NOT NULL,
  epoch     bigint NOT NULL
);

-- Coins are never stored: they are pixels / 10 - spent. The last line means that no
-- bug above this layer can ever let somebody spend what they do not have.
CREATE TABLE IF NOT EXISTS wallets (
  player text PRIMARY KEY,
  pixels bigint NOT NULL DEFAULT 0,
  spent  bigint NOT NULL DEFAULT 0 CHECK (spent >= 0),
  CONSTRAINT not_in_debt CHECK (spent <= pixels / 10)
);

CREATE TABLE IF NOT EXISTS orders (
  id      text PRIMARY KEY, -- player and the id their browser chose
  player  text NOT NULL REFERENCES wallets,
  item    text NOT NULL,
  x       int NOT NULL,
  y       int NOT NULL,
  r       int NOT NULL,
  team    int NOT NULL,
  lasts   bigint NOT NULL, -- milliseconds
  price   bigint NOT NULL,
  status  text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'done', 'refunded')),
  made    timestamptz NOT NULL DEFAULT now(),
  settled timestamptz
);
-- Lets a trace continue when the delivery happens later, or in another shop.
ALTER TABLE orders ADD COLUMN IF NOT EXISTS trace text NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS live_shields ON orders (settled) WHERE item = 'shield' AND status = 'done';

-- Every movement of coins. The key makes paying or refunding an order twice
-- impossible.
CREATE TABLE IF NOT EXISTS ledger (
  order_id text NOT NULL REFERENCES orders,
  kind     text NOT NULL CHECK (kind IN ('paid', 'refunded')),
  coins    bigint NOT NULL,
  at       timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (order_id, kind)
);

-- What still has to be delivered, one row for each chunk an order touches. It is
-- written together with the payment, so there is never one without the other.
CREATE TABLE IF NOT EXISTS outbox (
  order_id text NOT NULL REFERENCES orders,
  chunk    int NOT NULL,
  tries    int NOT NULL DEFAULT 0,
  due      timestamptz NOT NULL DEFAULT now(),
  landed   boolean, -- the answer, once there is one
  PRIMARY KEY (order_id, chunk)
);
CREATE INDEX IF NOT EXISTS outbox_due ON outbox (due) WHERE landed IS NULL;
