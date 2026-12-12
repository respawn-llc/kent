package runtimewire

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"core/internal/testharness/executionfixture"
	"core/internal/testharness/postprocessfixture"
	"core/internal/testharness/runtimewirefixture"
	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/llm"
	"core/server/metadata/sqlitegen"
	"core/server/runtimewire/toolcontracts"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	askquestion "core/server/tools"
	shelltool "core/server/tools/shell"
	"core/server/tools/shell/postprocess"
	"core/shared/config"
	"core/shared/imagefileio"
	"core/shared/jsoncontract"
	"core/shared/runtimeids"
	"core/shared/textutil"
	"core/shared/toolspec"
	"core/shared/transcriptmodel"
	patchformat "core/shared/transcriptmodel/patchformat"

	"core/shared/sessioncontract"
)

func TestMain(m *testing.M) {
	imagefileio.ExitIfWorker(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	os.Exit(m.Run())
}

func newTestRuntimeWiring(t *testing.T, inputs RuntimeInputs, deps RuntimeDependencies) (*RuntimeWiring, error) {
	t.Helper()
	if inputs.QuestionsEnabled == nil {
		inputs.QuestionsEnabled = textutil.Value(true)
	}
	if inputs.AutoCompactionEnabled == nil {
		inputs.AutoCompactionEnabled = textutil.Value(true)
	}
	inputs, deps = prepareRuntimeWiringFixture(t, inputs, deps)
	return NewRuntimeWiring(inputs, deps)
}

func prepareRuntimeWiringFixture(t *testing.T, inputs RuntimeInputs, deps RuntimeDependencies) (RuntimeInputs, RuntimeDependencies) {
	t.Helper()
	if deps.WorkspaceMembership == nil {
		deps.WorkspaceMembership = emptyWorkspaceMembership{}
	}
	inputs.MainWorkspaceRoot = inputs.FilesystemContext.Access.ExecutionTargetRoot.LexicalPath
	if deps.GlobalConfigDir == "" {
		deps.GlobalConfigDir = inputs.MainWorkspaceRoot
	}
	if deps.ProjectWorkspaceContextReader == nil {
		deps.ProjectWorkspaceContextReader = testsetup.OpenSessionProjectWorkspaceContextReader(t, deps.Store)
	}
	deps.EventLog = materializedRuntimeWireEventLog(t, deps.Store)
	active := testsetup.ProviderSettings(inputs.Settings)
	var loaders config.Loaders
	if inputs.Client == nil {
		testsetup.WriteProviderSettings(t, deps.GlobalConfigDir, active)
	} else {
		settings := config.DefaultOnboardingSettings()
		settings.Connection, settings.ConnectionOrder, settings.Connections = active.Connection, active.ConnectionOrder, active.Connections
		loaders = testsetup.StaticConfigLoaders(testsetup.ProgrammaticConfigAt(deps.GlobalConfigDir, inputs.MainWorkspaceRoot, settings, testsetup.OmitReviewerContextWindow))
	}
	config.InheritReviewerSettings(&active, inputs.Sources)
	if deps.ConnectionResolver == nil {
		deps.ConnectionResolver = authservice.NewConnectionResolver(deps.GlobalConfigDir, nil, nil, loaders)
	}
	inputs.Settings = active
	return inputs, deps
}

type emptyWorkspaceMembership struct{}

func (emptyWorkspaceMembership) FindContainingProjectWorkspace(context.Context, string, string) (*sqlitegen.Workspace, error) {
	return nil, nil
}

func TestRuntimeWiringRequiresAndAppliesEffectiveSessionSettings(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "effective-settings")
	inputs, deps := prepareRuntimeWiringFixture(t, RuntimeInputs{
		Settings:              runtimeWireShellSettings(config.ShellPostprocessingModeBuiltin, nil),
		FilesystemContext:     runtimeWireFilesystemContext(t, root),
		QuestionsEnabled:      textutil.Value(false),
		AutoCompactionEnabled: textutil.Value(false),
	}, RuntimeDependencies{Store: store})
	t.Run("explicitly disabled", func(t *testing.T) {
		wiring, err := NewRuntimeWiring(inputs, deps)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = wiring.Close() })
		if wiring.Engine.QuestionsEnabled() || wiring.Engine.AutoCompactionEnabled() {
			t.Fatal("runtime ignored disabled Session Questions or Auto-compaction")
		}
	})
	for _, tc := range []struct {
		name  string
		clear func(*RuntimeInputs)
	}{
		{"Questions", func(in *RuntimeInputs) { in.QuestionsEnabled = nil }},
		{"Auto-compaction", func(in *RuntimeInputs) { in.AutoCompactionEnabled = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := inputs
			tc.clear(&invalid)
			if wiring, err := NewRuntimeWiring(invalid, deps); err == nil {
				t.Cleanup(func() { _ = wiring.Close() })
				t.Fatalf("wiring accepted missing Session %s setting", tc.name)
			}
		})
	}
}

func TestRuntimeWiringRequiresResolverForItsPersistenceRoot(t *testing.T) {
	workspace := t.TempDir()
	root := t.TempDir()
	store := newRuntimeWireSession(t, workspace, "resolver-root")
	for _, tc := range []struct {
		name         string
		resolverRoot string
		wantWiring   bool
	}{
		{name: "different root", resolverRoot: t.TempDir()},
		{name: "same normalized root", resolverRoot: root + "/.", wantWiring: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
				Settings:          runtimeWireShellSettings(config.ShellPostprocessingModeBuiltin, nil),
				FilesystemContext: runtimeWireFilesystemContext(t, workspace),
			}, RuntimeDependencies{
				Store:              store,
				ConnectionResolver: authservice.NewConnectionResolver(tc.resolverRoot, nil, nil, config.Loaders{}),
				GlobalConfigDir:    root,
			})
			if err == nil {
				t.Cleanup(func() { _ = wiring.Close() })
			}
			if tc.wantWiring != (err == nil) {
				t.Fatalf("wiring accepted = %t, want %t: %v", err == nil, tc.wantWiring, err)
			}
		})
	}
}

func TestRuntimeWireAdvertisesOnlyCanonicalToolAndParameterNames(t *testing.T) {
	contracts, err := toolcontracts.Prepare(jsoncontract.NewPreparer(false))
	if err != nil {
		t.Fatalf("prepare static tool contracts: %v", err)
	}
	want := map[toolspec.ID]map[string]bool{
		toolspec.ToolExecCommand: {
			"cmd": true, "workdir": true, "shell": true, "login": true, "tty": true,
			"raw": true, "yield_time_ms": true, "max_output_tokens": true,
		},
		toolspec.ToolWriteStdin: {
			"session_id": true, "chars": true, "yield_time_ms": true,
		},
		toolspec.ToolViewImage: {"path": true, "raw": true},
		toolspec.ToolPatch:     {"patch": true},
		toolspec.ToolEdit:      {"path": true, "old_string": true, "new_string": true, "replace_all": true},
		toolspec.ToolAskQuestion: {
			"question": true, "suggestions": true, "recommended_option_index": true,
		},
		toolspec.ToolTriggerHandoff: {"summarizer_prompt": true, "future_agent_message": true},
		toolspec.ToolWebSearch:      {"query": true, "allowed_domains": true, "blocked_domains": true},
	}
	for id, fields := range want {
		registry, err := tools.NewStaticToolRegistry(contracts, tools.HandlerRegistration{
			ID:      id,
			Handler: mismatchedDeletionPresentationHandler{},
		})
		if err != nil {
			t.Fatalf("create %s static registry: %v", id, err)
		}
		definitions := registry.Definitions()
		if len(definitions) != 1 {
			t.Fatalf("%s definition count = %d, want 1", id, len(definitions))
		}
		definition := definitions[0]
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if err := json.Unmarshal(definition.Schema.JSON(), &schema); err != nil {
			t.Fatalf("decode %s schema: %v", definition.ID, err)
		}
		got := make(map[string]bool, len(schema.Properties))
		for field := range schema.Properties {
			got[field] = true
		}
		if !reflect.DeepEqual(got, fields) {
			t.Fatalf("%s schema fields = %v, want %v", definition.ID, got, fields)
		}
	}
}

type mismatchedDeletionPresentationHandler struct{}

func (mismatchedDeletionPresentationHandler) Call(_ context.Context, call tools.Call) (tools.Result, error) {
	received := patchformat.WholeFileDeletionOperationID{HunkOrdinal: 9}
	return tools.Result{
		CallID: call.ID,
		Name:   call.Name,
		Output: json.RawMessage(`{"ok":true}`),
		PresentationDelta: &transcript.ToolResultPresentationDelta{
			WholeFileDeletionFacts: []patchformat.WholeFileDeletionFact{{
				PhysicalGroup: patchformat.WholeFileDeletionGroupID{FirstOperation: received},
				OperationIDs:  []patchformat.WholeFileDeletionOperationID{received},
				Removed:       3,
			}},
		},
	}, nil
}

func TestRuntimeWiringSnapshotsActiveDebugSettingForToolCompletionMismatch(t *testing.T) {
	const childProcess = "KENT_RUNTIMEWIRE_DEBUG_MISMATCH_CHILD"
	if os.Getenv(childProcess) == "" {
		command := exec.Command(
			os.Args[0],
			"-test.run",
			"TestRuntimeWiringSnapshotsActiveDebugSettingForToolCompletionMismatch",
		)
		command.Env = append(os.Environ(), childProcess+"=1")
		output, err := command.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 2 {
			t.Fatalf("debug mismatch child process exit = %v, want panic exit code 2\n%s", err, output)
		}
		return
	}

	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "debug-mismatch")
	call := llm.ToolCall{
		ID:          "c5928052-8654-41eb-819e-b9d7e3f5200e",
		Name:        string(toolspec.ToolPatch),
		Custom:      true,
		CustomInput: textutil.Value("*** Begin Patch\n*** Delete File: target.txt\n*** End Patch\n"),
	}
	client := scriptedllm.NewClient(scriptedllm.Script{
		Steps: []scriptedllm.Step{scriptedllm.FinalAnswer("ready"), scriptedllm.ToolBatch("", call)},
	})
	active := runtimeWireShellSettings(config.ShellPostprocessingModeBuiltin, nil)
	active.Debug = true
	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		Settings:          active,
		EnabledTools:      []toolspec.ID{toolspec.ToolPatch},
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		Client:            client,
	}, RuntimeDependencies{
		Store:           store,
		GlobalConfigDir: t.TempDir(),
	})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
	if _, err := wiring.Engine.SubmitUserMessage(context.Background(), "establish contract"); err != nil {
		t.Fatal(err)
	}
	if err := wiring.LocalTools.registry.ReplaceHandlers(tools.HandlerRegistration{
		ID:      toolspec.ToolPatch,
		Handler: mismatchedDeletionPresentationHandler{},
	}); err != nil {
		t.Fatalf("ReplaceHandlers: %v", err)
	}

	if _, err := wiring.Engine.SubmitUserMessage(context.Background(), "delete target"); err != nil {
		t.Fatal(err)
	}
}

var runtimeWireFilePersistence = sessiontest.NewPersistence()

func runtimeWireFilesystemContext(t *testing.T, root string) tools.FilesystemContext {
	t.Helper()
	context, err := NewFilesystemContext(root, root, "test")
	if err != nil {
		t.Fatalf("NewFilesystemContext: %v", err)
	}
	return context
}

func TestBuildToolRegistryAllowsHostedWebSearchWithoutLocalRuntimeBuilder(t *testing.T) {
	workspace := t.TempDir()

	registry, _ := newRuntimeWireToolRegistry(t, workspace, toolspec.ToolExecCommand, toolspec.ToolWebSearch)

	defs := registry.Definitions()
	if len(defs) != 1 {
		t.Fatalf("expected only local runtime tools in registry, got %d", len(defs))
	}
	if defs[0].ID != toolspec.ToolExecCommand {
		t.Fatalf("expected exec_command runtime tool definition, got %+v", defs[0])
	}
}

func TestRuntimeWirePreparesExactlyEightOrdinaryStaticContracts(t *testing.T) {
	contracts, err := toolcontracts.Prepare(jsoncontract.NewPreparer(false))
	if err != nil {
		t.Fatalf("prepare static tool contracts: %v", err)
	}
	ids := toolspec.CatalogIDs()
	definitions := make([]tools.Definition, 0, len(ids))
	for _, id := range ids {
		if id == toolspec.ToolCompleteNode {
			continue
		}
		registry, err := tools.NewStaticToolRegistry(contracts, tools.HandlerRegistration{
			ID:      id,
			Handler: mismatchedDeletionPresentationHandler{},
		})
		if err != nil {
			t.Fatalf("create static registry for %s: %v", id, err)
		}
		definitions = append(definitions, registry.Definitions()[0])
	}
	if len(definitions) != 8 {
		t.Fatalf("static definition count = %d, want 8", len(definitions))
	}
	for _, definition := range definitions {
		var schema map[string]any
		if err := json.Unmarshal(definition.Schema.JSON(), &schema); err != nil {
			t.Fatalf("decode %s schema: %v", definition.ID, err)
		}
		if schema["additionalProperties"] != false {
			t.Fatalf("%s schema is not closed: %#v", definition.ID, schema)
		}
		if _, ok := schema["$defs"]; ok {
			t.Fatalf("%s schema contains provider-incompatible references", definition.ID)
		}
	}
}

func TestRegistryPrepareInputPreservesAliasesAndCanonicalPrecedence(t *testing.T) {
	registry, _ := newRuntimeWireToolRegistry(
		t,
		t.TempDir(),
		toolspec.ToolExecCommand,
		toolspec.ToolEdit,
		toolspec.ToolAskQuestion,
	)
	tests := []struct {
		name    string
		id      toolspec.ID
		raw     string
		want    map[string]any
		wantErr bool
	}{
		{
			name: "canonical wins over wrong typed alias",
			id:   toolspec.ToolExecCommand,
			raw:  `{"cmd":"canonical","command":7}`,
			want: map[string]any{"cmd": "canonical"},
		},
		{
			name: "alias only",
			id:   toolspec.ToolExecCommand,
			raw:  `{"command":"alias"}`,
			want: map[string]any{"cmd": "alias"},
		},
		{
			name: "edit aliases and unknown field",
			id:   toolspec.ToolEdit,
			raw:  `{"filePath":"a.go","oldText":"old","newText":"new","replaceAll":true,"unknown":1}`,
			want: map[string]any{
				"path":        "a.go",
				"old_string":  "old",
				"new_string":  "new",
				"replace_all": true,
			},
		},
		{
			name: "edit canonical wins over aliases",
			id:   toolspec.ToolEdit,
			raw:  `{"path":"a.go","filePath":7,"old_string":"old","oldText":null,"new_string":"new","newText":[]}`,
			want: map[string]any{"path": "a.go", "old_string": "old", "new_string": "new"},
		},
		{
			name: "legacy ask fields are ignored",
			id:   toolspec.ToolAskQuestion,
			raw:  `{"question":"Continue?","action":"legacy","approval":true,"approval_options":[]}`,
			want: map[string]any{"question": "Continue?"},
		},
		{
			name:    "wrong canonical type",
			id:      toolspec.ToolEdit,
			raw:     `{"path":7,"old_string":"old","new_string":"new"}`,
			wantErr: true,
		},
		{
			name:    "null optional array",
			id:      toolspec.ToolAskQuestion,
			raw:     `{"question":"Continue?","suggestions":null}`,
			wantErr: true,
		},
		{
			name:    "missing required",
			id:      toolspec.ToolExecCommand,
			raw:     `{"workdir":"."}`,
			wantErr: true,
		},
		{
			name:    "input must be object",
			id:      toolspec.ToolExecCommand,
			raw:     `null`,
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			prepared, err := registry.PrepareInput(test.id, json.RawMessage(test.raw))
			if test.wantErr {
				if err == nil {
					t.Fatalf("PrepareInput(%s) unexpectedly succeeded: %s", test.id, prepared)
				}
				return
			}
			if err != nil {
				t.Fatalf("PrepareInput(%s): %v", test.id, err)
			}
			var got map[string]any
			if err := json.Unmarshal(prepared, &got); err != nil {
				t.Fatalf("decode prepared input: %v", err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("prepared input = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestLocalToolRegistrySiblingWorkspaceBypassesNativeToolApprovals(t *testing.T) {
	workspace := t.TempDir()
	sibling := outsideNonTempDir(t)
	store := testsetup.OpenStore(t, t.TempDir())
	project, err := store.RegisterWorkspaceBinding(t.Context(), workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), project.ProjectID, sibling); err != nil {
		t.Fatal(err)
	}
	editPath := filepath.Join(sibling, "edit.txt")
	if err := os.WriteFile(editPath, []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write edit fixture: %v", err)
	}
	imagePath := filepath.Join(sibling, "image.pdf")
	if err := os.WriteFile(imagePath, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write image fixture: %v", err)
	}
	filesystemContext, err := NewFilesystemContext(workspace, workspace, project.ProjectID)
	if err != nil {
		t.Fatalf("NewFilesystemContext: %v", err)
	}
	binding, broker, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: store, FilesystemContext: filesystemContext,
		GlobalConfigDir:     t.TempDir(),
		Enabled:             []toolspec.ID{toolspec.ToolPatch, toolspec.ToolViewImage},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		SupportsVision:      func() bool { return true }})
	if err != nil {
		t.Fatalf("NewLocalToolRegistryBinding: %v", err)
	}
	var approvalRequests int
	broker.SetLifecycleAskHandler(func(_ context.Context, req askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		approvalRequests++
		resolution := askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionDeny}
		return resolution, req.AcceptApproval(resolution)
	})

	patchHandler, ok := binding.registry.Get(toolspec.ToolPatch)
	if !ok {
		t.Fatal("missing patch handler")
	}
	patchInput, err := json.Marshal(map[string]any{
		"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(sibling, "patch.txt") + "\n+patched\n*** End Patch\n",
	})
	if err != nil {
		t.Fatalf("marshal patch input: %v", err)
	}
	patchResult, err := patchHandler.Call(context.Background(), tools.Call{ID: "sibling-patch", Name: toolspec.ToolPatch, Input: patchInput})
	if err != nil || patchResult.IsError {
		t.Fatalf("sibling patch result = %+v, error=%v", patchResult, err)
	}

	viewImageHandler, ok := binding.registry.Get(toolspec.ToolViewImage)
	if !ok {
		t.Fatal("missing view_image handler")
	}
	viewInput, err := json.Marshal(map[string]any{"path": imagePath})
	if err != nil {
		t.Fatalf("marshal view_image input: %v", err)
	}
	viewResult, err := viewImageHandler.Call(context.Background(), tools.Call{ID: "sibling-view-image", Name: toolspec.ToolViewImage, Input: viewInput})
	if err != nil || viewResult.IsError {
		t.Fatalf("sibling view_image result = %+v, error=%v", viewResult, err)
	}
	if approvalRequests != 0 {
		t.Fatalf("sibling Workspace triggered %d approval requests", approvalRequests)
	}
}

func TestLocalToolRegistryTemporaryPathsBypassNativeToolApprovals(t *testing.T) {
	workspace := t.TempDir()
	temporaryRoot := t.TempDir()
	editPath := filepath.Join(temporaryRoot, "edit.txt")
	if err := os.WriteFile(editPath, []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write temporary edit fixture: %v", err)
	}
	imagePath := filepath.Join(temporaryRoot, "image.pdf")
	if err := os.WriteFile(imagePath, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write temporary image fixture: %v", err)
	}
	filesystemContext, err := NewFilesystemContext(workspace, workspace, "project")
	if err != nil {
		t.Fatalf("NewFilesystemContext: %v", err)
	}
	binding, broker, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: filesystemContext,
		GlobalConfigDir:     t.TempDir(),
		Enabled:             []toolspec.ID{toolspec.ToolPatch, toolspec.ToolViewImage},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		SupportsVision:      func() bool { return true }})
	if err != nil {
		t.Fatalf("NewLocalToolRegistryBinding: %v", err)
	}
	var approvalRequests int
	broker.SetLifecycleAskHandler(func(_ context.Context, req askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		approvalRequests++
		resolution := askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionDeny}
		return resolution, req.AcceptApproval(resolution)
	})

	patchHandler, ok := binding.registry.Get(toolspec.ToolPatch)
	if !ok {
		t.Fatal("missing patch handler")
	}
	patchInput, err := json.Marshal(map[string]any{
		"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(temporaryRoot, "patch.txt") + "\n+patched\n*** End Patch\n",
	})
	if err != nil {
		t.Fatalf("marshal patch input: %v", err)
	}
	patchResult, err := patchHandler.Call(context.Background(), tools.Call{ID: "temporary-patch", Name: toolspec.ToolPatch, Input: patchInput})
	if err != nil || patchResult.IsError {
		t.Fatalf("temporary patch result = %+v, error=%v", patchResult, err)
	}

	viewImageHandler, ok := binding.registry.Get(toolspec.ToolViewImage)
	if !ok {
		t.Fatal("missing view_image handler")
	}
	viewInput, err := json.Marshal(map[string]any{"path": imagePath})
	if err != nil {
		t.Fatalf("marshal view_image input: %v", err)
	}
	viewResult, err := viewImageHandler.Call(context.Background(), tools.Call{ID: "temporary-view-image", Name: toolspec.ToolViewImage, Input: viewInput})
	if err != nil || viewResult.IsError {
		t.Fatalf("temporary view_image result = %+v, error=%v", viewResult, err)
	}
	if approvalRequests != 0 {
		t.Fatalf("temporary paths triggered %d approval requests", approvalRequests)
	}
}

func TestPromptFacingSnapshotReloaderUsesActiveWorkspaceRoot(t *testing.T) {
	configRoot := t.TempDir()
	originalWorkspace := t.TempDir()
	targetWorkspace := t.TempDir()
	activeWorkspace := t.TempDir()
	for _, workspace := range []string{originalWorkspace, targetWorkspace, activeWorkspace} {
		configDir := filepath.Join(workspace, config.ConfigDirName)
		if err := os.MkdirAll(configDir, 0o755); err != nil {
			t.Fatalf("mkdir workspace config: %v", err)
		}
		if err := os.WriteFile(filepath.Join(configDir, "config.toml"), []byte("system_prompt_file = \"system.md\"\n"), 0o644); err != nil {
			t.Fatalf("write workspace config: %v", err)
		}
		if err := os.WriteFile(filepath.Join(configDir, "system.md"), []byte(filepath.Base(workspace)), 0o644); err != nil {
			t.Fatalf("write system prompt: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(originalWorkspace, config.ConfigDirName, "config.local.toml"), []byte("model = \"main-private\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(activeWorkspace, config.ConfigDirName, "config.local.toml"), []byte("invalid = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := session.Create(t.TempDir(), "ws", originalWorkspace, sessioncontract.SessionCategoryMain, runtimeWireFilePersistence.Options()...)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	binding := newRuntimeWireBinding(t, originalWorkspace, toolspec.ToolPatch)
	reloader := launchPromptFacingSnapshotReloader{
		store:             store,
		localTools:        binding,
		loadWorkspace:     authservice.NewConnectionResolver(configRoot, nil, nil, config.Loaders{}).LoadWorkspace,
		mainWorkspaceRoot: originalWorkspace,
	}
	testsetup.WriteProviderSettings(t, configRoot, config.Settings{})
	if err := store.EnsureDurable(); err != nil {
		t.Fatalf("materialize store: %v", err)
	}
	sourceDir := store.Dir()
	targetDir := filepath.Join(t.TempDir(), store.Meta().SessionID)
	if err := store.RunArtifactRelocation(session.ArtifactRelocationTarget{
		SessionDir:         targetDir,
		WorkspaceRoot:      targetWorkspace,
		WorkspaceContainer: filepath.Base(targetWorkspace),
		UpdatedAt:          time.Now().UTC(),
	}, func() error {
		return os.Rename(sourceDir, targetDir)
	}); err != nil {
		t.Fatalf("relocate store: %v", err)
	}
	if err := binding.ReplaceFilesystemContext(runtimeWireFilesystemContext(t, activeWorkspace)); err != nil {
		t.Fatalf("replace active working directory: %v", err)
	}

	reloaded, err := reloader.ReloadPromptFacingSnapshotConfig(context.Background(), store.Meta().SessionID)
	if err != nil {
		t.Fatalf("reload prompt-facing config: %v", err)
	}
	if reloaded.Settings.SystemPromptFile == nil {
		t.Fatal("expected system prompt file from active workspace config")
	}
	got := reloaded.Settings.SystemPromptFile.Path
	want := filepath.Join(activeWorkspace, config.ConfigDirName, "system.md")
	if got != want {
		t.Fatalf("system prompt path = %q, want active workspace path %q", got, want)
	}
	if reloaded.Settings.Model != "main-private" {
		t.Fatalf("private configuration followed Working Directory: %s", reloaded.Settings.Model)
	}
}

func TestOutsideWorkspaceToolsInheritTypedApprovalBarrierFromCallContext(t *testing.T) {
	workspace := t.TempDir()
	outside := outsideNonTempDir(t)
	patchPath := filepath.Join(outside, "patch.txt")
	editPath := filepath.Join(outside, "edit.txt")
	imagePath := filepath.Join(outside, "image.png")
	for path, contents := range map[string][]byte{
		patchPath: []byte("before\n"),
		editPath:  []byte("before\n"),
		imagePath: []byte("not-read-after-barrier"),
	} {
		if err := os.WriteFile(path, contents, 0o644); err != nil {
			t.Fatalf("write outside fixture %s: %v", path, err)
		}
	}
	registry, broker := newRuntimeWireToolRegistry(
		t,
		workspace,
		toolspec.ToolPatch,
		toolspec.ToolViewImage,
	)
	handlerCalled := false
	broker.SetLifecycleAskHandler(func(_ context.Context, req askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		handlerCalled = true
		return askquestion.AskQuestionApproval{
			Decision: askquestion.AskQuestionApprovalDecisionAllowOnce,
		}, nil
	})
	barrierErr := errors.New("Approval durability barrier failed")
	encode := func(value any) json.RawMessage {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal outside-workspace tool input: %v", err)
		}
		return encoded
	}

	tests := []struct {
		name          string
		toolID        toolspec.ID
		input         json.RawMessage
		unchangedPath string
		wantContents  []byte
	}{
		{
			name:   "patch",
			toolID: toolspec.ToolPatch,
			input: encode(map[string]any{
				"patch": "*** Begin Patch\n*** Update File: " + patchPath + "\n-before\n+after\n*** End Patch\n",
			}),
			unchangedPath: patchPath,
			wantContents:  []byte("before\n"),
		},
		{
			name:   "view_image",
			toolID: toolspec.ToolViewImage,
			input: encode(map[string]any{
				"path": imagePath,
			}),
			unchangedPath: imagePath,
			wantContents:  []byte("not-read-after-barrier"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			barrierCalls := 0
			toolCallID := "call-" + test.name
			ctx := tools.WithEffectBarrier(
				context.Background(),
				func(reason tools.EffectBarrierReason) error {
					barrierCalls++
					if reason != tools.EffectBarrierApproval {
						t.Fatalf("barrier reason = %d, want Approval", reason)
					}
					return barrierErr
				},
			)
			ctx = tools.WithExecutionIdentity(ctx, tools.ExecutionIdentity{
				StepID:     "22222222-2222-4222-8222-222222222222",
				ToolCallID: runtimeids.ToolCallID(toolCallID),
			})
			ctx = tools.WithApprovalLifecycle(ctx, tools.NewApprovalLifecycle())
			handler, ok := registry.Get(test.toolID)
			if !ok {
				t.Fatalf("missing %s handler", test.toolID)
			}

			result, err := handler.Call(ctx, tools.Call{
				ID:    runtimeids.ToolCallID(toolCallID),
				Name:  test.toolID,
				Input: test.input,
			})
			if err != nil {
				t.Fatalf("%s call returned operational error: %v", test.name, err)
			}
			if !result.IsError {
				t.Fatalf("%s result = %+v, want provisional approval error", test.name, result)
			}
			if barrierCalls != 1 {
				t.Fatalf("%s barrier calls = %d, want one", test.name, barrierCalls)
			}
			got, err := os.ReadFile(test.unchangedPath)
			if err != nil {
				t.Fatalf("read %s fixture: %v", test.name, err)
			}
			if string(got) != string(test.wantContents) {
				t.Fatalf("%s changed guarded file to %q", test.name, got)
			}
		})
	}
	if handlerCalled {
		t.Fatal("outside-workspace Approval entered broker handler after barrier failure")
	}
}

func TestRuntimewireGeneratedWritePolicyUsesActivePersistenceRoot(t *testing.T) {
	workspace := t.TempDir()
	configRoot := t.TempDir()
	generatedRoot := filepath.Join(configRoot, ".generated")
	if err := os.MkdirAll(generatedRoot, 0o755); err != nil {
		t.Fatalf("mkdir generated root: %v", err)
	}
	registry, _ := newRuntimeWireToolRegistryWithConfig(t, workspace, configRoot, false, toolspec.ToolPatch)

	patchHandler, ok := registry.Get(toolspec.ToolPatch)
	if !ok {
		t.Fatal("expected patch handler")
	}
	patchInput, _ := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(generatedRoot, "skill.txt") + "\n+generated\n*** End Patch\n"})
	patchResult, err := patchHandler.Call(context.Background(), tools.Call{ID: "patch-generated", Name: toolspec.ToolPatch, Input: patchInput})
	if err != nil {
		t.Fatalf("patch call: %v", err)
	}
	if !patchResult.IsError || !strings.Contains(string(patchResult.Output), filepath.Join(configRoot, "skills")+string(filepath.Separator)) {
		t.Fatalf("expected generated patch denial with active skills path, got error=%t output=%s", patchResult.IsError, string(patchResult.Output))
	}
	if _, err := os.Stat(filepath.Join(generatedRoot, "skill.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("generated patch created file, stat err=%v", err)
	}
	missingAncestorInput, _ := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(generatedRoot, "missing", "deep.txt") + "\n+generated\n*** End Patch\n"})
	missingAncestorResult, err := patchHandler.Call(context.Background(), tools.Call{ID: "patch-generated-missing-ancestor", Name: toolspec.ToolPatch, Input: missingAncestorInput})
	if err != nil {
		t.Fatalf("patch missing ancestor call: %v", err)
	}
	if !missingAncestorResult.IsError || !strings.Contains(string(missingAncestorResult.Output), filepath.Join(configRoot, "skills")+string(filepath.Separator)) {
		t.Fatalf("expected generated missing-ancestor denial, got error=%t output=%s", missingAncestorResult.IsError, string(missingAncestorResult.Output))
	}

}

func TestRuntimewireGeneratedWritePolicyDefaultGuidanceAndSiblingFallthrough(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	workspace := t.TempDir()
	defaultRoot := filepath.Join(home, config.ConfigDirName)
	generatedRoot := filepath.Join(defaultRoot, ".generated")
	siblingRoot := filepath.Join(defaultRoot, ".generated-backup")
	if err := os.MkdirAll(generatedRoot, 0o755); err != nil {
		t.Fatalf("mkdir generated root: %v", err)
	}
	if err := os.MkdirAll(siblingRoot, 0o755); err != nil {
		t.Fatalf("mkdir sibling root: %v", err)
	}
	registry, _ := newRuntimeWireToolRegistryWithConfig(t, workspace, defaultRoot, true, toolspec.ToolPatch)
	patchHandler, ok := registry.Get(toolspec.ToolPatch)
	if !ok {
		t.Fatal("expected patch handler")
	}

	deniedInput, _ := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(generatedRoot, "root-denied.txt") + "\n+generated\n*** End Patch\n"})
	denied, err := patchHandler.Call(context.Background(), tools.Call{ID: "patch-default-generated", Name: toolspec.ToolPatch, Input: deniedInput})
	if err != nil {
		t.Fatalf("patch generated call: %v", err)
	}
	if !denied.IsError || !strings.Contains(string(denied.Output), "~/.kent/skills/") {
		t.Fatalf("expected default generated guidance, got error=%t output=%s", denied.IsError, string(denied.Output))
	}

	siblingTarget := filepath.Join(siblingRoot, "allowed.txt")
	allowedInput, _ := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Add File: " + siblingTarget + "\n+allowed\n*** End Patch\n"})
	allowed, err := patchHandler.Call(context.Background(), tools.Call{ID: "patch-generated-sibling", Name: toolspec.ToolPatch, Input: allowedInput})
	if err != nil {
		t.Fatalf("patch sibling call: %v", err)
	}
	if allowed.IsError {
		t.Fatalf("expected sibling path to follow configured outside-workspace allow, got %s", string(allowed.Output))
	}
	if data, err := os.ReadFile(siblingTarget); err != nil || string(data) != "allowed\n" {
		t.Fatalf("sibling target content = %q err=%v", string(data), err)
	}
}

func TestRuntimewireGeneratedPolicyPreservedAcrossWorkspaceRebind(t *testing.T) {
	configRoot := t.TempDir()
	generatedRoot := filepath.Join(configRoot, ".generated")
	if err := os.MkdirAll(generatedRoot, 0o755); err != nil {
		t.Fatalf("mkdir generated root: %v", err)
	}
	binding, _, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimewirefixture.FilesystemContext(t, t.TempDir()),
		Enabled:             []toolspec.ID{toolspec.ToolPatch},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		SupportsVision:      func() bool { return true },
		GlobalConfigDir:     configRoot})
	if err != nil {
		t.Fatalf("new local tool registry binding: %v", err)
	}
	if err := binding.ReplaceFilesystemContext(runtimewirefixture.FilesystemContext(t, t.TempDir())); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	patchHandler, ok := binding.registry.Get(toolspec.ToolPatch)
	if !ok {
		t.Fatal("expected patch handler")
	}
	input, _ := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(generatedRoot, "after-rebind.txt") + "\n+generated\n*** End Patch\n"})
	result, err := patchHandler.Call(context.Background(), tools.Call{ID: "patch-after-rebind", Name: toolspec.ToolPatch, Input: input})
	if err != nil {
		t.Fatalf("patch call: %v", err)
	}
	if !result.IsError || !strings.Contains(string(result.Output), filepath.Join(configRoot, "skills")+string(filepath.Separator)) {
		t.Fatalf("expected generated denial after rebind, got error=%t output=%s", result.IsError, string(result.Output))
	}
}

func TestRuntimewireViewImageReadsGeneratedFileWithNormalApproval(t *testing.T) {
	workspace := t.TempDir()
	configRoot := t.TempDir()
	generatedRoot := filepath.Join(configRoot, ".generated")
	if err := os.MkdirAll(generatedRoot, 0o755); err != nil {
		t.Fatalf("mkdir generated root: %v", err)
	}
	generatedPDF := filepath.Join(generatedRoot, "doc.pdf")
	if err := os.WriteFile(generatedPDF, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write generated pdf: %v", err)
	}
	registry, broker := newRuntimeWireToolRegistryWithConfig(t, workspace, configRoot, false, toolspec.ToolPatch, toolspec.ToolViewImage)
	broker.SetLifecycleAskHandler(func(_ context.Context, req askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		if !req.Approval || len(req.ApprovalOptions) != 3 {
			t.Fatalf("generated-file request = %+v, want structured approval", req)
		}
		resolution := askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionAllowOnce}
		return resolution, req.AcceptApproval(resolution)
	})

	viewImageHandler, ok := registry.Get(toolspec.ToolViewImage)
	if !ok {
		t.Fatal("expected view_image handler")
	}
	viewInput, _ := json.Marshal(map[string]any{"path": generatedPDF})
	viewResult, err := viewImageHandler.Call(context.Background(), tools.Call{ID: "view-generated", Name: toolspec.ToolViewImage, Input: viewInput})
	if err != nil {
		t.Fatalf("view_image call: %v", err)
	}
	if viewResult.IsError {
		t.Fatalf("expected generated read success after normal approval, got %s", string(viewResult.Output))
	}

	patchHandler, ok := registry.Get(toolspec.ToolPatch)
	if !ok {
		t.Fatal("expected patch handler")
	}
	patchInput, _ := json.Marshal(map[string]any{"patch": "*** Begin Patch\n*** Add File: " + filepath.Join(generatedRoot, "write.txt") + "\n+generated\n*** End Patch\n"})
	patchResult, err := patchHandler.Call(context.Background(), tools.Call{ID: "patch-generated-read-regression", Name: toolspec.ToolPatch, Input: patchInput})
	if err != nil {
		t.Fatalf("patch call: %v", err)
	}
	if !patchResult.IsError {
		t.Fatal("expected generated write denial while read remains allowed")
	}
}

func TestLocalToolRegistryBindingRebindUpdatesExecCommandRoot(t *testing.T) {
	rootA := filepath.Join(t.TempDir(), "workspace-a")
	rootB := filepath.Join(t.TempDir(), "workspace-b")
	if err := os.MkdirAll(rootA, 0o755); err != nil {
		t.Fatalf("mkdir rootA: %v", err)
	}
	if err := os.MkdirAll(rootB, 0o755); err != nil {
		t.Fatalf("mkdir rootB: %v", err)
	}
	binding := newRuntimeWireBinding(t, rootA, toolspec.ToolExecCommand)
	if got := shellPwdOutput(t, binding.registry); got != canonicalPathForTest(t, rootA) {
		t.Fatalf("pwd before rebind = %q, want %q", got, canonicalPathForTest(t, rootA))
	}
	if err := binding.ReplaceFilesystemContext(runtimewirefixture.FilesystemContext(t, rootB)); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if got := shellPwdOutput(t, binding.registry); got != canonicalPathForTest(t, rootB) {
		t.Fatalf("pwd after rebind = %q, want %q", got, canonicalPathForTest(t, rootB))
	}
}

func TestReplaceFilesystemContextReplacesNativeToolTrustAndProjectWorkspaces(t *testing.T) {
	rootA := outsideNonTempDir(t)
	rootB := outsideNonTempDir(t)
	projectRootA := outsideNonTempDir(t)
	projectRootB := outsideNonTempDir(t)
	store := testsetup.OpenStore(t, t.TempDir())
	projectA, err := store.RegisterWorkspaceBinding(t.Context(), rootA)
	if err != nil {
		t.Fatal(err)
	}
	projectB, err := store.CreateProjectForWorkspaceWithKey(t.Context(), rootB, "B", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), projectA.ProjectID, projectRootA); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AttachWorkspaceToProject(t.Context(), projectB.ProjectID, projectRootB); err != nil {
		t.Fatal(err)
	}
	writeText := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
			t.Fatalf("write text fixture %s: %v", path, err)
		}
	}
	writePDF := func(path string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644); err != nil {
			t.Fatalf("write PDF fixture %s: %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(rootA, "patch.txt"),
		filepath.Join(rootA, "edit.txt"),
		filepath.Join(rootB, "patch.txt"),
		filepath.Join(rootB, "edit.txt"),
		filepath.Join(projectRootA, "patch.txt"),
		filepath.Join(projectRootB, "patch.txt"),
	} {
		writeText(path)
	}
	writePDF(filepath.Join(rootA, "image.pdf"))
	writePDF(filepath.Join(rootB, "image.pdf"))

	initial, err := NewFilesystemContext(rootA, rootA, projectA.ProjectID)
	if err != nil {
		t.Fatalf("initial filesystem context: %v", err)
	}
	binding, broker, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: store, FilesystemContext: initial,
		GlobalConfigDir:     t.TempDir(),
		Enabled:             []toolspec.ID{toolspec.ToolPatch, toolspec.ToolViewImage},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		SupportsVision:      func() bool { return true }})
	if err != nil {
		t.Fatalf("new local tool registry binding: %v", err)
	}
	approvalRequests := 0
	broker.SetLifecycleAskHandler(func(_ context.Context, req askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		approvalRequests++
		resolution := askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionDeny}
		return resolution, req.AcceptApproval(resolution)
	})

	next, err := NewFilesystemContext(rootB, rootB, projectB.ProjectID)
	if err != nil {
		t.Fatalf("replacement filesystem context: %v", err)
	}
	if err := binding.ReplaceFilesystemContext(next); err != nil {
		t.Fatalf("ReplaceFilesystemContext: %v", err)
	}

	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolPatch, map[string]any{
		"patch": "*** Begin Patch\n*** Update File: " + filepath.Join(rootB, "patch.txt") + "\n-before\n+after\n*** End Patch\n",
	})
	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolViewImage, map[string]any{
		"path": filepath.Join(rootB, "image.pdf"),
	})
	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolPatch, map[string]any{
		"patch": "*** Begin Patch\n*** Update File: " + filepath.Join(projectRootB, "patch.txt") + "\n-before\n+after\n*** End Patch\n",
	})
	if approvalRequests != 0 {
		t.Fatalf("replacement roots triggered %d approval requests", approvalRequests)
	}

	assertRuntimeWireToolError(t, binding.registry, toolspec.ToolPatch, map[string]any{
		"patch": "*** Begin Patch\n*** Update File: " + filepath.Join(rootA, "patch.txt") + "\n-before\n+after\n*** End Patch\n",
	})
	assertRuntimeWireToolError(t, binding.registry, toolspec.ToolViewImage, map[string]any{
		"path": filepath.Join(rootA, "image.pdf"),
	})
	assertRuntimeWireToolError(t, binding.registry, toolspec.ToolPatch, map[string]any{
		"patch": "*** Begin Patch\n*** Update File: " + filepath.Join(projectRootA, "patch.txt") + "\n-before\n+after\n*** End Patch\n",
	})
	if approvalRequests != 3 {
		t.Fatalf("retired roots triggered %d approval requests, want 3", approvalRequests)
	}
}

func TestReplaceFilesystemContextReplacesMutationManagedWorktreePolicyWithoutRestrictingReads(t *testing.T) {
	base := outsideNonTempDir(t)
	currentRoot := filepath.Join(base, "current")
	foreignRoot := filepath.Join(base, "foreign")
	for _, root := range []string{currentRoot, foreignRoot} {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("mkdir managed worktree root %s: %v", root, err)
		}
	}
	foreignPatch := filepath.Join(foreignRoot, "patch.txt")
	foreignEdit := filepath.Join(foreignRoot, "edit.txt")
	foreignImage := filepath.Join(foreignRoot, "image.pdf")
	for _, path := range []string{foreignPatch, foreignEdit} {
		if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
			t.Fatalf("write managed worktree fixture %s: %v", path, err)
		}
	}
	if err := os.WriteFile(foreignImage, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write managed worktree PDF: %v", err)
	}
	managed, err := tools.NewManagedWorktreePathContext(base, &currentRoot, []string{currentRoot, foreignRoot})
	if err != nil {
		t.Fatalf("NewManagedWorktreePathContext: %v", err)
	}
	initial := runtimewirefixture.FilesystemContext(t, currentRoot)
	binding, _, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: initial,
		GlobalConfigDir:     t.TempDir(),
		Enabled:             []toolspec.ID{toolspec.ToolPatch, toolspec.ToolViewImage},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		AllowNonCwdEdits:    true,
		SupportsVision:      func() bool { return true }})
	if err != nil {
		t.Fatalf("new local tool registry binding: %v", err)
	}
	next := initial.Clone()
	next.ManagedWorktree = managed
	if err := binding.ReplaceFilesystemContext(next); err != nil {
		t.Fatalf("ReplaceFilesystemContext: %v", err)
	}

	assertRuntimeWireToolError(t, binding.registry, toolspec.ToolPatch, map[string]any{
		"patch": "*** Begin Patch\n*** Update File: " + foreignPatch + "\n-before\n+after\n*** End Patch\n",
	})
	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolViewImage, map[string]any{
		"path": foreignImage,
	})
}

func TestReplaceFilesystemContextPreservesSessionApprovalsAcrossRebuildAndRejectedReplacement(t *testing.T) {
	rootA := outsideNonTempDir(t)
	rootB := outsideNonTempDir(t)
	outside := outsideNonTempDir(t)
	patchBefore := filepath.Join(outside, "patch-before.txt")
	editAfter := filepath.Join(rootA, "edit-after.txt")
	imageBefore := filepath.Join(outside, "image-before.pdf")
	imageAfter := filepath.Join(rootA, "image-after.pdf")
	for _, path := range []string{patchBefore, editAfter} {
		if err := os.WriteFile(path, []byte("before\n"), 0o644); err != nil {
			t.Fatalf("write edit fixture %s: %v", path, err)
		}
	}
	for _, path := range []string{imageBefore, imageAfter} {
		if err := os.WriteFile(path, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o644); err != nil {
			t.Fatalf("write image fixture %s: %v", path, err)
		}
	}
	binding, broker, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimewirefixture.FilesystemContext(t, rootA),
		GlobalConfigDir:     t.TempDir(),
		Enabled:             []toolspec.ID{toolspec.ToolPatch, toolspec.ToolViewImage},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		SupportsVision:      func() bool { return true }})
	if err != nil {
		t.Fatalf("new local tool registry binding: %v", err)
	}
	approvalRequests := 0
	broker.SetLifecycleAskHandler(func(_ context.Context, req askquestion.AskQuestionRequest) (askquestion.AskQuestionResolution, error) {
		approvalRequests++
		resolution := askquestion.AskQuestionApproval{Decision: askquestion.AskQuestionApprovalDecisionAllowSession}
		return resolution, req.AcceptApproval(resolution)
	})

	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolPatch, map[string]any{
		"patch": "*** Begin Patch\n*** Update File: " + patchBefore + "\n-before\n+after\n*** End Patch\n",
	})
	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolViewImage, map[string]any{"path": imageBefore})
	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolViewImage, map[string]any{"path": imageBefore})
	if approvalRequests != 2 {
		t.Fatalf("fresh edit/read approval requests = %d, want 2", approvalRequests)
	}

	if err := binding.ReplaceFilesystemContext(runtimewirefixture.FilesystemContext(t, rootB)); err != nil {
		t.Fatalf("ReplaceFilesystemContext: %v", err)
	}
	contextBeforeFailure := binding.FilesystemContext()
	if err := binding.ReplaceFilesystemContext(tools.FilesystemContext{}); err == nil {
		t.Fatal("ReplaceFilesystemContext accepted an invalid context")
	}
	if !binding.FilesystemContext().Equal(contextBeforeFailure) {
		t.Fatal("failed filesystem context replacement changed the active context")
	}

	assertRuntimeWireToolSuccess(t, binding.registry, toolspec.ToolViewImage, map[string]any{"path": imageAfter})
	if approvalRequests != 2 {
		t.Fatalf("approval requests after rebuild = %d, want cached edit/read decisions", approvalRequests)
	}
}

func assertRuntimeWireToolSuccess(t *testing.T, registry *tools.Registry, id toolspec.ID, input any) {
	t.Helper()
	result := callRuntimeWireTool(t, registry, id, input)
	if result.IsError {
		t.Fatalf("%s result = error: %s", id, string(result.Output))
	}
}

func assertRuntimeWireToolError(t *testing.T, registry *tools.Registry, id toolspec.ID, input any) {
	t.Helper()
	result := callRuntimeWireTool(t, registry, id, input)
	if !result.IsError {
		t.Fatalf("%s result = success, want policy rejection", id)
	}
}

func callRuntimeWireTool(t *testing.T, registry *tools.Registry, id toolspec.ID, input any) tools.Result {
	t.Helper()
	handler, ok := registry.Get(id)
	if !ok {
		t.Fatalf("missing %s handler", id)
	}
	encoded, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal %s input: %v", id, err)
	}
	toolCallID := "runtimewire-" + string(id)
	shortID := testsetup.ShellLogSessionShortID(t)
	ctx := tools.WithExecutionIdentity(context.Background(), tools.ExecutionIdentity{
		StepID:         "22222222-2222-4222-8222-222222222222",
		ToolCallID:     runtimeids.ToolCallID(toolCallID),
		SessionShortID: shortID,
	})
	ctx = tools.WithApprovalLifecycle(ctx, tools.NewApprovalLifecycle())
	result, err := handler.Call(ctx, tools.Call{
		ID:    runtimeids.ToolCallID(toolCallID),
		Name:  id,
		Input: encoded,
	})
	if err != nil {
		t.Fatalf("%s call: %v", id, err)
	}
	return result
}

func TestLocalToolRegistryBindingBindsExecutionCorrelationPerSuccessiveScope(t *testing.T) {
	workspace := t.TempDir()
	manager, err := shelltool.NewManager(t.TempDir(),
		shelltool.WithMinimumExecToBgTime(50*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("new shell manager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	binding, _, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimewirefixture.FilesystemContext(t, workspace),
		Enabled:             []toolspec.ID{toolspec.ToolExecCommand},
		MinimumExecToBgTime: 50 * time.Millisecond,
		ShellOutputMaxChars: 16_000,
		ModelContextWindow:  200_000,
		SupportsVision:      func() bool { return true },
		Background:          manager,
		ShellPostprocessor:  postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
	})
	if err != nil {
		t.Fatalf("new local tool registry binding: %v", err)
	}
	events := make(chan shelltool.Event, 6)
	manager.SetEventHandler(func(event shelltool.Event) bool {
		events <- event
		return true
	})
	nextEvent := func() shelltool.Event {
		t.Helper()
		select {
		case event := <-events:
			return event
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for shell event")
			return shelltool.Event{}
		}
	}
	startBackground := func(callID string) shelltool.Snapshot {
		t.Helper()
		handler, ok := binding.registry.Get(toolspec.ToolExecCommand)
		if !ok {
			t.Fatal("expected exec_command handler")
		}
		input, err := json.Marshal(map[string]any{
			"cmd":           "read -r release",
			"shell":         "/bin/sh",
			"login":         false,
			"tty":           true,
			"yield_time_ms": 50,
		})
		if err != nil {
			t.Fatalf("marshal exec_command input: %v", err)
		}
		result, err := handler.Call(executionfixture.ExecutionContext(t, context.Background(), callID), tools.Call{
			ID:    runtimeids.ToolCallID(callID),
			Name:  toolspec.ToolExecCommand,
			Input: input,
		})
		if err != nil {
			t.Fatalf("exec_command call: %v", err)
		}
		if result.IsError {
			t.Fatalf("exec_command result error: %s", string(result.Output))
		}
		if result.PresentationDelta == nil || !result.PresentationDelta.MovedToBackground {
			t.Fatalf("exec_command result did not move to background: %+v", result.PresentationDelta)
		}
		event := nextEvent()
		if event.Type != shelltool.EventBackgrounded {
			t.Fatalf("event type = %q, want %q", event.Type, shelltool.EventBackgrounded)
		}
		return event.Snapshot
	}
	assertCorrelation := func(location string, got *runtimeids.ExecutionCorrelation, want *runtimeids.ExecutionCorrelation) {
		t.Helper()
		if want == nil {
			if got != nil {
				t.Fatalf("%s execution correlation = %#v, want nil", location, *got)
			}
			return
		}
		if got == nil {
			t.Fatalf("%s execution correlation is nil", location)
		}
		if *got != *want {
			t.Fatalf("%s execution correlation = %#v, want %#v", location, *got, *want)
		}
	}

	correlationA, err := runtimeids.NewExecutionCorrelation(runtimeids.NewExecutionScopeID(), runtimeids.ResourceGeneration(1))
	if err != nil {
		t.Fatalf("new correlation A: %v", err)
	}
	if err := binding.BindExecutionCorrelation(&correlationA); err != nil {
		t.Fatalf("bind correlation A: %v", err)
	}
	snapshotA := startBackground("scope-a")
	assertCorrelation("scope A snapshot", snapshotA.ExecutionCorrelation, &correlationA)

	correlationB, err := runtimeids.NewExecutionCorrelation(runtimeids.NewExecutionScopeID(), runtimeids.ResourceGeneration(1))
	if err != nil {
		t.Fatalf("new correlation B: %v", err)
	}
	if err := binding.BindExecutionCorrelation(&correlationB); err != nil {
		t.Fatalf("bind correlation B: %v", err)
	}
	currentA, err := manager.Snapshot(snapshotA.ID)
	if err != nil {
		t.Fatalf("snapshot scope A after rebind: %v", err)
	}
	assertCorrelation("scope A snapshot after scope B bind", currentA.ExecutionCorrelation, &correlationA)
	snapshotB := startBackground("scope-b")
	assertCorrelation("scope B snapshot", snapshotB.ExecutionCorrelation, &correlationB)

	if err := binding.BindExecutionCorrelation(nil); err != nil {
		t.Fatalf("clear correlation: %v", err)
	}
	snapshotUnscoped := startBackground("scope-idle")
	assertCorrelation("unscoped snapshot", snapshotUnscoped.ExecutionCorrelation, nil)

	expectedByProcessID := map[string]*runtimeids.ExecutionCorrelation{
		snapshotA.ID:        &correlationA,
		snapshotB.ID:        &correlationB,
		snapshotUnscoped.ID: nil,
	}
	for processID := range expectedByProcessID {
		if _, err := manager.WriteStdin(context.Background(), shelltool.WriteRequest{
			SessionID: processID, Input: "\n", YieldTime: time.Millisecond,
		}); err != nil {
			t.Fatalf("release background process %s: %v", processID, err)
		}
	}
	for remaining := len(expectedByProcessID); remaining > 0; remaining-- {
		event := nextEvent()
		if event.Type != shelltool.EventCompleted {
			t.Fatalf("terminal event type = %q, want %q", event.Type, shelltool.EventCompleted)
		}
		want, ok := expectedByProcessID[event.Snapshot.ID]
		if !ok {
			t.Fatalf("unexpected terminal process ID %q", event.Snapshot.ID)
		}
		assertCorrelation("terminal event", event.Snapshot.ExecutionCorrelation, want)
		delete(expectedByProcessID, event.Snapshot.ID)
	}
	if len(expectedByProcessID) != 0 {
		t.Fatalf("missing terminal events for %d processes", len(expectedByProcessID))
	}
}

func TestRuntimeWiringExecCommandUsesEffectiveBuiltinWithSuppliedManager(t *testing.T) {
	root := t.TempDir()
	store := newRuntimeWireSession(t, root, "effective-builtin")
	background := newRuntimeWireShellManager(t)
	active := runtimeWireShellSettings(config.ShellPostprocessingModeBuiltin, nil)

	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		Settings:          active,
		EnabledTools:      []toolspec.ID{toolspec.ToolExecCommand},
		FilesystemContext: runtimeWireFilesystemContext(t, root),
		Client:            &runtimewireCaptureClient{},
	}, RuntimeDependencies{
		Store:      store,
		Background: background,
	})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
	if wiring.Background != background {
		t.Fatal("runtime wiring replaced the supplied global shell manager")
	}

	output := callRuntimeWireExec(t, wiring.LocalTools.registry, "printf '\\033[31mcolor\\033[0m'")
	if output != "color" {
		t.Fatalf("exec_command output = %q, want builtin output from supplied active settings", output)
	}
	if active.Shell.PostprocessingMode != config.ShellPostprocessingModeBuiltin {
		t.Fatalf("reported active shell mode = %q, want builtin", active.Shell.PostprocessingMode)
	}
}

func TestRuntimeWiringExecCommandUsesEffectiveHookAcrossWorkspaceRebind(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	store := newRuntimeWireSession(t, rootA, "effective-hook")
	effectiveHook := "EFFECTIVE"
	background := newRuntimeWireShellManager(t)
	effectiveHookPath := runtimeWireHookScript(t, effectiveHook)
	active := runtimeWireShellSettings(config.ShellPostprocessingModeUser, &effectiveHookPath)

	wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
		Settings:          active,
		EnabledTools:      []toolspec.ID{toolspec.ToolExecCommand},
		FilesystemContext: runtimeWireFilesystemContext(t, rootA),
		Client:            &runtimewireCaptureClient{},
	}, RuntimeDependencies{
		Store:      store,
		Background: background,
	})

	if err != nil {
		t.Fatalf("NewRuntimeWiring: %v", err)
	}
	t.Cleanup(func() { _ = wiring.Close() })
	if got := callRuntimeWireExec(t, wiring.LocalTools.registry, "printf original"); got != effectiveHook {
		t.Fatalf("effective hook output = %q, want %q", got, effectiveHook)
	}
	if err := wiring.LocalTools.ReplaceFilesystemContext(runtimewirefixture.FilesystemContext(t, rootB)); err != nil {
		t.Fatalf("rebind: %v", err)
	}
	if got := callRuntimeWireExec(t, wiring.LocalTools.registry, "printf rebound"); got != effectiveHook {
		t.Fatalf("effective hook output after rebind = %q, want %q", got, effectiveHook)
	}
	if active.Shell.PostprocessHook == nil || *active.Shell.PostprocessHook != effectiveHookPath {
		t.Fatalf("reported active hook = %#v, want %q", active.Shell.PostprocessHook, effectiveHookPath)
	}
}

func runtimeWireShellSettings(mode config.ShellPostprocessingMode, hookPath *string) config.Settings {
	var hook *string
	if hookPath != nil {
		copy := *hookPath
		hook = &copy
	}
	return config.Settings{
		Model:               "gpt-6-sol",
		ModelContextWindow:  200_000,
		Reviewer:            config.ReviewerSettings{Frequency: "off"},
		Timeouts:            config.Timeouts{ModelRequestSeconds: 1},
		ShellOutputMaxChars: 16_000,
		Shell: config.ShellSettings{
			PostprocessingMode: mode,
			PostprocessHook:    hook,
		},
	}
}

func runtimeWireHookScript(t *testing.T, replacement string) string {
	t.Helper()
	script := "#!/bin/sh\nprintf '{\"processed\":true,\"replaced_output\":\"" + replacement + "\"}'\n"
	return testsetup.WriteExecutable(t, "hook.sh", script)
}

func newRuntimeWireShellManager(t *testing.T) *shelltool.Manager {
	t.Helper()
	manager, err := shelltool.NewManager(t.TempDir(),
		shelltool.WithMinimumExecToBgTime(250*time.Millisecond),
	)
	if err != nil {
		t.Fatalf("new shell manager: %v", err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

func callRuntimeWireExec(t *testing.T, registry *tools.Registry, command string) string {
	t.Helper()
	handler, ok := registry.Get(toolspec.ToolExecCommand)
	if !ok {
		t.Fatal("expected exec_command handler")
	}
	input, err := json.Marshal(map[string]any{
		"cmd":           command,
		"shell":         "/bin/sh",
		"login":         false,
		"yield_time_ms": 1_000,
	})
	if err != nil {
		t.Fatalf("marshal exec_command input: %v", err)
	}
	result, err := handler.Call(executionfixture.ExecutionContext(t, context.Background(), "runtimewire-exec"), tools.Call{
		ID:    "runtimewire-exec",
		Name:  toolspec.ToolExecCommand,
		Input: input,
	})
	if err != nil {
		t.Fatalf("exec_command call: %v", err)
	}
	if result.IsError {
		t.Fatalf("exec_command result error: %s", string(result.Output))
	}
	var output string
	if err := json.Unmarshal(result.Output, &output); err != nil {
		t.Fatalf("decode exec_command output: %v", err)
	}
	return output
}

func TestNewLocalToolRegistryBindingRejectsEmptyWorkspaceRoot(t *testing.T) {
	_, _, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: tools.FilesystemContext{},
		Enabled:             []toolspec.ID{toolspec.ToolExecCommand},
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		SupportsVision:      func() bool { return true }})
	if !errors.Is(err, errWorkspaceRootRequired) {
		t.Fatalf("new local tool registry binding error = %v, want errWorkspaceRootRequired", err)
	}
}

func TestNewLocalToolRegistryBindingRejectsNonPositiveContextWindowForShellTools(t *testing.T) {
	for _, toolID := range []toolspec.ID{toolspec.ToolExecCommand, toolspec.ToolWriteStdin} {
		t.Run(string(toolID), func(t *testing.T) {
			_, _, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimeWireFilesystemContext(t, t.TempDir()),
				Enabled:             []toolspec.ID{toolID},
				ModelContextWindow:  0,
				MinimumExecToBgTime: 15 * time.Second,
				ShellOutputMaxChars: 16_000,
				SupportsVision:      func() bool { return true }})
			if err == nil {
				t.Fatal("accepted non-positive model context window for shell tool")
			}
		})
	}
}

func TestNewFilesystemContextValidatesNamedRoots(t *testing.T) {
	t.Parallel()
	executionRoot := t.TempDir()
	workingDirectory := filepath.Join(executionRoot, "nested")
	if err := os.Mkdir(workingDirectory, 0o755); err != nil {
		t.Fatalf("Mkdir working directory: %v", err)
	}
	if _, err := NewFilesystemContext(workingDirectory, executionRoot, "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFilesystemContext(filepath.Join(t.TempDir(), "outside"), executionRoot, "test"); err == nil {
		t.Fatal("accepted working directory outside execution target root")
	}
}

func TestNewFilesystemContextRequiresAvailableMandatoryRoots(t *testing.T) {
	executionRoot := t.TempDir()
	if _, err := NewFilesystemContext(filepath.Join(executionRoot, "missing"), executionRoot, "test"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing working directory error = %v, want os.ErrNotExist", err)
	}
	if _, err := NewFilesystemContext(executionRoot, filepath.Join(executionRoot, "missing"), "test"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing execution target error = %v, want os.ErrNotExist", err)
	}

}

func TestLocalToolRegistryBindingRebindRejectsEmptyWorkspaceRoot(t *testing.T) {
	root := t.TempDir()
	binding := newRuntimeWireBinding(t, root, toolspec.ToolExecCommand)
	if err := binding.ReplaceFilesystemContext(tools.FilesystemContext{}); !errors.Is(err, errWorkspaceRootRequired) {
		t.Fatalf("context replacement error = %v, want errWorkspaceRootRequired", err)
	}
}

func TestNewRuntimeWiringRejectsEmptyModelAfterBypassingConfigDefaults(t *testing.T) {
	root := t.TempDir()
	store, err := session.Create(root, "ws", root, sessioncontract.SessionCategoryMain, sessiontest.NewMemoryPersistence(session.EventLogVersionV2).Options()...)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}

	_, err = newTestRuntimeWiring(t, RuntimeInputs{
		Settings: config.Settings{
			Model:              "",
			ModelContextWindow: 272_000,
			Timeouts: config.Timeouts{
				ModelRequestSeconds: 1,
			},
			Shell: config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
		},
		EnabledTools:      []toolspec.ID{toolspec.ToolExecCommand},
		FilesystemContext: runtimeWireFilesystemContext(t, root),
	}, RuntimeDependencies{Store: store})

	if !errors.Is(err, runtime.ErrModelRequired) {
		t.Fatalf("expected runtime.ErrModelRequired, got %v", err)
	}
}

func TestReviewerModelCapabilitiesHonorExplicitFalseSources(t *testing.T) {
	locked := lockedModelCapabilitiesForConfig(
		"gpt-6-sol",
		config.ModelCapabilitiesOverride{SupportsReasoningEffort: false},
		llm.ProviderCapabilities{},
		map[string]config.Origin{"reviewer.model_capabilities.supports_reasoning_effort": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.model_capabilities.supports_reasoning_effort"}}},
		"reviewer.model_capabilities.supports_reasoning_effort",
		"reviewer.model_capabilities.supports_vision_inputs",
	)

	if locked.SupportsReasoningEffort {
		t.Fatalf("expected explicit reviewer reasoning false override to beat model contract, got %+v", locked)
	}
	if !locked.SupportsVisionInputs {
		t.Fatalf("expected default reviewer vision capability to come from model contract, got %+v", locked)
	}
}

func TestRuntimeWiringVisionDefaults(t *testing.T) {
	for _, test := range []struct {
		name       string
		providerID string
		override   *bool
		wantVision bool
	}{
		{name: "OpenAI default", providerID: "openai", wantVision: true},
		{name: "Codex default", providerID: "chatgpt-codex", wantVision: true},
		{name: "custom provider default", providerID: "openai-compatible", wantVision: false},
		{name: "explicit false", providerID: "openai", override: textutil.Value(false), wantVision: false},
		{name: "custom provider opt-in", providerID: "openai-compatible", override: textutil.Value(true), wantVision: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := session.Create(root, "ws", root, sessioncontract.SessionCategoryMain, sessiontest.NewMemoryPersistence(session.EventLogVersionV2).Options()...)
			if err != nil {
				t.Fatal(err)
			}
			caps, ok := llm.LookupProviderCapabilityContract(test.providerID)
			if !ok {
				t.Fatalf("unknown provider %q", test.providerID)
			}
			client := &runtimewireCaptureClient{
				caps: caps,
				responses: []llm.Response{{
					Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done")},
				}},
			}
			active := runtimeWireShellSettings(config.ShellPostprocessingModeBuiltin, nil)
			active.Model = "gpt-unknown-future"
			active = testsetup.ProviderSettings(active)
			definition := active.Connections[(*active.Connection)[0]]
			definition.Capabilities = config.ProviderCapabilitiesOverride{
				ProviderID: test.providerID, SupportsResponsesAPI: true,
				IsOpenAIFirstParty: caps.IsOpenAIFirstParty,
			}
			active.Connections[(*active.Connection)[0]] = definition
			sources := map[string]config.Origin{}
			if test.override != nil {
				active.ModelCapabilities.SupportsVisionInputs = *test.override
				sources["model_capabilities.supports_vision_inputs"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model_capabilities.supports_vision_inputs"}}

			}
			wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
				Settings:          active,
				EnabledTools:      []toolspec.ID{toolspec.ToolViewImage},
				Client:            client,
				Sources:           sources,
				FilesystemContext: runtimeWireFilesystemContext(t, root),
			}, RuntimeDependencies{
				Store:           store,
				GlobalConfigDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := wiring.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, err := wiring.Engine.SubmitUserMessage(context.Background(), "inspect"); err != nil {
				t.Fatal(err)
			}
			advertised := false
			for _, tool := range client.calls[0].Tools {
				if tool.Name == string(toolspec.ToolViewImage) {
					advertised = true
				}
			}
			if advertised != test.wantVision {
				t.Fatalf("view_image advertised = %t, want %t", advertised, test.wantVision)
			}
			imagePath := filepath.Join(root, "image.pdf")
			if err := os.WriteFile(imagePath, []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			input, err := json.Marshal(map[string]string{"path": imagePath})
			if err != nil {
				t.Fatal(err)
			}
			handler, ok := wiring.LocalTools.registry.Get(toolspec.ToolViewImage)
			if !ok {
				t.Fatal("missing view_image handler")
			}
			result, err := handler.Call(context.Background(), tools.Call{ID: "image", Name: toolspec.ToolViewImage, Input: input})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError == test.wantVision {
				t.Fatalf("view_image result = %+v, want vision %t", result, test.wantVision)
			}
		})
	}
}

func TestRuntimeWiringRawImageDetailUsesSelectedConnectionVariant(t *testing.T) {
	for _, test := range []struct {
		name       string
		connection config.ProviderConnection
		wantDetail string
	}{
		{
			name: "first-party Responses despite capability override",
			connection: config.ProviderConnection{
				Protocol: config.ConnectionResponses, Endpoint: textutil.Value(config.DefaultOpenAIResponsesEndpoint),
				Capabilities: config.ProviderCapabilitiesOverride{ProviderID: "compatible", SupportsResponsesAPI: true},
			},
			wantDetail: "original",
		},
		{
			name: "ChatGPT despite capability override",
			connection: config.ProviderConnection{
				Protocol:     config.ConnectionChatGPT,
				Capabilities: config.ProviderCapabilitiesOverride{ProviderID: "compatible", SupportsResponsesAPI: true},
			},
			wantDetail: "original",
		},
		{
			name: "compatible endpoint despite first-party override",
			connection: config.ProviderConnection{
				Protocol: config.ConnectionResponses, Endpoint: textutil.Value("https://example.test/v1"),
				Capabilities: config.ProviderCapabilitiesOverride{ProviderID: "openai", SupportsResponsesAPI: true, IsOpenAIFirstParty: true},
			},
			wantDetail: "auto",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			store := newRuntimeWireSession(t, root, "raw-image-detail")
			id := config.ConnectionID("selected")
			active := runtimeWireShellSettings(config.ShellPostprocessingModeBuiltin, nil)
			active.Model = "gpt-6-luna"
			active.ModelCapabilities.SupportsVisionInputs = true
			active.Connection = config.SingleConnection(id)
			active.ConnectionOrder = []config.ConnectionID{id}
			active.Connections = map[config.ConnectionID]config.ProviderConnection{id: test.connection}

			wiring, err := newTestRuntimeWiring(t, RuntimeInputs{
				Settings:          active,
				EnabledTools:      []toolspec.ID{toolspec.ToolViewImage},
				Client:            &runtimewireCaptureClient{},
				FilesystemContext: runtimeWireFilesystemContext(t, root),
			}, RuntimeDependencies{
				Store:           store,
				GlobalConfigDir: t.TempDir(),
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := wiring.Close(); err != nil {
					t.Error(err)
				}
			})

			var imageBytes bytes.Buffer
			if err := png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
				t.Fatal(err)
			}
			imagePath := filepath.Join(root, "image.png")
			if err := os.WriteFile(imagePath, imageBytes.Bytes(), 0o600); err != nil {
				t.Fatal(err)
			}
			handler, ok := wiring.LocalTools.registry.Get(toolspec.ToolViewImage)
			if !ok {
				t.Fatal("missing view_image handler")
			}
			result, err := handler.Call(context.Background(), tools.Call{
				ID: "raw-image", Name: toolspec.ToolViewImage,
				Input: json.RawMessage(`{"path":"image.png","raw":true}`),
			})
			if err != nil {
				t.Fatal(err)
			}
			if result.IsError {
				t.Fatalf("view_image failed: %s", result.Output)
			}
			var items []struct {
				Type     string `json:"type"`
				Detail   string `json:"detail"`
				ImageURL string `json:"image_url"`
			}
			if err := json.Unmarshal(result.Output, &items); err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || items[0].Type != "input_image" || items[0].Detail != test.wantDetail {
				t.Fatalf("raw image content = %+v, want detail %q", items, test.wantDetail)
			}
			payload, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(items[0].ImageURL, "data:image/png;base64,"))
			if err != nil || !bytes.Equal(payload, imageBytes.Bytes()) {
				t.Fatalf("raw image bytes = %d bytes, want original %d bytes: %v", len(payload), imageBytes.Len(), err)
			}
		})
	}
}

func TestReviewerModelCapabilitiesHonorInheritedExplicitFalseSources(t *testing.T) {
	locked := lockedModelCapabilitiesForConfig(
		"gpt-6-sol",
		config.ModelCapabilitiesOverride{SupportsReasoningEffort: false},
		llm.ProviderCapabilities{},
		map[string]config.Origin{"model_capabilities.supports_reasoning_effort": {Kind: config.SourceInput, Property: config.PropertyAddress{Key: "model_capabilities.supports_reasoning_effort"}}},
		"reviewer.model_capabilities.supports_reasoning_effort",
		"reviewer.model_capabilities.supports_vision_inputs",
	)

	if locked.SupportsReasoningEffort {
		t.Fatalf("expected inherited explicit reviewer reasoning false override to beat model contract, got %+v", locked)
	}
	if !locked.SupportsVisionInputs {
		t.Fatalf("expected default reviewer vision capability to come from model contract, got %+v", locked)
	}
}

type testLogger struct {
	lines []string
}

func (l *testLogger) Logf(format string, args ...any) {
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *testLogger) String() string {
	return strings.Join(l.lines, "\n")
}

func outsideNonTempDir(t *testing.T) string {
	t.Helper()
	return testsetup.NonTemporaryDirectory(
		t,
		"kent-runtimewire-outside-",
		tools.IsPathInTemporaryDir,
	)
}

func newRuntimeWireSession(t *testing.T, root string, name string) *session.Store {
	t.Helper()
	return newRuntimeWireSessionWithPersistence(t, root, name, sessiontest.NewMemoryPersistence(session.EventLogVersionV2))
}

func newRuntimeWireSessionWithPersistence(t *testing.T, root, name string, persistence *sessiontest.Persistence) *session.Store {
	t.Helper()
	store, err := session.Create(root, name, root, sessioncontract.SessionCategoryMain, persistence.Options()...)
	if err != nil {
		t.Fatalf("create store %s: %v", name, err)
	}
	return store
}

func materializedRuntimeWireEventLog(t *testing.T, store *session.Store) session.MaterializedEventLog {
	t.Helper()
	eventLog, err := store.MaterializeEventLog()
	if err != nil {
		t.Fatalf("materialize runtimewire event log: %v", err)
	}
	return eventLog
}

func newRuntimeWireToolRegistry(t *testing.T, workspace string, enabled ...toolspec.ID) (*tools.Registry, *askquestion.AskQuestionBroker) {
	t.Helper()
	return newRuntimeWireLoggedToolRegistry(t, workspace, nil, enabled...)
}

func newRuntimeWireLoggedToolRegistry(t *testing.T, workspace string, logger Logger, enabled ...toolspec.ID) (*tools.Registry, *askquestion.AskQuestionBroker) {
	t.Helper()
	binding, broker, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimewirefixture.FilesystemContext(t, workspace),
		GlobalConfigDir:     t.TempDir(),
		Enabled:             enabled,
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		ModelContextWindow:  200_000,
		SupportsVision:      func() bool { return true },
		Logger:              logger,
		ShellPostprocessor:  postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
	})
	if err != nil {
		t.Fatalf("build tool registry: %v", err)
	}
	return binding.registry, broker
}

func newRuntimeWireToolRegistryWithConfig(t *testing.T, workspace string, configRoot string, allowNonCwdEdits bool, enabled ...toolspec.ID) (*tools.Registry, *askquestion.AskQuestionBroker) {
	t.Helper()
	binding, broker, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimewirefixture.FilesystemContext(t, workspace),
		Enabled:             enabled,
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		ModelContextWindow:  200_000,
		AllowNonCwdEdits:    allowNonCwdEdits,
		SupportsVision:      func() bool { return true },
		GlobalConfigDir:     configRoot,
		ShellPostprocessor:  postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
	})
	if err != nil {
		t.Fatalf("build tool registry: %v", err)
	}
	return binding.registry, broker
}

func newRuntimeWireBinding(t *testing.T, workspace string, enabled ...toolspec.ID) *LocalToolRegistryBinding {
	t.Helper()
	binding, _, _, err := NewLocalToolRegistryBinding(LocalToolRegistryOptions{WorkspaceMembership: emptyWorkspaceMembership{}, FilesystemContext: runtimewirefixture.FilesystemContext(t, workspace),
		GlobalConfigDir:     t.TempDir(),
		Enabled:             enabled,
		MinimumExecToBgTime: 15 * time.Second,
		ShellOutputMaxChars: 16_000,
		ModelContextWindow:  200_000,
		SupportsVision:      func() bool { return true },
		ShellPostprocessor:  postprocessfixture.NewRunner(t, postprocess.Settings{Mode: config.ShellPostprocessingModeBuiltin}),
	})
	if err != nil {
		t.Fatalf("new local tool registry binding: %v", err)
	}
	return binding
}

func newRuntimeWireEngine(t *testing.T, store *session.Store, client llm.Client, cfg ...runtime.Config) *runtime.Engine {
	t.Helper()
	engineConfig := runtime.Config{Model: "gpt-6-sol"}
	if len(cfg) > 0 {
		engineConfig = cfg[0]
	}
	eng, err := runtime.New(
		store,
		materializedRuntimeWireEventLog(t, store),
		client,
		tools.NewRegistry(),
		engineConfig,
	)
	if err != nil {
		t.Fatalf("new runtime: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := eng.Close(); closeErr != nil {
			t.Fatalf("close runtime: %v", closeErr)
		}
	})
	return eng
}

func shellPwdOutput(t *testing.T, registry *tools.Registry) string {
	t.Helper()
	handler, ok := registry.Get(toolspec.ToolExecCommand)
	if !ok {
		t.Fatal("expected exec_command handler")
	}
	result, err := handler.Call(executionfixture.ExecutionContext(t, context.Background(), "call-pwd"), tools.Call{ID: "call-pwd", Name: toolspec.ToolExecCommand, Input: json.RawMessage(`{"cmd":"pwd"}`)})
	if err != nil {
		t.Fatalf("exec_command call: %v", err)
	}
	var payload string
	if err := json.Unmarshal(result.Output, &payload); err != nil {
		t.Fatalf("decode exec_command output: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(payload), "\n")
	if len(lines) == 0 {
		t.Fatalf("expected exec_command output, got %q", payload)
	}
	return canonicalPathForTest(t, strings.TrimSpace(lines[len(lines)-1]))
}

func canonicalPathForTest(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("canonicalize path %q: %v", path, err)
	}
	return filepath.Clean(canonical)
}

type busyToggleFakeClient struct {
	mu        sync.Mutex
	responses []llm.Response
	calls     int
}

type runtimewireCaptureClient struct {
	mu        sync.Mutex
	caps      llm.ProviderCapabilities
	responses []llm.Response
	calls     []llm.Request
}

func (f *runtimewireCaptureClient) Generate(ctx context.Context, req llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if len(f.responses) == 0 {
		return llm.Response{}, scriptedllm.ErrScriptExhausted
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	return resp, nil
}

func (f *runtimewireCaptureClient) ProviderCapabilities(context.Context) (llm.ProviderCapabilities, error) {
	return f.caps, nil
}

func (f *runtimewireCaptureClient) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *busyToggleFakeClient) Generate(ctx context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if len(f.responses) == 0 {
		return llm.Response{}, scriptedllm.ErrScriptExhausted
	}
	resp := f.responses[0]
	f.responses = f.responses[1:]
	return resp, nil
}

func (f *busyToggleFakeClient) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}
