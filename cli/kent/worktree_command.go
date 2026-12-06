package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"core/cli/internal/pathdisplay"
	"core/shared/client"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessionenv"
	"core/shared/worktreecontract"
)

const worktreeCommandTimeout = 5 * time.Second

func worktreeSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	if len(args) == 0 {
		return worktreeStatusSubcommand(nil, stdout, stderr)
	}
	switch args[0] {
	case "status":
		return worktreeStatusSubcommand(args[1:], stdout, stderr)
	case "list", "ls":
		return worktreeListSubcommand(args[1:], stdout, stderr)
	case "create":
		return worktreeCreateSubcommand(args[1:], stdout, stderr)
	case "enter":
		return worktreeEnterSubcommand(args[1:], stdout, stderr)
	case "leave":
		return worktreeLeaveSubcommand(args[1:], stdout, stderr)
	case "delete", "remove", "rm":
		return worktreeDeleteSubcommand(args[1:], stdout, stderr)
	case "--help", "-h":
		worktreeUsage.write(newCommandFlagSet(config.Command+" worktree", stderr, worktreeUsage))
		return 0
	default:
		fmt.Fprintf(stderr, "unknown worktree command: %s\n", args[0])
		return 2
	}
}

func worktreeStatusSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" worktree status", stderr, worktreeStatusUsage)
	sessionFlag := fs.String("session", "", "session to inspect; required outside Kent shell commands")
	jsonOut := fs.Bool("json", false, "write the status response as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintln(stderr, "worktree status does not accept positional arguments")
		return 2
	}
	sessionID, err := resolveWorktreeCommandSession(*sessionFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	return withWorktreeCommandRemote(stderr, sessionID, func(remote *client.Remote) int {
		ctx, cancel := context.WithTimeout(context.Background(), worktreeCommandTimeout)
		defer cancel()
		status, err := remote.GetWorktreeStatus(ctx, &worktreepb.StatusRequest{SessionId: protoapi.SessionSelectorToProto(sessionID)})
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if *jsonOut {
			output, err := worktreeStatusJSON(status)
			return writeWorktreeJSON(stdout, stderr, output, err)
		}
		fmt.Fprintln(stdout, status.GetWorktree().GetRecordedRoot())
		for _, problem := range status.Problems {
			fmt.Fprintln(stdout, worktreeStatusProblemKindJSON(problem.Kind))
		}
		return 0
	})
}

func worktreeListSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" worktree list", stderr, worktreeListUsage)
	sessionFlag := fs.String("session", "", "session whose current worktree to mark")
	projectFlag := fs.String("project", "", "project whose worktrees to manage")
	workspaceFlag := fs.String("workspace", "", "workspace within the selected project")
	jsonOut := fs.Bool("json", false, "write the list response as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintln(stderr, "worktree list does not accept positional arguments")
		return 2
	}
	selection, err := worktreeManagementSelection(fs, *projectFlag, *workspaceFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	sessionID, err := resolveOptionalWorktreeCommandSession(*sessionFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if sessionID != nil && selection.project == nil && selection.workspace == nil {
		return withWorktreeCommandRemote(stderr, sessionID, func(remote *client.Remote) int {
			ctx, cancel := context.WithTimeout(context.Background(), worktreeCommandTimeout)
			defer cancel()
			response, err := remote.ListWorktrees(ctx, &worktreepb.ListRequest{SessionId: protoapi.SessionSelectorToProto(sessionID)})
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			if *jsonOut {
				output, err := worktreeListJSON(response)
				return writeWorktreeJSON(stdout, stderr, output, err)
			}
			if err := writeWorktreeList(stdout, response.Worktrees, true); err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			return 0
		})
	}
	remote, binding, err := openWorktreeManagementRemote(context.Background(), selection, sessionID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = remote.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), worktreeCommandTimeout)
	defer cancel()
	response, err := remote.ListWorkspaceWorktrees(ctx, &worktreepb.WorkspaceListRequest{
		ProjectId:   binding.ProjectID,
		WorkspaceId: binding.WorkspaceID,
	})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *jsonOut {
		output, err := worktreeWorkspaceListJSON(response)
		return writeWorktreeJSON(stdout, stderr, output, err)
	}
	if err := writeWorktreeList(stdout, response.Worktrees, false); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func writeWorktreeList(stdout io.Writer, worktrees []*worktreepb.ListEntry, showCurrent bool) error {
	for _, entry := range worktrees {
		selector := entry.GetProjection().GetSelector()
		if filepath.IsAbs(selector) {
			selector = pathdisplay.Compact(selector, nil)
		}
		marker := ""
		if showCurrent {
			marker = "  "
			if entry.GetProjection().GetIsCurrent() {
				marker = "* "
			}
		}
		switch entry.GetTopology().GetTopology().(type) {
		case *worktreepb.TopologyEntry_MainWorkspace:
			selector += " (main workspace)"
		case *worktreepb.TopologyEntry_Registered:
		case *worktreepb.TopologyEntry_External:
			selector += " (external)"
		case *worktreepb.TopologyEntry_Missing:
			selector += " (missing)"
		default:
			return errors.New("worktree topology is missing")
		}
		if _, err := fmt.Fprintln(stdout, marker+selector); err != nil {
			return err
		}
	}
	return nil
}

func worktreeCreateSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" worktree create", stderr, worktreeCreateUsage)
	sessionFlag := fs.String("session", "", "Session context and default management workspace")
	projectFlag := fs.String("project", "", "project whose worktrees to manage")
	workspaceFlag := fs.String("workspace", "", "workspace within the selected project")
	baseRef := fs.String("base", "HEAD", "base ref for a new branch")
	jsonOut := fs.Bool("json", false, "write the create response as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	positionals := fs.Args()
	for _, positional := range positionals {
		positional = strings.TrimSpace(positional)
		if strings.HasPrefix(positional, "-") {
			fmt.Fprintf(stderr, "worktree create does not accept option-looking positional argument %q; put options before the branch/ref, or use ./ or an absolute path for a literal directory\n", positional)
			return 2
		}
	}
	if len(positionals) < 1 || len(positionals) > 2 {
		fmt.Fprintln(stderr, "worktree create requires <branch-or-ref> and optional [path]")
		return 2
	}
	selection, err := worktreeManagementSelection(fs, *projectFlag, *workspaceFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	sessionID, err := resolveOptionalWorktreeCommandSession(*sessionFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	remote, binding, err := openWorktreeManagementRemote(context.Background(), selection, sessionID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = remote.Close() }()
	var sessionContext *sharedpb.SessionSelector
	var enterProjectKey *string
	if sessionID != nil {
		sessionContext = protoapi.SessionSelectorToProto(sessionID)
		if selection.project != nil && !*jsonOut {
			key := *selection.project
			if !protoapi.IsProjectKey(key) {
				key, err = loadProjectKey(context.Background(), remote, binding.ProjectID)
				if err != nil {
					fmt.Fprintf(stderr, "Could not load the Project key for the worktree entry command: %v\n", err)
					return 1
				}
			}
			enterProjectKey = &key
		}
	}
	scope := worktreecontract.WorkspaceManagementScope(binding.ProjectID, binding.WorkspaceID, sessionContext)
	target := strings.TrimSpace(positionals[0])
	rootPath := ""
	if len(positionals) == 2 {
		rootPath = strings.TrimSpace(positionals[1])
	}
	resolveCtx, resolveCancel := context.WithTimeout(context.Background(), worktreeCommandTimeout)
	resolution, err := remote.ResolveWorktreeCreateTarget(resolveCtx, &worktreepb.CreateTargetResolveRequest{
		Scope:  scope,
		Target: target,
	})
	resolveCancel()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	request := &worktreepb.CreateRequest{
		SetupOperationId: worktreecontract.NewSetupOperationID().String(),
		Scope:            scope,
		Spec:             &worktreepb.CreateSpec{},
	}
	if rootPath != "" {
		request.RootPath = &rootPath
	}
	switch resolution.GetResolution().GetKind() {
	case worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH:
		base := strings.TrimSpace(*baseRef)
		request.Spec.BaseRef = &base
		request.Spec.CreateBranch = true
		request.Spec.BranchName = &target
	case worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_EXISTING_BRANCH,
		worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_DETACHED_REF:
		base := strings.TrimSpace(resolution.GetResolution().GetResolvedRef())
		request.Spec.BaseRef = &base
	}
	response, err := remote.CreateWorktree(context.Background(), request)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *jsonOut {
		output, err := worktreeCreateJSON(response)
		return writeWorktreeJSON(stdout, stderr, output, err)
	}
	registered := response.GetWorktree().GetTopology().GetRegistered()
	fmt.Fprintln(stdout, registered.GetGit().GetCanonicalRoot())
	if response.Session == nil {
		return 0
	}
	enter := []string{config.Command, "worktree", "enter"}
	if _, agent := sessionenv.LookupSessionID(os.LookupEnv); !agent {
		identity := protoapi.SessionIdentityFromProto(response.Session.SessionId, response.Session.ShortId)
		enter = append(enter, "--session", identity.String())
	}
	if enterProjectKey != nil {
		enter = append(enter, "--project", *enterProjectKey)
	}
	enter = append(enter, registered.GetGit().GetCanonicalRoot())
	fmt.Fprintf(stdout, "Enter with: %s\n", commandString(enter))
	return 0
}

func worktreeEnterSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" worktree enter", stderr, worktreeEnterUsage)
	sessionFlag := fs.String("session", "", "session to retarget; required outside Kent shell commands")
	projectFlag := fs.String("project", "", "Project key or UUID for the destination workspace")
	jsonOut := fs.Bool("json", false, "write the scheduled acknowledgement as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(stderr, "worktree enter requires exactly one selector")
		return 2
	}
	sessionID, err := resolveWorktreeCommandSession(*sessionFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	selector := strings.TrimSpace(fs.Args()[0])
	var projectRef *string
	if flagExplicit(fs, "project") {
		if strings.TrimSpace(*projectFlag) == "" {
			fmt.Fprintln(stderr, "--project must not be blank")
			return 2
		}
		projectRef = projectFlag
	}
	origin := sessionRetargetRuntimeOrigin()
	var transitionOrigin *worktreepb.TransitionRuntimeStepOrigin
	if origin != nil {
		transitionOrigin = &worktreepb.TransitionRuntimeStepOrigin{
			SessionId: origin.SessionId,
			StepId:    origin.StepId,
		}
	}
	operationID := worktreecontract.NewOperationID()
	return runScheduledWorktreeCommand(stdout, stderr, sessionID, *jsonOut, "enter", func(ctx context.Context, remote *client.Remote) (*worktreepb.ScheduledAcknowledgement, error) {
		targetWorkspace, err := resolveWorktreeTransitionWorkspace(ctx, remote, selector, projectRef)
		if err != nil {
			return nil, err
		}
		return remote.EnterWorktree(ctx, &worktreepb.EnterRequest{
			OperationId:     operationID.String(),
			SessionId:       protoapi.SessionSelectorToProto(sessionID),
			Selector:        selector,
			TargetWorkspace: targetWorkspace,
			Origin:          transitionOrigin,
		})
	})
}

func resolveWorktreeTransitionWorkspace(ctx context.Context, remote *client.Remote, selector string, projectRef *string) (*worktreepb.TransitionWorkspace, error) {
	configRoot, err := nearestCommandConfigRoot()
	if err != nil {
		return nil, err
	}
	cfg, err := loadCommandConnection(configRoot)
	if err != nil {
		return nil, err
	}
	path := worktreeTransitionResolutionPath(selector, cfg.WorkspaceRoot)
	sessionBinding, ok := remote.ProjectBinding()
	if !ok {
		return nil, errors.New("session workspace binding is unavailable")
	}
	request := &projectpb.ResolvePathRequest{
		Path: path, ProjectSelection: &projectpb.ResolvePathRequest_PreferredProjectId{PreferredProjectId: sessionBinding.ProjectID},
	}
	if projectRef != nil {
		projectID, err := resolveProjectID(ctx, remote, *projectRef)
		if err != nil {
			return nil, err
		}
		request.ProjectSelection = &projectpb.ResolvePathRequest_ProjectId{ProjectId: projectID}
	}
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	resolved, err := remote.ResolveProjectPath(rpcCtx, request)
	if err != nil {
		return nil, presentWorkspaceAmbiguity(ctx, remote, err, rerunWithProject)
	}
	workspace := resolved.GetBinding()
	if workspace == nil {
		if projectRef != nil {
			return nil, fmt.Errorf("workspace path %q is not attached to the selected Project", path)
		}
		return nil, errWorkspaceNotRegistered
	}
	return &worktreepb.TransitionWorkspace{
		WorkspaceId:   workspace.WorkspaceId,
		WorkspaceRoot: workspace.CanonicalRoot,
	}, nil
}

func worktreeTransitionResolutionPath(selector string, workspaceRoot string) string {
	selector = strings.TrimSpace(selector)
	if filepath.IsAbs(selector) {
		return filepath.Clean(selector)
	}
	return strings.TrimSpace(workspaceRoot)
}

func worktreeLeaveSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" worktree leave", stderr, worktreeLeaveUsage)
	sessionFlag := fs.String("session", "", "session to retarget; required outside Kent shell commands")
	jsonOut := fs.Bool("json", false, "write the scheduled acknowledgement as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintln(stderr, "worktree leave does not accept positional arguments")
		return 2
	}
	sessionID, err := resolveOptionalWorktreeCommandSession(*sessionFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if sessionID == nil {
		fmt.Fprintln(stderr, "This command makes no sense outside agent shells. Try supplying --session if you want to move an agent out of its worktree forcibly")
		return 2
	}
	operationID := worktreecontract.NewOperationID()
	return runScheduledWorktreeCommand(stdout, stderr, sessionID, *jsonOut, "leave", func(ctx context.Context, remote *client.Remote) (*worktreepb.ScheduledAcknowledgement, error) {
		return remote.LeaveWorktree(ctx, &worktreepb.LeaveRequest{
			OperationId: operationID.String(),
			SessionId:   protoapi.SessionSelectorToProto(sessionID),
		})
	})
}

func worktreeDeleteSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" worktree delete", stderr, worktreeDeleteUsage)
	sessionFlag := fs.String("session", "", "Session context and default management workspace")
	projectFlag := fs.String("project", "", "project whose worktrees to manage")
	workspaceFlag := fs.String("workspace", "", "workspace within the selected project")
	force := fs.Bool("force", false, "authorize forced Git worktree folder removal when dirty or indeterminate")
	deleteBranch := fs.Bool("delete-branch", false, "safely delete the local branch after removing the worktree")
	forceDeleteBranch := fs.Bool("force-delete-branch", false, "force-delete the local branch; requires --delete-branch")
	jsonOut := fs.Bool("json", false, "write the delete result as JSON")
	timeout := fs.Duration("timeout", 5*time.Minute, "maximum time for worktree deletion, including connection and workspace resolution")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(stderr, "worktree delete requires exactly one selector")
		return 2
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "--timeout must be a positive duration")
		return 2
	}
	policy, err := worktreeBranchCleanupPolicy(*deleteBranch, *forceDeleteBranch)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	selection, err := worktreeManagementSelection(fs, *projectFlag, *workspaceFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	sessionID, err := resolveOptionalWorktreeCommandSession(*sessionFlag)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	remote, binding, err := openWorktreeManagementRemote(ctx, selection, sessionID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = remote.Close() }()
	var sessionContext *sharedpb.SessionSelector
	if sessionID != nil {
		sessionContext = protoapi.SessionSelectorToProto(sessionID)
	}
	result, err := remote.DeleteWorktree(ctx, &worktreepb.DeleteRequest{
		Scope:               worktreecontract.WorkspaceManagementScope(binding.ProjectID, binding.WorkspaceID, sessionContext),
		Selector:            strings.TrimSpace(fs.Args()[0]),
		ForceFolderRemoval:  *force,
		BranchCleanupPolicy: policy,
	})
	if err != nil {
		writeWorktreeDeleteError(stderr, err)
		return 1
	}
	if *jsonOut {
		output, err := worktreeDeleteJSON(result)
		return writeWorktreeJSON(stdout, stderr, output, err)
	}
	fmt.Fprintln(stdout, "Deleted worktree")
	if result.GetCleanup().GetKind() == worktreepb.BranchCleanupOutcomeKind_WORKTREE_BRANCH_CLEANUP_OUTCOME_RETAINED {
		fmt.Fprintf(stdout, "Kept branch %s", result.GetCleanup().GetBranchName())
		if result.GetCleanup().Diagnostic != nil {
			fmt.Fprintf(stdout, ": %s", result.GetCleanup().GetDiagnostic())
		}
		fmt.Fprintln(stdout)
	}
	if result.LeftoverRoot != nil {
		fmt.Fprintf(stdout, "Left folder untouched: %s\n", result.GetLeftoverRoot())
	}
	return 0
}

func writeWorktreeDeleteError(stderr io.Writer, err error) {
	var blocked *worktreecontract.BlockedError
	if !errors.As(err, &blocked) {
		fmt.Fprintln(stderr, err)
		return
	}
	sessions := blocked.Details.GetActiveSessions()
	shells := blocked.Details.GetRunningShells()
	if sessions == nil && len(shells) == 0 {
		fmt.Fprintln(stderr, err)
		return
	}
	var partial *worktreecontract.DeletePartialError
	if errors.As(err, &partial) {
		fmt.Fprintln(stderr, partial)
	}
	if len(shells) > 0 {
		fmt.Fprintln(stderr, "Can't delete this worktree while a shell is running inside it. Wait for the shell to finish or stop it, then retry.")
		for _, shell := range shells {
			fmt.Fprintf(stderr, "- Shell %s: %q\n", shell.Id, shell.Command)
		}
	}
	if sessions == nil {
		return
	}
	fmt.Fprintln(stderr, "Can't delete a worktree that is used by other agents! First, ask the Sessions to leave that worktree or finish their work, then retry.")
	for _, session := range sessions.Sessions {
		name := "Unnamed session"
		if session.Name != nil {
			name = *session.Name
		}
		identity := protoapi.SessionIdentityFromProto(session.SessionId, session.ShortId)
		fmt.Fprintf(stderr, "- %s (%s)\n", name, identity.String())
	}
	if sessions.HasMore {
		fmt.Fprintln(stderr, "More Sessions are using this worktree; only the first 50 are shown.")
	}
}

func worktreeBranchCleanupPolicy(deleteBranch bool, forceDeleteBranch bool) (worktreepb.BranchCleanupMode, error) {
	if forceDeleteBranch && !deleteBranch {
		return worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_UNSPECIFIED, errors.New("--force-delete-branch requires --delete-branch")
	}
	if forceDeleteBranch {
		return worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_DELETE_FORCE, nil
	}
	if deleteBranch {
		return worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_DELETE_SAFE, nil
	}
	return worktreepb.BranchCleanupMode_WORKTREE_BRANCH_CLEANUP_MODE_RETAIN, nil
}

func runScheduledWorktreeCommand(
	stdout io.Writer,
	stderr io.Writer,
	sessionID runtimeids.SessionSelector,
	jsonOut bool,
	action string,
	call func(context.Context, *client.Remote) (*worktreepb.ScheduledAcknowledgement, error),
) int {
	return withWorktreeCommandRemote(stderr, sessionID, func(remote *client.Remote) int {
		ctx, cancel := context.WithTimeout(context.Background(), worktreeCommandTimeout)
		defer cancel()
		ack, err := call(ctx, remote)
		if err != nil {
			fmt.Fprintln(stderr, formatSessionRetargetCommandError(context.Background(), remote, err))
			return 1
		}
		if jsonOut {
			return writeCommandJSON(stdout, stderr, worktreeScheduledAcknowledgementJSON{OperationID: ack.OperationId})
		}
		fmt.Fprintf(stdout, "Worktree %s scheduled for the agent's next step. This usually takes a few seconds.\n", action)
		return 0
	})
}

func worktreeTopologyVariantJSON(topology *worktreepb.TopologyEntry) (string, error) {
	switch topology.GetTopology().(type) {
	case *worktreepb.TopologyEntry_MainWorkspace:
		return "main_workspace", nil
	case *worktreepb.TopologyEntry_Registered:
		return "registered", nil
	case *worktreepb.TopologyEntry_External:
		return "external", nil
	case *worktreepb.TopologyEntry_Missing:
		return "missing", nil
	default:
		return "", errors.New("worktree topology is missing")
	}
}

func worktreeStatusProblemKindJSON(kind worktreepb.StatusProblemKind) string {
	return map[worktreepb.StatusProblemKind]string{
		worktreepb.StatusProblemKind_WORKTREE_STATUS_PROBLEM_ROOT_MISSING:           "root_missing",
		worktreepb.StatusProblemKind_WORKTREE_STATUS_PROBLEM_ROOT_INACCESSIBLE:      "root_inaccessible",
		worktreepb.StatusProblemKind_WORKTREE_STATUS_PROBLEM_GIT_BINDING_MISSING:    "git_binding_missing",
		worktreepb.StatusProblemKind_WORKTREE_STATUS_PROBLEM_GIT_BINDING_MISMATCHED: "git_binding_mismatched",
		worktreepb.StatusProblemKind_WORKTREE_STATUS_PROBLEM_RECORDED_REF_MISSING:   "recorded_ref_missing",
	}[kind]
}

func withWorktreeCommandRemote(stderr io.Writer, sessionID runtimeids.SessionSelector, fn func(*client.Remote) int) int {
	remote, err := openWorktreeCommandRemote(context.Background(), sessionID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = remote.Close() }()
	return fn(remote)
}

func resolveWorktreeCommandSession(sessionFlag string) (runtimeids.SessionSelector, error) {
	sessionID, err := resolveOptionalWorktreeCommandSession(sessionFlag)
	if err != nil {
		return nil, err
	}
	if sessionID != nil {
		return sessionID, nil
	}
	return nil, errors.New("worktree command requires --session outside Kent shell commands")
}

func resolveOptionalWorktreeCommandSession(sessionFlag string) (runtimeids.SessionSelector, error) {
	if sessionID, ok := sessionenv.LookupSessionID(os.LookupEnv); ok {
		return runtimeids.ParseSessionSelector(sessionID)
	}
	if sessionFlag != "" {
		return runtimeids.ParseSessionSelector(sessionFlag)
	}
	return nil, nil
}

func openWorktreeCommandRemote(ctx context.Context, sessionID runtimeids.SessionSelector) (*client.Remote, error) {
	configRoot, err := nearestCommandConfigRoot()
	if err != nil {
		return nil, err
	}
	cfg, err := loadCommandConnection(configRoot)
	if err != nil {
		return nil, err
	}
	return dialWorktreeSessionRemote(ctx, cfg, sessionID)
}

func dialWorktreeSessionRemote(ctx context.Context, cfg config.Connection, sessionID runtimeids.SessionSelector) (*client.Remote, error) {
	dialCtx, cancel := context.WithTimeout(ctx, worktreeCommandTimeout)
	defer cancel()
	remote, err := client.DialConfiguredRemoteForSession(dialCtx, cfg, sessionID.String())
	if err != nil {
		return nil, err
	}
	if err := remote.RequireRoot(config.ExplicitPersistenceRootID(cfg)); err != nil {
		_ = remote.Close()
		return nil, err
	}
	return remote, nil
}

type worktreeSelection struct {
	project   *string
	workspace *string
}

func worktreeManagementSelection(fs *flag.FlagSet, project, workspace string) (worktreeSelection, error) {
	var selection worktreeSelection
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "project":
			value := strings.TrimSpace(project)
			selection.project = &value
		case "workspace":
			value := strings.TrimSpace(workspace)
			selection.workspace = &value
		}
	})
	if selection.project != nil && *selection.project == "" {
		return selection, errors.New("--project must not be blank")
	}
	if selection.workspace != nil && *selection.workspace == "" {
		return selection, errors.New("workspace id must not be blank")
	}
	return selection, nil
}

func openWorktreeManagementRemote(ctx context.Context, selection worktreeSelection, sessionID runtimeids.SessionSelector) (*client.Remote, serverapi.ProjectBinding, error) {
	configRoot, err := nearestCommandConfigRoot()
	if err != nil {
		return nil, serverapi.ProjectBinding{}, err
	}
	cfg, discoveryRemote, err := openBindingCommandRemote(ctx, configRoot)
	if err != nil {
		return nil, serverapi.ProjectBinding{}, err
	}
	defer func() { _ = discoveryRemote.Close() }()
	var binding serverapi.ProjectBinding
	if selection.project != nil {
		binding.ProjectID, err = resolveProjectID(ctx, discoveryRemote, *selection.project)
		if err != nil {
			return nil, serverapi.ProjectBinding{}, err
		}
		if selection.workspace == nil {
			rpcCtx, cancel := context.WithTimeout(ctx, worktreeCommandTimeout)
			defer cancel()
			response, err := discoveryRemote.ListProjectWorkspaces(rpcCtx, &projectpb.ProjectWorkspaceListRequest{
				ProjectId: binding.ProjectID, Offset: 0, Limit: 1,
			})
			if err != nil {
				return nil, serverapi.ProjectBinding{}, err
			}
			if len(response.Workspaces) != 1 || !response.Workspaces[0].IsDefault {
				return nil, serverapi.ProjectBinding{}, errors.New("project default workspace is unavailable")
			}
			binding.WorkspaceID = response.Workspaces[0].WorkspaceId
		}
	} else if sessionID != nil {
		sessionRemote, err := dialWorktreeSessionRemote(ctx, cfg, sessionID)
		if err != nil {
			return nil, serverapi.ProjectBinding{}, err
		}
		attached, ok := sessionRemote.ProjectBinding()
		_ = sessionRemote.Close()
		if !ok {
			return nil, serverapi.ProjectBinding{}, errors.New("session workspace binding is unavailable")
		}
		binding.ProjectID, binding.WorkspaceID = attached.ProjectID, attached.WorkspaceID
	} else {
		binding, err = resolveWorkspaceBinding(ctx, discoveryRemote, cfg.WorkspaceRoot)
		if err != nil {
			return nil, serverapi.ProjectBinding{}, presentWorkspaceAmbiguity(ctx, discoveryRemote, err, rerunWithProject)
		}
	}
	if selection.workspace != nil {
		binding.WorkspaceID = *selection.workspace
	}
	dialCtx, cancel := context.WithTimeout(ctx, worktreeCommandTimeout)
	defer cancel()
	remote, err := client.DialConfiguredRemoteForProjectWorkspaceID(
		dialCtx,
		cfg,
		strings.TrimSpace(binding.ProjectID),
		strings.TrimSpace(binding.WorkspaceID),
	)
	if err != nil {
		return nil, serverapi.ProjectBinding{}, err
	}
	if err := remote.RequireRoot(config.ExplicitPersistenceRootID(cfg)); err != nil {
		_ = remote.Close()
		return nil, serverapi.ProjectBinding{}, err
	}
	return remote, binding, nil
}

func nearestCommandConfigRoot() (string, error) {
	workspaceRoot, err := config.FindNearestWorkspaceSettingsRoot(".")
	if err != nil {
		return "", err
	}
	if workspaceRoot != nil {
		return *workspaceRoot, nil
	}
	return ".", nil
}
