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
		d := workflowfile.Definition{
			ID: runtimeids.NewWorkflowID(), Revision: 1, Name: strings.TrimSpace(req.Name),
			Nodes: workflowfile.Keyed[workflowfile.Node]{},
		}
		for _, node := range workflow.StarterNodes() {
			d.Nodes[workflowfile.Key(node.Key)] = workflowfile.Node{Kind: node.Kind, Name: &node.Name}
		}
		raw, doc, err := d.Encode()
		if err != nil {
			return nil, err
		}
		return s.installNewWorkflowFile(owned, req.Destination, settings, raw, doc, nil, project)
	})
}

func (s *Service) SaveWorkflowFileCopy(ctx context.Context, req *pb.FileCopyRequest, settings chatcontext.FixedRootWorkspaceResolver) (*pb.FileSaveResponse, error) {
	return observeTaskOperation(ctx, s.currentNodeExecution, func(owned context.Context) (*pb.FileSaveResponse, error) {
		draft, err := prepareFileEdit(req.Edit)
		if err != nil {
			return invalidFileDraft(err), nil
		}
		draft.next.ID, draft.next.Revision = runtimeids.NewWorkflowID(), 1
		raw, doc, evidence, err := draft.base.Render(draft.next, draft.edits, nil)
		if err != nil {
			return invalidFileDraft(err), nil
		}
		return s.installNewWorkflowFile(owned, req.Destination, settings, raw, doc, evidence, nil)
	})
}

func (s *Service) installNewWorkflowFile(ctx context.Context, destination *pb.FileSelection, settings chatcontext.FixedRootWorkspaceResolver, raw []byte, doc *workflowfile.Document, evidence *workflowfile.SavedEdit, project *string) (*pb.FileSaveResponse, error) {
	path, workspaceID, err := s.workflowFilePath(ctx, destination.Path, destination.WorkspaceId, project)
	if err != nil {
		return nil, err
	}
	path, err = resolveWorkflowFilePath(path, config.ResolveExistingAncestorRealPath)
	if err != nil {
		return nil, err
	}
	f := WorkflowFileSelection{WorkspaceID: workspaceID, Document: doc, Base: &pb.FileDraftBase{AuthoredBytes: raw}, Source: &pb.FileSourceStatus{Path: path}}
	root, err := s.inspectWorkflowFile(ctx, f)
	if err != nil {
		return nil, err
	}
	result := &pb.FileSaveResponse{Source: f.Source}
	if f.Source.Outcome == pb.FileSourceOutcome_FILE_SOURCE_OUTCOME_IDENTITY_CONFLICT {
		result.Outcome = pb.FileSaveOutcome_FILE_SAVE_OUTCOME_SOURCE_ERROR
		return result, nil
	}
	opts := workflowFileApplyOptions{project: project, saved: evidence}
	return result, s.saveFileCandidate(ctx, result, f, root, settings, nil, opts, nil)
}
