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
	"core/shared/apicontract"
	"core/shared/client"
	"core/shared/clientui"
	"core/shared/config"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessionenv"

	"google.golang.org/protobuf/types/known/emptypb"
)

var bindingCommandRPCTimeout = 5 * time.Second

func projectSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "list":
			return projectListSubcommand(args[1:], stdout, stderr)
		case "create":
			return projectCreateSubcommand(args[1:], stdout, stderr)
		case "default":
			return projectDefaultSubcommand(args[1:], stdout, stderr)
		case "detach":
			return detachSubcommand(args[1:], stdout, stderr)
		case "delete":
			return projectDeleteSubcommand(args[1:], stdout, stderr)
		case "workspaces":
			return projectWorkspacesSubcommand(args[1:], stdout, stderr)
		}
	}
	fs := newCommandFlagSet(config.Command+" project", stderr, projectUsage)
	projectRef := fs.String("project", "", "Project key or UUID to select when the path is shared")
	jsonOut := fs.Bool("json", false, "write the Project key and UUID as JSON")
	remaining, ok, exitCode := parseInterspersedPositionals(fs, args)
	if !ok {
		return exitCode
	}
	if len(remaining) > 1 {
		fmt.Fprintln(stderr, "project accepts at most one path argument")
		return 2
	}
	path := "."
	if len(remaining) == 1 {
		path = remaining[0]
	}
	var selection *string
	if flagExplicit(fs, "project") {
		if strings.TrimSpace(*projectRef) == "" {
			fmt.Fprintln(stderr, "--project must not be blank")
			return 2
		}
		selection = projectRef
	}
	project, err := projectForPath(context.Background(), path, selection)
	if err != nil {
		fmt.Fprintln(stderr, formatProjectLookupCommandError(path, err))
		return 1
	}
	return writeProjectIdentity(stdout, stderr, project, *jsonOut)
}

func projectListSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" project list", stderr, projectListUsage)
	jsonOut := fs.Bool("json", false, "write projects with their full IDs and canonical paths as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintln(stderr, "project list does not accept positional arguments")
		return 2
	}
	ctx := context.Background()
	_, remote, err := openBindingCommandRemote(ctx, ".")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = remote.Close() }()
	projects, err := loadProjectList(ctx, remote)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if *jsonOut {
		type projectOutput struct {
			projectIdentityOutput
			Name string `json:"display_name"`
			Root string `json:"root_path"`
		}
		output := make([]projectOutput, 0, len(projects))
		for _, project := range projects {
			output = append(output, projectOutput{projectIdentityOutput{ID: project.ProjectID, Key: project.ProjectKey}, project.DisplayName, project.RootPath})
		}
		return writeCommandJSON(stdout, stderr, output)
	}
	for _, project := range projects {
		fmt.Fprintf(stdout, "- %s (%s): %s\n", project.DisplayName, project.ProjectKey, pathdisplay.Compact(project.RootPath, nil))
	}
	return 0
}

func projectCreateSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" project create", stderr, projectCreateUsage)
	name := fs.String("name", "", "project name")
	path := fs.String("path", "", "existing workspace path on the Kent server")
	jsonOut := fs.Bool("json", false, "write the Project key and UUID as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	if len(fs.Args()) != 0 {
		fmt.Fprintln(stderr, "project create does not accept positional arguments")
		return 2
	}
	binding, err := createProject(context.Background(), *name, *path)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return writeProjectIdentity(stdout, stderr, projectIdentityOutput{ID: binding.ProjectId, Key: binding.ProjectKey}, *jsonOut)
}

func attachSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" attach", stderr, attachUsage)
	projectRef := fs.String("project", "", "Project key or UUID; defaults to the Project attached to the current directory")
	jsonOut := fs.Bool("json", false, "write the Project key and UUID as JSON")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	remaining := fs.Args()
	if len(remaining) > 1 {
		fmt.Fprintln(stderr, "attach accepts at most one path argument")
		return 2
	}
	if flagExplicit(fs, "project") && strings.TrimSpace(*projectRef) == "" {
		fmt.Fprintln(stderr, "--project must not be blank")
		return 2
	}
	targetPath := "."
	if len(remaining) == 1 {
		targetPath = remaining[0]
	}
	ctx := context.Background()
	cfg, remote, err := openBindingCommandRemote(ctx, ".")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer func() { _ = remote.Close() }()
	binding, err := attachWorkspace(ctx, cfg, remote, *projectRef, targetPath)
	if err != nil {
		fmt.Fprintln(stderr, formatAttachWorkspaceCommandError(ctx, remote, err))
		return 1
	}
	return writeProjectIdentity(stdout, stderr, projectIdentityOutput{ID: binding.ProjectId, Key: binding.ProjectKey}, *jsonOut)
}

func rebindSubcommand(args []string, stdout io.Writer, stderr io.Writer) int {
	fs := newCommandFlagSet(config.Command+" rebind", stderr, rebindUsage)
	projectID := fs.String("project", "", "target Project key or UUID; required to move a Session across Projects")
	if ok, exitCode := parseCommandFlags(fs, args); !ok {
		return exitCode
	}
	remaining := fs.Args()
	if len(remaining) != 2 {
		fmt.Fprintln(stderr, "rebind requires <session-id> and <new-path>")
		return 2
	}
	var targetProjectID *string
	fs.Visit(func(parsedFlag *flag.Flag) {
		if parsedFlag.Name != "project" {
			return
		}
		trimmed := strings.TrimSpace(*projectID)
		targetProjectID = &trimmed
	})
	if targetProjectID != nil && *targetProjectID == "" {
		fmt.Fprintln(stderr, "--project must not be blank")
		return 2
	}
	response, err := retargetSessionWorkspaceResponse(context.Background(), remaining[0], remaining[1], targetProjectID)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if response.Scheduled != nil {
		_, _ = fmt.Fprintln(stdout, "Session rebind scheduled between agent steps.")
		return 0
	}
	_, _ = fmt.Fprintln(stdout, response.Binding.WorkspaceId)
	if response.WorkspaceBindingCreated {
		_, _ = fmt.Fprintf(
			stderr,
			"Attached workspace %q to project %q (%s).\n",
			response.Binding.CanonicalRoot,
			response.Binding.ProjectName,
			response.Binding.ProjectKey,
		)
	}
	return 0
}

type projectIdentityOutput struct {
	ID  string `json:"project_id"`
	Key string `json:"project_key"`
}

func writeProjectIdentity(stdout, stderr io.Writer, project projectIdentityOutput, jsonOut bool) int {
	if jsonOut {
		return writeCommandJSON(stdout, stderr, project)
	}
	if _, err := fmt.Fprintln(stdout, project.Key); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func projectForPath(ctx context.Context, path string, projectRef *string) (projectIdentityOutput, error) {
	targetPath, err := normalizeBindingCommandPath(path)
	if err != nil {
		return projectIdentityOutput{}, err
	}
	_, remote, err := openBindingCommandRemote(ctx, targetPath)
	if err != nil {
		return projectIdentityOutput{}, err
	}
	defer func() { _ = remote.Close() }()
	if projectRef != nil {
		projectID, err := resolveProjectID(ctx, remote, *projectRef)
		if err != nil {
			return projectIdentityOutput{}, err
		}
		workspace, err := lookupCLIProjectWorkspacePath(ctx, remote, projectID, targetPath)
		if err != nil {
			return projectIdentityOutput{}, err
		}
		if workspace == nil {
			return projectIdentityOutput{}, fmt.Errorf("workspace path %q is not attached to the selected Project", targetPath)
		}
		return projectIdentityOutput{ID: workspace.ProjectId, Key: workspace.ProjectKey}, nil
	}
	binding, err := resolveWorkspaceBinding(ctx, remote, targetPath)
	if err != nil {
		return projectIdentityOutput{}, presentWorkspaceAmbiguity(ctx, remote, err, rerunWithProject)
	}
	return projectIdentityOutput{ID: binding.ProjectID, Key: binding.ProjectKey}, nil
}

func attachWorkspace(ctx context.Context, sourceCfg config.Connection, remote apicontract.ProjectViewService, explicitProject string, targetPath string) (*projectpb.ProjectMutationBinding, error) {
	projectID := strings.TrimSpace(explicitProject)
	if projectID == "" {
		sourceBinding, err := resolveWorkspaceBinding(ctx, remote, sourceCfg.WorkspaceRoot)
		if err != nil {
			if errors.Is(err, serverapi.ErrWorkspaceBindingAmbiguous) {
				return nil, presentWorkspaceAmbiguity(ctx, remote, err, rerunWithProject)
			}
			return nil, fmt.Errorf("%w: current workspace is not attached to a Project; use a Project key from `%s project list` with --project", err, config.Command)
		}
		projectID = strings.TrimSpace(sourceBinding.ProjectID)
	} else {
		resolved, err := resolveProjectID(ctx, remote, projectID)
		if err != nil {
			return nil, err
		}
		projectID = resolved
	}
	normalizedTargetPath, err := normalizeBindingCommandPath(targetPath)
	if err != nil {
		return nil, err
	}
	resp, err := attachWorkspaceToProject(ctx, remote, projectID, normalizedTargetPath)
	if err != nil {
		return nil, err
	}
	return resp.Binding, nil
}

func attachWorkspaceToProject(ctx context.Context, remote apicontract.ProjectViewService, projectID string, workspaceRoot string) (*projectpb.AttachWorkspaceSuccess, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	return remote.AttachWorkspaceToProject(rpcCtx, &projectpb.AttachWorkspaceRequest{ProjectId: projectID, WorkspaceRoot: workspaceRoot})
}

func listProjectsWithTimeout(ctx context.Context, remote apicontract.ProjectViewService) (*projectpb.ProjectListSuccess, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	return remote.ListProjects(rpcCtx, &emptypb.Empty{})
}

func createProjectWithTimeout(ctx context.Context, remote apicontract.ProjectViewService, displayName string, workspaceRoot string) (*projectpb.CreateProjectSuccess, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	return remote.CreateProject(rpcCtx, &projectpb.CreateProjectRequest{DisplayName: displayName, WorkspaceRoot: workspaceRoot})
}

func rebindWorkspaceWithTimeout(ctx context.Context, remote apicontract.ProjectViewService, oldWorkspaceRoot string, newWorkspaceRoot string) (*projectpb.RebindWorkspaceSuccess, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	return remote.RebindWorkspace(rpcCtx, &projectpb.RebindWorkspaceRequest{OldWorkspaceRoot: oldWorkspaceRoot, NewWorkspaceRoot: newWorkspaceRoot})
}

func retargetSessionWorkspace(ctx context.Context, remote apicontract.SessionLifecycleService, sessionID string, workspaceRoot string, projectID *string) (*sessionlaunchpb.SessionRetargetWorkspaceSuccess, error) {
	selector, err := runtimeids.ParseSessionSelector(sessionID)
	if err != nil {
		return nil, err
	}
	origin := sessionRetargetRuntimeOrigin()
	return remote.RetargetSessionWorkspace(ctx, &sessionlaunchpb.SessionRetargetWorkspaceRequest{
		SessionId:     protoapi.SessionSelectorToProto(selector),
		WorkspaceRoot: workspaceRoot,
		ProjectId:     projectID,
		Origin:        origin,
	})
}

func sessionRetargetRuntimeOrigin() *sessionlaunchpb.RuntimeStepOrigin {
	currentSessionID, ok := sessionenv.LookupSessionID(os.LookupEnv)
	if !ok {
		return nil
	}
	stepID, _ := sessionenv.LookupStepID(os.LookupEnv)
	if stepID == "" {
		return nil
	}
	return &sessionlaunchpb.RuntimeStepOrigin{SessionId: currentSessionID, StepId: stepID}
}

func loadProjectList(ctx context.Context, remote apicontract.ProjectViewService) ([]clientui.ProjectSummary, error) {
	resp, err := listProjectsWithTimeout(ctx, remote)
	if err != nil {
		return nil, err
	}
	projects := make([]clientui.ProjectSummary, 0, len(resp.Projects))
	for _, project := range resp.Projects {
		summary := client.ProjectSummaryFromProto(project)
		projects = append(projects, summary)
	}
	return projects, nil
}

func createProject(ctx context.Context, displayName string, workspaceRoot string) (*projectpb.ProjectMutationBinding, error) {
	trimmedDisplayName := strings.TrimSpace(displayName)
	normalizedWorkspaceRoot, err := normalizeBindingCommandPath(workspaceRoot)
	if err != nil {
		return nil, err
	}
	_, remote, err := openBindingCommandRemote(ctx, ".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = remote.Close() }()
	resp, err := createProjectWithTimeout(ctx, remote, trimmedDisplayName, normalizedWorkspaceRoot)
	if err != nil {
		return nil, err
	}
	return resp.Binding, nil
}

func retargetSessionWorkspaceResponse(ctx context.Context, sessionID string, newPath string, projectID *string) (*sessionlaunchpb.SessionRetargetWorkspaceSuccess, error) {
	newCfg, remote, err := openBindingCommandRemote(ctx, newPath)
	if err != nil {
		return &sessionlaunchpb.SessionRetargetWorkspaceSuccess{}, err
	}
	defer func() { _ = remote.Close() }()
	if projectID != nil {
		resolved, err := resolveProjectID(ctx, remote, *projectID)
		if err != nil {
			return nil, err
		}
		projectID = &resolved
	}
	resp, err := retargetSessionWorkspace(ctx, remote, sessionID, newCfg.WorkspaceRoot, projectID)
	if err != nil {
		return nil, formatSessionRetargetCommandError(ctx, remote, err)
	}
	return resp, nil
}

func openBindingCommandRemote(ctx context.Context, path string) (config.Connection, *client.Remote, error) {
	cfg, remote, err := openBindingCommandRemoteLifecycle(ctx, path)
	if err != nil && remote != nil {
		_ = remote.Close()
		return config.Connection{}, nil, err
	}
	return cfg, remote, err
}

func openBindingCommandRemoteLifecycle(ctx context.Context, path string) (config.Connection, *client.Remote, error) {
	cfg, err := loadBindingCommandConfig(path)
	if err != nil {
		return config.Connection{}, nil, err
	}
	dialCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	remote, err := client.DialConfiguredRemote(dialCtx, cfg)
	if err != nil {
		return config.Connection{}, nil, err
	}
	// When the operator selected an explicit non-default persistence root, only
	// operate on a server actually serving that root so project/binding commands
	// never display or mutate a different instance reachable on the same TCP
	// endpoint.
	if err := remote.RequireRoot(config.ExplicitPersistenceRootID(cfg)); err != nil {
		return cfg, remote, err
	}
	return cfg, remote, nil
}

func normalizeBindingCommandPath(path string) (string, error) {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(trimmedPath) {
		return filepath.Clean(trimmedPath), nil
	}
	return filepath.Abs(trimmedPath)
}

func resolveWorkspaceBinding(ctx context.Context, projectViews apicontract.ProjectViewService, workspaceRoot string) (serverapi.ProjectBinding, error) {
	rpcCtx, cancel := context.WithTimeout(ctx, bindingCommandRPCTimeout)
	defer cancel()
	resp, err := projectViews.ResolveProjectPath(rpcCtx, &projectpb.ResolvePathRequest{Path: workspaceRoot})
	if err != nil {
		return serverapi.ProjectBinding{}, err
	}
	if resp.Binding == nil {
		return serverapi.ProjectBinding{}, errWorkspaceNotRegistered
	}
	return client.ProjectBindingFromProto(resp.Binding), nil
}

func loadBindingCommandConfig(path string) (config.Connection, error) {
	trimmedPath := strings.TrimSpace(path)
	if trimmedPath == "" {
		trimmedPath = "."
	}
	absPath, err := filepath.Abs(trimmedPath)
	if err != nil {
		return config.Connection{}, err
	}
	if info, statErr := os.Stat(absPath); statErr == nil && !info.IsDir() {
		absPath = filepath.Dir(absPath)
	}
	return loadCommandConnection(absPath)
}

var errWorkspaceNotRegistered = serverapi.ErrWorkspaceNotRegistered
