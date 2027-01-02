# Contributing

Issues and pull requests are welcome.

- `make check-all` runs everything CI runs. See [development](docs/development.md).
- A video `ebb` gets wrong is easiest to fix with what `ebb lookup` says of it.

## Releases

- Changes collect under "Unreleased" in the [changelog](CHANGELOG.md).
- A version is tagged when a batch is worth upgrading for.
- Breaking changes are grouped into one release, not shipped one at a time.
- The tag must be signed (`git tag -s`); the release refuses one that is not.
- Pushing a `v*` tag publishes the Linux and macOS programs, the Homebrew formula and the Docker image, signed and with a record of how they were built.
