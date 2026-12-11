# Repository instructions

## Release version synchronization

- All Linksocks components share one release version. The Go CLI and library, CFFI SDK (`linksocks`), Gopy SDK (`linksockslib`), Python runtime version constants, and `.bumpversion.cfg` must use the same version as the release tag (without the `v` prefix where appropriate).
- Never bump an SDK independently or publish an SDK under a version different from the corresponding GitHub release.
- Update all version declarations together in a single release commit using the files listed in `.bumpversion.cfg`. Verify their equality and the release tag's target before publishing.
- Check that the intended version has not already been published to GitHub, PyPI, or the Go module proxy. Do not reuse published version numbers or move published tags.
- Verify CI, release binaries, and all required Python distributions before completing a release. A source-only or partially published release is not a completed release.
- Keep version changes tied to an explicitly requested release; ordinary fixes must not independently increment component versions.
