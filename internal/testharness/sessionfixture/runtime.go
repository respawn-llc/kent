package sessionfixture

import (
	"context"
	"testing"

	"core/server/launch"
	"core/server/llm"
	"core/server/runtimewire"
	"core/server/sessionruntime"
)

func WorkspaceOptions(t testing.TB, root, projectID string, client llm.Client, settings launch.RuntimeSettings) sessionruntime.AgentRuntimePlanOptions {
	t.Helper()
	filesystem, err := runtimewire.NewFilesystemContext(root, root, projectID)
	if err != nil {
		t.Fatal(err)
	}
	return sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot: root, FilesystemContext: filesystem, Client: client, RuntimeSettings: settings,
		},
	}
}

func WorkspacePlan(t testing.TB, root, projectID string, client llm.Client, settings launch.RuntimeSettings) sessionruntime.AgentRuntimePlan {
	t.Helper()
	return Plan(t, WorkspaceOptions(t, root, projectID, client, settings))
}

func Plan(t testing.TB, options sessionruntime.AgentRuntimePlanOptions) sessionruntime.AgentRuntimePlan {
	t.Helper()
	plan, err := sessionruntime.NewAgentRuntimePlan(options)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func Authority(t testing.TB, options sessionruntime.AuthorityOptions) *sessionruntime.Authority {
	t.Helper()
	authority := sessionruntime.NewAuthority(options)
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close runtime authority: %v", err)
		}
	})
	return authority
}
