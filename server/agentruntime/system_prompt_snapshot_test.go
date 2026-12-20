package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"core/server/workflowruntime"
	"core/shared/config"
)

func TestWorkflowPromptSnapshotOmitsOnlyBuiltInResponseChannels(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := filepath.Join(root, "system.md")
	const custom = "Custom progress instructions."
	if err := os.WriteFile(path, []byte(custom+`{{if .DefaultSystemPromptResponseChannels}}:present{{end}}`), 0600); err != nil {
		t.Fatal(err)
	}
	reloaded := PromptFacingSnapshotConfig{Settings: config.Settings{
		ToolPreambles: true,
		SystemPromptFile: &config.SystemPromptFile{
			Path: path, Scope: config.SystemPromptFileScopeWorkspaceConfig,
		},
	}}
	for _, tc := range []struct {
		name     string
		workflow *workflowruntime.PromptContract
		want     string
	}{
		{name: "interactive", want: custom + ":present"},
		{name: "workflow", workflow: &workflowruntime.PromptContract{}, want: custom},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{store: mustCreateFileTestSession(t), cfg: Config{GlobalConfigDir: root, WorkflowPrompt: tc.workflow}}
			snapshot, err := e.mainPromptSnapshotFromConfig(root, reloaded)
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.SystemPrompt != tc.want {
				t.Fatalf("system prompt = %q, want %q", snapshot.SystemPrompt, tc.want)
			}
		})
	}
}
