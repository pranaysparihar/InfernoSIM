# Release process

InfernoSIM releases are produced from annotated `v*` tags by
`.github/workflows/release.yml`. The tag workflow runs the same
[read-only infrastructure job](../.github/workflows/infrastructure.yml)
as pull requests and branch CI. It checks that the first heading of
`RELEASE_NOTES.md` matches the tag, builds an image stamped with the version
and commit, and verifies all 19 groups. Only a successful job allows the
publishing job to start. The evidence stays in Actions for seven days.

## Maintainer checklist

1. Confirm `go test -race ./...`, nested Testcontainers module tests,
   `go vet ./...`, `go mod tidy -diff`, the fuzz smoke suite, Docker builds,
   both Compose smoke profiles, `scripts/kafka-smoke.sh`, and the 100-run
   category benchmark pass. For v4, also require `scripts/agent-smoke.sh`, the
   20-iteration agent benchmark, generated agent-harness validation, and an
   Ollama compatibility smoke when a local tool-capable model is available.
   For 4.0.1 also run `bash scripts/reliability-smoke.sh` and the pinned SDK
   tests in `integrations/mcp-go`. For v4.1 also run
   `bash scripts/discovery-smoke.sh` and retain the explore/minimize/reproduce
   fixture evidence. See `docs/AGENT_SAFETY_4_0_1.md` for the
   bounded compatibility contract. For v4.2, require `scripts/causal-smoke.sh`,
   three seeded SQLite/filesystem campaigns, ten-minute planner/stream fuzz runs,
   `bash scripts/provider-stream-smoke.sh` with pinned independent SDK consumers,
   and a two-hour `cmd/causalbenchmark -soak 2h` run of the retained regressions.
   Save resource samples, exact execution checks and source provenance with the
   release evidence. For v4.2.1 also require `scripts/community-smoke.sh`,
   three seeds of `cmd/communitybenchmark` with 12 retry/cancel schedules per
   seed, and the capture/live-recovery/checker CLI regression tests. The optional
   local Ollama smoke now checks live recovery JSON and NDJSON budget accounting. Use the patched Go toolchain pinned in CI and run
   `govulncheck`; a previously passing scan is not evidence for a new release.
   Do not equate cross-compilation with native
   execution on every release platform.
   For v4.3 run `bash scripts/infra-ci.sh /tmp/infra-43-release` with a fresh
   output path in a trusted checkout. Follow the [infrastructure guide](INFRASTRUCTURE_4_3.md)
   for prerequisites and expected unsafe controls. Keep evidence outside
   GoReleaser's output directory.
2. Update `RELEASE_NOTES.md` and `docs/UPGRADING.md`. Start the notes with
   `# InfernoSIM vMAJOR.MINOR.PATCH` matching the proposed tag. The release
   workflow uses the first section up to the first `---` separator and
   removes the `Release target:` line.
3. Run `goreleaser check` and a local snapshot with
   `goreleaser release --snapshot --clean`.
4. Create and push an annotated version tag.
5. Verify GoReleaser uploaded exactly eight platform archives and
   `checksums.txt`—nine uploaded assets total. GitHub adds two source-code
   downloads automatically, so the release UI displays the established count
   of 11. Generated benchmark JSON, incident logs, reports, SBOMs, signature
   bundles, and GoReleaser's internal JSON/YAML metadata are not release
   assets.
6. Verify every archive against the checksum manifest:

   ```bash
   sha256sum --check checksums.txt
   ```

The InfernoSIM release workflow uses only its repository-scoped `GITHUB_TOKEN`.
The separate `pranaysparihar/homebrew-infernosim` repository checks the latest
public release on a schedule and on manual dispatch, generates a source-built
formula with `scripts/update-homebrew-formula.sh`, and pushes it with that
repository's own `GITHUB_TOKEN`. No cross-repository personal access token is
required. Building from the tagged source avoids requiring users to bypass
macOS Gatekeeper.

A maintainer-driven release also needs no stored personal access token. A
maintainer with write access may temporarily disable the tag workflow, push the
annotated tag, run GoReleaser locally with the authenticated GitHub token
supplied as `GITHUB_TOKEN`, clone the tap, and generate the formula with:

```bash
scripts/update-homebrew-formula.sh v4.0.0 /path/to/homebrew-infernosim/Formula/infernosim.rb
```

Commit and push the formula using the maintainer's existing Git credentials,
verify the release and tap, and re-enable the workflow. Do not print, commit,
or persist the authenticated token. Alternatively, manually dispatch the tap's
formula-update workflow after the GitHub Release is public.
