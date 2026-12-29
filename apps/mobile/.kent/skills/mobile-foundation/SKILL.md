---
name: mobile-foundation
description: Use before planning or implementing Kent Android or iOS work, including Kotlin Multiplatform modules, Compose screens, FlowMVI, Metro, navigation, transport, and mobile checks.
---

## Start in the mobile workspace
Start a top-level Kent session in the registered `apps/mobile` workspace. From an external shell, launch a headless session with `kent run --workspace <absolute-path-to-apps/mobile> "<prompt>"`. Child agents inherit the parent session's workspace even when their launch command includes `--workspace`. Delegate mobile work from a parent session already bound to `apps/mobile`.

Resolve Kent paths below from the repository root (`git rev-parse --show-toplevel`). Read `docs/dev/specs/mobile.md` for product behavior and `docs/dev/mobile-architecture.md` for module boundaries, libraries, and test policy. For transport work, follow the server API contract linked from those documents.

## Find the Kent owner
- Build and source sets: start at `apps/mobile/settings.gradle.kts`, `apps/mobile/gradle/libs.versions.toml`, and `apps/mobile/build-logic/`.
- Application assembly: start at `apps/mobile/shared/src/commonMain/kotlin/sh/kent/mobile/AppGraph.kt` for the Metro root and `App.kt` alongside it for the shared Compose entry point. Trace platform handoff through `androidApp/` and `iosApp/` under the mobile workspace.
- Checks: run `just lint mobile`, `just test mobile`, or `just build mobile` from the repository root, according to the change. Use `just build mobile ios` for the iOS build.
