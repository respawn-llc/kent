## Mobile stack

| Area                     | Choice                                                                                                       |
| ------------------------ | ------------------------------------------------------------------------------------------------------------ |
| Platforms                | Kotlin Multiplatform for Android (minSdk 29) and iOS (deployment target 26.0)                                |
| UI and screen state      | Compose Multiplatform with Material 3. FlowMVI containers own screen state independently of Compose.         |
| Dependency injection     | Metro                                                                                                        |
| Error handling           | ApiResult                                                                                                    |
| Form validation          | KMP Utils `inputforms` for fast checks of user-entered values.                                               |
| API                      | Square Wire generates Kotlin DTOs from Kent’s Protobuf schemas into `commonMain`.                            |
| Networking               | Ktor Client with OkHttp on Android and Darwin on iOS. Use Kent’s binary WebSocket protocol for API messages. |
| Navigation               | Decompose. Use `disableInputDuringAnimation` for page stack transitions.                                     |
| Local storage            | SQLDelight with SQLite for features that need relational storage. Draft storage is a separate decision.      |
| Background notifications | Official builds use FCM via Kent’s closed-source relay. Self-built iOS apps can use direct APNs.             |
| Crash reporting          | Firebase Crashlytics, enabled by default with an opt-out setting.                                            |
| Unit tests and lint      | Kotest without mocks, Detekt for Kotlin, and Android Lint.                                                   |

## Build and module boundaries

Kent mobile uses one Kotlin Multiplatform build under `apps/mobile`, with shared Gradle conventions, thin Android and iOS entry points, and a Metro composition root. Create a module when it has production code to own. Keep shared mobile components in that build.

- Domain modules own client contracts and models. Server business rules belong on the Kent server.
- Domain repository contracts belong in `domain.repo`. Data modules own their implementations and the data source interfaces they use. Inject those interfaces into repositories. Keep their arguments and results independent of transport, storage, and platform types.
- Only data source implementations access network clients, database drivers, storage frameworks, or platform data APIs such as Android content providers. Keep these implementations in infrastructure modules. The composition root binds implementations to contracts.
- Feature modules own FlowMVI containers and their Compose Multiplatform screens. Keep shared logic and containers independent of Compose so a future Swift UI can use them. Use Material 3 for the shared UI.
- Name typed FlowMVI intents for user actions, such as editing an address or tapping Connect. Send them from the subscribed screen scope with `Intent.send()`. Pass immutable values and callbacks to rendering functions.

## API and storage

Read operation metadata from the generated Protobuf descriptor set. Follow the [server API contract](specs/server-api-contract.md) when decoding responses and events. For fast feedback on user input, use KMP Utils and small Kotlin validators for checks such as UUID or URL syntax.

Do not run Go or Buf from the mobile build. The server API contract defines the temporary Settings Connect exception until KENT-844.

Use ApiResult for structured recoverable errors. Use SQLDelight over SQLite when a feature requires relational storage.

Keep `PrivateSettings` to one small preferences record, separate from regular preferences. Android stores it in one encrypted DataStore file. On iOS, Keychain `SecItem` operations read and write one whole `CFData` value, not a stream. Stream serialization where the storage API permits and avoid extra copies. Settings updates commit a whole value, so do not put lists, maps, or other fields that grow with use in settings models. Put usage history in the database and document this boundary beside each settings model.

## Contributor tools

### Brand palette source

`BrandColors.kt` uses `material-color-utilities` 0.2.6 (Python), `Variant.EXPRESSIVE`, and contrast level `0.0`. Build light and dark schemes from blue `#3185FC`. Keep its surface and neutral roles, including dark surface `#12131A`. For each secondary, tertiary, and error role, take the corresponding **primary** role from an Expressive scheme generated with the family seed: `#F96824` for secondary and tertiary, `#DC2E3C` for error.

For each accent-family role, including its fixed and “on” roles, set the final color to the sampled role's HCT tone in `TonalPalette(Hct(seed).hue, Hct(seed).chroma)`. Apply this step to `surfaceTint` with the primary seed. Set `primary` and `primaryContainer` to Kent blue, `secondary` and `tertiary` to orange, `error` to the error seed, and `onPrimary`, `onPrimaryContainer`, `onSecondary`, and `onTertiary` to `#12100E` in both schemes. Use `onSurface` for `onBackground`. Export the color roles except `shadow` in Material utility order.

Use KSRC for Kotlin dependency source inspection. Write unit tests with Kotest without mocks.

## Gradle configuration

Use `sh.kent.mobile` as the official Android application ID and iOS bundle identifier. Supply app identifiers, Firebase project settings, and the push relay endpoint through build or deployment configuration. From a clean checkout, a contributor must be able to build and run the debug app against their own server without organization access, Firebase configuration, or release signing credentials. Configure Firebase to test relay-backed push delivery or crash uploads.

For direct APNs, sign the iOS build with your Apple team and enable push for its bundle ID. Configure the matching team ID, key ID, and `.p8` signing key on your Kent server at runtime. For relay delivery, keep provider credentials with the relay operator. Never put private sending keys in the mobile app, source control, or a distributed server binary.

Pin Gradle with the wrapper in `apps/mobile`. Pin Kotlin and Android Gradle Plugin versions in `apps/mobile/gradle/libs.versions.toml`. Put shared build settings in `apps/mobile/gradle.properties`.

## Android CI

- On a pull request that changes the mobile build or its inputs, run Android Lint, Detekt, and Kotest unit tests on the host JVM. Assemble the Android debug app.
- When those changes reach `main`, assemble the Android release app with R8 enabled. This job builds the artifact without publishing it.
- Generate the startup Baseline Profile in a periodic job. After regeneration, assemble the R8-optimized release and check the artifact for the compiled profile.
