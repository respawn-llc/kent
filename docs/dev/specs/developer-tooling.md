## Test execution

- The default `just test` command must execute all selected tests on each invocation. It must not substitute cached test results for execution.
- Successful test commands must show pass-only output. Failed test commands must show the full failure diagnostics.

## Build reuse

- When relevant inputs and existing executables are unchanged, repeated test commands must reuse the executables without rebuilding or rewriting them.
- Test-only changes must rebuild affected test executables without rebuilding the production Kent executable.
- Production-code changes may rebuild affected executables.

## Disk writes

- With already-built executables and unchanged production code and build inputs, a full default `just test` run must stay below approximately 20 MB of physical disk writes, with a goal below 10 MB.
- The write budget must include the entire command and all child processes, including Desktop and integration tests.
- Measurement reports must distinguish logical writes, physical writes, and elapsed time. Reports must separate cold-build costs from unchanged warm runs.
- Write reductions must use documented, supported capabilities of the existing testing and technical stack.
- Filesystem behavior must have meaningful test coverage on ordinary isolated temporary directories.
- Write reductions must not weaken behavior assertions or disable tests.
- Write reductions must not introduce test-run wrappers, custom test runners or scripts, virtual filesystems, filesystem hooks, RAM disks, or mandatory RAM-backed volumes.
