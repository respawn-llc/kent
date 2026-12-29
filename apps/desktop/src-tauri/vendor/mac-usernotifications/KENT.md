# mac-usernotifications in Kent

The source and README are based on the crates.io release `0.3.1`, archive SHA-256
`08adbb1b9e11709f9ce628dd7471208e5dd3ad35a245dbc81e59a36dce3f3780`.
The license files come from the release's upstream Git commit,
`hoodie/mac-usernotifications@5f63a95e317262761242efdde8abe1c1c4b0e819`.

The Desktop Cargo workspace resolves both its direct dependency and `notify-rust`'s
dependency to this package. The local manifest keeps the runtime dependencies and
features from the release. The delegate, response guard and Desktop's macOS
closer share the state of each response registration. The delegate records a
default action when taking its sender. A delivered-notification snapshot can
synthesize a dismissal only by retiring a waiting registration. Desktop uses
the same retirement operation for automatic removal on picker focus. The guard
closes the channel before deregistering its sender; the worker checks for a
closed channel under the pending map lock.

Remove this copy when a registry release provides equivalent response handling
and passes Kent's macOS click, replacement and removal checks.
