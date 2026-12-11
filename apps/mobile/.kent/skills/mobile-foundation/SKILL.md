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

## Consult Respawn source for implementation patterns
If you have access to the private Respawn mobile source checkout, resolve these paths from its Git root. Read the relevant files for implementation patterns and check APIs against Kent's pinned dependencies with KSRC. Use Kent's product and architecture documents to decide which patterns apply. If the checkout is unavailable, use the Kent owners above and inspect the pinned dependency sources.

- Feature conventions: `build-logic/plugins/src/main/kotlin/sharedFeature.gradle.kts` shows how a shared feature composes Gradle conventions and dependencies.
- App assembly: `apps/respawn/shared/src/commonMain/kotlin/pro/respawn/app/RespawnModule.kt` shows how Respawn groups common and platform bindings with Kodein. Apply the ownership pattern using Kent's Metro graph.
- Screen state and UI: in `apps/respawn/feature/impl/account/src/commonMain/kotlin/pro/respawn/app/feature/account/ui/screens/signin/`, read `SignInContainer.kt` for intent reduction and recoverable form state, and `SignInScreen.kt` for lifecycle-aware state subscription and action handling.
- Navigation: `apps/respawn/impl/navigation/src/commonMain/kotlin/pro/respawn/app/impl/navigation/navigator/AppNavigator.kt` shows how feature navigation connects to the app's navigation owner.
