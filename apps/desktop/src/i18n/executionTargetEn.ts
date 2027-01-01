export const executionTargetEnglish = {
  title: "Choose where this task runs",
  preparationFailed: "Task preparation failed",
  choice: "Execution target",
  policyRequiresSelection:
    "This workflow asks you to choose an execution target the first time automation runs.",
  configuredTargetUnavailable:
    "The workflow's configured target is unavailable. Choose a task-local target to continue.",
  mode_none: "Source workspace",
  mode_noneHelp: "Run in the task's source workspace without a managed worktree.",
  mode_head: "Current source HEAD",
  mode_headHelp: "Create the managed worktree from the source repository's current commit.",
  mode_default_branch: "Repository default branch",
  mode_default_branchHelp: "Create the managed worktree from the repository's default branch.",
  mode_custom_ref: "Custom Git revision",
  mode_custom_refHelp: "Create the managed worktree from a branch, tag, or commit you specify.",
  customRef: "Git revision",
  branchName: "Branch name (optional)",
  branchNameDefault: "Task Short ID",
  branch_invalid_name: "“{{value}}” is not a valid branch name.",
  branch_local_collision: "Branch “{{value}}” already exists. Choose another name.",
  branch_remote_tracking_collision:
    "This repository has a remote-tracking branch named “{{value}}”. Choose another name.",
  branch_no_managed_target: "A branch name requires a managed Worktree.",
  branch_operation_cannot_create_worktree: "This operation cannot create branch “{{value}}”.",
  branch_post_creation_mismatch: "The existing Worktree uses a different branch from “{{value}}”.",
  branchCheckoutFailed: "Git could not prepare the Worktree for branch “{{value}}”.",
  startRequestFailed: "The Start request could not be completed.",
  startBranch: {
    invalid_name: "“{{value}}” is not a valid branch name.",
    local_collision: "Branch “{{value}}” already exists in this repository.",
    remote_tracking_collision: "This repository has a remote-tracking branch named “{{value}}”.",
    no_managed_target: "This Start request needs a managed Worktree to use a branch name.",
    operation_cannot_create_worktree: "This Start request cannot create a Worktree for branch “{{value}}”.",
    post_creation_mismatch: "The existing Worktree uses a different branch from “{{value}}”.",
  },
  startBranchSource: "{{cause}} Choose Source workspace to start without a managed Worktree.",
  startBranchSourceFromWorkflowSettings:
    "{{cause}} To run without a managed Worktree, open {{settings}}, set {{target}} to {{ask}}, and save the Workflow. Then start the Task and choose {{source}}.",
  revision_invalid_revision: "Git revision “{{value}}” could not be resolved.",
  revision_non_commit: "Git revision “{{value}}” does not resolve to a commit.",
  revision_git_failure: "Git could not resolve “{{value}}”.",
  defaultBranchResolution: {
    default_branch_missing: "Git could not find local metadata for the Repository default branch.",
    default_branch_ambiguous:
      "The repository metadata identifies more than one candidate for its default branch.",
    invalid_revision: "Git could not resolve the Repository default branch.",
    non_commit: "The Repository default branch does not point to a commit.",
    git_failure: "Git could not inspect the repository for its default branch.",
    guidance:
      "To retry this target, first correct or update the repository's default-branch metadata or resolve the Git error. Then select Repository default branch above and choose Continue. To use another target, select it above and choose Continue.",
    diagnostic: "Git diagnostic",
  },
  continue: "Continue",
  unavailable_invalid_revision: "The configured Git revision could not be resolved.",
  unavailable_non_commit: "The configured Git revision does not resolve to a commit.",
  unavailable_default_branch_missing: "The repository has no detectable default branch.",
  unavailable_default_branch_ambiguous: "The repository default branch is ambiguous.",
  unavailable_git_failure: "Git could not resolve the configured target.",
  original_detached_head:
    "The original target cannot be restored from a detached HEAD. Choose a new execution target.",
  original_invalid_root:
    "The original location is no longer a valid Worktree. Choose a new execution target.",
  original_root_inaccessible: "The original Worktree cannot be accessed. Choose a new execution target.",
  original_missing_branch: "The original branch is missing. Choose a new execution target.",
  original_conflict:
    "The original target cannot be safely reused because of a conflict. Choose a new execution target.",
  original_git_failure: "Git could not safely restore the original target. Choose a new execution target.",
} as const;
