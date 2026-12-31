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
- Settings must keep the server address draft exactly as entered, including incomplete or invalid text. Settings must restore the draft when reopened, including after an app restart. Restoring the draft must leave Connect idle.
- Settings must validate the address only when the user selects Connect. If the address is invalid or includes credentials, Settings must show an error and keep the draft editable without opening a connection.
- In Settings, users enter a server address and select Connect. Settings must show green success feedback only after the WebSocket opens and the Kent handshake succeeds on that socket. The app must close the socket after the exchange. This action must not save a configured server, open a Session, or subscribe to updates.
- When the user submits an address, Settings must ignore surrounding whitespace and accept the address with or without the `/rpc` path. Settings must connect to `/rpc` in either case.
- Settings must use `wss://` for an address without a scheme. All build variants must honor explicit `ws://` and `wss://`. The app must permit cleartext WebSocket connections in its platform network policies. When the platform identifies a policy block, Settings must report that refusal.
- If an encrypted Settings Connect attempt fails, the app must not retry it over unencrypted WebSocket.
- If the server is unreachable or its protocol version differs from the app's, the connection screen must explain the failure, let the user edit the address, and offer Retry.
- Connection recovery may retry opening the socket. Once a socket opens, the app must send its handshake once. The app must not automatically replay non-idempotent operations.
- After the first successful connection to its configured server, the app must open Inbox.
- Changing the configured server must restart the mobile app against the new address.
- Users must provide network reachability and protection for their connection.
- During server setup, a phone must be able to connect to a Kent server on the same Wi-Fi network using its local IP address and explicit `ws://`. The app must request local network permission when the platform requires it. After permission is granted, this connection must not require a VPN, proxy, redirect, or custom certificate.
- Mobile must follow the [server API contract](server-api-contract.md).
- Mobile must require a live connection for server operations.
- Mobile must give users local feedback on invalid input when the check is fast and needs no server state. The server must validate submitted requests and check facts such as whether a referenced Task exists.
- Mobile must keep unsent drafts across app restarts.

## Data access

- Repositories must depend on data source contracts. Only data source implementations may access network clients, databases, storage frameworks, or platform data services.

## Layout

- Android and iOS must use one adaptive interface for phones, tablets, and foldables.
- Each window must own its navigation and open forms independently. Navigating or closing one window must leave other windows on their current pages with their edits intact.
- Each window must present at most one modal at a time. Replacing a modal must transition its content without dropping the scrim or returning focus to the page behind it.
- On iOS, portrait windows must show one pane. In landscape, when a secondary page is open, the two panes must divide the available content width equally. Full-screen pages must use the whole content area. The layout must be independent of fold posture and hinge and camera geometry.
- On Android, the app must support two panes when space permits. When a vertical hinge separates the panes, the app must place one pane on each side.
- On both platforms, the secondary pane must accept only pages designed for it. Each secondary pane must have its own navigation stack.
- When users open Settings from the app root, Settings must open beside the root in a two-pane layout and full screen in a single-pane layout.
- Mobile must use the motion behavior provided by the platform and its UI components. The app must not override that behavior for Reduced Motion or Low Power.
- Pages must block input during navigation stack animations. Resizing, configuration changes, and folding must accept input normally.
- On platforms that provide a progressive Back gesture, mobile navigation must follow the gesture’s progress, cancellation, and completion. Cancelling must animate from the position where the user released the gesture.
- On iOS, swiping back must dismiss a secondary pane at the root of its navigation stack. The shared layout must not add a Back button or top bar.
- On wide windows, modal sheets must use Material’s centered placement with a pane-width cap.
- A full-screen destination must use the whole content area with its ordinary layout across the crease.
- When the layout narrows to one pane with a secondary destination open, the app must show that destination full screen. Back must close it and reveal the destination that was on the primary pane.
- A foldable layout with a navigation rail must place it on the right. The app must keep interactive controls clear of system-reserved areas in both layouts. Destination backgrounds may fill the entire available window or pane.
- Each destination must show a loading or error state when work affects the entire destination. A pending action that affects only its own control must show progress in that control without replacing the destination.

## Appearance settings

- Appearance must offer System, Light, and Dark. Clock format must offer System, 12-hour, and 24-hour. Both preferences must default to System and follow device changes until the user selects an override.
- Kent must use its brand colors by default. On platforms that supply device colors, Appearance must offer an opt-in switch for them.
- The default mobile palette uses Expressive surfaces in light and dark modes, with Kent blue buttons and selectors and bright orange accents. Follow the [brand color proportions](brand.md#color-palette).
- Changes must apply across open destinations without a restart and survive an app restart. The mobile UI must use English.
- Both platforms must use Material 3 Expressive styling and motion. H1 and H2 must use Montserrat Alternates. Headings from H3 down, subheadings, body text, and overlines must use Nunito. Code and other monospace text must use Monaspace Neon.
- The app root must render with System Appearance defaults while it reads saved preferences and apply those preferences when available.
- Outside a destination, the app must render with System Appearance defaults if saved preferences cannot load.
- If saved Appearance preferences cannot load, Settings must show its error state without Retry.
- If Settings cannot save an Appearance change, Settings must show its error state. The saved preference must govern the app's appearance.

## Private data

- The Android app must encrypt private data even if dedicated hardware key protection is unavailable. If encrypted data is corrupt, the app may reset it to encrypted defaults but must never accept the corrupt payload or store private data unencrypted.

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
- Debug builds must enable full logging without redaction. Release builds must disable logging except for crash reporting.
