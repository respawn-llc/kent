---
title: Shared resources
description: Coordinate access to shared resources across agents and worktrees.
---

Use a shared resource when agents on the same Kent server need to take turns using something in limited supply, such as test devices or build slots. Choose one resource name and agree on what each numbered slot means across worktrees. Kent assigns slots to agents that claim them. Your instructions or scripts decide what the slots represent.

## Set up an emulator pool

For example, if you have two Android emulators named `QA_1` and `QA_2`, give your agents this instruction or add it to `AGENTS.md`:

> Before using an emulator, run `kent resource claim android-emulators --max 2 --wait 20m` from your Kent agent shell. Use `QA_1` for slot 1 or `QA_2` for slot 2, in every worktree. Once work using the emulator has stopped, run `kent resource release android-emulators` from the same session. The wait limit applies to getting a slot, not to keeping it.

## See who is using a resource

From your own terminal, run `kent resource list` to see active pools. Run `kent resource inspect android-emulators` to see the sessions holding slots and which sessions are waiting.

## Claim a resource from an agent shell

Run `kent resource claim <name>` for immediate access or add `--wait <duration>` to queue for a slot. The first claim sets the number of slots with `--max <n>`, defaulting to one. Once the last holder and waiter leave, the next claim can set a different limit.

Use the same name across projects that share a resource. Kent coordinates sessions that claim slots. It cannot prevent other processes from using the resource directly.

Use `kent resource inspect <name>` to find a holder's numeric session ID and `kent run steer <session-id> "<message>"` to contact a running agent. To leave the queue, run `kent resource cancel <name>` from the requesting session. Closing the waiting shell leaves a pending request in the queue.

## Release a slot

Slots belong to sessions, not shell processes. A lease has no expiry. Run `kent resource release <name>` once all work using the slot has stopped. The next waiter can get that slot immediately.

If a headless run finishes with claims after a warning, Kent reports which leases it released and which waits it cancelled. Check for background work before reusing a freed slot. Releasing a lease leaves that work running.

In scripts, read `acquired`, `slot`, and `grant_id` from `kent resource claim <name> --json`. A repeat claim reuses the session's slot and returns `acquired: false`. Release only a grant your script acquired. Use `kent resource release <name> --grant-id <id>` so delayed cleanup cannot release a newer grant on the same running server.

## Override a limit

Use `--force` without `--wait` only if you can use an extra slot beyond the configured capacity. With `--wait`, `--force` bypasses only the possible deadlock check. Capacity and queue order apply.
