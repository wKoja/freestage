# The rework: what changed and why

> Design history: written on 2026-10-28, when Freestage was rewritten from an earlier
> Elixir app kept in a separate, unpublished repository. The README describes Freestage
> as it is now.

**Date:** 2026-10-28 · **Replaces:** the Elixir/Phoenix app in the earlier, unpublished repository

## TL;DR

FreestageStreams set out to serve creators who want to **own their delivery and their
subscription business** instead of renting both from YouTube, Twitch or Patreon. The
code had drifted into something else: a hosted bandwidth reseller that billed creators per
gigabyte. It had no way for a creator to charge their *own* audience, which is the part
of the vision that makes money. Its own pricing analysis concluded that the business was
not viable.

The rework turns it into a **self-hostable creator platform**:

- Each deployment is one creator's site: channel pages, live video and audio, replays,
  chat, and paid memberships.
- Memberships are billed through the **creator's own Stripe account**, so the creator
  keeps the revenue and is merchant of record.
- It ships as **one Go binary plus MediaMTX**, with SQLite as the database. It runs on a
  €5 VPS with `docker compose up`, or as two binaries under systemd.

Freestage-the-business sells managed hosting of these instances (see
[Business model](#business-model)).

| | Before | After |
|---|---|---|
| Control plane | Elixir/Phoenix, ~32k lines (19.6k `.ex` + 12.3k `.heex`) | Go, ~11k lines (Go, templ views, CSS and a little JS) |
| Media | OvenMediaEngine + a legacy FFmpeg/Membrane pipeline | MediaMTX (one static binary) |
| Database | PostgreSQL | SQLite (WAL), one file |
| Who pays whom | Creators pay Freestage per GB | Viewers pay the creator; the creator pays for hosting, or self-hosts |
| Deploy | Elixir release + Postgres + OME + Docker | One binary + MediaMTX; built-in Let's Encrypt |
| Tests | 351 tests, 117 failing (last recorded run) | 45 tests, all passing under `-race` |

---

## 1. Diagnosis

### The product didn't match the vision

The vision is "creators who want to roll their own infrastructure for content delivery and
subscription management". The code had the delivery half. For subscription management it
had **Freestage's own** subscriptions: creators paying Freestage. A creator could not sell
anything to their audience. The closest feature was a per-stream password.

The repository's own pricing analysis (in the unpublished Elixir repository) had
already found the result:

> A business whose sole revenue axis is a commodity with a declining price, and whose
> differentiated value is given away, does not get healthier with scale.

It estimated about $12 of contribution per account per month, so reaching $1M ARR would
take around 7,000 paying accounts. Its prescription was a second revenue axis tied to the
creator's success: "monetization tooling for broadcasters … listener subscriptions". The
rework makes that axis the product instead of adding it on later.

### The architecture fought the use case

- **Every viewer byte went through a buffering proxy.** `HlsController.proxy_to_ome` held
  whole segments in memory and forced `connection: close` to work around artifacts the
  buffering itself caused (`c2889e7`). For video this was flagged as a prerequisite fix
  (VIDEO_STREAMING H1) and never done.
- **The ingest key was the playback key.** Playback URLs were `/live/<stream_key>/…`, and
  the same key authorized publishing. Anyone who opened a public listen page could take
  the key from the URL and push their own stream to that channel.
- **Two media pipelines.** Each operation dispatched on `media_backend`, with exactly-once
  billing claims across two stop paths. The legacy pipeline existed mainly for a public
  demo and depended on yt-dlp, which keeps breaking as YouTube changes.
- **OME's per-application output profiles** forced a combinatorial set of apps
  (`app_lo`/`app`/`app_hi`/`app_video`/`app_video_dual`). The ingest URL depended on
  choices made at creation, and stream names stopped mapping 1:1 to database rows.
- **Billing machinery out of proportion to the product.** Credit balances, a −$1 grace
  period, overage, auto-recharge with failure latches, and egress allowances, all to
  meter a commodity. One-off purchases had already been removed and a plan was required
  just to stream.
- **Hostile to self-hosting.** Running it meant a BEAM release, PostgreSQL, OME's XML
  configuration (with version-specific gotchas), and Docker.

---

## 2. The new shape

### One deployment = one creator's site

The rework is **single-tenant**, like Ghost, Owncast or WordPress. That is the main
decision, and these are the reasons for it:

1. **The creator is merchant of record.** With the creator's own Stripe keys there is no
   Stripe Connect onboarding, no KYC, no payout liability, no 1099s and no
   dispute-handling burden on Freestage. For a small team this decides whether
   "subscription management" can be offered at all.
2. **"Roll your own" literally means running it yourself.** A single-tenant binary with a
   SQLite file can be self-hosted, backed up with `cp`, and moved between providers. A
   multi-tenant SaaS can't.
3. **Isolation is free.** No tenant-scoping bugs, no noisy neighbours in one database, and
   one creator's data can be exported by copying one file.
4. **Managed hosting still works.** Ghost(Pro) runs the same open-source single-tenant
   software for paying customers. Instances here are small: freestage measured about
   50 MB resident when idle, plus MediaMTX's own footprint.

A site can still have several **channels** (a podcast network, a church with several
services) and several **staff** (owner, admin, moderator).

### What a creator gets

- **Channels**: a page at `/c/<slug>` with player, chat and replays. Each channel can be
  *public*, *members* (optionally "tier X and above") or *private*.
- **Live ingest**: RTMP (OBS defaults), SRT, and WHIP (OBS 30+, or **go live from the
  browser** with camera, screen or mic, no software needed).
- **Playback**: HLS (about six seconds of latency, works everywhere; low-latency HLS was tried and stalled in hls.js, 2026-12-14) or WebRTC "real-time"
  mode (under a second), plus an optional **audio-only rendition** (stereo AAC at
  64–256 kbps, about a tenth of the bytes). This keeps the "one input, two ways out"
  positioning.
- **Video passthrough**: what the broadcaster sends is what viewers get, never
  re-encoded. This is the earlier passthrough decision (VIDEO_STREAMING D1), kept.
- **Replays**: recordings become replays automatically, with the channel's access rules.
  They can be hidden, published or deleted, and staff can download them.
- **Memberships**: tiers with monthly and yearly prices, synced to the creator's Stripe.
  Checkout and the customer portal are Stripe's own. Staff can grant complimentary access.
- **Audience**: free accounts for chat, go-live emails to opted-in and verified people
  (limited to one email per channel every 3 hours), and one-click unsubscribe.
- **Chat**: WebSocket, persistent history, moderator delete and timeout, and members-only
  mode.
- **Studio**: dashboard (who's live, viewers, members, MRR, 30-day revenue, delivery
  chart, setup checklist), broadcasts with per-show audience, watch hours and bytes,
  members, settings, notifications and audit log.
- **Operator controls** (environment variables, which the creator can't change): a
  monthly delivery budget with alerts at 80% and 100% and an optional hard cap, a channel
  limit, recording retention, and a Prometheus `/metrics` endpoint.

---

## 3. Technology decisions

### Go for the control plane (replacing Elixir)

The earlier plan argued "Elixir is the right control plane, Membrane was the problem". For
a hosted, multi-node SaaS with heavy realtime features that is a fair argument. Under the
new framing it doesn't hold:

- **Distribution is the feature.** `CGO_ENABLED=0 go build` produces one static 16 MB
  binary for any OS or architecture, with views, CSS, JS, fonts and migrations
  compiled or embedded in. Elixir releases are platform-specific and bring a runtime with them.
- **Same ecosystem as the media server.** MediaMTX is Go, so operators deal with one
  toolchain and one way of configuring, logging and deploying.
- **Realtime needs are small at single-creator scale.** Chat, server-sent status events
  and the media proxy are a few hundred lines of goroutines. Phoenix Channels' strength is
  millions of connections across a cluster, which one creator's site doesn't need.
- **The standard library covers most of the rest.** Go 1.22+ routing patterns,
  `httputil.ReverseProxy` streaming, `slog`, and Go 1.25's `http.CrossOriginProtection`
  (CSRF protection with no tokens). The direct dependencies are SQLite, `x/crypto`
  (argon2id and ACME), gorilla/websocket, templ (views) and stripe-go.

Rust would be faster, but the hot path is MediaMTX (already native code) and a streaming
reverse proxy that Go handles at line rate. The extra development cost buys nothing here.

### MediaMTX for media (replacing OME + FFmpeg/Membrane)

| Need | OvenMediaEngine | MediaMTX |
|---|---|---|
| Deploy | C++, Docker-centric, XML config with version gotchas | One static binary or image, YAML, any OS/arch |
| Passthrough video (D1) | Yes, via per-app output profiles | Native, since it never transcodes |
| Per-stream options | One *application* per option combination | Per-*path* config set at runtime through the API |
| Auth | Admission webhooks / signed policy (unused before) | `authMethod: http` hook, used for every publish and read |
| Ingest | RTMP, SRT, WHIP | RTMP(S), SRT, WHIP, RTSP |
| Output | LL-HLS, WebRTC | LL-HLS, WebRTC (WHEP), plus a CDN mode for HLS |
| Recording + VOD | Recording; VOD is DIY | Recording plus a built-in playback server |

What we give up is OME's built-in transcoding. Video passthrough was already the
decision. The audio-only rendition is now an `ffmpeg` that MediaMTX itself runs while a
channel is live (`runOnAvailable`), which costs about 1% of a core per stream. WebRTC
can't carry AAC, which OBS sends over RTMP, so real-time viewers of such a stream read
a copy MediaMTX makes on demand (`runOnDemand` on `rtc/<slug>`): video passed through,
audio converted to Opus.

### SQLite (replacing PostgreSQL)

SQLite was rejected for the Elixir app because the credit-balance billing relied on
`SELECT … FOR UPDATE` and Postgres-specific SQL. **That machinery no longer exists.**
Stripe is the source of truth for money, the local membership table is a mirror updated
by idempotent upserts, and one writer process with `BEGIN IMMEDIATE` transactions handles
far more than one creator's write rate. The payoff is zero database operations: back up
with `sqlite3 freestage.db ".backup b.db"` or Litestream, and move a site by copying one
file. `modernc.org/sqlite` is pure Go, so the binary stays static.

### templ + htmx (replacing LiveView, Tailwind and Vidstack)

- Pages are [templ](https://templ.guide) components in `internal/web/views`: HTML
  templates compiled to Go, with escaping by default. A wrong field name or argument is a
  compile error instead of a page that fails at render time. `go tool templ generate`
  turns them into ordinary Go files, and there is no Node toolchain anywhere.
- [htmx](https://htmx.org) 2.0.11 (vendored, 0BSD) handles the studio's live parts with
  HTML fragments from the server instead of a JSON API: the dashboard's channel panel
  polls, a channel's status panel switches to the stream when the encoder connects (the
  server answers 204 until the state changes, so a playing preview is never torn down),
  member search updates as you type, and replay actions replace just their table row.
  Every form still works as a plain POST without JavaScript. Public pages don't load it.
- htmx runs inside the strict CSP: its injected styles and every eval-based feature
  (`hx-on`, `js:` values, trigger filters) are turned off by its config.
- The player, chat and browser go-live are small vanilla JS files on data attributes,
  since they drive media and WebSocket APIs directly. They re-attach to content htmx
  swaps in and release their connections when it is swapped out.
- This pairs better with Go than a single-page framework such as Svelte: one source of
  truth for access rules, server-rendered link previews, no API to keep in sync, and no
  build step beyond `go generate`.
- **hls.js 1.6.16** is vendored. Fonts (Bricolage Grotesque, Instrument Sans, IBM Plex
  Mono, all OFL-licensed) are self-hosted, so pages make **no third-party requests**. The
  old layout loaded Google Fonts and Vidstack from CDNs, which leaked every viewer's IP
  address to Google.
- The CSP is strict (`script-src 'self'; style-src 'self'`, no inline code). The
  creator's accent colour is served as `/theme.css` so the CSP can stay strict.
- The "Studio Console" visual identity (ink, VU-meter amber, ON AIR red, the VU-bar logo)
  carries over. It is mobile-first, with 44 px touch targets and tables that become cards
  on phones.

### Stripe's official Go SDK (stripe-go v87)

Billing calls Stripe through [stripe-go](https://github.com/stripe/stripe-go) v87, pinned
to API version `2026-09-30.endive`: typed objects, automatic retries with idempotency
keys, and Stripe's own webhook signature verification.

- **Webhooks register themselves.** With only `STRIPE_SECRET_KEY` set, freestage creates
  its webhook endpoint at `PUBLIC_URL/webhooks/stripe` through the API, at the SDK's API
  version and with exactly the events it needs. It stores the signing secret (Stripe
  shows it only once) and on later starts repairs the endpoint's URL and events, or
  recreates it if it was deleted. `STRIPE_WEBHOOK_SECRET` is only for an endpoint added
  by hand, such as `stripe listen` during development.
- **Endpoint API versions don't matter.** An SDK is tied to one API version, and a
  hand-made endpoint usually sends another, which the SDK rejects by default. Freestage
  reads only the event's ID, type and object ID from the payload and **re-reads every
  object** (subscription, checkout session, invoice) from the API at the SDK's version.
  This also means out-of-order delivery can't corrupt state. Event IDs are claimed, so
  each event is processed exactly once.

---

## 4. Architecture

```
 Broadcaster                          Viewer (browser / embed)
 OBS · ffmpeg · browser               │  HTML, chat (WS), status (SSE)
   │ RTMP :1935                       │  /media/<token>/hls/live/index.m3u8
   │ SRT  :8890/udp                   │  /media/<token>/rtc/live/whep   ──┐ WebRTC media
   │ WHIP /ingest/whip/<slug> ──┐     ▼                                  │ :8189/udp
   ▼                            │  ┌──────────────────────────────┐      │
 ┌──────────────────────┐       └─▶│  freestage (Go, one binary)    │      │
 │ MediaMTX             │◀─────────│  • pages, studio, accounts    │      │
 │ • ingest             │  proxy   │  • access check per request   │      │
 │ • LL-HLS / WebRTC    │  + API   │  • egress metering, viewers   │      │
 │ • recording/playback │          │  • chat hub, SSE status       │      │
 │ • ffmpeg audio-only  │─────────▶│  • auth hook for MediaMTX     │      │
 └──────────────────────┘ auth hook│  • Stripe webhooks, mail      │      │
   ▲  └──────────────────────────────────────────────────────────────────┘
   │                               └──────────────┬───────────────┘
 recordings/                                SQLite (data/freestage.db)
```

**Publishing.** The encoder connects to `rtmp://host/live` with stream key
`<slug>?key=<secret>`. MediaMTX asks `/internal/mediamtx/auth`, which checks the key
against that channel only. The check reads through to the database, so a rotated key or
an "end broadcast" pause applies to the very next reconnect. Failed attempts are
rate-limited per IP.

**Watching.** The page `POST`s `/api/channels/<slug>/play`. If the viewer may watch, the
server returns an HMAC-signed token **in the URL path** (`/media/<token>/hls/…`). HLS
playlists use relative URIs, so every segment and part request inherits the token
automatically in hls.js, Safari and VLC, with no playlist rewriting. Each request:

1. verifies the token,
2. re-checks membership (cached for 30 s, so a lapsed member loses access within
   seconds),
3. limits one token to 4 addresses, so a members-only URL can't simply be reposted,
4. proxies to MediaMTX with **streaming, flushed writes** (no buffering),
5. counts the bytes.

MediaMTX's HLS and WebRTC listeners are never exposed. The proxy presents MediaMTX's
`hlsCDNSecret`, so every viewer shares one muxer session.

**Live state.** A poller reads MediaMTX's path list every 2 s and reconciles it against
the database:

- An offline→live transition opens a broadcast.
- A channel gone for longer than a **20 s grace period** closes it. A reconnecting
  encoder doesn't split a show into two replays or send a second go-live email.
- After a restart, still-live broadcasts are resumed silently and dead ones are closed at
  their last sighting.
- A short MediaMTX API outage changes nothing. A long one ends broadcasts.

Per-channel MediaMTX settings (recording, audio rendition, retention) are applied through
its API and re-applied every 30 s, because MediaMTX doesn't persist API changes across
restarts.

**Money.** Join → Stripe Checkout on the creator's account → back to `/account/welcome`.
The subscription is synced there immediately, so access doesn't wait for the webhook,
and again from the webhook, idempotently. Membership state is mirrored locally, and
access checks never call Stripe.

---

## 5. Security model

- **Nothing on MediaMTX is public except ingest.** Every read goes through access checks.
  The hook refuses direct reads even when the caller presents a valid stream key.
- **Stream keys** are 24 characters from an alphabet without look-alike characters
  (no `0/O/1/l/I`), which carries the earlier homoglyph fix forward. They never appear in
  viewer URLs, and staff can rotate them, which also disconnects the current publisher.
- **Passwords** use argon2id (OWASP parameters). Unknown accounts get the same response
  time on login. Login and setup are rate-limited per IP and per email, and a password
  reset ends all sessions.
- **First run** has no default credentials. `/setup` needs a one-time code printed in the
  server log, so only whoever runs the server can claim the site.
- **CSRF** is handled by Go's `CrossOriginProtection` (`Sec-Fetch-Site`/`Origin`), with
  server-to-server endpoints (Stripe, the MediaMTX hook) exempt and authenticated by
  their own signature or secret.
- **Headers**: strict CSP; `frame-ancestors` is open only on `/embed/`; HSTS over HTTPS;
  a Permissions-Policy that allows camera and mic on the site's own origin only.
- **Audit**: staff actions such as key rotation, ending broadcasts, deletions, roles,
  complimentary grants and chat bans are logged with the actor and IP.

---

## 6. What happened to each old feature

| Old | New |
|---|---|
| Streams with start/stop/restart and a new key on each restart | **Channels** with a permanent address; rotate the key, end a broadcast (kick + 5-minute pause), allow publishing again |
| OME RTMP/SRT ingest | Same protocols through MediaMTX, plus **WHIP** and **browser go-live** |
| Video passthrough plus audio companion (`app_video_dual`) | Passthrough plus an **audio-only rendition** toggle per channel, changeable without a new ingest URL |
| Audio bitrate tiers (64/128/256) as a pricing lever | A per-channel audio-only bitrate; quality is no longer how creators are charged |
| Password-protected streams | **Members-only channels** with tier thresholds, plus private (staff-only) channels |
| `/listen/:key` public pages | `/c/:slug` channel pages and an `/embed/:slug` player |
| Viewer tracking (IP + user-agent hash) | Counted per signed playback session, plus WebRTC sessions from MediaMTX |
| Bandwidth metering for billing | Exact byte metering in the proxy, used for analytics and the **operator delivery budget** |
| Freestage plans, credit, overage, auto-recharge | **Removed** from the instance. Freestage bills hosting outside the instance (see below); creators bill members via Stripe |
| Notifications | Studio notifications (new member, payment failed, cancellations, live/ended, budget) |
| God view (all users, all streams) | Studio for the site's owner and admins; multi-site oversight belongs to the hosting control panel |
| Support tickets | **Dropped.** A creator's audience emails the creator (footer support address); Freestage's own support desk is not part of a creator's site |
| Public 90-second demo (legacy pipeline, yt-dlp) | **Dropped** together with the pull pipeline and yt-dlp. A self-hosted site has no anonymous demo; the marketing site can link to a demo instance |
| `/tools` media converters | **Dropped.** An SEO feature of the marketing site, not of a creator's platform |
| Cost simulator, pricing page | Replaced by the membership page (what the *creator* sells) |

Nothing here migrates data from the Elixir app. The product was unreleased (it was still
in testing).

---

## Business model

Revenue comes from **managed hosting**, which grows with the creator's success, not from
a margin on bytes.

- **Self-hosted**: free and open source. This is the "roll your own" crowd, and the top of
  the funnel.
- **Freestage Cloud**: Freestage runs the instance, domain and TLS, backups and updates. The
  creator still connects their own Stripe and keeps **100% of member revenue** (Stripe
  fees aside), compared with 8–12% on Patreon and 30–50% on platform subscriptions.

An illustrative price list, to validate rather than adopt:

| Plan | $/mo | Channels | Delivery included | Retention |
|---|---|---|---|---|
| Creator | 29 | 1 | 2 TB (~900 h of 1080p) | 30 days |
| Studio | 79 | 5 | 8 TB | 180 days |
| Network | 199 | unlimited | 25 TB | 1 year |
| Overage | $10/TB | | | |

Cost basis: Hetzner-class servers include 20 TB and charge about €1/TB beyond it; OCI
gives 10 TB free, then about $8.50/TB. At $10/TB overage the margin holds on either. One
modest box hosts dozens of small instances, and delivery, not compute, is the variable
cost.

The instance already enforces what a host needs: `FREESTAGE_EGRESS_BUDGET_GB` with
`FREESTAGE_EGRESS_HARD_CAP`, `FREESTAGE_MAX_CHANNELS`, retention, and `/metrics` for
billing scrapes. The provisioning and billing control panel is a separate, small service
and is not built yet.

---

## 7. Status, limits and next steps

**Done and tested** (45 tests, all under `-race`):

- access rules
- membership state (comp expiry, past-due grace, MRR normalisation)
- playback tokens
- proxy authorization, header scrubbing and token-sharing limits
- the auth hook
- the WHIP/WHEP `Location` rewrite
- the tracker's broadcast lifecycle (grace, restart recovery, outage tolerance, metering,
  budget cap, path-config reconciliation)
- the subscription lifecycle through webhooks, via stripe-go against a fake Stripe
  (idempotency, grandfathered prices, events from endpoints on older API versions,
  signature rejection)
- webhook endpoint registration (create, reuse, repair, recreate, refuse local addresses)
- chat over a real WebSocket (moderation, live bans)
- every page rendering, empty and with data
- the htmx fragments (dashboard poll, status panel 204s, member search, replay rows) and
  their plain-POST fallbacks
- CSRF rejection

**Not yet verified against a real MediaMTX or Stripe** (per your instruction, nothing heavy
was run). Webhook registration is tested against a fake; the first real check is the
*Settings* page showing the endpoint as registered on a public HTTPS deploy.
The integration is written against the documented v1.21 API, and the checklist is in the
README under *First-run verification*. The assumptions most worth checking:

- RTMP `slug?key=` mapping
- `hlsCDNSecret` sessions through the proxy
- the WHEP/WHIP `Location` format
- `runOnAvailable` environment expansion
- `/get` fMP4 replays in browsers

**Known limitations**

- Replays are a single progressive fMP4 from MediaMTX's playback server. Seeking in very
  long replays depends on browser support; HLS VOD packaging is the upgrade path.
- Without a CDN, all delivery is from origin. A CDN in front of `/media/` works for
  caching segments, but per-viewer tokens prevent cross-viewer cache hits. If that
  matters, issue path tokens per channel for public channels.
- No ABR ladder (passthrough by design), no thumbnails yet (a poster frame via
  `ffmpeg -frames:v 1` from the RTSP loopback is a small addition), no pay-per-view
  tickets (Checkout `mode=payment` plus a ticket table), no internationalisation.

**Suggested order**

1. Run the verification checklist against MediaMTX 1.22.1 with OBS.
2. Thumbnails and poster frames.
3. Ticketed events (pay-per-view), the biggest monetisation gap for musicians and event
   creators.
4. The hosting control panel (provision instances, scrape `/metrics`, bill hosting plans
   via Freestage's own Stripe).
5. Retire the Elixir app.
