package workflowsvc

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"core/server/chatcontext"
	"core/server/workflow"
	"core/server/workflowfile"
	"core/server/workflowstore"
	"core/shared/config"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
)

func (s *Service) WorkflowCreateDirectory(ctx context.Context, projectID *string) (string, error) {
	return s.workflowDirectory(ctx, projectID, nil)
}

func (s *Service) SuggestWorkflowCopyPath(ctx context.Context, path string) (string, error) {
	path, err := config.ResolveExistingAncestorRealPath(path)
	if err != nil {
		return "", err
	}
	dir, name := filepath.Split(path)
	for n := 1; ; n++ {
		candidate := filepath.Join(dir, workflowfile.NumberedFilename(name, n))
		if _, err := os.Lstat(candidate); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		claimed, err := s.metadata.WorkflowSourcePathClaimed(ctx, candidate)
		if err != nil || !claimed {
			return candidate, err
		}
	}
}

func (s *Service) CreateWorkflowFile(ctx context.Context, req *pb.FileCreateRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileSaveResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileSaveResponse, error) {
		project := req.ProjectId
		if project != nil {
			project = new(strings.TrimSpace(*project))
		}
		path, workspace, err := s.workflowFilePath(owned, req.Destination.Path, req.Destination.WorkspaceId, project)
		if err != nil {
			return nil, err
		}
		d := workflowfile.Document{Definition: workflowfile.Definition{
			ID: runtimeids.NewWorkflowID(), Revision: 1, Name: strings.TrimSpace(req.Name),
			Nodes: workflowfile.Keyed[workflowfile.Node]{},
		}}
		for _, node := range workflow.StarterNodes() {
			d.Nodes[workflowfile.Key(node.Key)] = workflowfile.Node{Kind: node.Kind, Name: &node.Name}
		}
		prepared, err := d.Prepare(d.Definition, workflowfile.Renames{})
		if err != nil {
			return nil, err
		}
		raw, doc, _, err := prepared.Finalize(d.ID, d.Revision, nil)
		if err != nil {
			return nil, err
		}
		return s.installNewWorkflowFile(owned, path, workspace, settings, raw, doc, nil, project)
	})
}

func (s *Service) SaveWorkflowFileCopy(ctx context.Context, req *pb.FileCopyRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileSaveResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileSaveResponse, error) {
		_, draft, err := prepareFileEdit(req.Edit)
		if err != nil {
			return invalidFileDraft(err), nil
		}
		raw, doc, evidence, err := draft.Finalize(runtimeids.NewWorkflowID(), 1, nil)
		if err != nil {
			return invalidFileDraft(err), nil
		}
		path, workspace, err := s.workflowFilePath(owned, req.Destination.Path, req.Destination.WorkspaceId, nil)
		if err != nil {
			return nil, err
		}
		return s.installNewWorkflowFile(owned, path, workspace, settings, raw, doc, evidence, nil)
	})
}

func (s *Service) installNewWorkflowFile(ctx context.Context, path string, workspaceID *string, settings chatcontext.FixedRootWorkspaceResolver, raw []byte, doc *workflowfile.Document, evidence *workflowfile.SavedEdit, project *string) (*pb.FileSaveResponse, error) {
	path, err := resolveWorkflowFilePath(path, config.ResolveExistingAncestorRealPath)
	if err != nil {
		return nil, err
	}
	f := WorkflowFileSelection{WorkspaceID: workspaceID, Document: doc, Base: fileBase(raw), Source: workflowstore.FileSourceStatus{Path: path}}
	status, root, err := s.inspectWorkflowFile(ctx, f)
	if err != nil {
		return nil, err
	}
	result := &pb.FileSaveResponse{Source: workflowFileSource(&status)}
	if status.Outcome == workflowstore.FileSourceIdentityConflict {
		result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR
		return result, nil
	}
	opts := workflowFileApplyOptions{project: project, saved: evidence}
	return result, s.saveFileCandidate(ctx, result, f, root, settings, nil, opts, nil)
}
