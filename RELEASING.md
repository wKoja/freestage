# Releasing

## First public release

The code lives at `github.com/wKoja/freestage` and the waitlist at
`github.com/wKoja/freestage-cloud` (private). Do these in order.

1. **Make the repository public** (`gh repo edit wKoja/freestage --visibility public
   --accept-visibility-change-consequences`). Then, in its settings, turn on
   **Private vulnerability reporting** (SECURITY.md sends reporters there).
2. **Tag the release:**

   ```sh
   git tag -s v0.1.0 -m v0.1.0
   git push origin v0.1.0
   ```

   The Release workflow builds the multi-arch image to GHCR, plus the Linux
   binaries with `SHA256SUMS`, and creates the GitHub release.
3. **Make the GHCR package public.** New packages start private: go to *Package
   settings → Change visibility*.
4. **Check:**
   - `docker pull ghcr.io/wkoja/freestage:v0.1.0`;
   - the binaries match `SHA256SUMS`;
   - a fresh site's footer links to the repository.
5. **Deploy the waitlist** from `freestage-cloud/waitlist` (its README covers the steps).

## Later releases

1. `make test` passes on `main`.
2. Tag and push the tag (`git tag -s vX.Y.Z -m vX.Y.Z && git push origin vX.Y.Z`).
3. Check the Release workflow and the release page.

Upgrading a site is replacing the image or binary and restarting; migrations run on
start.
