> **Historical record only.** This guide describes the retired Rust terminal UI. It is neither a current specification nor a procedure for the Go terminal UI.

The test suite ran from `/tui-rs`:

```sh
cargo test --workspace --all-targets
```

Packages with root-level integration tests used one generated `integration` harness. Cargo auto-discovery was disabled with `autotests = false`. Each package pointed `package.build` at `../../build-support/integration_harness.rs` to generate module declarations for direct `tests/*.rs` files into `OUT_DIR`.

The generated harness selected individual tests by module path.

Direct `tests/*.rs` filenames had to be valid Rust module identifiers, such as `path_reference_search_controller.rs`. Nested support files under `tests/support/` were regular modules, not generated root integration tests.

## Dependency Policy

The TUI test gate included `cargo deny --manifest-path tui-rs/Cargo.toml check`. When the tool could not express the intended scope of an advisory ignore in `tui-rs/deny.toml`, the policy required a `manifest-check` test to pin the dependency chain and a written rationale in the guide.
