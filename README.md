# Freestage

Run your own live channel: video and audio streaming, replays, chat, and paid
memberships billed through your own Stripe account. You keep your audience, your data
and your revenue.

![A Freestage channel page: a live show playing test colour bars, with viewers chatting beside it](docs/screenshots/channel.webp)

The stack is one Go binary plus [MediaMTX](https://github.com/bluenviron/mediamtx), with
SQLite as the database. For the reasons behind this design and how it replaces the
earlier Elixir app, see [REWORK.md](REWORK.md).

```
OBS / browser ──RTMP·SRT·WHIP──▶ MediaMTX ◀──proxy, API, auth hook──▶ freestage ◀── viewers
```

## Screenshots

The studio, where you run your channels, broadcasts, members and settings:

![The studio dashboard: what's on air, members, revenue, data delivered this month and a chart of the last 30 days](docs/screenshots/studio.webp)

Every page is built for phones first:

![A channel site's home page and the studio dashboard on a phone](docs/screenshots/phones.webp)

The screenshots show a made-up show, Low Tide Radio, streaming a test pattern.

## Status

Freestage is young. It has been run against MediaMTX 1.22.1 with ffmpeg as the encoder.
Not yet verified:

- OBS.
- Replays in Safari and on iPhone: MediaMTX's playback server doesn't serve byte
  ranges, which iOS needs.
- Stripe in live mode.

See [First-run verification](#first-run-verification) below.

## Freestage Cloud (coming soon)

Don't want to run a server? Freestage Cloud will run your site for you, with updates,
backups, HTTPS and email handled. Your members still pay you through your own Stripe
account, and we take no cut. Join the waitlist at <https://freestage.app/>.

## Quick start (Docker)

```sh
cp .env.example .env
# Set FREESTAGE_PUBLIC_URL, INGEST_HOST and MEDIAMTX_SECRET (openssl rand -hex 24)
docker compose up -d
docker compose logs freestage | grep "setup code"
```

`docker compose up -d` uses the published image. Add `--build` to build from this
checkout instead.

Open `FREESTAGE_PUBLIC_URL/setup`, enter the code, and create the owner account. Then in
the studio:

1. **Channels → New channel.** Copy the RTMP server and stream key into OBS
   (*Settings → Stream → Service: Custom*).
2. **Start streaming** in OBS. The channel page goes live within a few seconds, and any
   viewer already on the page starts playing automatically.
3. *(Optional)* Connect Stripe and create a membership tier. Then set a channel to
   *Members* so only members can watch it.

The web port is 8080, published on 127.0.0.1 only. Put your TLS proxy (Caddy, nginx,
Traefik) in front of it on the same host and set `FREESTAGE_TRUST_PROXY=true`, otherwise
every visitor appears to come from the proxy's address and they all share one set of
rate limits. Alternatively, set `FREESTAGE_ACME_DOMAIN` and publish ports 80 and 443 for
built-in Let's Encrypt. To reach port 8080 from other machines (say, a phone on your
network), set `FREESTAGE_BIND=0.0.0.0`. `FREESTAGE_TRUST_PROXY=true` believes forwarded
addresses from anything connecting from this host or a private network, so keep port
8080 reachable only by your proxy (the default), or list the proxy's address instead;
for a proxy or CDN elsewhere, listing is the only option.

Ports to open in your firewall:

| Port | What |
|---|---|
| 80 + 443/tcp | Web: pages, playback, chat (your proxy, or built-in HTTPS) |
| 1935/tcp | RTMP ingest |
| 8890/udp | SRT ingest |
| 8189/udp | WebRTC media (real-time playback, browser go-live) |

## Bare metal (no Docker)

```sh
make build                                   # → ./freestage (static binary)
sudo install freestage /usr/local/bin/
# Install MediaMTX 1.22.x from its releases page, plus ffmpeg (with libopus) for audio-only
# renditions and for sound in real-time mode from AAC sources.

sudo useradd --system freestage
sudo install -d -m 700 -o freestage /etc/freestage /var/lib/freestage
sudo install -m 600 .env.example /etc/freestage/freestage.env   # holds secrets; edit with sudoedit
sudo -u freestage env $(sudo grep -v '^#' /etc/freestage/freestage.env | xargs) FREESTAGE_DATA_DIR=/var/lib/freestage \
  freestage mediamtx-config | sudo install -m 600 -o freestage -g freestage /dev/stdin /etc/freestage/mediamtx.yml
sudo cp deploy/systemd/*.service /etc/systemd/system/
sudo systemctl enable --now mediamtx freestage
journalctl -u freestage | grep "setup code"
```

`freestage mediamtx-config` prints a MediaMTX configuration matching your settings, with
the shared secret and auth-hook URL filled in. MediaMTX's internal listeners bind to
loopback, so only the ingest ports face the internet.

## Encoder settings

| Protocol | Server | Key / credentials |
|---|---|---|
| RTMP (OBS, most apps) | `rtmp://HOST/live` | `<slug>?key=<stream key>` |
| SRT | `srt://HOST:8890?streamid=publish:live/<slug>:publisher:<key>` | included |
| WHIP (OBS 30+) | `https://HOST/ingest/whip/<slug>` | Bearer token = stream key |
| Browser | Studio → channel → *Go live from browser* | — |

The channel page in the studio shows all of these ready to copy. Video is **passed
through untouched**, so what you send is what viewers get. Use H.264 + AAC (OBS defaults)
for the widest playback support, at a bitrate your audience can handle (4–6 Mbps for
1080p).

## Payments (Stripe)

Members pay **you**, through your own Stripe account. Freestage takes no cut.

1. Paste your secret key (or a restricted key) under *Studio → Settings → Payments*. No
   restart needed. Freestage registers its own webhook endpoint at
   `FREESTAGE_PUBLIC_URL/webhooks/stripe` with the events it needs, and keeps it in
   shape on every start. *Studio → Settings* shows its status. This needs a public
   `https://` address. On a laptop, use `stripe listen --forward-to
   localhost:8080/webhooks/stripe` and set the `whsec_…` it prints as
   `STRIPE_WEBHOOK_SECRET` instead.
2. *(Only if you'd rather add the endpoint by hand.)* Add it in the Stripe dashboard with
   the events listed in *Settings*, and set `STRIPE_WEBHOOK_SECRET`. Any API version
   works: freestage re-reads every object from Stripe instead of trusting the payload.
3. Turn on the **customer portal** (Settings → Billing → Customer portal), so members
   can change tier, update their card or cancel by themselves.
4. In the studio, create tiers. Each tier becomes a Stripe product with monthly (and
   optionally yearly) prices.

Changing a tier's price creates a new Stripe price. Existing members stay on the price
they joined at. Receipts, failed-payment retries and tax follow your Stripe settings.

**The key.** Only the owner can save or remove it. It's stored encrypted with the
instance secret (`FREESTAGE_SECRET`, or `secret.key` in the data folder): if that
changes, the studio asks for the key again. `STRIPE_SECRET_KEY` in the environment wins
over the studio. A key for another Stripe account, or live instead of test, asks for
confirmation first: tiers are recreated on the new account, and memberships billed
through the previous one end here (cancel them in the previous account too, or Stripe
keeps billing them). If `STRIPE_SECRET_KEY` changes to another account or mode, the
studio offers *Finish switching* and ends nothing until you do.

**Resync.** Once a day, after a key is saved, and from *Settings*, Freestage reads every
subscription on the account and mirrors it. Memberships Stripe no longer has are ended,
unless that would end at least 5 and more than half of them: then none are ended and
the studio asks you to check the key.

## Configuration

Everything is set by environment variables. [`.env.example`](.env.example) documents
each one. The ones you'll most likely change:

| Variable | Default | |
|---|---|---|
| `FREESTAGE_PUBLIC_URL` | `http://localhost:8080` | Address viewers use |
| `INGEST_HOST` | host of the public URL | Address encoders push to |
| `MEDIAMTX_SECRET` | derived from `FREESTAGE_SECRET` | Shared with MediaMTX |
| `FREESTAGE_DATA_DIR` | `./data` | SQLite database, secret, ACME certificates |
| `FREESTAGE_ADDR` | `:8080` | Plain-HTTP listen address. With `FREESTAGE_ACME_DOMAIN` it serves only MediaMTX's auth hook and `/healthz`; keep it off public interfaces |
| `FREESTAGE_ACME_DOMAIN` | — | Serve HTTPS with Let's Encrypt |
| `FREESTAGE_TRUST_PROXY` | `false` | Read client IPs from `X-Forwarded-For` sent by your proxy: `true` for one on this host or a private network, or its addresses / CIDR ranges, comma-separated |
| `STRIPE_SECRET_KEY` | — | Memberships; the webhook is registered automatically. Instead, the owner can paste the key in the studio; when set, this wins |
| `STRIPE_WEBHOOK_SECRET` | — | Only for a webhook endpoint you added by hand |
| `SMTP_URL`, `MAIL_FROM` | — | Email; without these, emails are only logged |
| `FREESTAGE_EGRESS_BUDGET_GB` / `_HARD_CAP` | `0` / `false` | Monthly delivery budget with alerts, optionally enforced |
| `FREESTAGE_RECORDING_RETENTION_DAYS` | `30` | `0` keeps recordings forever |
| `FREESTAGE_RECORDINGS_DIR` | — (`/recordings` in Docker Compose) | The folder MediaMTX records into, read-only: *Broadcasts* shows its size |
| `FREESTAGE_RECORDING_MAX_GB` | `0` (no cap) | Cap on that folder, in GiB: the oldest recordings are deleted to stay under it (each broadcast stays listed). A show is kept for 24 hours after it ends, even over the cap. Needs `FREESTAGE_RECORDINGS_DIR` |
| `FREESTAGE_RECORDING_MIN_FREE_GB` | `0` (off) | Delete the oldest recordings while the disk has less than this free, recent shows included. Needs `FREESTAGE_RECORDINGS_DIR` |
| `FREESTAGE_MAX_CHANNELS` | `0` (unlimited) | |
| `FREESTAGE_MAX_CONNECTIONS` | `5000` | Chat sockets plus live-status streams held at once (a watching page holds two). The last fifth is kept for staff and members; each address may hold 256 and each account 16. Past a limit, pages check live status every 15 s and chat retries |
| `FREESTAGE_METRICS_TOKEN` | — | Bearer token for `/metrics`; unset = `/metrics` is off |
| `FREESTAGE_SOURCE_URL` | release builds: their repository; source builds: none | Footer link to the source; point it at your fork if you change the code |
| `FREESTAGE_SETUP_CODE` | none: a random code is printed in the log | First-run setup code (8–64 letters and digits), for sending a claim link: `/setup?code=…&email=…&site_name=…` fills the form in. Not logged |

Site name, tagline, about text, accent colour, currency, tiers and channels are edited in
the studio.

## Operations

- **Backup**: `sqlite3 data/freestage.db ".backup backup.db"` (safe while running), or
  stream continuously with [Litestream](https://litestream.io). Recordings live in
  MediaMTX's `recordings/` directory.
- **Health**: `GET /healthz`.
- **Metrics**: `GET /metrics` (Prometheus) with `Authorization: Bearer $FREESTAGE_METRICS_TOKEN`:
  live status, viewers, monthly egress, active members, MRR. Off until the token is set.
- **Accounts from the CLI**:
  - `freestage user create -email you@example.com -role owner`
  - `freestage user password -email you@example.com`

  Both read the password from `FREESTAGE_PASSWORD`, or prompt for it.
- **Upgrades**: replace the binary or image and restart. Migrations run on start.
  With docker compose, `docker compose pull && docker compose up -d` fetches the
  newest published image (plain `up -d` keeps the one already downloaded); from a
  source checkout, `git pull && docker compose up -d --build`.
  Viewers reconnect by themselves; live broadcasts survive a freestage restart.

## First-run verification

The integration has been run against MediaMTX 1.22.1 on one machine, with ffmpeg as the
encoder, but not yet against OBS, real browsers or Stripe. On first deploy, check these
(about 15 minutes, with OBS):

1. **Publish over RTMP** with `<slug>?key=…`. The studio shows *On air* within about 4 s,
   with the incoming codecs listed. A wrong key is refused (`publish refused` in the
   freestage log).
2. **Watch** the channel page in Chrome and Safari. HLS plays about six seconds behind,
   and the viewer count updates.
3. **Real-time** mode (WebRTC) plays with sound and under a second of delay. This needs
   UDP 8189 open and `INGEST_HOST` set to the public address.
4. **Audio only**: enable it on a channel and go live again. The *Audio only* button
   plays sound with no video.
5. **Members-only**: an anonymous browser sees the lock card, and its playback URL
   returns 403.
6. **End broadcast** from the studio: OBS is disconnected and can't reconnect for
   5 minutes.
7. **Replay**: after the stream ends, the replay appears and plays. Staff can download
   it.
8. **WHIP**: OBS's WHIP output and *Go live from browser* both reach *On air*.
9. **Stripe (test mode)**: on a public HTTPS deploy, *Settings* shows the webhook as
   *Registered*. Join a tier → membership is active immediately → cancel in the portal →
   access ends when Stripe cancels the subscription.
10. **Studio live panels** (htmx): with a channel's studio page open, start OBS. The status
    panel switches to the stream within about 4 s without a reload, and the dashboard's
    channel list updates within 10 s.

If something misbehaves, compare a request through freestage
(`/media/<token>/hls/live/index.m3u8`) with MediaMTX directly
(`curl -H "Authorization: Bearer $MEDIAMTX_SECRET" http://127.0.0.1:8888/live/<slug>/index.m3u8`)
to tell proxy problems from media problems.

## Development

```sh
make generate # compile internal/web/views/*.templ to Go (also run by build and test)
make test     # go vet + go test -race ./...
make dev      # regenerate views and restart on save; run MediaMTX alongside with `freestage mediamtx-config`
```

Pages are [templ](https://templ.guide) components (`internal/web/views/*.templ`). Edit the
`.templ` file, never the generated `*_templ.go` next to it. The templ CLI comes from the
`tool` directive in `go.mod`, so `go tool templ` needs no separate install. The studio
uses [htmx](https://htmx.org) for in-place updates. A handler can tell an htmx request with
`htmx(r)` and answer with a fragment component, and every form must keep working as a plain
POST.

Code layout:

| Package | Role |
|---|---|
| `cmd/freestage` | Wiring, CLI, MediaMTX config generator, broadcast event hooks |
| `internal/store` | SQLite schema (`migrations/`) and every query |
| `internal/live` | Polls MediaMTX: broadcasts, viewers, egress, budget, path config |
| `internal/playback` | Signed tokens, media proxy, MediaMTX auth hook, WHIP ingest |
| `internal/billing` | Tiers ↔ Stripe (stripe-go), checkout, portal, webhooks and their registration |
| `internal/access` | Who may watch and who may chat (pure rules) |
| `internal/chat` | WebSocket chat rooms and moderation |
| `internal/mail` | SMTP sender and database outbox |
| `internal/web` | Handlers for pages, studio, htmx fragments and JSON/SSE endpoints; static assets (embedded) |
| `internal/web/views` | templ components and the view models handlers fill |

## License

Freestage is free software under the [GNU Affero General Public License, version 3
only](LICENSE) (SPDX: `AGPL-3.0-only`). You may run it, change it and share it,
including running it for other people. If you run a modified copy for
others, offer them its source: `FREESTAGE_SOURCE_URL` points the footer link at it.

Contributions are welcome; see [CONTRIBUTING.md](CONTRIBUTING.md). Report security
problems privately, as [SECURITY.md](SECURITY.md) describes.

Third-party code shipped in the binary:
- hls.js 1.6.16 (Apache-2.0), license in `internal/web/static/hls.LICENSE.txt`
- htmx 2.0.11 (0BSD), license in `internal/web/static/htmx.LICENSE.txt`
- templ runtime (MIT) and stripe-go (MIT), as Go modules
- Bricolage Grotesque, Instrument Sans and IBM Plex Mono (SIL OFL 1.1), latin subsets
