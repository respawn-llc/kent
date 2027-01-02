package runtimewire

import (
	"context"

	"core/server/sessionstore"
	"core/server/tools"
	"core/server/tools/readimage"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
)

func TargetWebPRecovery(
	ctx context.Context, target *worktreepb.SessionExecutionTarget, projectID string,
	membership WorkspaceMembership, allowOutsideWorkspace, debug bool,
) session.WebPRecovery {
	return sessionWebPRecovery(ctx, func() (tools.FileAccessPolicyConfig, error) {
		root := target.WorkspaceRoot
		if target.Worktree != nil {
			root = target.Worktree.Root
		}
		filesystem, err := NewFilesystemContext(target.EffectiveWorkdir, root, projectID)
		return tools.FileAccessPolicyConfig{
			Context:               filesystem,
			Permissions:           tools.NewWorkspacePermissions(workspaceRootLookup(membership, debug)),
			AllowOutsideWorkspace: allowOutsideWorkspace,
		}, err
	})
}

func sessionWebPRecovery(ctx context.Context, access func() (tools.FileAccessPolicyConfig, error)) session.WebPRecovery {
	var read func(context.Context, string, bool, string) ([]byte, error)
	return func(file session.WebPArtifact) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if read == nil {
			cfg, err := access()
			if err != nil {
				return nil, err
			}
			read, err = readimage.NewWebPRecovery(cfg)
			if err != nil {
				return nil, err
			}
		}
		return read(ctx, file.OriginalPath, file.Raw, file.OriginalDigest)
	}
}
