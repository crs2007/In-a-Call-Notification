# CLAUDE.md

## Release process

- **Version source of truth:** `cmd/callmqtt/main.go`'s `var version = "dev"`,
  overridden only via goreleaser's `-X main.version={{.Version}}` ldflag in the
  release build (Windows) and by the equivalent `-X main.version=<version>` in
  `scripts/package-macos.sh` (macOS). There is no separate VERSION file and nothing to bump by
  hand — the version comes from the git tag the workflow creates.
- **How a release is cut — every push to `main` is a release:**
  `.github/workflows/release.yml` runs on `push` to `main`. Its `version` job
  computes the next CalVer tag (see *Version scheme* below), pushes it, and the
  `goreleaser` job (`windows-latest`, gated by `go vet` + `go test -race`,
  and by the macOS `verify-macos` job) runs
  `goreleaser release --clean --skip=validate` for
  that tag. In between, the `package-macos` job (`macos-latest`) runs
  `scripts/package-macos.sh` to build the universal `.app` zip and hands it to
  goreleaser as an artifact (`macos-assets/`); goreleaser lists it in
  `checksums.txt` and uploads it (`checksum.extra_files` /
  `release.extra_files` in `.goreleaser.yaml`). Published assets:
  `callmqtt_<version>_windows_amd64.zip`,
  `callmqtt_<version>_windows_arm64.zip`,
  `callmqtt_<version>_darwin_universal.zip`, and `checksums.txt` on
  `crs2007/In-a-Call-Notification`. The macOS zip is ad-hoc signed; if the
  `MACOS_SIGN_P12`, `MACOS_SIGN_PASSWORD`, `MACOS_NOTARY_KEY`,
  `MACOS_NOTARY_KEY_ID` and `MACOS_NOTARY_ISSUER_ID` secrets exist it is
  Developer-ID signed and notarized instead (off otherwise). There is no
  manual version bump step and no version file to edit — the tag *is* the
  version.
- **Version scheme — date-based CalVer `YYYY.MM.DD.N`:** the git tag is `v` +
  version (`v2026.12.17.0`); everywhere else — what `-version` prints, Home
  Assistant's "Firmware" (`sw_version`), the zip names — the version has no
  `v` (`2026.12.17.0`). The date is the Israel local date
  (`TZ=Asia/Jerusalem`; the runner clock is UTC), month and day zero-padded.
  `N` counts that day's stable releases from 0 (`v2026.12.17.0`,
  `v2026.12.17.1`, …), compared as numbers, so `.10` follows `.9`. The
  first CalVer release follows `v0.3.1` and sorts after it (version sort
  compares `2026` > `0`).
  - GoReleaser can't parse a 4-part tag as semver, so `release.yml` runs it
    with `--skip=validate` and re-does the checks that skips itself (tag
    format, clean tree, tag at HEAD). For the same reason
    `prerelease: auto` never fires: for a tag with a `-suffix` the workflow
    hands GoReleaser a temp copy of `.goreleaser.yaml` with
    `prerelease: true`.
- **Controlling the release from the commit subject line** (first line of
  the head commit of the push — the body is ignored, so it can mention the
  markers freely):
  - default → release with the next tag (`v2026.12.17.0` → `v2026.12.17.1`
    the same day, `v2026.12.18.0` the next). Only stable tags are counted,
    so a pre-release is promoted to its base version
    (`v2026.12.17.0-rc.1` → `v2026.12.17.0`).
  - `[skip release]` / `[no release]` → push nothing (docs-only or WIP
    commits). Use this deliberately; the default is to ship.
  - Pushing a `v*` tag by hand still releases that exact tag — that is how a
    pre-release is cut (`v2026.12.17.0-rc.1`; any `-suffix` is published as
    a GitHub pre-release). It must match `vYYYY.MM.DD.N[-suffix]` or the
    workflow fails. A branch push whose HEAD is already tagged skips its own
    release so the two runs don't collide.
  - `workflow_dispatch` on the Release workflow (no inputs) cuts a release
    of `main`'s HEAD on demand, without a new commit; it ignores a
    `[skip release]` marker, since the dispatch is itself the request.
- **Before pushing to `main`, always:** run `go vet ./...` and
  `go test -race ./...` locally — and, if the change touches
  `third_party/systray` (the patched tray library, a separate module that
  `./...` never reaches), the same two from inside that directory (the `verify` job re-runs these plus the tidy
  check and tray builds, and `verify-macos` re-runs them on macOS plus a
  packaging dry run of the `.app`, *before* the tag is pushed, so a red build consumes no
  version; if publishing itself fails after tagging, re-run the workflow — a
  tagged HEAD with no GitHub release is published automatically); decide whether the commit message needs a `[skip release]`
  marker in its subject line; and if the change alters what ships (see the
  checklist below), update README in the same push so the release and its
  docs match.
- **macOS runner shortages:** a macOS job that GitHub never gives a runner
  is cancelled after ~15 min with zero steps ("not acquired by Runner").
  `.github/workflows/retry-unstarted-jobs.yml` re-runs such CI / Release runs
  automatically (up to 3 times), and never when a job actually ran and
  failed. If it gives up, `gh run rerun <id> --failed` by hand.
- **Squash or batch work before pushing** — each push to `main` is one
  release, so ten small pushes are ten tags. Prefer one push per coherent
  change.
- **Checklist after cutting a release, or whenever `.goreleaser.yaml`
  changes:**
  - Confirm the release's actually-published assets match what README's
    Installation section describes (filenames, architectures, archive
    contents like `configs/example.yaml`).
  - If the goreleaser config's build targets, archive naming pattern, or
    shipped files change (e.g. a new OS/arch is added, or the archive format
    changes), update README's Installation section to match, in the same
    change.
  - The macOS asset (`callmqtt_<version>_darwin_universal.zip`) is not built
    by goreleaser: its shape lives in `scripts/package-macos.sh`,
    `scripts/make-app.sh` and `packaging/darwin/Info.plist` (bundle name and
    id, `LSMinimumSystemVersion`, zip contents). Changing any of them is a
    change to the shape of the release: update README's Installation section
    (the macOS steps and the archive table) in the same change. Check that
    the published `checksums.txt` lists all three zips.
  - README links to `/releases/latest`, so a plain new version needs no
    README edit — only a change in the *shape* of the release (new platform,
    renamed binary, different archive format, etc.) requires touching README.
  - Use the `release-ci` subagent for this documentation work — it owns
    `.github/workflows/`, `.goreleaser.yaml`, and the user-facing docs
    (README, CONTRIBUTING, SECURITY, docs/).

## README standards

- Any change to `README.md` (or a new README anywhere in the repo) follows the
  `readme-standards` skill in `.claude/skills/readme-standards/` — checklist,
  template, and validator.
- Run the validator before merging a README change:
  `go run ./.claude/skills/readme-standards/scripts/validate_readme.go`
  (add `--strict` to also fail on recommended sections).
