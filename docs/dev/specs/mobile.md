## Platform support

- The Android app must support Android 10 (API level 29) and later.
- The iOS app must support iOS 26.0 and later.

## Launcher

- The Android and iOS apps must display the Kent icon in the platform launcher.
- On launch, the Android app must show the Kent icon on the system splash screen.
- The iOS app must hide the status bar during the system launch screen without applying that setting after launch.

## Android release signing

- If locating the keystore or reading its credential settings fails with an error other than absence, the Android release build must fail with a diagnostic.
- If the keystore or any required credential setting is absent and discovering the signing inputs reports no error other than absence, the Android release build must produce an unsigned artifact without validating the keystore or credentials.
- If the keystore and all required credential settings are present, the Android release build must sign automatically. If signing fails because an input is invalid or inaccessible, the build must report a diagnostic and must not produce an unsigned substitute.

## Connection

For build and module decisions, see [Mobile architecture](../mobile-architecture.md).

- The mobile app must connect to one already configured and operational Kent server.
- Users must be able to enter the server address manually and change it in Settings.
- If the server is unreachable or its protocol version differs from the app's, the connection screen must explain the failure, let the user edit the address, and offer Retry.
- Connection recovery may retry opening the socket. Once connected, each Test must send the handshake once. The app must not automatically replay non-idempotent operations.
- After the first successful connection, the app must open Inbox.
- Changing the configured server must restart the mobile app against the new address.
- Users must provide network reachability and protection for their connection.
- Mobile must follow the [server API contract](server-api-contract.md).
- Mobile must require a live connection for server operations.
- Mobile must give users local feedback on invalid input when the check is fast and needs no server state. The server must validate submitted requests and check facts such as whether a referenced Task exists.
- Mobile must keep unsent drafts across app restarts.

## Layout

- Android and iOS must use one adaptive interface for phones, tablets, and foldables.
- When space permits two panes, users must be able to open eligible pages in the secondary pane. The secondary pane must have its own navigation stack. Full-screen-only pages must open full screen.
- When users open Settings from the app root, Settings must open beside the root if both panes fit and full screen otherwise.
- When a vertical hinge separates the two panes, the app must place one pane on each side.
- During navigation and pane-resize animations, the mobile window must ignore new touches, ongoing drag events, keyboard input, and Back. A text-selection timer started by a stationary long press before the animation may finish during it.
- A full-screen destination must use the whole content area with its ordinary layout across the crease.
- When the layout narrows to one pane with a secondary destination open, the app must show that destination full screen. Back must close it and reveal the destination that was on the primary pane.
- A foldable layout with a navigation rail must place it on the right. The app must keep content and controls clear of system-reserved areas in both layouts.
- Each destination must show a loading or error state when work affects the entire destination. A pending action that affects only its own control must show progress in that control without replacing the destination.

## Appearance settings

- Appearance must offer System, Light, and Dark. Clock format must offer System, 12-hour, and 24-hour. Both preferences must default to System and follow device changes until the user selects an override.
- Kent must use its brand colors by default. On platforms that supply device colors, Appearance must offer an opt-in switch for them.
- The default mobile palette uses Expressive surfaces in light and dark modes, with Kent blue buttons and selectors and bright orange accents. Follow the [brand color proportions](brand.md#color-palette).
- Changes must apply across open destinations without a restart and survive an app restart. The mobile UI must use English.
- Both platforms must use Material 3 Expressive styling and motion. H1 and H2 must use Montserrat Alternates. Headings from H3 down, subheadings, body text, and overlines must use Nunito. Code and other monospace text must use Monaspace Neon.
- If saved Appearance preferences cannot load, Settings must show its error state and offer Retry before users can use Settings.
- If Settings cannot save an Appearance change, Settings must show its error state and keep the previously saved preference in effect.

## Private data

- If dedicated hardware key protection is unavailable on Android, the app must still encrypt private data. If encrypted data is corrupt, the app may reset it to encrypted defaults but must never accept the corrupt payload or store private data unencrypted.

## Inbox

- Inbox must list Task-scoped attention. Selecting an item must open Task Detail to view the Task, answer a Question, or respond to an Approval.
- Standalone Session prompts belong in Session Chat.
- The app must keep an unfinished answer until the user explicitly clears it or the Question is resolved. After leaving Task Detail or restarting the app, the app must restore the draft only when the user reopens the same pending Question on the same server.

## Notifications and diagnostics

- Mobile must support background attention notifications on Android and iOS.
- Official mobile builds must use the Kent-operated relay. Independently built apps and their paired servers must support a separately configured relay without relying on the official deployment or its credentials.
- A self-built iOS app must also support direct APNs delivery: the app registers its device token with its paired Kent server, and that server sends notifications to Apple using the operator's credentials for that build. Direct delivery must work without a relay or Firebase project.
- Enabling notifications must authorize the configured server to notify that installation without a separate pairing step or Kent account. Changing servers must revoke the former server's permission to send notifications to that installation.
- If the beta relay exhausts its free allowance, push delivery must stop. Users must be able to open Inbox and respond to attention without push delivery.
- Mobile must enable each push category only when its tap destination is available.
- Tapping a notification for a resolved Task Question must open the current Task Detail without an answer form for that Question.
- Notification content and tap destinations must match the [Desktop attention contract](desktop-gui.md#inbox-questions-approvals-and-notifications).
- Crash reporting must default to enabled and offer an opt-out setting.
