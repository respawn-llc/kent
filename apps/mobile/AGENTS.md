Start mobile planning and implementation in the registered `apps/mobile` workspace. Read the [repository instructions](../../AGENTS.md) for repository-wide rules.

Read the [mobile product spec](../../docs/dev/specs/mobile.md), the [mobile architecture guide](../../docs/dev/mobile-architecture.md), and the [mobile foundation skill](.kent/skills/mobile-foundation/SKILL.md) before planning or editing mobile code.

- Keep FlowMVI containers independent of Decompose and Essenty. Inject a FlowMVI `Saver` for draft persistence.
- Use `asyncInit` only for one-time startup work. Collect ongoing data flows inside `whileSubscribed` so observation stops when subscribers leave.
- Enable full logging in Debug without redaction. In Release, disable all logging except Crashlytics and redact sensitive values only in `toString()`.
- Report sensitive data in Debug logs or other Debug behavior as a QA issue only if you can show it affects users who run Release builds exclusively.
- Send ordinary text edits directly as intents. Do not screen fields for secrets a user might accidentally paste. Validate the input when the user submits it.
- Use `@Transient` on state fields that must stay out of saved state. Keep ordinary drafts such as the server address restorable.
