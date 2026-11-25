set working-directory := ".."
set default-list
set positional-arguments

[parallel]
[private]
_default: go docs desktop

# Build Go, docs, and Desktop.
default:
    @bash scripts/quiet-on-success.sh --success done just build _default

# Build the Go CLI and server.
go *args:
    @bash scripts/quiet-on-success.sh --success done just build _go {{ args }}

# Build the active Go terminal UI.
tui *args:
    @bash scripts/quiet-on-success.sh --success done just build go {{ args }}

# Build Android debug (default), unsigned release, signed release, or the iOS simulator app.
mobile variant="debug":
    @bash scripts/quiet-on-success.sh --success done just -- build _mobile "$1"

[private]
_mobile variant:
    #!/usr/bin/env bash
    set -euo pipefail
    cd apps/mobile
    case "$1" in
        debug) exec ./gradlew :androidApp:assembleDebug ;;
        release) exec ./gradlew :androidApp:assembleRelease -Pkent.signRelease=false ;;
        signed-release) exec ./gradlew :androidApp:assembleRelease -Pkent.signRelease=true ;;
        ios)
            exec xcodebuild -project iosApp/Kent.xcodeproj -scheme Kent -configuration Debug \
                -destination 'generic/platform=iOS Simulator' -derivedDataPath build/ios \
                ARCHS=arm64 CODE_SIGNING_ALLOWED=NO build ;;
        *) echo "Usage: just build mobile [debug|release|signed-release|ios]" >&2; exit 2 ;;
    esac

# Frozen Rust is explicit-only while tui-rs/ remains frozen.
rust *args:
    @bash scripts/quiet-on-success.sh --success done cargo build --manifest-path tui-rs/Cargo.toml --workspace --locked {{ args }}

# Build the native Desktop application.
desktop *args:
    @bash scripts/quiet-on-success.sh --success done just build _desktop {{ args }}

[private]
_desktop *args:
    bash scripts/build-desktop.sh --skip-install {{ args }}

# Build the documentation site.
docs *args:
    @bash scripts/quiet-on-success.sh --success done just build _docs {{ args }}

[private]
_docs *args:
    bun run --bun --cwd docs astro build {{ args }}
    bun docs/scripts/emit-deployment-files.mjs

[private]
_go *args:
    @bash scripts/quiet-on-success.sh --success done just build _go-implementation {{ args }}

[private]
_go-implementation *args:
    just _gen-go
    bash scripts/build.sh server {{ args }}

[private]
_desktop-web:
    @bash scripts/quiet-on-success.sh --success done just build _desktop-web-implementation

[private]
_desktop-web-implementation:
    just _gen-typescript
    just build _desktop-compiler
    bun run --bun --cwd apps/desktop vite --config tooling/vite.config.ts build
    bun apps/scripts/check-desktop-font-assets.mjs

[private]
_desktop-compiler:
    just install _effect-compiler
    just _lint _effect-policy
    bun apps/desktop/node_modules/typescript7/bin/tsc -b apps/desktop/tsconfig.json --pretty false

[private]
_desktop-smoke-macos bundle_dir:
    @bash scripts/quiet-on-success.sh --success done just build _desktop-smoke-macos-implementation {{ bundle_dir }}

[private]
_desktop-smoke-macos-implementation bundle_dir:
    #!/usr/bin/env bash
    set -euo pipefail
    shopt -s nullglob
    dmgs=({{ bundle_dir }}/*.dmg)
    [ "${#dmgs[@]}" -eq 1 ] || { echo "Expected exactly one macOS DMG, found ${#dmgs[@]}." >&2; exit 1; }
    mount_dir="$(mktemp -d)"
    printf 'Y\n' | hdiutil attach "${dmgs[0]}" -nobrowse -readonly -mountpoint "$mount_dir"
    cleanup() {
        local smoke_status=$?
        local detach_status=0
        # This is a read-only smoke image; force eject after the application exits.
        hdiutil detach -force "$mount_dir" || detach_status=$?
        if [ "$smoke_status" -eq 0 ]; then
            smoke_status=$detach_status
        fi
        trap - EXIT
        exit "$smoke_status"
    }
    trap cleanup EXIT
    app="$mount_dir/Kent.app"
    executable="$app/Contents/MacOS/kent-desktop"
    [ "$(plutil -extract LSMinimumSystemVersion raw "$app/Contents/Info.plist")" = "15.0" ]
    lipo "$executable" -verify_arch arm64
    "$executable" >"$TMPDIR/kent-desktop.log" 2>&1 &
    app_pid=$!
    sleep 10
    kill -0 "$app_pid" || { cat "$TMPDIR/kent-desktop.log" >&2; wait "$app_pid"; }
    kill -TERM "$app_pid"
    wait "$app_pid" || true

[private]
_desktop-ci-debug key:
    @bash scripts/quiet-on-success.sh --success done just build _desktop-ci-debug-implementation {{ key }}

[private]
_desktop-ci-debug-implementation key:
    bun run --bun --cwd apps/desktop tauri signer generate -f -w {{ key }} -p ""
    TAURI_SIGNING_PRIVATE_KEY="$(cat {{ key }})" TAURI_SIGNING_PRIVATE_KEY_PASSWORD="" bash scripts/build-desktop.sh --skip-install -- --debug
