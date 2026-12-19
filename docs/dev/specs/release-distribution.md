## Release Identity

- Every artifact in one release uses the same Kent version.
- The release workflow must produce the server, Desktop, Android, and iOS artifacts for every Kent version, including platforms with no code changes. Client connections must follow the [protocol compatibility contract](server-api-contract.md#authority-and-compatibility).
- Release tags use the normalized form `v<version>`.

## Mobile distribution

- The first mobile beta must include working Task attention pushes.
- Each GitHub release that includes mobile must provide a signed Android APK. GitHub publication must proceed independently of mobile store review or availability.
- Android beta testers must install the APK from GitHub Releases. Kent must distribute iOS beta builds through TestFlight.
- If Kent publishes Android releases through Play App Signing, it must use its own single Android release-signing key for both app signing and uploads.
- Starting with the first public mobile release, the app must notify users about updates and direct them to their installation channel when a compatible update is available.

## Metadata Upgrades

- Kent directly upgrades an existing Metadata database created by Kent v2.0.0 or newer.
- Kent rejects an older existing Metadata database before changing its schema or data.
- A missing Metadata database is a supported fresh installation.
- Kent provides no fallback migration path or downgrade path.
- A supported Metadata upgrade atomically normalizes an empty or whitespace-only Session parent-provenance value to absence.
- A supported Metadata upgrade converts a canceled Workflow Task to its Workflow's `done` terminal Node when present. Without `done`, Kent uses the Task's unique valid active terminal Node or otherwise chooses one terminal Node deterministically.
- When a canceled Task's Workflow has no terminal Node, a supported Metadata upgrade removes the Task, makes its Sessions workflow-neutral, and leaves its worktrees and other external artifacts intact.
- When serial Workflow state contains a pending Approval and a conflicting current position, a supported Metadata upgrade keeps the Approval source as the Task's sole Current Node.
- When serial Workflow state has no pending Approval and has several active Start or Terminal Nodes, a supported Metadata upgrade keeps the position with the latest update time, then latest creation time, then greatest identifier.

## Targets

- Supported release targets are `darwin/arm64`, `linux/amd64`, `linux/arm64`, `windows/amd64`, and `windows/arm64`.
- Kent publishes no macOS Intel release.
- Linux CLI binaries are statically linked.

## GitHub Releases

- GitHub releases publish `checksums.txt`.
- The installer verifies an archive against `checksums.txt` when the file is available.
- Kent publishes no GitHub artifact attestations.

## TUI Update Discovery

- The Kent server determines TUI update status. Update status is independent of Session activity and transcript ordering.
- Kent checks GitHub Releases when a client requests update status.
- Kent refreshes a completed update result at most once per hour. Concurrent requests share one bounded check, and Kent caches every completed outcome for the one-hour freshness period.
- A newer valid release produces structured update information for the client to present.
- HTTP errors, invalid release information, malformed release versions, and unexpected update state appear as update-check failures with their cause.
- Network failures and timeouts report no available update and show no user-facing error.
- Kent releases advance the client/server protocol. The TUI performs no application-version reconciliation within one protocol version. Its picker title shows the local client version while update discovery evaluates the attached server version.

## Installers

- The command-line installers for macOS, Linux, and Windows must offer to install and start the background server service after installing the binary.
- Interactive service-install prompts must default to Yes, including on upgrades. Unattended installs must skip service installation unless accepted through `-Service` or `-Yes` on Windows, or `--service` on macOS/Linux.
- Declining or skipping service installation must show how to start the server manually with `kent serve`.
- Windows must request service-install elevation only after acceptance. The elevated operation must use the invoking user's selected persistence root and return its failure diagnostics.
- Temporary stdout and stderr capture for elevated Windows service operations must use the OS temporary directory's `kent/service` subdirectory.
- Installing an existing matching service registration must reload or restart it so the installed binary takes effect. A differing registration must fail unless replacement is explicitly requested with `--force` or the only difference is a [macOS service PATH](cli-commands.md#macos-service-path) addition or change.
- Service-install failure must report the cause and leave the installed binary available. Installers must never report that the server started when service installation failed.
- Windows one-command installs are served by `scripts/install.ps1`.
- The default Windows user install path is `~/.kent/bin/kent.exe`, matching the user-scoped Kent persistence root.
- Windows installer uninstalls remove only installer-owned binary, PATH, registry, and marker files.
- Windows uninstalls never remove Kent config, sessions, auth, worktrees, skills, or winget-installed dependencies.

## Homebrew

- A Kent release includes the Homebrew `kent` formula.
- A macOS desktop release also includes the `kent-desktop` cask.
- Homebrew upgrades the server and desktop together for Homebrew installations.
- A delayed Homebrew publication uses the same Kent version without requiring a second application release.

## Desktop Bundle Artifacts

- The desktop app ships arm64 macOS, x86_64 Linux, and x86_64 Windows bundles:
  - `Kent_<ver>_aarch64.dmg` (macOS installer),
  - `Kent_<ver>_aarch64.app.tar.gz` and `.sig` — macOS updater,
  - `Kent_<ver>_amd64.AppImage` (+`.sig`) — Linux updater artifact,
  - `Kent_<ver>_amd64.deb` (Linux, apt/manual updates),
  - `Kent_<ver>_x64-setup.exe` and `.sig` — Windows installer and updater.
- `latest.json` lists the updater artifacts for `darwin-aarch64`, `linux-x86_64`, and `windows-x86_64`.
- `desktop-checksums.txt` contains SHA-256 checksums for distributable desktop bundles.
- macOS Desktop bundles must be Developer ID signed and Apple-notarized, with a validated stapled notarization ticket.
- The minimum macOS version is macOS 15 Sequoia.
- Liquid Glass falls back to the standard translucent material on macOS versions before 26.

## Desktop App Updates

The desktop app controls a separately installed Kent server. The server is not bundled with the app and must not update itself. The client and server must be version-compatible.

### Install-source-aware update channel

The installation source determines the update channel. Users cannot select it through a setting. Each installation must have exactly **one** update channel. Homebrew and the in-app updater must never manage the same bundle.

- **Direct download** (`.dmg`, AppImage, or Windows installer): the in-app updater is the channel. The app checks on startup and shows an update indicator. Windows desktop is available only through this channel.
- **Linux `.deb` or plain binary**: the system package manager or manual installation is the channel. The in-app updater is available only for AppImage installations.
- **Homebrew on macOS**: Homebrew is the channel. `brew upgrade` updates the `kent` formula and `kent-desktop` cask together. The in-app updater is disabled.

### Update-channel lock

- Each desktop installation has one device-local `selfUpdate` setting whose value is `enabled` or `disabled`.
- This setting controls only client update behavior. It must contain no server state and must not sync.
- Homebrew installation writes `selfUpdate: "disabled"`, and the desktop reads that value at startup to disable in-app updates.
- Direct-download installation enables in-app updates when the package format supports them.
- The same macOS application bundle can serve direct-download and Homebrew channels.

### Homebrew authority

- The `kent-desktop` cask must not tell Homebrew to skip desktop upgrades in favor of app-managed updates.
- The cask requires the `kent` formula, Apple silicon, and macOS 15 or later.
- The cask installs `Kent.app` and disables the in-app updater.

### Server-version handshake

The desktop verifies client/server compatibility when it connects. A mismatch shows a clear `update your Kent server` state. It never hangs or shows a cryptic error page.
