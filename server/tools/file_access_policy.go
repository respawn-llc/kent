package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"core/shared/clientui"
	"core/shared/config"
)

type FileAccessMode uint8

const (
	FileAccessRead FileAccessMode = iota + 1
	FileAccessMutation
)

type FileAccessRequest struct {
	RequestedPath    string
	ResolvedPath     string
	WorkingDirectory string
}

type FileAccessTarget = clientui.FileAccessTarget

type FileAccessApprovalRequest struct {
	WorkingDirectory string
	Targets          []FileAccessTarget
}

type FileAccessApprovalKind uint8

const (
	FileAccessApprovalDeny FileAccessApprovalKind = iota + 1
	FileAccessApprovalAllowOnce
	FileAccessApprovalAllowSession
	FileAccessApprovalSessionCached
)

type FileAccessApproval struct {
	Kind       FileAccessApprovalKind
	Commentary *string
}

type FileAccessApprover interface {
	SessionAllowed() bool
	Approve(context.Context, FileAccessApprovalRequest) (FileAccessApproval, error)
}

type FileAccessOutcomeKind uint8

const (
	FileAccessTargetAccepted FileAccessOutcomeKind = iota + 1
	FileAccessAllowed
	FileAccessDeniedOutsideWorkspace
	FileAccessDeniedByUser
	FileAccessDeniedByPathPolicy
	FileAccessDeniedForeignManagedWorktree
	FileAccessApprovalFailed
	FileAccessPolicyFailed
)

type FileAccessReason string

const (
	FileAccessReasonTrustedRoot     FileAccessReason = "trusted_root"
	FileAccessReasonTemporaryAllow  FileAccessReason = "temporary_allow"
	FileAccessReasonCacheAllow      FileAccessReason = "cache_allow"
	FileAccessReasonConfiguredAllow FileAccessReason = "configured_allow"
	FileAccessReasonCallAllow       FileAccessReason = "call_allow"
	FileAccessReasonAllowOnce       FileAccessReason = "allow_once"
	FileAccessReasonAllowSession    FileAccessReason = "allow_session"
	FileAccessReasonSessionAllow    FileAccessReason = "session_allow"
)

type FileAccessOutcome struct {
	Kind       FileAccessOutcomeKind
	Request    FileAccessRequest
	Reason     FileAccessReason
	PathDeny   *PathDenyMatch
	Commentary *string
	Cause      error
}

func (o FileAccessOutcome) IsAllowed() bool {
	return o.Kind == FileAccessAllowed
}

type FilesystemRoot struct {
	LexicalPath string
	RealPath    string
	Info        os.FileInfo
}

type FileAccessScope struct {
	WorkingDirectory    FilesystemRoot
	ExecutionTargetRoot FilesystemRoot
	ProjectID           string
}

func ValidateFileAccessScope(scope FileAccessScope) error {
	if strings.TrimSpace(scope.WorkingDirectory.LexicalPath) == "" ||
		strings.TrimSpace(scope.WorkingDirectory.RealPath) == "" ||
		strings.TrimSpace(scope.ExecutionTargetRoot.LexicalPath) == "" ||
		strings.TrimSpace(scope.ExecutionTargetRoot.RealPath) == "" {
		return errors.New("file access scope requires working and execution target roots")
	}
	return nil
}

func (s FileAccessScope) Clone() FileAccessScope {
	return s
}

type FilesystemContext struct {
	Access          FileAccessScope
	ManagedWorktree *ManagedWorktreePathContext
}

func (c FilesystemContext) Clone() FilesystemContext {
	return FilesystemContext{Access: c.Access.Clone(), ManagedWorktree: c.ManagedWorktree}
}

func (c FilesystemContext) Equal(other FilesystemContext) bool {
	if !sameFilesystemRoot(c.Access.WorkingDirectory, other.Access.WorkingDirectory) ||
		!sameFilesystemRoot(c.Access.ExecutionTargetRoot, other.Access.ExecutionTargetRoot) ||
		c.Access.ProjectID != other.Access.ProjectID ||
		!c.ManagedWorktree.Equal(other.ManagedWorktree) {
		return false
	}
	return true
}

func sameFilesystemRoot(left, right FilesystemRoot) bool {
	if left.LexicalPath != right.LexicalPath || left.RealPath != right.RealPath {
		return false
	}
	if left.Info == nil || right.Info == nil {
		return left.Info == nil && right.Info == nil
	}
	return os.SameFile(left.Info, right.Info)
}

type FileAccessPolicy struct {
	permissions           *WorkspacePermissions
	context               FilesystemContext
	mode                  FileAccessMode
	allowOutsideWorkspace bool
	approver              FileAccessApprover
	pathDenyPolicy        PathDenyPolicy
}

type FileAccessPolicyConfig struct {
	Permissions           *WorkspacePermissions
	Context               FilesystemContext
	Mode                  FileAccessMode
	AllowOutsideWorkspace bool
	Approver              FileAccessApprover
	PathDenyPolicy        PathDenyPolicy
}

func NewFileAccessPolicy(config FileAccessPolicyConfig) (*FileAccessPolicy, error) {
	if err := ValidateFileAccessScope(config.Context.Access); err != nil {
		return nil, fmt.Errorf("validate file access scope: %w", err)
	}
	if config.Mode != FileAccessRead && config.Mode != FileAccessMutation {
		return nil, fmt.Errorf("unsupported file access mode %d", config.Mode)
	}
	if config.Mode == FileAccessRead && len(config.PathDenyPolicy.rules) > 0 {
		return nil, errors.New("read file access policy cannot contain mutation path-deny rules")
	}
	return &FileAccessPolicy{
		permissions:           config.Permissions,
		context:               config.Context.Clone(),
		mode:                  config.Mode,
		allowOutsideWorkspace: config.AllowOutsideWorkspace,
		approver:              config.Approver,
		pathDenyPolicy:        config.PathDenyPolicy,
	}, nil
}

type FileAccessCall struct {
	policy            *FileAccessPolicy
	prepared          bool
	approvalPresented bool
	disclosures       map[string]preparedFileAccessTarget
	disclosureOrder   []string
	authorized        map[string]struct{}
}

type preparedFileAccessTarget struct {
	target   FileAccessTarget
	identity string
}

func (p *FileAccessPolicy) BeginCall() *FileAccessCall {
	return &FileAccessCall{
		policy:      p,
		disclosures: make(map[string]preparedFileAccessTarget),
		authorized:  make(map[string]struct{}),
	}
}

func (p *FileAccessPolicy) WorkingDirectory() FilesystemRoot {
	if p == nil {
		return FilesystemRoot{}
	}
	return p.context.Access.WorkingDirectory
}

func (p *FileAccessPolicy) CheckMutationTarget(requestedPath string, resolvedPath string) FileAccessOutcome {
	req := p.request(requestedPath, resolvedPath)
	if p == nil {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: errors.New("file access policy is required")}
	}
	if p.mode != FileAccessMutation {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: errors.New("mutation target check requires mutation file access policy")}
	}
	if p.context.ManagedWorktree != nil && p.context.ManagedWorktree.IsForeignManagedWorktreePath(resolvedPath) {
		return FileAccessOutcome{Kind: FileAccessDeniedForeignManagedWorktree, Request: req}
	}
	match, denied, err := p.pathDenyPolicy.Check(PathDenyCheck{
		RequestedPath:        requestedPath,
		ResolvedPath:         resolvedPath,
		WorkingDirectoryReal: p.context.Access.WorkingDirectory.RealPath,
	})
	if err != nil {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: err}
	}
	if denied {
		matchCopy := match
		return FileAccessOutcome{Kind: FileAccessDeniedByPathPolicy, Request: req, PathDeny: &matchCopy}
	}
	return FileAccessOutcome{Kind: FileAccessTargetAccepted, Request: req}
}

func (p *FileAccessPolicy) ValidateMutationTarget(resolvedPath string) error {
	if p == nil {
		return errors.New("file access policy is required")
	}
	if p.mode != FileAccessMutation {
		return errors.New("mutation target validation requires mutation file access policy")
	}
	if p.context.ManagedWorktree != nil && p.context.ManagedWorktree.IsForeignManagedWorktreePath(resolvedPath) {
		return ErrForeignManagedWorktreeEdit
	}
	return nil
}

func (c *FileAccessCall) Authorize(ctx context.Context, requestedPath string, resolvedPath string) FileAccessOutcome {
	if c == nil || c.policy == nil {
		return FileAccessOutcome{
			Kind:    FileAccessPolicyFailed,
			Request: FileAccessRequest{RequestedPath: requestedPath, ResolvedPath: resolvedPath},
			Cause:   errors.New("file access call is required"),
		}
	}
	if !c.prepared {
		return c.Prepare(ctx, []FileAccessTarget{{
			RequestedPath: requestedPath,
			ResolvedPath:  resolvedPath,
		}})
	}
	return c.authorizePrepared(ctx, requestedPath, resolvedPath)
}

// Prepare freezes the complete path set for one tool call and presents at most
// one Approval for all outside-workspace targets.
func (c *FileAccessCall) Prepare(ctx context.Context, targets []FileAccessTarget) FileAccessOutcome {
	if c == nil || c.policy == nil {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Cause: errors.New("file access call is required")}
	}
	if c.prepared {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Cause: errors.New("file access call is already prepared")}
	}
	if len(targets) == 0 {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Cause: errors.New("file access preparation requires at least one target")}
	}

	p := c.policy
	ordered := make([]FileAccessTarget, 0, len(targets))
	outside := make([]FileAccessTarget, 0, len(targets))
	disclosures := make(map[string]preparedFileAccessTarget, len(targets))
	authorized := make(map[string]struct{}, len(targets))
	var cacheRoots []FilesystemRoot
	cacheRootsLoaded := false
	loadCacheRoots := func() []FilesystemRoot {
		if !cacheRootsLoaded {
			cacheRoots = nativeFileCacheRoots()
			cacheRootsLoaded = true
		}
		return cacheRoots
	}
	for _, target := range targets {
		req := p.request(target.RequestedPath, target.ResolvedPath)
		if strings.TrimSpace(target.RequestedPath) == "" || strings.TrimSpace(target.ResolvedPath) == "" {
			return FileAccessOutcome{
				Kind:    FileAccessPolicyFailed,
				Request: req,
				Cause:   errors.New("file access target requires requested and resolved paths"),
			}
		}
		identity, err := config.ResolveExistingAncestorRealPath(target.ResolvedPath)
		if err != nil {
			return FileAccessOutcome{
				Kind:    FileAccessPolicyFailed,
				Request: req,
				Cause:   fmt.Errorf("resolve file access identity for %q: %w", target.RequestedPath, err),
			}
		}
		if existing, ok := disclosures[target.RequestedPath]; ok {
			if existing.identity != identity {
				return FileAccessOutcome{
					Kind:    FileAccessPolicyFailed,
					Request: req,
					Cause:   fmt.Errorf("file access target %q resolved inconsistently during preparation", target.RequestedPath),
				}
			}
			continue
		}
		if p.mode == FileAccessMutation {
			outcome := p.CheckMutationTarget(target.RequestedPath, target.ResolvedPath)
			if outcome.Kind != FileAccessTargetAccepted {
				return outcome
			}
		}
		prepared := preparedFileAccessTarget{
			target: FileAccessTarget{
				RequestedPath: target.RequestedPath,
				ResolvedPath:  target.ResolvedPath,
			},
			identity: identity,
		}
		disclosures[target.RequestedPath] = prepared
		ordered = append(ordered, prepared.target)

		reason, err := c.authorizationReason(target.ResolvedPath, identity, loadCacheRoots)
		if err != nil {
			return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: p.request(target.RequestedPath, target.ResolvedPath), Cause: err}
		}
		if reason == nil {
			if p.permissions != nil {
				learned, err := p.permissions.Learn(ctx, p.context.Access.ProjectID, target.ResolvedPath)
				if err != nil {
					return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: err}
				}
				if learned {
					authorized[identity] = struct{}{}
					continue
				}
			}
			outside = append(outside, prepared.target)
			continue
		}
		if *reason != FileAccessReasonCacheAllow {
			authorized[identity] = struct{}{}
		}
	}
	c.disclosures = disclosures
	c.authorized = authorized
	c.disclosureOrder = make([]string, 0, len(ordered))
	for _, target := range ordered {
		c.disclosureOrder = append(c.disclosureOrder, target.RequestedPath)
	}
	c.prepared = true

	first := ordered[0]
	if len(outside) == 0 {
		return c.authorizePrepared(ctx, first.RequestedPath, first.ResolvedPath)
	}
	return c.requestApproval(ctx, outside)
}

func (c *FileAccessCall) authorizePrepared(ctx context.Context, requestedPath string, resolvedPath string) FileAccessOutcome {
	p := c.policy
	req := p.request(requestedPath, resolvedPath)
	if p.mode == FileAccessMutation {
		outcome := p.CheckMutationTarget(requestedPath, resolvedPath)
		if outcome.Kind != FileAccessTargetAccepted {
			return outcome
		}
	}
	prepared, ok := c.disclosures[requestedPath]
	if !ok {
		return FileAccessOutcome{
			Kind:    FileAccessPolicyFailed,
			Request: req,
			Cause:   fmt.Errorf("file access target %q was not disclosed before access", requestedPath),
		}
	}
	identity, err := config.ResolveExistingAncestorRealPath(resolvedPath)
	if err != nil {
		return FileAccessOutcome{
			Kind:    FileAccessPolicyFailed,
			Request: req,
			Cause:   fmt.Errorf("resolve file access identity for %q: %w", requestedPath, err),
		}
	}
	if identity != prepared.identity {
		return FileAccessOutcome{
			Kind:    FileAccessPolicyFailed,
			Request: req,
			Cause:   fmt.Errorf("file access target %q changed after approval", requestedPath),
		}
	}
	reason, err := c.authorizationReason(resolvedPath, identity, nativeFileCacheRoots)
	if err != nil {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: err}
	}
	if reason != nil {
		return FileAccessOutcome{Kind: FileAccessAllowed, Request: req, Reason: *reason}
	}
	if _, ok := c.authorized[identity]; ok {
		return FileAccessOutcome{Kind: FileAccessAllowed, Request: req, Reason: FileAccessReasonCallAllow}
	}
	if c.approvalPresented {
		if p.permissions != nil {
			learned, err := p.permissions.Learn(ctx, p.context.Access.ProjectID, resolvedPath)
			if err != nil {
				return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: err}
			}
			if learned {
				return FileAccessOutcome{Kind: FileAccessAllowed, Request: req, Reason: FileAccessReasonTrustedRoot}
			}
		}
		return FileAccessOutcome{Kind: FileAccessDeniedOutsideWorkspace, Request: req}
	}

	outside, err := c.targetsRequiringApproval(ctx)
	if err != nil {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: err}
	}
	if len(outside) > 0 {
		outcome := c.requestApproval(ctx, outside)
		if !outcome.IsAllowed() {
			return outcome
		}
	}
	reason, err = c.authorizationReason(resolvedPath, identity, nativeFileCacheRoots)
	if err != nil {
		return FileAccessOutcome{Kind: FileAccessPolicyFailed, Request: req, Cause: err}
	}
	if reason != nil {
		return FileAccessOutcome{Kind: FileAccessAllowed, Request: req, Reason: *reason}
	}
	if _, ok := c.authorized[identity]; ok {
		return FileAccessOutcome{Kind: FileAccessAllowed, Request: req, Reason: FileAccessReasonCallAllow}
	}
	return FileAccessOutcome{Kind: FileAccessDeniedOutsideWorkspace, Request: req}
}

func (c *FileAccessCall) targetsRequiringApproval(ctx context.Context) ([]FileAccessTarget, error) {
	p := c.policy
	targets := make([]FileAccessTarget, 0, len(c.disclosureOrder))
	var cacheRoots []FilesystemRoot
	cacheRootsLoaded := false
	loadCacheRoots := func() []FilesystemRoot {
		if !cacheRootsLoaded {
			cacheRoots = nativeFileCacheRoots()
			cacheRootsLoaded = true
		}
		return cacheRoots
	}
	for _, requestedPath := range c.disclosureOrder {
		prepared := c.disclosures[requestedPath]
		reason, err := c.authorizationReason(prepared.target.ResolvedPath, prepared.identity, loadCacheRoots)
		if err != nil {
			return nil, fmt.Errorf("recheck file access for %q: %w", requestedPath, err)
		}
		if reason != nil {
			continue
		}
		if _, ok := c.authorized[prepared.identity]; ok {
			continue
		}
		if p.permissions != nil {
			learned, err := p.permissions.Learn(ctx, p.context.Access.ProjectID, prepared.target.ResolvedPath)
			if err != nil {
				return nil, fmt.Errorf("learn workspace access for %q: %w", requestedPath, err)
			}
			if learned {
				continue
			}
		}
		targets = append(targets, prepared.target)
	}
	return targets, nil
}

func (c *FileAccessCall) requestApproval(ctx context.Context, targets []FileAccessTarget) FileAccessOutcome {
	p := c.policy
	first := targets[0]
	req := p.request(first.RequestedPath, first.ResolvedPath)
	if c.approvalPresented {
		return FileAccessOutcome{Kind: FileAccessDeniedOutsideWorkspace, Request: req}
	}
	if p.approver == nil {
		return FileAccessOutcome{Kind: FileAccessDeniedOutsideWorkspace, Request: req}
	}
	c.approvalPresented = true
	approval, err := p.approver.Approve(ctx, p.approvalRequest(targets))
	if err != nil {
		return FileAccessOutcome{Kind: FileAccessApprovalFailed, Request: req, Cause: err}
	}
	switch approval.Kind {
	case FileAccessApprovalAllowOnce, FileAccessApprovalAllowSession, FileAccessApprovalSessionCached:
		for _, target := range targets {
			c.authorized[c.disclosures[target.RequestedPath].identity] = struct{}{}
		}
		reason := FileAccessReasonAllowOnce
		if approval.Kind == FileAccessApprovalAllowSession {
			reason = FileAccessReasonAllowSession
		} else if approval.Kind == FileAccessApprovalSessionCached {
			reason = FileAccessReasonSessionAllow
		}
		return FileAccessOutcome{Kind: FileAccessAllowed, Request: req, Reason: reason}
	case FileAccessApprovalDeny:
		return FileAccessOutcome{
			Kind:       FileAccessDeniedByUser,
			Request:    req,
			Commentary: cloneOptionalString(approval.Commentary),
		}
	default:
		return FileAccessOutcome{
			Kind:    FileAccessPolicyFailed,
			Request: req,
			Cause:   fmt.Errorf("unsupported file access approval kind %d", approval.Kind),
		}
	}
}

func (c *FileAccessCall) authorizationReason(
	resolvedPath string,
	identity string,
	loadCacheRoots func() []FilesystemRoot,
) (*FileAccessReason, error) {
	p := c.policy
	insideWorkspace, err := p.isWithinTrustedRoot(resolvedPath)
	if err != nil {
		return nil, fmt.Errorf("workspace boundary check: %w", err)
	}
	if insideWorkspace {
		return fileAccessReason(FileAccessReasonTrustedRoot), nil
	}
	if IsPathInTemporaryDir(resolvedPath) {
		return fileAccessReason(FileAccessReasonTemporaryAllow), nil
	}
	if nativeCachePathWithinRoots(identity, loadCacheRoots()) {
		return fileAccessReason(FileAccessReasonCacheAllow), nil
	}
	if p.allowOutsideWorkspace {
		return fileAccessReason(FileAccessReasonConfiguredAllow), nil
	}
	if p.permissions != nil {
		inside, err := p.permissions.Contains(resolvedPath)
		if err != nil {
			return nil, err
		}
		if inside {
			return fileAccessReason(FileAccessReasonTrustedRoot), nil
		}
	}
	if p.approver != nil && p.approver.SessionAllowed() {
		return fileAccessReason(FileAccessReasonSessionAllow), nil
	}
	return nil, nil
}

func fileAccessReason(reason FileAccessReason) *FileAccessReason {
	return &reason
}

func (p *FileAccessPolicy) request(requestedPath string, resolvedPath string) FileAccessRequest {
	workingDirectory := ""
	if p != nil {
		workingDirectory = p.context.Access.WorkingDirectory.LexicalPath
	}
	return FileAccessRequest{
		RequestedPath:    requestedPath,
		ResolvedPath:     resolvedPath,
		WorkingDirectory: workingDirectory,
	}
}

func (p *FileAccessPolicy) approvalRequest(targets []FileAccessTarget) FileAccessApprovalRequest {
	workingDirectory := ""
	if p != nil {
		workingDirectory = p.context.Access.WorkingDirectory.LexicalPath
	}
	return FileAccessApprovalRequest{
		WorkingDirectory: workingDirectory,
		Targets:          append([]FileAccessTarget(nil), targets...),
	}
}

// LexicalPathForDenyPolicy resolves a requested tool path for deny-policy
// matching without following symlinks below the workspace root.
func LexicalPathForDenyPolicy(workspaceRootReal string, requestedPath string) (string, error) {
	if strings.TrimSpace(requestedPath) == "" {
		return "", errors.New("path is required")
	}
	path := requestedPath
	if !filepath.IsAbs(path) {
		path = filepath.Join(workspaceRootReal, path)
	}
	return filepath.Clean(path), nil
}

func (p *FileAccessPolicy) isWithinTrustedRoot(real string) (bool, error) {
	return filesystemRootContains(p.context.Access.ExecutionTargetRoot, real)
}

// FilesystemRootContains reports whether real is inside root using the same
// identity-aware containment rules as native file-access authorization.
func FilesystemRootContains(root FilesystemRoot, real string) (bool, error) {
	return filesystemRootContains(root, real)
}

func filesystemRootContains(root FilesystemRoot, real string) (bool, error) {
	if root.RealPath == "" {
		return false, nil
	}
	rel, relErr := filepath.Rel(root.RealPath, real)
	if relErr == nil {
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true, nil
		}
	}

	if root.Info == nil {
		return false, nil
	}

	current := real
	for {
		info, statErr := os.Stat(current)
		if statErr != nil {
			if !errors.Is(statErr, os.ErrNotExist) {
				return false, fmt.Errorf("stat candidate path %q: %w", current, statErr)
			}
			next := filepath.Dir(current)
			if next == current {
				return false, fmt.Errorf("stat candidate path %q: %w", real, statErr)
			}
			current = next
			continue
		}
		if os.SameFile(info, root.Info) {
			return true, nil
		}
		next := filepath.Dir(current)
		if next == current {
			break
		}
		current = next
	}

	return false, nil
}

func filesystemRootLexicallyContains(root string, candidate string) bool {
	if root == "" {
		return false
	}
	root = filepath.Clean(root)
	candidate = filepath.Clean(candidate)
	relative, err := filepath.Rel(root, candidate)
	return err == nil && relativePathIsWithinRoot(relative) &&
		filepath.Clean(filepath.Join(root, relative)) == candidate
}

func relativePathIsWithinRoot(relative string) bool {
	return relative == "." ||
		(relative != ".." && !filepath.IsAbs(relative) && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

func cloneOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}
