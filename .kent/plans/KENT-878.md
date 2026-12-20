## Recon

### Current policy and tool wiring

- `server/tools/file_access_policy.go` owns shared native file authorization. `NewFileAccessPolicy` takes a filesystem context, read or mutation mode, optional workspace permissions, the `allow_non_cwd_edits` setting, an approver, and (for mutation mode) path-deny rules. `authorizationReason` currently permits the execution target root, OS temporary paths, configured outside-workspace access, learned Workspace roots, and session-approved access, in that order; otherwise it requests approval.
- `server/tools/temporary_paths.go` implements the existing temporary-directory exception. It gathers the OS temp directory and platform environment variables, plus `/tmp`, `/var/tmp` and macOS aliases on non-Windows systems. Existing directory symlink aliases are recorded; containment uses `filepath.Rel` component boundaries. `FileAccessReasonTemporaryAllow` is the current outcome reason used for this allowance.
- `server/tools/patch/tool.go`, `server/tools/edit/tool.go`, and `server/tools/readimage/tool.go` each construct `FileAccessPolicy`. Patch and edit use mutation mode; `view_image` uses read mode. The local registry in `server/runtimewire/tool_registry.go` supplies approvers, workspace permissions and edit path-deny policy, so a shared policy change reaches all three tools.
- Patch resolves and prepares all target paths before applying changes (`server/tools/patch/tool_state.go`). Edit resolves its target and authorizes before applying (`server/tools/edit/tool.go`). Image reads resolve the path and authorize through the same policy before preparing the attachment (`server/tools/readimage/tool.go`).

### Path identity and denial precedence

- `shared/config/config_root_identity.go` provides `CanonicalPathIdentity`, `CanonicalLexicalPathIdentity`, `ResolveExistingPathRealPath`, and `ResolveExistingAncestorRealPath`. The ancestor resolver follows existing symlink ancestors and appends a missing tail, which is the identity path used by policy and supports proposed creation targets.
- `server/tools/file_access_policy.go` checks mutation targets against `ManagedWorktreePathContext` and `PathDenyPolicy` before authorization/approval. `PathDenyPolicy.Check` evaluates the resolved identity and the requested lexical identity. Its literal-tree matcher and `filepath.Rel` containment avoid sibling-prefix matches.
- `server/tools/managed_worktree_path.go` resolves managed roots and checks containment by path components. Foreign managed Worktree denial currently applies to mutation operations; the read-mode policy test explicitly permits a foreign managed Worktree when configured outside access is enabled. This distinction is relevant when interpreting the ticket’s precedence language for image reads.
- Existing tests cover denial of a sibling managed Worktree before approval (`server/tools/file_access_policy_test.go`), path-deny priority over allowances, a lexical symlink path-deny, symlink escape from a trusted Workspace, and a textual sibling that must not match a literal-tree rule.

### Existing tests and evidence locations

- `server/tools/file_access_policy_test.go` has shared policy tests for configured and temporary allowances, ordinary outside denial, path-deny priority, symlink escapes, case aliases, and temporary-root aliases. `TestTemporaryPathAliasesAreRecognized` checks `/tmp` ↔ `/private/tmp` and `/var/tmp` ↔ `/private/var/tmp` only when the paths exist and identify the same filesystem object.
- `server/runtimewire/runtimewire_test.go` includes `TestLocalToolRegistryTemporaryPathsBypassNativeToolApprovals`, which exercises actual registered tool handlers against an isolated temporary root and counts approval requests. It currently enables patch and view_image; inspect the adjacent registry tests for edit-handler setup patterns.
- Tool-specific integration and path-resolution coverage lives in `server/tools/patch/*_test.go`, `server/tools/edit/tool_test.go`, and `server/tools/readimage/tool_test.go`. These use test-created directories and paths rather than writes to the developer’s real cache.
- The current execution environment is macOS. No cross-platform behavior has been exercised during this recon; the platform-dependent path helpers and build/test setup should be inspected by the implementation and verification work.

### Product contract

- `docs/dev/specs/core-runtime-tools.md`, section `Patch And Image Tools`, contains the existing native file access contract. It currently documents the OS temporary-root exception and aliases, the ordinary outside-Workspace approval default, path-deny and managed-Worktree restrictions, and resolved-path image checks. The native file policy currently has no cache-root exception.
- The same section says patch/edit deny targets under the managed Worktree Base Dir outside the current Worktree before requesting approval; the managed Worktree restriction is explicitly an edit restriction. The task’s requested policy extension should be reconciled with these existing statements when the behavior is designed.
- `docs/dev/specs/terminology.md` is the spec vocabulary reference. `docs/dev/specs/core-runtime-tools.md` is the owning specification for the policy.

## Design

- Use one cache allowance for `patch`, `edit`, and `view_image`. Keep existing edit denials and do not add a Worktree-specific image restriction. As Nikita put it: “NO SPECIAL HANDLING, JUST EXTEND EXISTING CODE WITH PAHTS”.
- On macOS, recognize `~/.cache` and `~/Library/Caches`.
- On Windows, recognize `~/.cache` and only `pip\Cache` and `D3DSCache` under LocalAppData.
- On Linux, recognize `~/.cache` and an absolute `XDG_CACHE_HOME` that does not resolve to the server user's home, an ancestor of home, or `/`. A separate cache directory outside home is allowed.
- Commit focused automated coverage of the shared approval rules and reuse the existing native-tool integration coverage. Do not build a separate integration suite for the cache allowance.
- A redirected cache root may qualify only when it resolves to a proper directory that is not a filesystem volume root and does not contain the server user's home directory. On Windows, a redirected `~/.cache` must not resolve to LocalAppData or a directory containing it; a destination under LocalAppData qualifies only within `pip\Cache` or `D3DSCache`. With LocalAppData unavailable, `~/.cache` remains eligible only at its conventional location.
- Ordinary Workspace and Execution Target containment keeps `filepath.Rel` component semantics when filesystem metadata is unavailable; exact-spelling containment remains specific to cache roots.
- Use Go's standard path-resolution behavior. If it leaves a cache root or target ancestry unresolved, that path receives no cache auto-approval and follows ordinary approval or the tool's existing resolution error. Do not add a junction resolver.
- Have separate QA exercise all three native tools using disposable caches and Workspaces. Use `edit` on a fixture at `~/.cache/busy-task-flow/<task>/kent/<run>/live-verification.md`, create a file with `patch`, and open a fixture with `view_image`. Verify no outside-Workspace approval for those operations or an alias into a recognized cache. Verify ordinary approval for a neighboring non-cache path and a link out of a cache. Verify that an edit to a sibling managed Worktree inside a cache is denied without an approval prompt.
- Record runtime evidence for macOS, Linux, and Windows, including platform-specific cache paths. Use Go's standard path-resolution behavior on Windows. Cross-compilation does not count as runtime evidence. Do not touch real user caches.

## Architecture

## Planning

1. [x] Confirm the scope and retain the approved specification.
   - The worktree contains Recon, Design, and the change to `Patch And Image Tools` in `docs/dev/specs/core-runtime-tools.md`. There are no implementation changes to reconcile. Keep the spec's roots and edit-denial precedence; do not reopen the existing read rules.
2. [x] Extend the shared native file allowance and add the approved focused policy coverage, one red–green case at a time.
   - Start at `FileAccessPolicy`: with `allow_non_cwd_edits=false`, show that an untrusted nested `~/.cache` target requests approval before the change, then succeeds without approval. Use a disposable home and reuse the existing non-temporary fixture and approver helpers. Keep positive and negative fixtures outside OS temporary roots, learned Workspaces, and the Execution Target Root so another allowance cannot make the test pass.
   - Add the other roots from Design through the same shared path. Resolve roots and use the tools' already-resolved access targets with the existing component-aware containment helpers. Compare actual destinations, including creation paths resolved through their existing ancestors. On Linux, reject relative `XDG_CACHE_HOME` and apply the approved exclusion to the resolved directory. On Windows, derive only the two approved children of LocalAppData; LocalAppData itself is not a cache root. Do not add a per-tool policy, test-only production hook, new configuration or approval mode.
   - Enforce the Windows limit in one place when selecting cache roots. Admit `pip\Cache` and `D3DSCache` only at their exact resolved LocalAppData child paths. Include `~/.cache` only when it is outside LocalAppData and does not contain LocalAppData; accesses within the two named children remain covered by those roots. A `~/.cache` root that covers LocalAppData would otherwise exempt unrelated LocalAppData files. Keep ordinary aliases into a recognized cache and existing edit denials unchanged. Completion: only the two named LocalAppData cache children receive the cache allowance, while other LocalAppData files require approval.
   - Keep focused policy assertions on the new decisions: recognized roots skip approval, an unrecognized sibling path and rejected XDG values do not gain the allowance, and the existing protected-path and foreign managed Worktree edit denials still win within a cache. Reuse the existing policy tests for other allowance and denial behavior. Completion: the approved cases pass through the shared policy without asserting private helpers or internal reason names.
3. [x] Verify the change with the existing server and native-tool coverage, then build.
   - Run `just test server -- ./server/tools/... ./server/runtimewire` for the focused loop and existing registry integration coverage, then `just test server`, `just lint server --dry-run`, `just build go`, and `git diff --check HEAD`. Completion: the focused cases, existing tool coverage, and build pass; the final diff has one shared cache allowance and no changes to individual tool behavior or test infrastructure.
   - Hand the separate runtime checklist below to QA. A test pass or cross-build is not evidence of Windows runtime behavior.
4. [x] Address implementation review findings within the approved cache policy.
   - Discover cache roots during the shared authorization decision. Skip and diagnose unusable optional roots so policy creation and ordinary approval remain available.
   - Reuse resolved filesystem roots and targets for containment. Accept directory roots only, preserve actual filesystem identity, and keep the Windows LocalAppData boundary to the approved cache children.
   - Consolidate cache policy coverage in a dedicated test file and verify unusable XDG and LocalAppData settings preserve ordinary access.
5. [x] Correct valid implementation-review findings within the approved Design.
   - [x] Keep `~/.cache` available on Windows when LocalAppData is missing or unusable, while excluding home-cache redirects that cover the home directory, an ancestor, or a volume root.
   - [x] Use the existing Go path resolver for cache roots and native tool targets; remove the cache-only Windows junction resolver.
   - [x] Preserve first-write access beneath a missing conventional cache root and use one shared containment decision with filesystem identity and exact-case lexical checks.
   - [x] Keep Windows runtime verification assigned to separate QA; cross-compilation is recorded as build evidence only.
6. [x] Correct the next implementation-review findings within the approved Design.
   - [x] Ensure containment uses filesystem identity when roots exist and exact-case lexical containment when roots are missing; named Windows cache roots must not admit case-distinct siblings.
   - [x] Discover optional cache roots lazily, only after target validation, mutation denials, trusted-root checks, and temporary-path checks.
   - [x] Apply the approved cache redirect boundary and update the owning product specification.
   - [x] Run focused and full server tests, server lint, native Go build, Windows cross-build, documentation checks, and diff validation.
   - [x] Commit the completed correction round.
7. [x] Correct the latest review findings within the user's approved path-resolution behavior.
   - [x] Withhold the cache allowance when default filesystem resolution leaves the cache root or target ancestry unresolved, and record that rule in Design, the owning spec, and separate QA steps.
   - [x] Recognize case-only path aliases when they identify the same Windows/macOS directory, while retaining approval for distinct case-sensitive siblings.
   - [x] Compute exact lexical containment once, with filesystem identity as the fallback for existing roots.
   - [x] Run focused and full server tests, server lint, docs checks, native Go build, Windows cross-build, and diff validation. One full-suite attempt hit a PTY evidence-cap failure during concurrent worktree testing; the isolated PTY case and subsequent full suite passed.
   - [x] Commit this correction round.
8. [x] Correct the newest implementation-review findings within the approved cache policy.
   - [x] Allow cache-contained patch file-to-directory replacements while preserving ordinary approval for unresolved redirections.
   - [x] Reuse one target ancestry inspection for cache-root matching and terminal metadata for root admission; avoid duplicate home-cache alias checks.
   - [x] Admit resolved Cloud Files directories while continuing to reject unresolved mount points and redirects through any case-aliased path component.
   - [x] Share the case-alias fixture setup and skip rule across its policy tests.
   - [x] Align Design with the approved unresolved-junction behavior, run focused verification and the required Go build, and commit the correction round.
9. [x] Correct the latest review findings without changing the approved behavior.
   - [x] Use the shared containment implementation for cache and ordinary file-access paths, tracking only whether any cache root matches during one ancestry walk.
   - [x] Adjust Windows QA expectations so unresolved junction operations receive no cache exemption and do not write absent approval; ordinary approval or the existing resolution error satisfies the check.
   - [x] Run focused tests, server lint, Go build, and diff checks.
   - [x] Commit the correction round.
10. [x] Keep cache-specific path checks separate from ordinary Workspace containment.
   - [x] Keep the ordinary single-root containment behavior direct, while sharing its exact lexical comparison and only the mechanical ancestry walk with cache inspection.
   - [x] Keep cache root matching to one ancestry pass and a single any-root result, without mode flags or per-root match state.
   - [x] Run focused tests, server lint, Go build, and diff checks.
   - [x] Commit the correction round.
11. [x] Remove unintended changes to ordinary containment and direct cache roots.
   - [x] Preserve prior ordinary Workspace and Execution Target Root path normalization, error, and identity behavior while retaining cache-contained patch replacement support.
   - [x] Apply the volume-root exclusion only to redirected cache roots; retain the explicit Linux exclusion for `/` and home-covering roots.
   - [x] Run focused tests, server lint, Go build, and diff checks.
   - [x] Commit the correction round.

12. [x] Use actual filesystem identity for the Windows LocalAppData redirect boundary.
   - [x] Keep ordinary Workspace containment unchanged while resolving the LocalAppData relationship through cache-specific identity checks.
   - [x] Make the ENOTDIR cache exception and normal cache allowance share one cache decision; reuse the exact lexical helper for missing roots.
   - [x] Run focused tests, server lint, Go build, and diff checks.
   - [x] Commit the correction round.
13. [x] Use actual filesystem identity for the server-home redirect boundary.
   - [x] Reuse cache-specific containment for redirected cache roots while preserving ordinary Workspace containment behavior.
   - [x] Run focused tests, server lint, Go build, and diff checks.
   - [x] Commit the correction round.

14. [x] Preserve ordinary containment when filesystem metadata is unavailable.
   - [x] Cover metadata-free attached Workspace membership with the existing Windows case-alias behavior; compile the Windows test, with runtime execution assigned to separate QA.
   - [x] Restore `filepath.Rel` component containment for ordinary roots while retaining exact cache-root matching.
   - [x] Run focused tools/runtimewire tests, the full server suite, server lint, native Go build, Windows test-binary cross-compile, and diff checks.
15. [x] Consolidate ordinary root containment before the metadata fallback.
   - [x] Compute the ordinary lexical containment result once for every root.
   - [x] Run focused tools/runtimewire tests, server lint, native Go build, Windows test-binary cross-compile, and diff checks.

## Testing

Manual verification for the separate QA agent. Use the isolated Kent QA harness where supported and a disposable native runtime elsewhere. Use disposable home, cache, and Workspace fixtures. Keep cache and control paths outside the Execution Target Root, any learned Workspace, and OS temporary roots. Use a Session without prior outside-Workspace approval and keep `allow_non_cwd_edits=false`.

1. [ ] **All three native tools.** Seed `~/.cache/busy-task-flow/<task>/kent/<run>/live-verification.md` and a small image in the disposable cache. Change the Markdown with `edit`, create a new file inside an existing cache directory with `patch`, and open the image with `view_image`. The edit and creation reach disk and the image opens without an outside-Workspace prompt.
2. [ ] **Platform roots.** Repeat a cache access on macOS under `~/Library/Caches`; on Linux under an absolute `XDG_CACHE_HOME` outside home; and on Windows under each approved LocalAppData child. Each succeeds without a prompt. On Linux, start a fresh isolated instance for each rejected XDG value (relative, home, an ancestor of home, and `/`) and access a non-cache fixture that the value would otherwise cover. On Windows, access an ordinary file in LocalAppData outside the approved children. Those controls still request approval.
3. [ ] **Aliases and boundary controls.** Use an alias that leads into a cache, one inside a cache that resolves outside it, and a non-cache sibling directory whose name starts with the cache directory's name. Exercise an outside target reached with `..`. Use symlinks on macOS and Linux; Windows uses Go's standard path-resolution behavior. The alias into a cache needs no approval. The outside destinations and the sibling still request approval. Deny those requests so the fixtures are unchanged.
   - On Windows, exercise an unresolved junction inside a recognized cache pointing to an untrusted directory; confirm the operation receives no cache exemption and does not write without ordinary approval. If the tool's existing path resolution returns an error first, that also satisfies the check. Make a named cache root an unresolved junction to an untrusted directory and verify direct access to its destination receives no cache exemption; ordinary approval or the existing resolution error satisfies the check. Apply the same outcome rule to `view_image`.
   - Verify the approved Windows cache roots still work when their stored capitalization differs from `pip\Cache` or `~/.cache` on a case-insensitive filesystem. On a case-sensitive directory, distinct case variants must continue to request approval.
4. [ ] **Managed Worktree edit denial.** Configure the isolated Worktree Base Dir under a recognized cache and set up a current and a sibling managed Worktree. Try to edit a fixture in the sibling from the current Worktree. Kent denies the edit without an outside-Workspace prompt and the fixture is unchanged.
5. [ ] **Runtime evidence.** Record the host OS, scenarios executed, and observed outcomes from macOS, Linux, and Windows. The repository's `just test` wrapper rejects Windows hosts, so use the built Kent executable on a Windows runtime for this checklist without adding CI or test infrastructure. Report any unexecuted checks explicitly; do not substitute a cross-build or touch real user caches.
