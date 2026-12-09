-- Times are unix seconds (UTC). Money is integer minor units (cents).

CREATE TABLE users (
  id                 INTEGER PRIMARY KEY,
  email              TEXT    NOT NULL COLLATE NOCASE UNIQUE,
  name               TEXT    NOT NULL DEFAULT '',
  password_hash      TEXT    NOT NULL,
  role               TEXT    NOT NULL DEFAULT 'member'
                     CHECK (role IN ('owner', 'admin', 'moderator', 'member')),
  email_verified_at  INTEGER,
  disabled_at        INTEGER,
  chat_banned_until  INTEGER,
  notify_live        INTEGER NOT NULL DEFAULT 1,
  stripe_customer_id TEXT UNIQUE,
  created_at         INTEGER NOT NULL,
  updated_at         INTEGER NOT NULL
);

CREATE TABLE sessions (
  token_hash   TEXT    PRIMARY KEY,
  user_id      INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  created_at   INTEGER NOT NULL,
  expires_at   INTEGER NOT NULL,
  last_seen_at INTEGER NOT NULL,
  ip           TEXT    NOT NULL DEFAULT '',
  user_agent   TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE user_tokens (
  token_hash TEXT    PRIMARY KEY,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  purpose    TEXT    NOT NULL CHECK (purpose IN ('verify_email', 'reset_password')),
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE INDEX user_tokens_user ON user_tokens(user_id, purpose);

CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);

-- A tier is what a member buys. Rank orders tiers so a channel can require
-- "this tier or better"; a higher rank includes everything below it.
CREATE TABLE tiers (
  id                INTEGER PRIMARY KEY,
  name              TEXT    NOT NULL,
  description       TEXT    NOT NULL DEFAULT '',
  perks             TEXT    NOT NULL DEFAULT '',
  rank              INTEGER NOT NULL DEFAULT 1,
  monthly_cents     INTEGER NOT NULL,
  yearly_cents      INTEGER NOT NULL DEFAULT 0,
  currency          TEXT    NOT NULL,
  stripe_product_id TEXT,
  archived_at       INTEGER,
  created_at        INTEGER NOT NULL,
  updated_at        INTEGER NOT NULL
);

-- Stripe prices are immutable, so changing a tier's price creates a new one.
-- Every price ever issued stays here so existing subscriptions on an old
-- (grandfathered) price still resolve to their tier.
CREATE TABLE tier_prices (
  stripe_price_id TEXT    PRIMARY KEY,
  tier_id         INTEGER NOT NULL REFERENCES tiers(id),
  interval        TEXT    NOT NULL CHECK (interval IN ('month', 'year')),
  amount_cents    INTEGER NOT NULL,
  currency        TEXT    NOT NULL,
  active          INTEGER NOT NULL DEFAULT 1,
  created_at      INTEGER NOT NULL
);
CREATE INDEX tier_prices_tier ON tier_prices(tier_id, interval, active);

-- Stripe is the source of truth for paid memberships; these rows mirror the
-- subscription so access checks never call out. 'comp' rows are granted by
-- staff and have no Stripe object behind them.
CREATE TABLE memberships (
  id                     INTEGER PRIMARY KEY,
  user_id                INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  tier_id                INTEGER NOT NULL REFERENCES tiers(id),
  source                 TEXT    NOT NULL CHECK (source IN ('stripe', 'comp')),
  stripe_subscription_id TEXT UNIQUE,
  stripe_price_id        TEXT,
  status                 TEXT    NOT NULL,
  interval               TEXT    NOT NULL DEFAULT 'month',
  amount_cents           INTEGER NOT NULL DEFAULT 0,
  currency               TEXT    NOT NULL DEFAULT 'usd',
  current_period_end     INTEGER,
  cancel_at_period_end   INTEGER NOT NULL DEFAULT 0,
  note                   TEXT    NOT NULL DEFAULT '',
  created_at             INTEGER NOT NULL,
  updated_at             INTEGER NOT NULL
);
CREATE INDEX memberships_user ON memberships(user_id);
CREATE INDEX memberships_status ON memberships(status);

CREATE TABLE payments (
  stripe_invoice_id TEXT    PRIMARY KEY,
  user_id           INTEGER REFERENCES users(id) ON DELETE SET NULL,
  amount_cents      INTEGER NOT NULL,
  currency          TEXT    NOT NULL,
  paid_at           INTEGER NOT NULL
);
CREATE INDEX payments_paid ON payments(paid_at);

CREATE TABLE stripe_events (
  id          TEXT    PRIMARY KEY,
  type        TEXT    NOT NULL,
  received_at INTEGER NOT NULL
);

-- stream_key is the publish credential. It never appears in a playback URL:
-- viewers address a channel by slug and carry a signed token instead.
CREATE TABLE channels (
  id                    INTEGER PRIMARY KEY,
  slug                  TEXT    NOT NULL UNIQUE,
  title                 TEXT    NOT NULL,
  description           TEXT    NOT NULL DEFAULT '',
  stream_key            TEXT    NOT NULL,
  access                TEXT    NOT NULL DEFAULT 'public'
                        CHECK (access IN ('public', 'members', 'private')),
  required_tier_id      INTEGER REFERENCES tiers(id) ON DELETE SET NULL,
  chat_mode             TEXT    NOT NULL DEFAULT 'signed_in'
                        CHECK (chat_mode IN ('off', 'signed_in', 'members')),
  record                INTEGER NOT NULL DEFAULT 1,
  audio_rendition       INTEGER NOT NULL DEFAULT 0,
  audio_kbps            INTEGER NOT NULL DEFAULT 128,
  publish_blocked_until INTEGER,
  sort                  INTEGER NOT NULL DEFAULT 0,
  last_notified_at      INTEGER,
  created_at            INTEGER NOT NULL,
  updated_at            INTEGER NOT NULL
);

-- One row per time a channel went live. A broadcast that was recorded becomes
-- a replay when it ends.
CREATE TABLE broadcasts (
  id             INTEGER PRIMARY KEY,
  channel_id     INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  title          TEXT    NOT NULL DEFAULT '',
  started_at     INTEGER NOT NULL,
  last_seen_at   INTEGER NOT NULL,
  ended_at       INTEGER,
  has_video      INTEGER NOT NULL DEFAULT 0,
  tracks         TEXT    NOT NULL DEFAULT '',
  source         TEXT    NOT NULL DEFAULT '',
  peak_viewers   INTEGER NOT NULL DEFAULT 0,
  viewer_seconds INTEGER NOT NULL DEFAULT 0,
  bytes_out      INTEGER NOT NULL DEFAULT 0,
  recorded       INTEGER NOT NULL DEFAULT 0,
  replay_state   TEXT    NOT NULL DEFAULT 'none'
                 CHECK (replay_state IN ('none', 'published', 'hidden', 'deleted'))
);
CREATE INDEX broadcasts_channel ON broadcasts(channel_id, started_at DESC);
CREATE INDEX broadcasts_open ON broadcasts(ended_at) WHERE ended_at IS NULL;

CREATE TABLE usage_daily (
  day            TEXT    NOT NULL,
  channel_id     INTEGER NOT NULL,
  bytes_out      INTEGER NOT NULL DEFAULT 0,
  viewer_seconds INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (day, channel_id)
);

CREATE TABLE chat_messages (
  id         INTEGER PRIMARY KEY,
  channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
  user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  body       TEXT    NOT NULL,
  created_at INTEGER NOT NULL,
  deleted_at INTEGER
);
CREATE INDEX chat_channel ON chat_messages(channel_id, id DESC);

-- Studio notifications. The deployment has one creator, so they are shared by
-- all staff rather than addressed per user.
CREATE TABLE notifications (
  id         INTEGER PRIMARY KEY,
  kind       TEXT    NOT NULL,
  body       TEXT    NOT NULL,
  link       TEXT    NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  read_at    INTEGER
);

CREATE TABLE audit_log (
  id         INTEGER PRIMARY KEY,
  actor_id   INTEGER REFERENCES users(id) ON DELETE SET NULL,
  action     TEXT    NOT NULL,
  subject    TEXT    NOT NULL DEFAULT '',
  detail     TEXT    NOT NULL DEFAULT '',
  ip         TEXT    NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE INDEX audit_log_created ON audit_log(created_at DESC);

CREATE TABLE outbox (
  id              INTEGER PRIMARY KEY,
  to_addr         TEXT    NOT NULL,
  subject         TEXT    NOT NULL,
  body            TEXT    NOT NULL,
  attempts        INTEGER NOT NULL DEFAULT 0,
  next_attempt_at INTEGER NOT NULL,
  sent_at         INTEGER,
  last_error      TEXT    NOT NULL DEFAULT '',
  created_at      INTEGER NOT NULL
);
CREATE INDEX outbox_pending ON outbox(next_attempt_at) WHERE sent_at IS NULL;
