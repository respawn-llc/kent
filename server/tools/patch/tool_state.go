package patch

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"

	"core/server/tools"
	patchformat "core/shared/transcriptmodel/patchformat"
)

type applyState struct {
	tool          *Tool
	ctx           context.Context
	state         map[string]*patchFileState
	deleteTargets map[string]wholeFileDeletionTarget
	accessCall    *tools.FileAccessCall
}

type wholeFileDeletionTarget []patchformat.WholeFileDeletionOperationID

func newApplyState(tool *Tool, ctx context.Context) *applyState {
	return &applyState{
		tool:          tool,
		ctx:           ctx,
		state:         map[string]*patchFileState{},
		deleteTargets: map[string]wholeFileDeletionTarget{},
	}
}

func hasAncestor[T any](paths map[string]T, path string) bool {
	for parent := filepath.Dir(path); parent != path; parent = filepath.Dir(path) {
		if _, ok := paths[parent]; ok {
			return true
		}
		path = parent
	}
	return false
}

func documentPaths(doc patchformat.Document) iter.Seq2[string, bool] {
	return func(yield func(path string, mustExist bool) bool) {
		for _, hunk := range doc.Hunks {
			switch op := hunk.(type) {
			case patchformat.AddFile:
				if !yield(op.Path, false) {
					return
				}
			case patchformat.DeleteFile:
				if !yield(op.Path, true) {
					return
				}
			case patchformat.UpdateFile:
				if !yield(op.Path, false) {
					return
				}
				if strings.TrimSpace(op.MoveTo) != "" && !yield(op.MoveTo, false) {
					return
				}
			}
		}
	}
}

func (s *applyState) lockDocumentPaths(doc patchformat.Document) (func(), error) {
	targets := make([]tools.FileAccessTarget, 0, len(doc.Hunks))
	for raw, mustExist := range documentPaths(doc) {
		resolved, err := s.tool.resolvePathTarget(raw, false)
		if err != nil {
			return nil, err
		}
		outcome := s.tool.fileAccess.CheckMutationTarget(raw, resolved)
		if outcome.Kind != tools.FileAccessTargetAccepted {
			return nil, fileAccessFailure(outcome)
		}
		if mustExist {
			resolved, err = s.tool.resolvePathTarget(raw, true)
			if err != nil {
				return nil, err
			}
		}
		targets = append(targets, tools.FileAccessTarget{RequestedPath: raw, ResolvedPath: resolved})
	}
	call, outcome := s.tool.fileAccess.PrepareCall(s.ctx, targets)
	if !outcome.IsAllowed() {
		return nil, fileAccessFailure(outcome)
	}
	s.accessCall = call

	paths := make([]string, 0, len(targets))
	for raw, mustExist := range documentPaths(doc) {
		current, err := s.tool.resolvePath(raw, mustExist, call)
		if err != nil {
			return nil, err
		}
		paths = append(paths, current)
	}
	return tools.LockFileAccessPaths(paths), nil
}

func (s *applyState) getState(path, resolved string) (*patchFileState, error) {
	if existing, ok := s.state[resolved]; ok {
		return existing, nil
	}
	snapshot, err := captureSnapshot(resolved)
	if err != nil {
		return nil, internalFailure(path, fmt.Sprintf("read file failed: %v", err))
	}
	if !snapshot.Exists {
		return nil, targetMissingFailure(path, "cannot update a file that does not exist")
	}
	fileState := &patchFileState{
		Mode: snapshot.Mode, NewPath: resolved, Original: resolved,
		Content: splitLines(string(snapshot.Data)),
	}
	s.state[resolved] = fileState
	return fileState, nil
}

func (s *applyState) addFile(op patchformat.AddFile) error {
	target, err := s.tool.resolvePath(op.Path, false, s.accessCall)
	if err != nil {
		return err
	}
	if _, exists := s.state[target]; exists {
		return targetExistsFailure(op.Path, "patch already referenced this path earlier in the same patch")
	}
	_, allowReplacement := s.deleteTargets[target]
	allowBlockedAncestor := hasAncestor(s.deleteTargets, target)
	if _, err := os.Stat(target); err == nil {
		if !allowReplacement {
			return targetExistsFailure(op.Path, "cannot add a file over an existing path")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		if !allowReplacement && !allowBlockedAncestor {
			return internalFailure(op.Path, fmt.Sprintf("stat add target failed: %v", err))
		}
	}
	s.state[target] = &patchFileState{
		Content:  append([]string(nil), op.Content...),
		Mode:     0o644,
		NewPath:  target,
		Original: target,
	}
	return nil
}

func (s *applyState) deleteFile(
	op patchformat.DeleteFile,
	operationID patchformat.WholeFileDeletionOperationID,
) error {
	target, err := s.tool.resolvePath(op.Path, true, s.accessCall)
	if err != nil {
		return err
	}
	if _, exists := s.state[target]; exists {
		return malformedFailure(fmt.Sprintf("delete target already referenced: %s", op.Path))
	}
	snapshot, err := captureSnapshot(target)
	if err != nil {
		return internalFailure(op.Path, fmt.Sprintf("stat delete target failed: %v", err))
	}
	if !snapshot.Exists {
		return targetMissingFailure(op.Path, "cannot delete a file that does not exist")
	}
	s.deleteTargets[target] = append(s.deleteTargets[target], operationID)
	return nil
}

func (s *applyState) updateFile(op patchformat.UpdateFile) error {
	resolved, err := s.tool.resolvePath(op.Path, false, s.accessCall)
	if err != nil {
		return err
	}
	if _, ok := s.deleteTargets[resolved]; ok {
		return malformedFailure(fmt.Sprintf("update target already marked for deletion: %s", op.Path))
	}
	fileState, err := s.getState(op.Path, resolved)
	if err != nil {
		return err
	}
	updated, err := applyEdit(fileState.Content, op.Changes)
	if err != nil {
		return attachFailurePath(err, op.Path)
	}
	fileState.Content = updated
	if strings.TrimSpace(op.MoveTo) == "" {
		return nil
	}
	moveTarget, err := s.tool.resolvePath(op.MoveTo, false, s.accessCall)
	if err != nil {
		return err
	}
	if moveTarget == fileState.Original {
		return nil
	}
	if _, ok := s.state[moveTarget]; ok {
		return targetExistsFailure(op.MoveTo, "patch already referenced the move destination earlier in the same patch")
	}
	_, allowReplacement := s.deleteTargets[moveTarget]
	allowBlockedAncestor := hasAncestor(s.deleteTargets, moveTarget)
	if _, err := os.Stat(moveTarget); err == nil {
		if !allowReplacement {
			return targetExistsFailure(op.MoveTo, "cannot move onto an existing path")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		if !allowReplacement && !allowBlockedAncestor {
			return internalFailure(op.MoveTo, fmt.Sprintf("stat move target failed: %v", err))
		}
	}
	delete(s.state, fileState.NewPath)
	fileState.NewPath = moveTarget
	s.state[moveTarget] = fileState
	return nil
}

func (s *applyState) prepareCommitStates() ([]*patchFileState, error) {
	states := sortedCommitStates(s.state)
	for _, file := range states {
		if hasAncestor(s.state, file.NewPath) {
			return nil, malformedFailure(fmt.Sprintf("another output file is a parent of %s", file.NewPath))
		}
	}
	for _, fileState := range states {
		if err := revalidateCommitPath(s.tool, fileState.NewPath); err != nil {
			cleanupStagedFiles(states)
			return nil, err
		}
		text := strings.Join(fileState.Content, "\n")
		if len(fileState.Content) > 0 && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		staged, err := createStagedFile(fileState.NewPath, []byte(text), fileState.Mode)
		if err != nil {
			cleanupStagedFiles(states)
			return nil, internalFailure(fileState.NewPath, fmt.Sprintf("stage write failed: %v", err))
		}
		fileState.StagedPath = staged
	}
	return states, nil
}
