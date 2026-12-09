# Contributing to Freestage

Thanks for helping. Freestage is one creator's site: live video and audio, replays,
chat and memberships. People run it for their audiences, so changes are held to a
simple rule: **nothing that works today may stop working.**

## Commands

```sh
make test      # regenerate views, go vet, go test -race ./...
make generate  # compile internal/web/views/*.templ to Go
make build     # static binary ./freestage
make dev       # regenerate views and restart on save
docker compose up -d --build   # local stack (freestage + MediaMTX) from this checkout; settings in .env
```

`README.md` explains what Freestage is and how to run it; `REWORK.md` records why it
is built this way.

## Before you open a pull request

- Run `make test`. It regenerates the views, runs `go vet` and runs the tests with
  the race detector. All of it must pass.
- For a change in behaviour, add a test that fails without your change.
- If you change a page, check it at 320–768 px wide.

## How the code is put together

- **Views** are templ components in `internal/web/views/*.templ`. Edit those, never
  the generated `*_templ.go` files next to them; `make generate` rebuilds them.
  - A text node that starts with `for `, `if ` or `switch ` right after an element
    (e.g. `</a> for details`) is parsed as Go and breaks generation. Reword the
    text.
- **The studio uses htmx** for in-place updates.
  - **Every form must still work as a plain POST.**
  - htmx runs with `allowEval: false`, so no `hx-on`, `js:` values or trigger
    filters.
- **The Content Security Policy is strict** (`script-src 'self'; style-src 'self'`).
  No inline scripts, styles or event handlers.
- **Payments** go through stripe-go in `internal/billing`. Stripe is the source of
  truth for money; the local membership table is a mirror.
- **Migrations** live in `internal/store/migrations` (SQLite). Static assets live in
  `internal/web/static` and are embedded.
- **No test or debug routes** (`/test-*`, `/debug-*`) and no temporary testing code
  in handlers.

## Mobile first

Every page is designed for phones first, then widened.

- Interactive elements are at least 44 px tall (`var(--tap)`), with at least 8 px
  between them.
- Layouts stack on phones and widen at 640, 768 and 1024 px. Tables become cards on
  phones.
- Nothing scrolls sideways except a table meant to. Single-column grids use
  `minmax(0, 1fr)`.
- Form inputs are full size. Submit buttons are full width on phones.

## No regressions

Don't remove or break existing behaviour: broadcasting (go live, end broadcast, key
rotation), routes and their responses, accounts and access rules, and what pages
show. Prefer additive changes. If something must go, say so in the pull request and
wait for the maintainer's agreement.

## Sign your commits

Every commit needs a `Signed-off-by:` line, added by `git commit -s`. It certifies
the [Developer Certificate of Origin](https://developercertificate.org/): that you
wrote the change, or otherwise have the right to submit it under this project's
license.

## License

Freestage is licensed under the [GNU AGPL, version 3 only](LICENSE)
(`AGPL-3.0-only`). By contributing, you agree that your contribution is licensed
under it too.
