package projectview

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"core/server/metadata"
	"core/server/operation"
	"core/server/registry"
	"core/server/sessionruntime"
	"core/server/workflow"
	"core/server/workflowexecution"
	"core/server/workflowstore"
	servicecontract "core/shared/apicontract"
	"core/shared/clientui"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/serverapi"
)

type Service struct {
	metadata              *metadata.Store
	operations            *operation.OperationOwner
	sessionCatalogRuntime *registry.RuntimeRegistry
	runtimeAuthority      *sessionruntime.Authority
	taskMutations         *workflowexecution.TaskMutationCoordinator
	workflowExecution     interface {
		EnsureTaskQuiescent(workflow.TaskID) error
	}
	workflowStore *workflowstore.Store
}

// ErrSessionArtifactEscapesRoot is returned when a session artifact path
// resolves outside its project sessions root. Callers and tests match this with
// errors.Is rather than comparing rendered message text.
var ErrSessionArtifactEscapesRoot = errors.New("session artifact path escapes project sessions root")

const (
	defaultProjectHomePageSize = 50
	maxProjectHomePageSize     = 100
)

func NewMetadataService(metadataStore *metadata.Store, operations *operation.OperationOwner) (*Service, error) {
	if metadataStore == nil {
		return nil, errors.New("metadata store is required")
	}
	if operations == nil {
		return nil, errors.New("operation owner is required")
	}
	return &Service{metadata: metadataStore, operations: operations}, nil
}

func (s *Service) WithRuntimeAuthority(authority *sessionruntime.Authority) *Service {
	if s == nil {
		return nil
	}
	s.runtimeAuthority = authority
	return s
}

func (s *Service) WithSessionCatalogRuntime(runtime *registry.RuntimeRegistry) *Service {
	s.sessionCatalogRuntime = runtime
	return s
}

func (s *Service) WithWorkflowExecution(taskMutations *workflowexecution.TaskMutationCoordinator, execution interface {
	EnsureTaskQuiescent(workflow.TaskID) error
}, store *workflowstore.Store) *Service {
	if s == nil {
		return nil
	}
	s.taskMutations = taskMutations
	s.workflowExecution = execution
	s.workflowStore = store
	return s
}

func (s *Service) ListProjects(ctx context.Context, req *projectpb.ProjectListRequest) (*projectpb.ProjectListSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	if err := protoapi.Validate(req); err != nil {
		return nil, err
	}
	offset, limit := int(req.Offset), int(req.Limit)
	projects, err := s.metadata.ListProjectPage(ctx, offset, limit+1)
	if err != nil {
		return nil, err
	}
	success := &projectpb.ProjectListSuccess{}
	if len(projects) > limit {
		projects = projects[:limit]
		next, err := nonNegativeInt32(offset+limit, "project next offset")
		if err != nil {
			return nil, err
		}
		success.NextOffset = &next
	}
	success.Projects = projectSummariesToGenerated(projects)
	return success, nil
}

func projectSummariesToGenerated(projects []clientui.ProjectSummary) []*projectpb.ProjectSummary {
	result := make([]*projectpb.ProjectSummary, 0, len(projects))
	for _, project := range projects {
		result = append(result, projectSummaryToGenerated(project))
	}
	return result
}

func (s *Service) ListProjectHome(ctx context.Context, req *projectpb.ProjectHomeListRequest) (*projectpb.ProjectHomeListSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	pageSize := int(req.GetPageSize())
	if pageSize == 0 {
		pageSize = defaultProjectHomePageSize
	}
	if pageSize > maxProjectHomePageSize {
		pageSize = maxProjectHomePageSize
	}
	offset := 0
	if req.PageToken != nil {
		var err error
		offset, err = strconv.Atoi(*req.PageToken)
		if err != nil {
			return nil, errors.New("page_token is invalid")
		}
	}
	summaries, err := s.metadata.ListProjectHomeSummaries(ctx, pageSize+1, offset)
	if err != nil {
		return nil, err
	}
	var nextPageToken *string
	if len(summaries) > pageSize {
		summaries = summaries[:pageSize]
		value := strconv.Itoa(offset + pageSize)
		nextPageToken = &value
	}
	success := &projectpb.ProjectHomeListSuccess{
		Projects:      make([]*projectpb.ProjectHomeSummary, 0, len(summaries)),
		NextPageToken: nextPageToken,
	}
	for _, summary := range summaries {
		project, err := projectHomeSummaryToGenerated(summary)
		if err != nil {
			return nil, err
		}
		success.Projects = append(success.Projects, project)
	}
	return success, nil
}

func (s *Service) ResolveProjectKey(ctx context.Context, req *projectpb.ResolveKeyRequest) (*projectpb.ResolveKeySuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	id, err := s.metadata.ResolveProjectKey(ctx, req.GetProjectKey())
	if err != nil {
		return nil, err
	}
	return &projectpb.ResolveKeySuccess{ProjectId: id}, nil
}

func (s *Service) ResolveProjectPath(ctx context.Context, req *projectpb.ResolvePathRequest) (*projectpb.ResolvePathSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	canonicalRoot, binding, err := s.resolveProjectPathBinding(ctx, req)
	if err != nil {
		return nil, err
	}
	availability, err := protoapi.ProjectAvailabilityToProto(clientui.ProjectAvailability(availabilityForProjectPath(canonicalRoot)))
	if err != nil {
		return nil, err
	}
	resp := &projectpb.ResolvePathSuccess{CanonicalRoot: canonicalRoot, PathAvailability: availability}
	if binding != nil {
		resp.Binding, err = BindingToProto(*binding)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func (s *Service) resolveProjectPathBinding(ctx context.Context, req *projectpb.ResolvePathRequest) (string, *metadata.Binding, error) {
	var resolution metadata.ProjectWorkspacePathResolution
	var err error
	switch selection := req.ProjectSelection.(type) {
	case *projectpb.ResolvePathRequest_ProjectId:
		resolution, err = s.metadata.ResolveProjectWorkspacePath(ctx, selection.ProjectId, req.Path)
	case *projectpb.ResolvePathRequest_PreferredProjectId:
		resolution, err = s.metadata.ResolveWorkspacePathPreferringProject(ctx, selection.PreferredProjectId, req.Path)
	case nil:
		return s.metadata.ResolveWorkspacePath(ctx, req.Path)
	default:
		return "", nil, errors.New("invalid Project path selection")
	}
	if err != nil {
		return "", nil, err
	}
	switch resolution.Kind {
	case metadata.ProjectWorkspacePathUnregistered, metadata.ProjectWorkspacePathOtherProject:
		return resolution.CanonicalRoot, nil, nil
	case metadata.ProjectWorkspacePathWorkspace, metadata.ProjectWorkspacePathWorktree:
		return resolution.CanonicalRoot, &resolution.Binding, nil
	default:
		return "", nil, fmt.Errorf("invalid Project Workspace path resolution kind %d", resolution.Kind)
	}
}

func (s *Service) PlanWorkspaceBinding(ctx context.Context, req *projectpb.PlanWorkspaceBindingRequest) (*projectpb.PlanWorkspaceBindingSuccess, error) {
	resolved, err := s.ResolveProjectPath(ctx, &projectpb.ResolvePathRequest{Path: req.Path})
	if err != nil {
		if ambiguous, ok := serverapi.AsWorkspaceBindingAmbiguous(err); ok {
			availability, availabilityErr := protoapi.ProjectAvailabilityToProto(clientui.ProjectAvailability(availabilityForProjectPath(ambiguous.CanonicalRoot)))
			if availabilityErr != nil {
				return nil, availabilityErr
			}
			resp := &projectpb.PlanWorkspaceBindingSuccess{
				CanonicalRoot:    ambiguous.CanonicalRoot,
				PathAvailability: availability,
			}
			switch req.Mode {
			case projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE:
				selector := serverapi.NewProjectWorkspaceSelectorForRoot(ambiguous.CanonicalRoot)
				var defaultProjectID string
				defaultProjectCount := 0
				for _, projectID := range ambiguous.ProjectIDs {
					workspace, err := s.metadata.GetProjectWorkspaceCatalogRow(ctx, projectID, selector)
					if err != nil {
						return nil, err
					}
					if workspace.IsDefault {
						defaultProjectID = projectID
						defaultProjectCount++
					}
				}
				if defaultProjectCount == 1 {
					binding, err := s.metadata.ResolveProjectWorkspaceSelector(ctx, defaultProjectID, selector)
					if err != nil {
						return nil, err
					}
					generated, err := BindingToProto(binding)
					if err != nil {
						return nil, err
					}
					resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_BOUND
					resp.Binding = generated
					return resp, nil
				}
				projects, err := s.metadata.ListProjects(ctx)
				if err != nil {
					return nil, err
				}
				matchingProjectIDs := make(map[string]struct{}, len(ambiguous.ProjectIDs))
				for _, projectID := range ambiguous.ProjectIDs {
					matchingProjectIDs[projectID] = struct{}{}
				}
				resp.Projects = make([]*projectpb.ProjectSummary, 0, len(matchingProjectIDs))
				for _, project := range projects {
					if _, matches := matchingProjectIDs[project.ProjectID]; matches {
						resp.Projects = append(resp.Projects, projectSummaryToGenerated(project))
					}
				}
				if len(resp.Projects) == 0 {
					return nil, serverapi.ErrWorkspaceNotRegistered
				}
				resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_ATTACHED_WORKSPACE_PROJECT_SELECTION
				return resp, nil
			case projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_HEADLESS:
				resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_HEADLESS_REMOTE_AMBIGUOUS
				return resp, nil
			default:
				return nil, errors.New("mode must be interactive or headless")
			}
		}
		return nil, err
	}
	resp := &projectpb.PlanWorkspaceBindingSuccess{
		CanonicalRoot:    resolved.CanonicalRoot,
		PathAvailability: resolved.PathAvailability,
		Binding:          resolved.Binding,
	}
	if resolved.Binding != nil {
		resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_BOUND
		return resp, nil
	}
	switch req.Mode {
	case projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_INTERACTIVE:
		projects, err := s.metadata.ListProjects(ctx)
		if err != nil {
			return nil, err
		}
		resp.Projects = projectSummariesToGenerated(projects)
		if resolved.PathAvailability == projectpb.ProjectAvailability_PROJECT_AVAILABILITY_MISSING ||
			resolved.PathAvailability == projectpb.ProjectAvailability_PROJECT_AVAILABILITY_INACCESSIBLE {
			resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_SERVER_WORKSPACE_SELECTION
			return resp, nil
		}
		resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_LOCAL_UNBOUND
		return resp, nil
	case projectpb.WorkspaceBindingPlanMode_WORKSPACE_BINDING_PLAN_MODE_HEADLESS:
		if resolved.PathAvailability == projectpb.ProjectAvailability_PROJECT_AVAILABILITY_AVAILABLE {
			resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_LOCAL_UNBOUND
			return resp, nil
		}
		workspace, found, err := s.selectSingleAvailableWorkspace(ctx)
		if err != nil {
			return nil, err
		}
		if !found {
			resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_HEADLESS_REMOTE_AMBIGUOUS
			return resp, nil
		}
		resp.Kind = projectpb.WorkspaceBindingPlanKind_WORKSPACE_BINDING_PLAN_KIND_HEADLESS_REMOTE_SELECTED
		resp.Workspace = workspace
		return resp, nil
	default:
		return nil, errors.New("mode must be interactive or headless")
	}
}

func (s *Service) CreateProject(ctx context.Context, req *projectpb.CreateProjectRequest) (*projectpb.CreateProjectSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.CreateProjectSuccess, error) {
		return s.createProject(scope.Context(), req)
	})
}

func (s *Service) createProject(ctx context.Context, req *projectpb.CreateProjectRequest) (*projectpb.CreateProjectSuccess, error) {
	binding, err := s.metadata.CreateProjectForWorkspaceWithKey(ctx, req.WorkspaceRoot, req.DisplayName, req.GetProjectKey())
	if err != nil {
		return nil, projectMutationStorageError(err, req.GetProjectKey())
	}
	generated, err := projectMutationBindingToGenerated(binding)
	if err != nil {
		return nil, err
	}
	return &projectpb.CreateProjectSuccess{Binding: generated}, nil
}

func (s *Service) UpdateProject(ctx context.Context, req *projectpb.UpdateProjectRequest) (*projectpb.UpdateProjectSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.UpdateProjectSuccess, error) {
		return s.updateProject(scope.Context(), req)
	})
}

func (s *Service) updateProject(ctx context.Context, req *projectpb.UpdateProjectRequest) (*projectpb.UpdateProjectSuccess, error) {
	if err := s.metadata.UpdateProjectMetadata(ctx, req.ProjectId, req.DisplayName, req.GetProjectKey()); err != nil {
		return nil, projectMutationStorageError(err, req.GetProjectKey())
	}
	return &projectpb.UpdateProjectSuccess{}, nil
}

func (s *Service) GetProjectEdit(ctx context.Context, req *projectpb.ProjectEditGetRequest) (*projectpb.GetProjectEditSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	project, err := s.metadata.GetProjectEditMetadata(ctx, req.ProjectId)
	if err != nil {
		return nil, err
	}
	return &projectpb.GetProjectEditSuccess{
		ProjectId:   project.ProjectID,
		ProjectKey:  project.ProjectKey,
		DisplayName: project.DisplayName,
	}, nil
}

func (s *Service) DeleteProject(ctx context.Context, req *projectpb.DeleteProjectRequest) (*projectpb.DeleteProjectSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.DeleteProjectSuccess, error) {
		return s.deleteProject(scope.Context(), req)
	})
}

func (s *Service) deleteProject(ctx context.Context, req *projectpb.DeleteProjectRequest) (*projectpb.DeleteProjectSuccess, error) {
	projectID := strings.TrimSpace(req.ProjectId)
	if s.taskMutations == nil || s.workflowExecution == nil {
		return nil, errors.New("workflow execution is required for project deletion")
	}
	taskIDs, err := s.metadata.ListProjectTaskIDs(ctx, projectID)
	if err != nil {
		return nil, err
	}

	deleteProject := func(ctx context.Context) ([]serverapi.ProjectDeleteBlocker, error) {
		for _, taskID := range taskIDs {
			if err := s.workflowExecution.EnsureTaskQuiescent(workflow.TaskID(taskID)); err != nil {
				return nil, err
			}
		}
		if s.workflowStore == nil {
			return nil, errors.New("workflow store is required for project deletion")
		}
		sessionArtifacts, err := s.metadata.ListProjectSessionArtifacts(ctx, projectID)
		if err != nil {
			return nil, err
		}
		sessionIDs := make([]string, 0, len(sessionArtifacts))
		for _, artifact := range sessionArtifacts {
			sessionIDs = append(sessionIDs, artifact.SessionID)
		}
		runtimeBlockers, release, err := withRuntimeBlockers(
			ctx,
			sessionIDs,
			s.projectActiveSessionBlockers,
			s.blockSessionStarts,
		)
		if release != nil {
			defer release()
		}
		if err != nil || len(runtimeBlockers) > 0 {
			return runtimeBlockers, err
		}
		currentTaskIDs, err := s.metadata.ListProjectTaskIDs(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if !metadata.StringSetsEqual(taskIDs, currentTaskIDs) {
			return nil, workflowstore.ErrProjectDeletePreparationInvalidated
		}
		persistenceRoot := s.metadata.PersistenceRoot()
		projectSessionsRoot := filepath.Join(persistenceRoot, "projects", projectID, "sessions")
		var otherSessionDirs []string
		for _, artifact := range sessionArtifacts {
			if filepath.Base(artifact.SessionDir) != artifact.SessionID {
				return nil, fmt.Errorf("invalid artifact directory for session %q", artifact.SessionID)
			}
			if filepath.Dir(artifact.SessionDir) != projectSessionsRoot {
				otherSessionDirs = append(otherSessionDirs, artifact.SessionDir)
			}
		}
		blockers, err := s.workflowStore.DeleteProject(ctx, workflowstore.ProjectDeleteRequest{
			ProjectID:          projectID,
			ExpectedSessionIDs: sessionIDs,
		})
		if err != nil || len(blockers) > 0 {
			return blockers, err
		}
		if err := deleteProjectSessionArtifacts(persistenceRoot, projectID, otherSessionDirs...); err != nil {
			return nil, fmt.Errorf("project %q was deleted, but session artifact cleanup failed: %w", projectID, err)
		}
		return nil, nil
	}
	workflowTaskIDs := make([]workflow.TaskID, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		workflowTaskIDs = append(workflowTaskIDs, workflow.TaskID(taskID))
	}
	var blockers []serverapi.ProjectDeleteBlocker
	err = s.taskMutations.RunMany(ctx, workflowTaskIDs, func(ctx context.Context) error {
		var runErr error
		blockers, runErr = deleteProject(ctx)
		return runErr
	})
	if err != nil {
		return nil, err
	}
	generatedBlockers := make([]*projectpb.ProjectDeleteBlocker, 0, len(blockers))
	for _, blocker := range blockers {
		count, conversionErr := nonNegativeInt32(blocker.Count, "project delete blocker count")
		if conversionErr != nil {
			return nil, conversionErr
		}
		generatedBlockers = append(generatedBlockers, &projectpb.ProjectDeleteBlocker{Code: blocker.Code, Count: count})
	}
	if len(blockers) > 0 {
		return &projectpb.DeleteProjectSuccess{ProjectId: projectID, Blockers: generatedBlockers}, nil
	}
	return &projectpb.DeleteProjectSuccess{ProjectId: projectID, Deleted: true}, nil
}

func (s *Service) blockSessionStarts(ctx context.Context, sessionIDs []string) (func(), error) {
	if s == nil || s.runtimeAuthority == nil {
		return func() {}, nil
	}
	ids, err := sessionruntime.ParseSessionIDs(sessionIDs)
	if err != nil || len(ids) == 0 {
		return func() {}, err
	}
	release, err := s.runtimeAuthority.BlockSessionStarts(ctx, ids, sessionruntime.SessionStartBlockMaintenance)
	if err != nil {
		return nil, err
	}
	return func() {
		if err := release.Close(context.Background()); err != nil {
			panic(fmt.Sprintf("release project session start block: %v", err))
		}
	}, nil
}

func withRuntimeBlockers[T any](
	ctx context.Context,
	sessionIDs []string,
	check func(context.Context, []string) ([]T, error),
	block func(context.Context, []string) (func(), error),
) ([]T, func(), error) {
	blockers, err := check(ctx, sessionIDs)
	if err != nil || len(blockers) > 0 {
		return blockers, nil, err
	}
	release, err := block(ctx, sessionIDs)
	if err != nil {
		return nil, nil, err
	}
	blockers, err = check(ctx, sessionIDs)
	if err != nil {
		release()
		return nil, nil, err
	}
	return blockers, release, nil
}

func (s *Service) projectActiveSessionBlockers(ctx context.Context, sessionIDs []string) ([]serverapi.ProjectDeleteBlocker, error) {
	count, err := s.countBlockingRuntimeActivity(ctx, sessionIDs)
	if err != nil || count == 0 {
		return nil, err
	}
	return []serverapi.ProjectDeleteBlocker{{
		Code:  "active_sessions",
		Count: count,
	}}, nil
}

func (s *Service) workspaceActiveSessionBlockers(ctx context.Context, sessionIDs []string) ([]serverapi.ProjectWorkspaceUnlinkBlocker, error) {
	count, err := s.countBlockingRuntimeActivity(ctx, sessionIDs)
	if err != nil || count == 0 {
		return nil, err
	}
	return []serverapi.ProjectWorkspaceUnlinkBlocker{{
		Code:  "active_sessions",
		Count: count,
	}}, nil
}

func (s *Service) countBlockingRuntimeActivity(ctx context.Context, sessionIDs []string) (int, error) {
	if s == nil || s.runtimeAuthority == nil {
		return 0, nil
	}
	if err := context.Cause(ctx); err != nil {
		return 0, err
	}
	ids, err := sessionruntime.ParseSessionIDs(sessionIDs)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, id := range ids {
		active, err := s.runtimeAuthority.HasBlockingRuntimeActivity(ctx, id.String())
		if err != nil {
			return 0, err
		}
		if active {
			count++
		}
	}
	return count, nil
}

func deleteProjectSessionArtifacts(persistenceRoot string, projectID string, otherSessionDirs ...string) error {
	root, err := persistenceRootPath(persistenceRoot)
	if err != nil {
		return err
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" || projectID == "." || projectID == ".." || filepath.Base(projectID) != projectID {
		return fmt.Errorf("invalid project id %q", projectID)
	}
	dirs := append(otherSessionDirs, filepath.Join(persistenceRoot, "projects", projectID, "sessions"))
	for _, dir := range dirs {
		rel, err := filepath.Rel(persistenceRoot, dir)
		if err != nil {
			return err
		}
		target := filepath.Join(root, rel)
		if err := rejectSymlinkComponents(root, target); err != nil {
			return fmt.Errorf("validate project session artifacts: %w", err)
		}
		if err := os.RemoveAll(target); err != nil {
			return fmt.Errorf("remove project session artifacts: %w", err)
		}
	}
	return nil
}

func persistenceRootPath(persistenceRoot string) (string, error) {
	root, err := filepath.Abs(filepath.Clean(persistenceRoot))
	if err != nil {
		return "", fmt.Errorf("resolve persistence root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve persistence root symlinks: %w", err)
	}
	return root, nil
}

func rejectSymlinkComponents(root string, target string) error {
	relative, err := filepath.Rel(root, target)
	if err != nil {
		return fmt.Errorf("resolve path containment: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return ErrSessionArtifactEscapesRoot
	}
	current := root
	for _, component := range strings.Split(relative, string(filepath.Separator)) {
		if component == "." {
			continue
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect path component %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ErrSessionArtifactEscapesRoot
		}
	}
	return nil
}

func (s *Service) selectSingleAvailableWorkspace(ctx context.Context) (*projectpb.SelectedProjectWorkspace, bool, error) {
	projects, err := s.metadata.Queries().ListProjectKeyRows(ctx)
	if err != nil {
		return nil, false, err
	}
	var selection *projectpb.SelectedProjectWorkspace
	for _, project := range projects {
		if strings.TrimSpace(project.ID) == "" {
			return nil, false, errors.New("project id is required")
		}
		offset := 0
		for {
			page, err := s.metadata.ListProjectWorkspaceCatalogPage(ctx, project.ID, offset, metadata.MaxProjectWorkspacePageSize)
			if err != nil {
				return nil, false, err
			}
			for _, workspace := range page.Workspaces {
				info, err := os.Stat(workspace.CanonicalRoot)
				if err != nil || !info.IsDir() {
					continue
				}
				if selection != nil {
					return nil, false, nil
				}
				selection = &projectpb.SelectedProjectWorkspace{ProjectId: project.ID, WorkspaceId: workspace.WorkspaceID}
			}
			if page.NextOffset == nil {
				break
			}
			offset = *page.NextOffset
		}
	}
	return selection, selection != nil, nil
}

func (s *Service) ListProjectWorkspaces(ctx context.Context, req *projectpb.ProjectWorkspaceListRequest) (*projectpb.ListProjectWorkspacesSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	page, err := s.metadata.ListProjectWorkspaceCatalogPage(ctx, req.ProjectId, int(req.Offset), int(req.Limit))
	if err != nil {
		return nil, err
	}
	response := &projectpb.ListProjectWorkspacesSuccess{
		ProjectId:  req.ProjectId,
		Offset:     req.Offset,
		Workspaces: make([]*projectpb.ProjectWorkspaceCatalogSummary, 0, len(page.Workspaces)),
	}
	for _, workspace := range page.Workspaces {
		response.Workspaces = append(response.Workspaces, projectWorkspaceCatalogRowToGenerated(workspace))
	}
	if page.NextOffset != nil {
		nextOffset, err := nonNegativeInt32(*page.NextOffset, "project workspace next offset")
		if err != nil {
			return nil, err
		}
		response.NextOffset = &nextOffset
	}
	return response, nil
}

func (s *Service) GetProjectWorkspace(ctx context.Context, req *projectpb.GetProjectWorkspaceRequest) (*projectpb.GetProjectWorkspaceSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	selector := projectWorkspaceGetSelectorFromGenerated(req)
	workspace, err := s.metadata.GetProjectWorkspaceCatalogRow(ctx, req.ProjectId, selector)
	if errors.Is(err, serverapi.ErrWorkspaceNotRegistered) {
		return &projectpb.GetProjectWorkspaceSuccess{
			ProjectId: req.ProjectId,
			Result:    projectpb.ProjectWorkspaceGetResult_PROJECT_WORKSPACE_GET_RESULT_NOT_ATTACHED,
		}, nil
	}
	if err != nil {
		return nil, err
	}
	return &projectpb.GetProjectWorkspaceSuccess{
		ProjectId: req.ProjectId,
		Result:    projectpb.ProjectWorkspaceGetResult_PROJECT_WORKSPACE_GET_RESULT_ATTACHED,
		Workspace: projectWorkspaceCatalogRowToGenerated(workspace),
	}, nil
}

func (s *Service) AttachWorkspaceToProject(ctx context.Context, req *projectpb.AttachWorkspaceRequest) (*projectpb.AttachWorkspaceSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.AttachWorkspaceSuccess, error) {
		return s.attachWorkspaceToProject(scope.Context(), req)
	})
}

func (s *Service) attachWorkspaceToProject(ctx context.Context, req *projectpb.AttachWorkspaceRequest) (*projectpb.AttachWorkspaceSuccess, error) {
	result, err := s.metadata.AttachWorkspaceToProjectWithResult(ctx, req.ProjectId, req.WorkspaceRoot)
	if err != nil {
		return nil, projectMutationStorageError(err, "")
	}
	outcome := projectpb.ProjectWorkspaceAttachOutcome_PROJECT_WORKSPACE_ATTACH_OUTCOME_ALREADY_ATTACHED
	if result.Attached {
		outcome = projectpb.ProjectWorkspaceAttachOutcome_PROJECT_WORKSPACE_ATTACH_OUTCOME_ATTACHED
	}
	binding, err := projectMutationBindingToGenerated(result.Binding)
	if err != nil {
		return nil, err
	}
	return &projectpb.AttachWorkspaceSuccess{Binding: binding, Outcome: outcome}, nil
}

func (s *Service) RebindWorkspace(ctx context.Context, req *projectpb.RebindWorkspaceRequest) (*projectpb.RebindWorkspaceSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	return operation.Run(ctx, s.operations, func(scope operation.OperationScope) (*projectpb.RebindWorkspaceSuccess, error) {
		return s.rebindWorkspace(scope.Context(), req)
	})
}

func (s *Service) rebindWorkspace(ctx context.Context, req *projectpb.RebindWorkspaceRequest) (*projectpb.RebindWorkspaceSuccess, error) {
	prepared, err := s.metadata.PrepareWorkspaceRebind(ctx, req.OldWorkspaceRoot)
	if err != nil {
		return nil, projectMutationStorageError(err, "")
	}
	binding, err := s.metadata.RebindWorkspaceWithExpectedBinding(
		ctx,
		req.OldWorkspaceRoot,
		req.NewWorkspaceRoot,
		prepared.ProjectID,
		prepared.WorkspaceID,
	)
	if err != nil {
		return nil, projectMutationStorageError(err, "")
	}
	generated, err := projectMutationBindingToGenerated(binding)
	if err != nil {
		return nil, err
	}
	return &projectpb.RebindWorkspaceSuccess{Binding: generated}, nil
}

func projectMutationStorageError(err error, projectKey string) error {
	switch {
	case errors.Is(err, metadata.ErrProjectKeyAlreadyInUse):
		return serverapi.ProjectKeyConflictError{ProjectKey: strings.TrimSpace(projectKey)}
	case errors.Is(err, metadata.ErrWorkspaceAlreadyBound):
		return errors.Join(serverapi.ErrWorkspaceAlreadyBound, err)
	case errors.Is(err, metadata.ErrWorkspacePathMissing):
		return errors.Join(serverapi.ErrWorkspacePathMissing, err)
	default:
		return err
	}
}

func (s *Service) ListSessionPage(ctx context.Context, req *projectpb.SessionPageRequest) (*projectpb.SessionPageSuccess, error) {
	if s == nil {
		return nil, errors.New("project service is required")
	}
	if s.sessionCatalogRuntime == nil {
		return nil, errors.New("session catalog runtime is required")
	}
	category := protoapi.SessionCategoryFromProto(req.Category)
	offset := 0
	if req.Offset != nil {
		offset = int(*req.Offset)
	}
	limit := metadata.MaxSessionPageSize
	if req.Limit != nil {
		limit = int(*req.Limit)
	}
	page, err := s.metadata.ListSessionPage(ctx, req.ProjectId, category, offset, limit)
	if err != nil {
		return nil, err
	}
	return sessionPageToGenerated(page, s.sessionCatalogRuntime)
}

func availabilityForProjectPath(path string) string {
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return string(clientui.ProjectAvailabilityMissing)
		}
		return string(clientui.ProjectAvailabilityInaccessible)
	}
	return string(clientui.ProjectAvailabilityAvailable)
}

var _ servicecontract.ProjectViewService = (*Service)(nil)
