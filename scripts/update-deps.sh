#!/usr/bin/env bash

set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"

cd "$repo_root"

usage() {
	cat <<'USAGE'
Usage: scripts/update-deps.sh [--dry-run] [--skip-apps] [--skip-go] [--skip-docs] [--skip-rust] [--only-mobile]

Updates repository dependencies for the currently supported package managers:
  - root Go module (`go.mod` / `go.sum`)
  - desktop Bun workspace (`apps/package.json` / `apps/bun.lock`)
  - docs Bun workspace (`docs/package.json` / `docs/bun.lock`)
  - Rust Cargo workspaces (`Cargo.toml` / `Cargo.lock`)

GitHub Actions version pins are intentionally excluded from this script. Run this
script on the same 7-day dependency update cadence as the other ecosystems.

Options:
  --dry-run    Print planned update commands without executing them.
  --skip-apps  Skip desktop Bun dependency updates.
  --skip-go    Skip Go module dependency updates.
  --skip-docs  Skip docs Bun dependency updates.
  --skip-rust  Skip Rust Cargo dependency updates.
  --only-mobile  Update only the mobile Gradle wrapper and version catalog.
USAGE
}

dry_run="false"
skip_apps="false"
skip_go="false"
skip_docs="false"
skip_rust="false"
only_mobile="false"

while [[ $# -gt 0 ]]; do
	case "$1" in
	--dry-run)
		dry_run="true"
		shift
		;;
	--skip-apps)
		skip_apps="true"
		shift
		;;
	--skip-go)
		skip_go="true"
		shift
		;;
	--skip-docs)
		skip_docs="true"
		shift
		;;
	--skip-rust)
		skip_rust="true"
		shift
		;;
	--only-mobile)
		only_mobile="true"
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		echo "Unknown argument: $1" >&2
		usage >&2
		exit 1
		;;
	esac
done

run_cmd() {
	if [[ "$dry_run" == "true" ]]; then
		printf '[dry-run]'
		printf ' %q' "$@"
		printf '\n'
		return
	fi
	"$@"
}

require_cmd() {
	local cmd="$1"
	if [[ "$dry_run" == "true" ]]; then
		return
	fi
	if command -v "$cmd" >/dev/null 2>&1; then
		return
	fi
	echo "Required command not found: $cmd" >&2
	exit 1
}

updated_any="false"

update_go_deps() {
	if [[ "$skip_go" == "true" ]]; then
		return
	fi
	if [[ ! -f "$repo_root/go.mod" ]]; then
		return
	fi
	require_cmd go
	echo "==> Updating Go module dependencies"
	run_cmd go get -u -t ./...
	run_cmd go mod tidy
	updated_any="true"
}

update_apps_deps() {
	if [[ "$skip_apps" == "true" ]]; then
		return
	fi
	if [[ ! -f "$repo_root/apps/package.json" ]]; then
		return
	fi
	require_cmd bun
	echo "==> Updating desktop Bun dependencies"
	# Keep version-specific patches on their declared package versions until they
	# are recreated intentionally for a newer release.
	run_cmd bun update --cwd "$repo_root/apps" --recursive --latest '!streamdown'
	# The lint parser supports TypeScript 6 only. Desktop build/typecheck scripts
	# invoke the stable TypeScript 7 alias explicitly.
	run_cmd bun add --cwd "$repo_root/apps" --filter @app/desktop --filter @app/native-bridge --dev "typescript@^6.0.3"
	updated_any="true"
}

update_docs_deps() {
	if [[ "$skip_docs" == "true" ]]; then
		return
	fi
	if [[ ! -f "$repo_root/docs/package.json" ]]; then
		return
	fi
	require_cmd bun
	echo "==> Updating docs Bun dependencies"
	run_cmd bun update --cwd "$repo_root/docs" --latest '!starlight-llms-txt'
	updated_any="true"
}

update_rust_deps() {
	if [[ "$skip_rust" == "true" ]]; then
		return
	fi

	local manifests=(
		"$repo_root/apps/desktop/src-tauri/Cargo.toml"
	)
	local manifest
	local updated_rust="false"

	for manifest in "${manifests[@]}"; do
		if [[ ! -f "$manifest" ]]; then
			continue
		fi
		if [[ ! -f "$(dirname "$manifest")/Cargo.lock" ]]; then
			continue
		fi
		if [[ "$updated_rust" != "true" ]]; then
			require_cmd cargo
			echo "==> Updating Rust Cargo dependencies"
			updated_rust="true"
		fi
		run_cmd cargo update --manifest-path "$manifest"
		updated_any="true"
	done
}

if [[ "$only_mobile" == "true" ]]; then
	cd "$repo_root/apps/mobile"
	if [[ "$dry_run" == "true" ]]; then
		run_cmd sh gradle/launch wrapper --gradle-version latest --gradle-distribution-sha256-sum '<official checksum>'
	else
		gradle_release="$(curl -fsSL https://services.gradle.org/versions/current)"
		gradle_version="$(jq -er '.version' <<<"$gradle_release")"
		gradle_checksum="$(curl -fsSL "$(jq -er '.checksumUrl' <<<"$gradle_release")")"
		sh gradle/launch wrapper --gradle-version "$gradle_version" --gradle-distribution-sha256-sum "$gradle_checksum"
	fi
	run_cmd sh gradle/launch versionCatalogUpdate
	exit
fi

update_go_deps
update_apps_deps
update_docs_deps
update_rust_deps

if [[ "$updated_any" != "true" ]]; then
	echo "No supported dependency manifests found to update."
fi
