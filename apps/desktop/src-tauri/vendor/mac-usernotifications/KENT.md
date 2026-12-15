# mac-usernotifications in Kent

The source and README come from the crates.io release `0.3.1`, archive SHA-256
`08adbb1b9e11709f9ce628dd7471208e5dd3ad35a245dbc81e59a36dce3f3780`.
The license files come from the release's upstream Git commit,
`hoodie/mac-usernotifications@5f63a95e317262761242efdde8abe1c1c4b0e819`.

The Desktop Cargo workspace resolves both its direct dependency and `notify-rust`'s
dependency to this package. The local manifest keeps the runtime dependencies and
features from the release. In `delegate.rs`, response delivery and deregistration
share the crate-private `take_response_sender` operation. The response future in
`send.rs` retains its registration guard until completion or cancellation. The
guard closes the channel before removing its sender; the worker checks for a
closed channel under the registration lock.

Remove this copy when a registry release provides equivalent response-registration
cleanup and passes Kent's macOS notification replacement and removal checks.
