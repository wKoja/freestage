# Releasing

## First public release

Until the first release, the GitHub organization is unknown, so a few files carry
placeholders. Do these in order.

1. **Create the repositories:**
   - a GitHub organization;
   - a public repository for this code;
   - a private one for `freestage-cloud` (the waitlist and, later, the control
     panel).
2. **Replace the placeholders** in both repositories:
   - `OWNER`, in source links: `grep -rn "OWNER/" --exclude-dir=.git .`. Replace it
     with the organization.
   - `registry.invalid/owner/freestage`, the image in `docker-compose.yml` and
     `.env.example`: `grep -rn registry.invalid --exclude-dir=.git .`. Replace it
     with `ghcr.io/<org>/freestage`, all lower case. Until then, `docker compose up`
     can't pull and builds from source.
   - `https://freestage.example/`, the waitlist link in the README: no Freestage
     domain is bought yet. Replace it with the waitlist's real address.
3. **Push.** In the repository settings, turn on **Private vulnerability
   reporting** (SECURITY.md sends reporters there).
4. **Tag the release:**

   ```sh
   git tag -s v0.1.0 -m v0.1.0
   git push origin v0.1.0
   ```

   The Release workflow builds the multi-arch image to GHCR, plus the Linux
   binaries with `SHA256SUMS`, and creates the GitHub release.
5. **Make the GHCR package public.** New packages start private: go to *Package
   settings → Change visibility*.
6. **Check:**
   - `docker pull ghcr.io/<org>/freestage:v0.1.0`;
   - the binaries match `SHA256SUMS`;
   - a fresh site's footer links to the repository.
7. **Deploy the waitlist** from `freestage-cloud` (its README covers the settings),
   and point the domain at it.

## Later releases

1. `make test` passes on `main`.
2. Tag and push the tag (`git tag -s vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`).
3. Check the Release workflow and the release page.

Upgrading a site is replacing the image or binary and restarting; migrations run on
start.
