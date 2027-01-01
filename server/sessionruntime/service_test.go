package sessionruntime

import (
	"bytes"
	"context"
	"core/server/runlog"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"core/internal/testharness/httpclient"
	"core/internal/testharness/requestfixture"
	"core/internal/testharness/testsetup"
	"core/prompts"
	runtimepkg "core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/llm"
	"core/server/metadata"
	"core/server/runtimewire"
	"core/server/sessionstore"
	"core/server/sessionstore/sessiontest"
	"core/server/tools"
	shelltool "core/server/tools/shell"
	"core/shared/config"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/textutil"
	"core/shared/toolspec"
	"golang.org/x/sync/semaphore"
)

func planActivation(ctx context.Context, planner launch.Planner, request launch.SessionRequest) (launch.SessionPlan, error) {
	id, _ := request.Intent.SessionID()
	record, err := planner.ResolveExistingSession(ctx, id)
	if err != nil {
		return launch.SessionPlan{}, err
	}
	prepared, _, err := planner.PrepareExistingSelection(ctx, request.Mode, serverapi.RunPromptOverrides{}, *record.Meta)
	if err != nil {
		return launch.SessionPlan{}, err
	}
	plan, _, err := planner.PlanPersistedSessionWithPreparedOverrides(ctx, request, record, prepared, launch.RunPromptOverrideOptions{})
	return plan, err
}

func activationSettings(settings config.Settings) launch.RuntimeSettings {
	return launch.RuntimeSettings{
		ActiveSettings: settings, QuestionsEnabled: true, AutoCompactionEnabled: true,
		Source: config.SourceReport{Sources: map[string]config.Origin{}},
	}
}

func activationDescriptor(t testing.TB, id runtimeids.SessionID) session.SessionDescriptor {
	t.Helper()
	descriptor, err := session.NewOpenSessionDescriptor(id)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func TestSyncExecutionTargetAfterCompactionDeliversSwitch(t *testing.T) {
	previousSwitch, previousCompaction := prompts.WorktreeModePrompt, prompts.WorktreePostCompactionPrompt
	prompts.WorktreeModePrompt, prompts.WorktreePostCompactionPrompt = "{{branch}}", "{{cwd}}"
	t.Cleanup(func() {
		prompts.WorktreeModePrompt, prompts.WorktreePostCompactionPrompt = previousSwitch, previousCompaction
	})
	for _, dormant := range []bool{false, true} {
		t.Run(fmt.Sprint(dormant), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fixture := newSessionRuntimeFixture(t)
				initial := &session.WorktreeReminderState{
					Mode: session.WorktreeReminderModeEnter,
					WorktreeContext: session.WorktreeContext{
						Branch: new("source"), WorktreePath: fixture.config.WorkspaceRoot,
						WorkspaceRoot: fixture.config.WorkspaceRoot, EffectiveCwd: fixture.config.WorkspaceRoot,
					},
				}
				if err := fixture.store.SetWorktreeReminderState(initial); err != nil {
					t.Fatal(err)
				}
				client := &sessionRuntimeTestLLMClient{responses: []llm.Response{
					{Assistant: llm.Message{Role: llm.RoleAssistant, Phase: new(llm.MessagePhaseFinal), Content: new("initial")}},
					{Assistant: llm.Message{Role: llm.RoleAssistant, Phase: new(llm.MessagePhaseFinal), Content: new("summary")}},
					{Assistant: llm.Message{Role: llm.RoleAssistant, Phase: new(llm.MessagePhaseFinal), Content: new("done")}},
				}}
				fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
					RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
						return client, nil
					},
				})
				settings := testsetup.ProviderSettings(config.DefaultOnboardingSettings())
				settings.CompactionMode = config.CompactionModeLocal
				settings.Reviewer.Frequency = "off"
				request := launch.SessionPlan{
					Descriptor:      activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
					RuntimeSettings: activationSettings(settings),
				}
				err := fixture.api.ActivateSessionRuntime(t.Context(), request)
				if err != nil {
					t.Fatal(err)
				}
				id, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
				if err != nil {
					t.Fatal(err)
				}
				if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
					if _, err := engine.SubmitUserMessage(ctx, "start"); err != nil {
						return err
					}
					if err := engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{}, nil); err != nil {
						return err
					}
					deadline := time.Now().Add(5 * time.Second)
					for (engine.CompactionCount() == 0 || engine.ActiveRun() != nil) && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
					}
					if engine.CompactionCount() != 1 || engine.ActiveRun() != nil {
						return errors.New("compaction did not finish before target synchronization")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if dormant {
					time.Sleep(3 * time.Minute)
					synctest.Wait()
				}
				root := t.TempDir()
				target := &session.WorktreeReminderState{
					Mode: session.WorktreeReminderModeEnter,
					WorktreeContext: session.WorktreeContext{
						Branch: new("target"), WorktreePath: root,
						WorkspaceRoot: fixture.config.WorkspaceRoot, EffectiveCwd: root,
					},
				}
				if err := fixture.authority.SyncExecutionTarget(t.Context(), id.String(), &worktreepb.SessionExecutionTarget{
					WorkspaceRoot: fixture.config.WorkspaceRoot, EffectiveWorkdir: root,
					Worktree: &worktreepb.SessionExecutionWorktreeTarget{Root: root},
				}, target); err != nil {
					t.Fatal(err)
				}
				if dormant {
					if err := fixture.api.ActivateSessionRuntime(t.Context(), request); err != nil {
						t.Fatal(err)
					}
				}
				if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
					_, err := engine.SubmitUserMessage(ctx, "continue")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				requests := client.requestSnapshot()
				if len(requests) != 3 {
					t.Fatalf("provider requests = %d, want initial, summary, continuation", len(requests))
				}
				count := 0
				for _, item := range requests[2].Items {
					if item.WorktreeContext != nil {
						count++
						if item.WorktreeContext.EffectiveCwd != root || item.Content == nil || *item.Content != *target.Branch {
							t.Fatal("target synchronization did not deliver the switch template for the new worktree")
						}
					}
				}
				if count != 1 {
					t.Fatalf("worktree contexts = %d, want one", count)
				}
			})
		})
	}
}

func TestLaunchRetainsFirstExplicitToolListAcrossReopening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newFileSessionRuntimeFixture(t)
		workspaceConfig := filepath.Join(fixture.config.WorkspaceRoot, config.ConfigDirName)
		if err := os.MkdirAll(workspaceConfig, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspaceConfig, "config.toml"), []byte(`
[subagents.worker.tools]
patch = false
shell = true
`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := fixture.store.SetContinuationContext(session.ContinuationContext{AgentRole: new("worker")}); err != nil {
			t.Fatal(err)
		}
		client := &sessionRuntimeTestLLMClient{responses: []llm.Response{
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("first"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}},
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("summary"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}},
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("after compaction"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}},
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("after reopening"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}},
			{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("fork answer"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}},
		}}
		var firstRuntimeSources map[string]config.Origin
		fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
			RuntimeClientFactory: func(_ context.Context, req runtimewire.RuntimeClientRequest) (llm.Client, error) {
				if req.Purpose == runtimewire.RuntimeClientPurposeMain && firstRuntimeSources == nil {
					firstRuntimeSources = req.Sources
				}
				return client, nil
			},
		})
		t.Setenv("KENT_TOOLS", "exec_command")
		cfg, err := config.Load(fixture.config.WorkspaceRoot, fixture.config.WorkspaceRoot, config.LoadOptions{
			ConfigRoot: fixture.config.PersistenceRoot, Tools: "patch",
		})
		if err != nil {
			t.Fatal(err)
		}
		planner := launch.Planner{
			Config: cfg, ContainerDir: filepath.Dir(fixture.store.Dir()),
			StoreOptions:      fixture.metadata.AuthoritativeSessionStoreOptions(),
			PersistedSessions: fixture.metadata, ExecutionTargets: fixture.metadata, SessionProjects: fixture.metadata, ManagedWorktreeRoots: fixture.metadata,
		}
		id, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
		if err != nil {
			t.Fatal(err)
		}
		request := launch.SessionRequest{Mode: launch.ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(id)}
		plan, err := planActivation(t.Context(), planner, request)
		if err != nil {
			t.Fatal(err)
		}
		err = fixture.api.ActivateSessionRuntime(t.Context(), plan)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range []string{"tools.patch", "tools.shell"} {
			origin := firstRuntimeSources[tool]
			if origin.Kind != config.SourceCLI || origin.Option == nil || *origin.Option != "--tools" {
				t.Fatalf("first activation attribution for %s: %+v, want --tools", tool, origin)
			}
		}
		record, err := fixture.metadata.ResolvePersistedSession(t.Context(), id.String())
		if err != nil {
			t.Fatal(err)
		}
		override := serverapi.RunPromptOverrides{Tools: "exec_command"}
		prepared, err := launch.PrepareRunPromptOverridesWithContext(t.Context(), cfg, override, launch.RunPromptPreparationContext{Mode: launch.ModeInteractive})
		if err != nil {
			t.Fatal(err)
		}
		projected, _, err := planner.PlanPersistedSessionWithPreparedOverrides(t.Context(), request, record, prepared, launch.RunPromptOverrideOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(projected.EnabledTools, []toolspec.ID{toolspec.ToolPatch}) {
			t.Fatalf("prepared later list replaced an unlocked Session selection: %v", projected.EnabledTools)
		}
		checkReusedSource := func(sources map[string]config.Origin) {
			t.Helper()
			for _, tool := range []string{"tools.patch", "tools.shell"} {
				origin := sources[tool]
				if origin.Kind != config.SourceSession || origin.Option != nil || origin.RetainedSessionID == nil || *origin.RetainedSessionID != id {
					t.Fatalf("reused list attribution for %s: %+v, want owning Session %s", tool, origin, id)
				}
			}
		}
		checkReusedSource(projected.Source.Sources)
		t.Setenv("KENT_TOOLS", "")
		if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
			if _, err := engine.SubmitUserMessage(ctx, "first"); err != nil {
				return err
			}
			if err := engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{}, nil); err != nil {
				return err
			}
			deadline := time.Now().Add(5 * time.Second)
			for (engine.CompactionCount() == 0 || engine.ActiveRun() != nil) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if engine.CompactionCount() == 0 || engine.ActiveRun() != nil {
				return errors.New("compaction did not complete")
			}
			_, err := engine.SubmitUserMessage(ctx, "after compaction")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		requests := client.requestSnapshot()
		if len(requests) != 3 {
			t.Fatalf("provider requests = %d, want first turn, compaction, next turn", len(requests))
		}
		for _, index := range []int{0, 2} {
			if len(requests[index].Tools) != 1 || requests[index].Tools[0].Name != string(toolspec.ToolPatch) {
				t.Fatalf("provider request %d changed retained tools: %+v", index, requests[index].Tools)
			}
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		for _, tools := range []string{"", "exec_command"} {
			planner.Config, err = config.Load(fixture.config.WorkspaceRoot, fixture.config.WorkspaceRoot, config.LoadOptions{ConfigRoot: fixture.config.PersistenceRoot, Tools: tools})
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := planActivation(t.Context(), planner, request)
			if err != nil {
				t.Fatal(err)
			}
			if reopened.Continuation == nil || reopened.Continuation.AgentRole == nil || *reopened.Continuation.AgentRole != "worker" {
				t.Fatalf("reopen lost the persisted Agent role: %+v", reopened.Continuation)
			}
			if !reflect.DeepEqual(reopened.EnabledTools, []toolspec.ID{toolspec.ToolPatch}) {
				t.Fatalf("reopen with tools %q changed the first list: %v", tools, reopened.EnabledTools)
			}
			checkReusedSource(reopened.Source.Sources)
			if err := fixture.api.ActivateSessionRuntime(t.Context(), reopened); err != nil {
				t.Fatal(err)
			}
		}
		reopened, err := planActivation(t.Context(), planner, request)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(reopened.EnabledTools, []toolspec.ID{toolspec.ToolPatch}) {
			t.Fatalf("later activation replaced the retained selection: %v", reopened.EnabledTools)
		}
		if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
			_, err := engine.SubmitUserMessage(ctx, "after reopening")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		requests = client.requestSnapshot()
		if len(requests) != 4 || len(requests[3].Tools) != 1 || requests[3].Tools[0].Name != string(toolspec.ToolPatch) {
			t.Fatal("a recreated runtime lost the original tool list")
		}
		parent, err := session.OpenByID(fixture.config.PersistenceRoot, id.String(), fixture.metadata.AuthoritativeSessionStoreOptions()...)
		if err != nil {
			t.Fatal(err)
		}
		parentMeta := parent.Meta()
		log, err := parent.MaterializeEventLog()
		if err != nil {
			t.Fatal(err)
		}
		window, err := log.ReadRecentRecords(64)
		if err != nil {
			t.Fatal(err)
		}
		var cut *int64
		for _, record := range window.Records {
			payload, err := record.Payload()
			if err != nil {
				t.Fatal(err)
			}
			if message, ok := payload.(session.MessageRecord); ok && message.Role == session.MessageRoleUser {
				cut = textutil.Value(record.Seq())
			}
		}
		if cut == nil {
			t.Fatal("missing rollback user message")
		}
		child, _, err := session.ForkAtUserMessage(log, *cut, "tools fork", sessioncontract.SessionCategoryMain, session.ForkThinking{Desired: "medium"})
		if err != nil {
			t.Fatal(err)
		}
		if child.Meta().RetainedToolSelection != nil {
			t.Fatal("rollback inherited its parent's retained tool list")
		}
		childID, err := runtimeids.ParseSessionID(child.Meta().SessionID)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("KENT_WEB_SEARCH", "off")
		planner.Config, err = config.Load(fixture.config.WorkspaceRoot, fixture.config.WorkspaceRoot, config.LoadOptions{ConfigRoot: fixture.config.PersistenceRoot, Tools: "exec_command", Model: "different-child-config"})
		if err != nil {
			t.Fatal(err)
		}
		forkPlan, err := planActivation(t.Context(), planner, launch.SessionRequest{Mode: launch.ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(childID)})
		if err != nil {
			t.Fatal(err)
		}
		if forkPlan.Locked != nil {
			t.Fatal("interactive fork started with its source's generation snapshot")
		}
		if err := fixture.api.ActivateSessionRuntime(t.Context(), forkPlan); err != nil {
			t.Fatal(err)
		}
		if err := fixture.authority.WithCurrentRuntime(t.Context(), childID, func(ctx context.Context, engine *runtimepkg.Engine) error {
			_, err := engine.SubmitUserMessage(ctx, "fork turn")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		requests = client.requestSnapshot()
		last := requests[len(requests)-1]
		if len(last.Tools) != 1 || last.Tools[0].Name != string(toolspec.ToolExecCommand) {
			t.Fatalf("rollback first request used copied tools: %v", last.Tools)
		}
		childRecord, err := fixture.metadata.ResolvePersistedSession(t.Context(), childID.String())
		if err != nil {
			t.Fatal(err)
		}
		childLock := childRecord.Meta.Locked
		if last.Model != planner.Config.Settings.Model || childLock.Model != planner.Config.Settings.Model ||
			childLock.WebSearchMode != planner.Config.Settings.WebSearch {
			t.Fatalf("rollback did not adopt fresh interactive settings: model %s/%s, web %s/%s",
				last.Model, planner.Config.Settings.Model, childLock.WebSearchMode, planner.Config.Settings.WebSearch)
		}
		parentRecord, err := fixture.metadata.ResolvePersistedSession(t.Context(), id.String())
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(parentMeta.Locked, parentRecord.Meta.Locked) || !reflect.DeepEqual(parentMeta.RetainedToolSelection, parentRecord.Meta.RetainedToolSelection) {
			t.Fatal("rollback changed its parent's contract or retained list")
		}
	})
}

func TestOlderSessionAdoptsToolListAtCompactionBoundary(t *testing.T) {
	fixture := newFileSessionRuntimeFixture(t)
	client := &sessionRuntimeTestLLMClient{}
	for _, answer := range []string{"first", "before compaction", "summary", "after compaction"} {
		client.responses = append(client.responses, llm.Response{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: &answer, Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		})
	}
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) { return client, nil },
	})
	id, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	open := func(tools string) {
		t.Helper()
		cfg, err := config.Load(fixture.config.WorkspaceRoot, fixture.config.WorkspaceRoot, config.LoadOptions{ConfigRoot: fixture.config.PersistenceRoot, Tools: tools})
		if err != nil {
			t.Fatal(err)
		}
		planner := launch.Planner{Config: cfg, ContainerDir: filepath.Dir(fixture.store.Dir()), PersistedSessions: fixture.metadata, ExecutionTargets: fixture.metadata, SessionProjects: fixture.metadata, ManagedWorktreeRoots: fixture.metadata}
		plan, err := planActivation(t.Context(), planner, launch.SessionRequest{Mode: launch.ModeInteractive, Intent: serverapi.OpenExistingSessionLaunchIntent(id)})
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.api.ActivateSessionRuntime(t.Context(), plan); err != nil {
			t.Fatal(err)
		}
	}
	turn := func(message string) {
		t.Helper()
		if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
			_, err := engine.SubmitUserMessage(ctx, message)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	readMeta := func() session.Meta {
		t.Helper()
		record, err := fixture.metadata.ResolvePersistedSession(t.Context(), id.String())
		if err != nil {
			t.Fatal(err)
		}
		return *record.Meta
	}
	open("")
	turn("first")
	before := readMeta()
	if before.RetainedToolSelection != nil || before.Locked == nil {
		t.Fatalf("older Session must have a contract without an inferred list: %+v", before)
	}
	open("patch")
	adopted := readMeta()
	if adopted.RetainedToolSelection == nil || !reflect.DeepEqual(before.Locked, adopted.Locked) || before.LastSequence != adopted.LastSequence {
		t.Fatal("adoption must retain the list without changing locked history")
	}
	turn("before compaction")
	requests := client.requestSnapshot()
	if len(requests) != 2 || !reflect.DeepEqual(requests[0].Tools, requests[1].Tools) {
		t.Fatal("an adopted list must not change requests before compaction")
	}
	if err := fixture.authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
		if err := engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{}, nil); err != nil {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for (engine.CompactionCount() == 0 || engine.ActiveRun() != nil) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if engine.CompactionCount() == 0 || engine.ActiveRun() != nil {
			return errors.New("compaction did not complete")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	open("")
	turn("after compaction")
	requests = client.requestSnapshot()
	if len(requests) != 4 {
		t.Fatalf("provider requests = %d, want two turns, compaction and another turn", len(requests))
	}
	if len(requests[3].Tools) != 1 || requests[3].Tools[0].Name != string(toolspec.ToolPatch) {
		names := make([]string, 0, len(requests[3].Tools))
		for _, tool := range requests[3].Tools {
			names = append(names, tool.Name)
		}
		t.Fatalf("post-compaction request must use the adopted list: %v", names)
	}
}

type sessionRuntimeTestLLMClient struct {
	responses []llm.Response
	mu        sync.Mutex
	requests  []llm.Request
	final     chan struct{}
	finalOnce sync.Once
}

func (c *sessionRuntimeTestLLMClient) Generate(_ context.Context, request llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.mu.Lock()
	captured := request
	captured.Items = llm.CloneResponseItems(request.Items)
	captured.Tools = append([]llm.Tool(nil), request.Tools...)
	c.requests = append(c.requests, captured)
	if len(c.responses) == 0 {
		c.mu.Unlock()
		return llm.Response{}, nil
	}
	resp := c.responses[0]
	c.responses = c.responses[1:]
	c.mu.Unlock()
	if resp.Assistant.Phase != nil && *resp.Assistant.Phase == llm.MessagePhaseFinal && c.final != nil {
		c.finalOnce.Do(func() { close(c.final) })
	}
	return resp, nil
}

func (c *sessionRuntimeTestLLMClient) requestSnapshot() []llm.Request {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]llm.Request, len(c.requests))
	for index := range c.requests {
		out[index] = c.requests[index]
		out[index].Items = llm.CloneResponseItems(c.requests[index].Items)
	}
	return out
}

type blockingLLMClient struct {
	entered     chan struct{}
	enteredOnce sync.Once
	release     chan struct{}
}

func (c *blockingLLMClient) Generate(_ context.Context, _ llm.Request, _ llm.StreamCallbacks) (llm.Response, error) {
	c.enteredOnce.Do(func() { close(c.entered) })
	<-c.release
	return llm.Response{
		Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
		Usage:     llm.Usage{WindowTokens: 200000},
	}, nil
}

func TestAppendRecoveredWarningIfNeededPersistsOnce(t *testing.T) {
	fixture := newFileSessionRuntimeFixture(t)
	warning := "generated warning"
	if err := fixture.store.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable: %v", err)
	}
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RecoveredWarningProvider: func() (string, bool, error) { return warning, true, nil },
	})
	if err := appendRecoveredWarning(fixture.store, fixture.api.options.RecoveredWarningProvider); err != nil {
		t.Fatalf("append warning: %v", err)
	}
	if err := appendRecoveredWarning(fixture.store, fixture.api.options.RecoveredWarningProvider); err != nil {
		t.Fatalf("append duplicate warning: %v", err)
	}
	count := recoveredWarningEntryCount(t, fixture.store, warning)
	if count != 1 {
		t.Fatalf("warning count = %d, want 1", count)
	}
	if !fixture.store.Meta().GeneratedRecoveredWarningIssued {
		t.Fatal("expected generated recovered warning marker to be persisted")
	}
	reopened, err := session.OpenByID(fixture.config.PersistenceRoot, fixture.store.Meta().SessionID, fixture.metadata.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if !reopened.Meta().GeneratedRecoveredWarningIssued {
		t.Fatal("expected generated recovered warning marker to survive reopen")
	}
	if err := appendRecoveredWarning(reopened, fixture.api.options.RecoveredWarningProvider); err != nil {
		t.Fatalf("append warning after reopen: %v", err)
	}
	reopenedCount := recoveredWarningEntryCount(t, reopened, warning)
	if reopenedCount != 1 {
		t.Fatalf("reopened warning count = %d, want 1", reopenedCount)
	}
}

func TestAppendRecoveredWarningCommitsMarkerWithEventBeforeObserverFailure(t *testing.T) {
	persistence := sessiontest.NewPersistence()
	gate := sessiontest.NewPersistenceGate(persistence)
	projectSessionsDir := t.TempDir()
	workspaceRoot := t.TempDir()
	store, err := session.Create(
		projectSessionsDir,
		filepath.Base(projectSessionsDir),
		workspaceRoot,
		sessioncontract.SessionCategoryMain,
		append(persistence.Options(), session.WithPersistenceObserver(gate))...,
	)
	if err != nil {
		t.Fatalf("create gated session: %v", err)
	}
	warning := "generated warning"
	observerErr := errors.New("warning metadata observer failed")
	gate.FailAfterCommitWhen(func(snapshot session.PersistedStoreSnapshot) bool {
		return snapshot.Meta.GeneratedRecoveredWarningIssued
	}, observerErr)

	if err := appendRecoveredWarning(
		store,
		func() (string, bool, error) { return warning, true, nil },
	); !errors.Is(err, observerErr) {
		t.Fatalf("append warning error = %v, want %v", err, observerErr)
	}
	if !store.Meta().GeneratedRecoveredWarningIssued {
		t.Fatal("committed warning append did not retain its metadata marker")
	}

	reopened, err := session.OpenByID(
		projectSessionsDir,
		store.Meta().SessionID,
		persistence.Options()...,
	)
	if err != nil {
		t.Fatalf("reopen committed warning: %v", err)
	}
	if !reopened.Meta().GeneratedRecoveredWarningIssued {
		t.Fatal("reopened warning lost its atomic metadata marker")
	}
	if err := appendRecoveredWarning(
		reopened,
		func() (string, bool, error) { return warning, true, nil },
	); err != nil {
		t.Fatalf("retry warning after reopen: %v", err)
	}
	if count := recoveredWarningEntryCount(t, reopened, warning); count != 1 {
		t.Fatalf("warning count after committed retry = %d, want 1", count)
	}
}

func TestAppendRecoveredWarningIfNeededSurfacesProviderError(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	providerErr := errors.New("recovered dir unreadable")
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RecoveredWarningProvider: func() (string, bool, error) {
			return "", false, providerErr
		},
	})
	if err := appendRecoveredWarning(fixture.store, fixture.api.options.RecoveredWarningProvider); !errors.Is(err, providerErr) {
		t.Fatalf("warning lookup error = %v, want %v", err, providerErr)
	}
}

func TestActivateSessionRuntimeRetainsTargetWhenProjectionFails(t *testing.T) {
	fixture := newFileSessionRuntimeFixture(t)
	id, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.metadata.Close(); err != nil {
		t.Fatal(err)
	}
	err = fixture.api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, id),
		RuntimeSettings: launch.RuntimeSettings{
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
		},
	})
	var target *serverapi.SessionTargetError
	if err == nil || !errors.As(err, &target) || target.SessionID() == nil || *target.SessionID() != id || target.Projection() != nil {
		t.Fatalf("activation projection failure lost canonical target: %v", err)
	}
}

func TestServicePassesRuntimeClientFactoryIntoInteractiveRuntime(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	if err := fixture.store.MarkModelDispatchLocked(session.LockedContract{Model: "gpt-6-sol"}); err != nil {
		t.Fatalf("lock Session model: %v", err)
	}
	calls := 0
	factory := func(_ context.Context, req runtimewire.RuntimeClientRequest) (llm.Client, error) {
		calls++
		if req.Purpose != runtimewire.RuntimeClientPurposeMain {
			t.Fatalf("factory purpose = %v, want main", req.Purpose)
		}
		if req.ActiveSettings.ModelContextWindow != 40 {
			t.Fatalf("factory context window = %d, want current configured window 40", req.ActiveSettings.ModelContextWindow)
		}
		return &sessionRuntimeTestLLMClient{responses: []llm.Response{{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("ok"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}}}}, nil
	}
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{RuntimeClientFactory: factory})
	settings := testsetup.ProviderSettings(config.DefaultOnboardingSettings())
	settings.Model = "gpt-6-sol"
	settings.ModelContextWindow = 40
	settings.CompactionMode = config.CompactionModeNative
	settings.Reviewer.Frequency = "off"
	err := fixture.api.ActivateSessionRuntime(context.Background(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		RuntimeSettings: launch.RuntimeSettings{
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
			ActiveSettings:        settings,
			EnabledTools:          []toolspec.ID{toolspec.ToolExecCommand},
			Source:                config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	if calls != 1 {
		t.Fatalf("factory calls = %d, want 1", calls)
	}
}

func TestDecisionCapacityIsSharedAcrossSessionsOnOneAuthority(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		settings := config.DefaultOnboardingSettings()
		chatID, decisionID := config.ConnectionID("chat"), config.ConnectionID("decision")
		chatEndpoint, decisionEndpoint := "http://127.0.0.1:1/v1", "http://127.0.0.1:2/v1"
		settings.Connection = config.SingleConnection(chatID)
		settings.ConnectionOrder = []config.ConnectionID{chatID, decisionID}
		settings.Connections = map[config.ConnectionID]config.ProviderConnection{
			chatID:     {Protocol: config.ConnectionResponses, Endpoint: &chatEndpoint},
			decisionID: {Protocol: config.ConnectionSystemOne, Endpoint: &decisionEndpoint},
		}
		settings.Model = "gpt-6-sol"
		settings.ModelContextWindow = 60_000
		settings.ContextCompactionThresholdTokens = 30_000
		settings.CompactionMode = config.CompactionModeLocal
		settings.Reviewer.Frequency = "off"
		settings.Timeouts.ModelRequestSeconds = 10
		settings.Decision.Connection = config.SingleConnection(decisionID)
		settings.Decision.Model = new("local-decision")
		settings.Decision.Window = new(60_000)
		settings.Decision.Concurrency = 1
		appConfig := testsetup.ProgrammaticConfigAt(
			fixture.config.PersistenceRoot,
			fixture.config.WorkspaceRoot,
			settings,
			testsetup.OmitReviewerContextWindow,
		)
		resolver := authservice.NewConnectionResolver(
			appConfig.PersistenceRoot,
			nil,
			nil,
			testsetup.StaticConfigLoaders(appConfig),
		)

		type heldRequest struct{ release func() }
		requests := make(chan heldRequest, 4)
		previousTransport := http.DefaultTransport
		http.DefaultTransport = httpclient.RoundTripFunc(func(request *http.Request) (*http.Response, error) {
			if request.URL.Path != "/v1/systemone" {
				return nil, fmt.Errorf("unexpected provider request path %q", request.URL.Path)
			}
			var payload struct {
				Questions map[string]json.RawMessage `json:"questions"`
			}
			if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
				return nil, err
			}
			stopped := make(chan struct{})
			release := sync.OnceFunc(func() { close(stopped) })
			requests <- heldRequest{release: release}
			select {
			case <-request.Context().Done():
				return nil, request.Context().Err()
			case <-stopped:
			}
			type answer struct {
				Type string  `json:"type"`
				Noul float64 `json:"noul"`
			}
			answers := make(map[string]answer, len(payload.Questions))
			for name := range payload.Questions {
				answers[name] = answer{Type: "noul", Noul: 1}
			}
			encoded, err := json.Marshal(struct {
				Answers map[string]answer `json:"answers"`
			}{Answers: answers})
			if err != nil {
				return nil, err
			}
			header := make(http.Header)
			header.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     header,
				Body:       io.NopCloser(bytes.NewReader(encoded)),
				Request:    request,
			}, nil
		})

		authority := NewAuthority(AuthorityOptions{
			ConnectionResolver:            resolver,
			DecisionPermits:               semaphore.NewWeighted(int64(settings.Decision.Concurrency)),
			OpenRunLog:                    testsetup.OpenMemoryRunLog,
			WorkspaceMembership:           fixture.metadata,
			ProjectWorkspaceContextReader: fixture.metadata,
			StoreOptions:                  fixture.metadata.AuthoritativeSessionStoreOptions(),
		})
		var held []heldRequest
		defer func() {
			for _, request := range held {
				request.release()
			}
			for {
				select {
				case request := <-requests:
					request.release()
				default:
					goto released
				}
			}
		released:
			if err := authority.Close(context.Background()); err != nil {
				t.Errorf("close configured Session Runtime Authority: %v", err)
			}
			http.DefaultTransport = previousTransport
		}()

		second, err := session.Create(
			filepath.Dir(fixture.store.Dir()),
			"decision-capacity-session-b",
			fixture.config.WorkspaceRoot,
			sessioncontract.SessionCategoryMain,
			fixture.metadata.AuthoritativeSessionStoreOptions()...,
		)
		if err != nil {
			t.Fatal(err)
		}
		stores := []*session.Store{fixture.store, second}
		clients := make(map[string]*sessionRuntimeTestLLMClient, len(stores))
		for _, store := range stores {
			responses := make([]llm.Response, 4)
			for index := range responses {
				responses[index] = llm.Response{
					Assistant: llm.Message{
						Role:    llm.RoleAssistant,
						Content: textutil.Value("completed"),
						Phase:   textutil.Value(llm.MessagePhaseFinal),
					},
					Usage: llm.Usage{WindowTokens: 200_000},
				}
			}
			clients[store.Identity().ID.String()] = &sessionRuntimeTestLLMClient{responses: responses}
		}
		api := NewAPI(fixture.metadata, authority, APIOptions{
			RuntimeClientFactory: func(_ context.Context, request runtimewire.RuntimeClientRequest) (llm.Client, error) {
				client := clients[request.SessionID]
				if client == nil {
					return nil, fmt.Errorf("missing Session client for %q", request.SessionID)
				}
				return client, nil
			},
		})
		for _, store := range stores {
			if err := api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
				Descriptor: activationDescriptor(t, store.Identity().ID),
				RuntimeSettings: launch.RuntimeSettings{
					ActiveSettings:        settings,
					Source:                appConfig.Source,
					QuestionsEnabled:      true,
					AutoCompactionEnabled: true,
				},
			}); err != nil {
				t.Fatalf("activate Session %s: %v", store.Identity().ID, err)
			}
			if err := authority.WithCurrentRuntime(t.Context(), store.Identity().ID, func(ctx context.Context, engine *runtimepkg.Engine) error {
				for _, message := range []string{"keep first", "keep second", "keep third"} {
					if _, err := engine.SubmitUserMessage(ctx, message); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatalf("seed Session %s: %v", store.Identity().ID, err)
			}
		}

		completions := make(chan error, len(stores))
		for _, store := range stores {
			id := store.Identity().ID
			go func() {
				completions <- authority.WithCurrentRuntime(t.Context(), id, func(ctx context.Context, engine *runtimepkg.Engine) error {
					if err := engine.CompactContextAdmissionWithAcceptance(ctx, runtimeinput.ManualCompactionAdmission{}, nil); err != nil {
						return err
					}
					if err := engine.RunWhenIdle(ctx, runtimepkg.ActiveKindRuntimeMaintenance, func() error { return nil }); err != nil {
						return err
					}
					if engine.CompactionCount() != 1 {
						return fmt.Errorf("Session %s completed %d compactions", id, engine.CompactionCount())
					}
					return nil
				})
			}()
		}
		synctest.Wait()
		first := make([]heldRequest, 0, 2)
	collectFirst:
		for {
			select {
			case request := <-requests:
				first = append(first, request)
			default:
				break collectFirst
			}
		}
		held = append(held, first...)
		if len(first) != 1 {
			t.Fatalf("provider requests while both Sessions compacted = %d, want one", len(first))
		}
		first[0].release()
		synctest.Wait()
		secondRequests := make([]heldRequest, 0, 1)
	collectSecond:
		for {
			select {
			case request := <-requests:
				secondRequests = append(secondRequests, request)
			default:
				break collectSecond
			}
		}
		held = append(held, secondRequests...)
		if len(secondRequests) != 1 {
			t.Fatalf("provider requests after the first slot opened = %d, want one", len(secondRequests))
		}
		secondRequests[0].release()
		synctest.Wait()
		for range stores {
			if err := <-completions; err != nil {
				t.Fatalf("compact both Sessions: %v", err)
			}
		}
	})
}

func TestSessionFastModeRemainsEngineLocalAcrossActivationMutationAndReopen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fixture := newSessionRuntimeFixture(t)
		second, err := session.Create(
			filepath.Dir(fixture.store.Dir()),
			filepath.Base(filepath.Dir(fixture.store.Dir())),
			fixture.config.WorkspaceRoot,
			sessioncontract.SessionCategoryMain,
			fixture.metadata.AuthoritativeSessionStoreOptions()...,
		)
		if err != nil {
			t.Fatalf("create second Session: %v", err)
		}
		sessiontest.CommitChatSettingsTestState(t, fixture.store, func(settings *session.ChatSettingsOverrides) { settings.Fast = textutil.Value(true) })
		sessiontest.CommitChatSettingsTestState(t, second, func(settings *session.ChatSettingsOverrides) { settings.Fast = textutil.Value(false) })
		factory := func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		}
		fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
			RuntimeClientFactory: factory,
		})
		firstSettings := sessionRuntimeFastSettings(true)
		secondSettings := sessionRuntimeFastSettings(false)
		activateSessionRuntimeForFastTest(t, fixture.api, fixture.store.Meta().SessionID, "fast-first", firstSettings)
		activateSessionRuntimeForFastTest(t, fixture.api, second.Meta().SessionID, "fast-second", secondSettings)

		firstEngine := currentSessionRuntimeEngine(t, fixture.authority, fixture.store.Meta().SessionID)
		secondEngine := currentSessionRuntimeEngine(t, fixture.authority, second.Meta().SessionID)
		if !firstEngine.FastModeEnabled() {
			t.Error("first Session Fast = false, want true")
		}
		if secondEngine.FastModeEnabled() {
			t.Error("second Session Fast = true, want false")
		}
		if _, err := firstEngine.SetFastModeEnabled(true); err != nil {
			t.Fatalf("set first Fast: %v", err)
		}
		if secondEngine.FastModeEnabled() {
			t.Error("mutating first Session changed second Session Fast")
		}

		time.Sleep(3 * time.Minute)
		synctest.Wait()
		activateSessionRuntimeForFastTest(t, fixture.api, fixture.store.Meta().SessionID, "fast-first-reopen", firstSettings)
		activateSessionRuntimeForFastTest(t, fixture.api, second.Meta().SessionID, "fast-second-reopen", secondSettings)
		if !currentSessionRuntimeEngine(t, fixture.authority, fixture.store.Meta().SessionID).FastModeEnabled() {
			t.Error("reopened first Session Fast = false, want true")
		}
		if currentSessionRuntimeEngine(t, fixture.authority, second.Meta().SessionID).FastModeEnabled() {
			t.Error("reopened second Session Fast = true, want false")
		}
	})
}

func TestActivateSessionRuntimeUsesTypedQuestionAndAutoCompactionSettings(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		},
	})
	settings := sessionRuntimeFastSettings(false)
	err := fixture.api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, fixture.store.Identity().ID),
		RuntimeSettings: launch.RuntimeSettings{
			ActiveSettings:        settings,
			QuestionsEnabled:      false,
			AutoCompactionEnabled: false,
			Source:                config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	engine := currentSessionRuntimeEngine(t, fixture.authority, fixture.store.Meta().SessionID)
	if engine.QuestionsEnabled() || engine.AutoCompactionEnabled() {
		t.Fatalf("runtime settings = questions %t auto-compaction %t, want false/false", engine.QuestionsEnabled(), engine.AutoCompactionEnabled())
	}
}

func TestActivateSessionRuntimeCommitsPlannedAgentSelection(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	child, err := session.Create(filepath.Dir(fixture.store.Dir()), "child", fixture.config.WorkspaceRoot,
		sessioncontract.SessionCategorySubagent, fixture.metadata.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	fixture.store = child
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		},
	})
	settings := sessionRuntimeFastSettings(true)
	settings.Reviewer.Frequency = "all"
	settings.ThinkingLevel = "high"
	err = fixture.api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		ActivationAgentSelection: &session.ChatSettingsState{
			AgentRole: textutil.Value("worker"), Settings: &session.ChatSettingsOverrides{
				Supervisor:     new("all"),
				Thinking:       new("high"),
				Fast:           new(true),
				Questions:      new(false),
				AutoCompaction: new(false),
			},
		},
		RuntimeSettings: launch.RuntimeSettings{
			ActiveSettings:        settings,
			QuestionsEnabled:      false,
			AutoCompactionEnabled: false,
			Source:                config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	persisted, err := fixture.metadata.ResolvePersistedSession(t.Context(), fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("resolve persisted Session: %v", err)
	}
	if persisted.Meta.Category == nil || *persisted.Meta.Category != sessioncontract.SessionCategorySubagent {
		t.Fatal("Runtime activation promoted the Subagent without an explicit Session mutation")
	}
	state, err := session.ChatSettingsStateFromMeta(*persisted.Meta)
	if err != nil {
		t.Fatalf("resolve persisted Chat settings: %v", err)
	}
	if state.AgentSelector() != "worker" ||
		state.Settings == nil ||
		state.Settings.Supervisor == nil || *state.Settings.Supervisor != "all" ||
		state.Settings.Thinking == nil || *state.Settings.Thinking != "high" ||
		state.Settings.Fast == nil || !*state.Settings.Fast ||
		state.Settings.Questions == nil || *state.Settings.Questions ||
		state.Settings.AutoCompaction == nil || *state.Settings.AutoCompaction {
		t.Fatalf("persisted Chat settings = %+v, want complete worker selection", state)
	}

}

func TestActivateSessionRuntimePreservesDefaultRoleIdentity(t *testing.T) {
	for _, role := range []*string{nil, textutil.Value(config.DefaultSubagentRole)} {
		fixture := newSessionRuntimeFixture(t)
		fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
			RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
				return &sessionRuntimeTestLLMClient{}, nil
			},
		})
		if err := fixture.store.SetContinuationContext(session.ContinuationContext{
			AgentRole: textutil.Value(config.DefaultSubagentRole),
		}); err != nil {
			t.Fatal(err)
		}
		settings := sessionRuntimeFastSettings(false)
		state := sessiontest.CompleteChatSettingsState(t, config.DefaultSubagentRole, settings.Reviewer.Frequency, settings.ThinkingLevel, false, true, true)
		state.AgentRole = role
		err := fixture.api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
			Descriptor:               activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
			ActivationAgentSelection: &state,
			RuntimeSettings:          activationSettings(settings),
		})
		if err != nil {
			t.Fatal(err)
		}
		persisted, err := fixture.metadata.ResolvePersistedSession(t.Context(), fixture.store.Meta().SessionID)
		if err != nil {
			t.Fatal(err)
		}
		actualRole := session.ContinuationAgentRole(*persisted.Meta)
		if !textutil.EqualOptional(actualRole, role) {
			t.Fatalf("activated role=%v, want exact role=%v", actualRole, role)
		}

	}
}

func TestActivateSessionRuntimeReplacesReadyRuntimeAfterAgentSelection(t *testing.T) {
	synctest.Test(t, testAgentActivationDuringTargetChange)
}

func testAgentActivationDuringTargetChange(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		},
	})
	activateSessionRuntimeForFastTest(
		t,
		fixture.api,
		fixture.store.Meta().SessionID,
		"first-agent",
		sessionRuntimeFastSettings(false),
	)

	settings := sessionRuntimeFastSettings(true)
	id := fixture.store.Identity().ID
	request := launch.SessionPlan{
		Descriptor: activationDescriptor(t, id),
		ActivationAgentSelection: &session.ChatSettingsState{
			AgentRole: textutil.Value("worker"), Settings: &session.ChatSettingsOverrides{
				Supervisor:     new(settings.Reviewer.Frequency),
				Thinking:       new(settings.ThinkingLevel),
				Fast:           new(true),
				Questions:      new(true),
				AutoCompaction: new(true),
			},
		},
		RuntimeSettings: activationSettings(settings),
	}
	binding, err := fixture.metadata.ResolveSessionNavigationBinding(t.Context(), id.String())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(fixture.config.WorkspaceRoot, "updated")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	target, err = config.CanonicalWorkspaceRoot(target)
	if err != nil {
		t.Fatal(err)
	}
	activated := make(chan error, 1)
	err = fixture.authority.WithCurrentRuntime(t.Context(), id, func(context.Context, *runtimepkg.Engine) error {
		go func() { activated <- fixture.api.ActivateSessionRuntime(t.Context(), request) }()
		synctest.Wait()
		return fixture.metadata.UpdateSessionExecutionTarget(t.Context(), metadata.SessionExecutionTargetUpdate{
			SessionID: id.String(), Workspace: &metadata.SessionExecutionTargetUpdateWorkspace{ID: binding.WorkspaceId},
			CwdRelpath: "updated",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	err = <-activated
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	engine := currentSessionRuntimeEngine(t, fixture.authority, id.String())
	if got := engine.TranscriptWorkingDir(); got != target {
		t.Fatalf("replacement working directory = %q, want %q", got, target)
	}
	if !engine.FastModeEnabled() {
		t.Fatal("replacement runtime Fast = false, want selected Agent baseline true")
	}

}

func TestActivateSessionRuntimeUsesLatestPersistedQuestionAndAutoCompactionSettings(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		},
	})
	sessiontest.CommitChatSettingsTestState(t, fixture.store, func(settings *session.ChatSettingsOverrides) {
		settings.Questions, settings.AutoCompaction = textutil.Value(false), textutil.Value(false)
	})

	err := fixture.api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
		Descriptor:      activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		RuntimeSettings: activationSettings(sessionRuntimeFastSettings(false)),
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	engine := currentSessionRuntimeEngine(t, fixture.authority, fixture.store.Meta().SessionID)
	if engine.QuestionsEnabled() || engine.AutoCompactionEnabled() {
		t.Fatalf("runtime settings = questions %t auto-compaction %t, want latest persisted false/false", engine.QuestionsEnabled(), engine.AutoCompactionEnabled())
	}

}

func TestActivateSessionRuntimeRevalidatesSettingsChangedAfterPlanning(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		},
	})
	sessiontest.CommitChatSettingsTestState(t, fixture.store, func(settings *session.ChatSettingsOverrides) {
		settings.Supervisor, settings.Thinking, settings.Fast, settings.Questions, settings.AutoCompaction = new("off"), new("low"), new(false), new(true), new(true)
	})
	cfg := fixture.config
	cfg.Settings = sessionRuntimeFastSettings(false)
	planner := launch.Planner{
		Config: cfg, ContainerDir: filepath.Dir(fixture.store.Dir()),
		StoreOptions:      fixture.metadata.AuthoritativeSessionStoreOptions(),
		PersistedSessions: fixture.metadata, ExecutionTargets: fixture.metadata,
		SessionProjects: fixture.metadata, ManagedWorktreeRoots: fixture.metadata,
	}
	plan, err := planActivation(t.Context(), planner, launch.SessionRequest{
		Mode:   launch.ModeInteractive,
		Intent: serverapi.OpenExistingSessionLaunchIntent(fixture.store.Identity().ID),
	})
	if err != nil {
		t.Fatal(err)
	}
	sessiontest.CommitChatSettingsTestState(t, fixture.store, func(settings *session.ChatSettingsOverrides) {
		settings.Supervisor, settings.Thinking, settings.Fast, settings.Questions, settings.AutoCompaction = new("all"), new("high"), new(true), new(false), new(false)
	})
	if err := fixture.api.ActivateSessionRuntime(t.Context(), plan); err != nil {
		t.Fatal(err)
	}
	engine := currentSessionRuntimeEngine(t, fixture.authority, fixture.store.Meta().SessionID)
	if engine.ReviewerFrequency() != "all" || engine.ThinkingLevel() != "high" ||
		!engine.FastModeEnabled() || engine.QuestionsEnabled() || engine.AutoCompactionEnabled() {
		t.Fatalf("activation ignored settings saved after planning: supervisor=%s thinking=%s fast=%t questions=%t auto-compaction=%t",
			engine.ReviewerFrequency(), engine.ThinkingLevel(), engine.FastModeEnabled(), engine.QuestionsEnabled(), engine.AutoCompactionEnabled())
	}
}

func TestActivateSessionRuntimePreservesExplicitThinkingOverPersistedSetting(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return &sessionRuntimeTestLLMClient{}, nil
		},
	})
	sessiontest.CommitChatSettingsTestState(t, fixture.store, func(settings *session.ChatSettingsOverrides) { settings.Thinking = textutil.Value("low") })
	settings := sessionRuntimeFastSettings(false)
	settings.ThinkingLevel = "high"

	err := fixture.api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
		Descriptor:               activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		ThinkingOverrideExplicit: true,
		RuntimeSettings:          activationSettings(settings),
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	engine := currentSessionRuntimeEngine(t, fixture.authority, fixture.store.Meta().SessionID)
	if engine.ThinkingLevel() != "high" {
		t.Fatalf("runtime Thinking = %q, want explicit high", engine.ThinkingLevel())
	}

}

func sessionRuntimeFastSettings(enabled bool) config.Settings {
	settings := config.DefaultOnboardingSettings()
	settings.Model = "gpt-6-sol"
	settings.PriorityRequestMode = enabled
	settings = testsetup.ProviderSettings(settings)
	settings.Reviewer.Frequency = "off"
	return settings
}

func activateSessionRuntimeForFastTest(t *testing.T, api *API, sessionID string, label string, settings config.Settings) {
	t.Helper()
	err := api.ActivateSessionRuntime(t.Context(), launch.SessionPlan{
		Descriptor:      activationDescriptor(t, requestfixture.SessionID(t, sessionID)),
		RuntimeSettings: activationSettings(settings),
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime %s: %v", label, err)
	}
}

func currentSessionRuntimeEngine(t *testing.T, authority *Authority, rawSessionID string) *runtimepkg.Engine {
	t.Helper()
	sessionID, err := runtimeids.ParseSessionID(rawSessionID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	var engine *runtimepkg.Engine
	if err := authority.WithCurrentRuntime(t.Context(), sessionID, func(_ context.Context, current *runtimepkg.Engine) error {
		engine = current
		return nil
	}); err != nil {
		t.Fatalf("WithCurrentRuntime: %v", err)
	}
	return engine
}

func TestActivateSessionRuntimeAllowsNativeEditInSiblingWorkspace(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	sibling := t.TempDir()
	target := filepath.Join(sibling, "interactive.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write sibling fixture: %v", err)
	}
	binding, err := fixture.metadata.ResolveSessionNavigationBinding(context.Background(), fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolveSessionNavigationBinding: %v", err)
	}
	if _, err := fixture.metadata.AttachWorkspaceToProject(context.Background(), binding.ProjectId, sibling); err != nil {
		t.Fatalf("AttachWorkspaceToProject: %v", err)
	}
	client := &sessionRuntimeTestLLMClient{responses: []llm.Response{
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("editing"), Phase: textutil.Value(llm.MessagePhaseCommentary)},
			ToolCalls: []llm.ToolCall{{
				ID:    "call-interactive-edit",
				Name:  string(toolspec.ToolEdit),
				Input: json.RawMessage(`{"path":"` + target + `","old_string":"before","new_string":"interactive"}`),
			}},
			Usage: llm.Usage{WindowTokens: 200000},
		},
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		},
	}}
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return client, nil
		},
	})
	err = fixture.api.ActivateSessionRuntime(context.Background(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		RuntimeSettings: launch.RuntimeSettings{
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
			ActiveSettings: testsetup.ProviderSettings(config.Settings{
				Model:              "gpt-6-sol",
				ThinkingLevel:      "medium",
				ModelContextWindow: 200000,
				AllowNonCwdEdits:   false,
				Reviewer:           config.ReviewerSettings{Frequency: "off"},
				Timeouts:           config.Timeouts{ModelRequestSeconds: 1},
				Shell:              config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			}),
			EnabledTools: []toolspec.ID{toolspec.ToolEdit},
			Source:       config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	sessionID, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	if err := fixture.authority.WithCurrentRuntime(context.Background(), sessionID, func(_ context.Context, engine *runtimepkg.Engine) error {
		_, err := engine.SubmitUserMessage(context.Background(), "edit the sibling Workspace")
		return err
	}); err != nil {
		t.Fatalf("SubmitUserMessage through activated runtime: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, readErr := os.ReadFile(target); readErr == nil && string(data) == "interactive\n" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	data, readErr := os.ReadFile(target)
	t.Fatalf("interactive sibling edit data = %q, read error = %v", data, readErr)
}

func TestActivateSessionRuntimeDeniesEditInForeignManagedWorktree(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	binding, err := fixture.metadata.ResolveSessionNavigationBinding(context.Background(), fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolveSessionNavigationBinding: %v", err)
	}
	managedBase := t.TempDir()
	currentRoot := filepath.Join(managedBase, "current")
	foreignRoot := filepath.Join(managedBase, "foreign")
	missingRoot := filepath.Join(managedBase, "missing")
	for _, root := range []string{currentRoot, foreignRoot} {
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", root, err)
		}
	}
	currentRoot, err = config.CanonicalWorkspaceRoot(currentRoot)
	if err != nil {
		t.Fatalf("canonical current worktree: %v", err)
	}
	foreignRoot, err = config.CanonicalWorkspaceRoot(foreignRoot)
	if err != nil {
		t.Fatalf("canonical foreign worktree: %v", err)
	}
	if err := fixture.metadata.UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID: "interactive-current", WorkspaceID: binding.WorkspaceId, CanonicalRoot: currentRoot,
		DisplayName: "current", Availability: "available", Managed: true, GitMetadataJSON: `{}`,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord current: %v", err)
	}
	if err := fixture.metadata.UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID: "interactive-missing", WorkspaceID: binding.WorkspaceId, CanonicalRoot: missingRoot,
		DisplayName: "missing", Availability: "missing", Managed: true, GitMetadataJSON: `{}`,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord missing: %v", err)
	}
	if err := fixture.metadata.UpdateSessionExecutionTarget(context.Background(), metadata.SessionExecutionTargetUpdate{
		SessionID:  fixture.store.Meta().SessionID,
		Workspace:  &metadata.SessionExecutionTargetUpdateWorkspace{ID: binding.WorkspaceId},
		Worktree:   &metadata.SessionExecutionTargetUpdateWorktree{ID: "interactive-current"},
		CwdRelpath: ".",
	}); err != nil {
		t.Fatalf("UpdateSessionExecutionTarget: %v", err)
	}
	foreignBinding, err := fixture.metadata.AttachWorkspaceToProject(context.Background(), binding.ProjectId, foreignRoot)
	if err != nil {
		t.Fatalf("AttachWorkspaceToProject foreign: %v", err)
	}
	if err := fixture.metadata.UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID: "interactive-foreign-workspace", WorkspaceID: foreignBinding.WorkspaceID, CanonicalRoot: foreignRoot,
		DisplayName: "foreign-workspace", Availability: "available", Managed: true, GitMetadataJSON: `{}`,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord foreign workspace: %v", err)
	}
	for index := 0; index < 500; index++ {
		if _, err := fixture.metadata.AttachWorkspaceToProject(context.Background(), binding.ProjectId, t.TempDir()); err != nil {
			t.Fatalf("AttachWorkspaceToProject filler %d: %v", index, err)
		}
	}
	target := filepath.Join(foreignRoot, "foreign.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write foreign fixture: %v", err)
	}
	client := &sessionRuntimeTestLLMClient{final: make(chan struct{}), responses: []llm.Response{
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("editing"), Phase: textutil.Value(llm.MessagePhaseCommentary)},
			ToolCalls: []llm.ToolCall{{ID: "call-foreign-edit", Name: string(toolspec.ToolEdit), Input: json.RawMessage(`{"path":"` + target + `","old_string":"before","new_string":"forbidden-direct"}`)}},
			Usage:     llm.Usage{WindowTokens: 200000},
		},
		{Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)}, Usage: llm.Usage{WindowTokens: 200000}},
	}}
	fixture.api = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		ManagedWorktreeBaseDir: managedBase,
		RuntimeClientFactory:   func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) { return client, nil },
	})
	err = fixture.api.ActivateSessionRuntime(context.Background(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		RuntimeSettings: launch.RuntimeSettings{
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
			ActiveSettings: testsetup.ProviderSettings(config.Settings{
				Model: "gpt-6-sol", ThinkingLevel: "medium", ModelContextWindow: 200000,
				Reviewer: config.ReviewerSettings{Frequency: "off"}, Timeouts: config.Timeouts{ModelRequestSeconds: 1},
				Shell: config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			}),
			EnabledTools: []toolspec.ID{toolspec.ToolEdit},
			Source:       config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}
	sessionID, err := runtimeids.ParseSessionID(fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	if err := fixture.authority.WithCurrentRuntime(context.Background(), sessionID, func(_ context.Context, engine *runtimepkg.Engine) error {
		_, err := engine.SubmitUserMessage(context.Background(), "edit the foreign worktree")
		return err
	}); err != nil {
		t.Fatalf("SubmitUserMessage: %v", err)
	}
	select {
	case <-client.final:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for final model response")
	}
	denied := false
	for _, request := range client.requestSnapshot() {
		for _, item := range request.Items {
			if item.Type != llm.ResponseItemTypeFunctionCallOutput {
				continue
			}
			var output struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(item.Output, &output); err == nil && output.Error == tools.ForeignManagedWorktreeEditDeniedMessage {
				denied = true
			}
		}
	}
	if !denied {
		requests := client.requestSnapshot()
		var items []string
		for _, request := range requests {
			for _, item := range request.Items {
				items = append(items, fmt.Sprintf("type=%s call_id=%v name=%v output=%s", item.Type, item.CallID, item.Name, item.Output))
			}
		}
		t.Fatalf("foreign edit tool result was not the typed denial: items=%v", items)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "before\n" {
		t.Fatalf("foreign managed edit data = %q, error = %v", data, err)
	}
}

func TestActivateSessionRuntimeRejectsManagedWorktreeOutsideServerNamespace(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	binding, err := fixture.metadata.ResolveSessionNavigationBinding(context.Background(), fixture.store.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolveSessionNavigationBinding: %v", err)
	}
	legacyRoot := t.TempDir()
	if err := fixture.metadata.UpsertWorktreeRecord(context.Background(), metadata.WorktreeRecord{
		ID: "interactive-legacy-outside-namespace", WorkspaceID: binding.WorkspaceId, CanonicalRoot: legacyRoot,
		DisplayName: "legacy", Availability: "available", Managed: true, GitMetadataJSON: `{}`,
	}); err != nil {
		t.Fatalf("UpsertWorktreeRecord legacy: %v", err)
	}
	if err := fixture.metadata.UpdateSessionExecutionTarget(context.Background(), metadata.SessionExecutionTargetUpdate{
		SessionID:  fixture.store.Meta().SessionID,
		Workspace:  &metadata.SessionExecutionTargetUpdateWorkspace{ID: binding.WorkspaceId},
		Worktree:   &metadata.SessionExecutionTargetUpdateWorktree{ID: "interactive-legacy-outside-namespace"},
		CwdRelpath: ".",
	}); err != nil {
		t.Fatalf("UpdateSessionExecutionTarget: %v", err)
	}
	err = NewAPI(fixture.metadata, fixture.authority, APIOptions{
		ManagedWorktreeBaseDir: t.TempDir(),
	}).ActivateSessionRuntime(context.Background(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, requestfixture.SessionID(t, fixture.store.Meta().SessionID)),
		RuntimeSettings: launch.RuntimeSettings{
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
			ActiveSettings: config.Settings{
				Model: "gpt-6-sol", ThinkingLevel: "medium", ModelContextWindow: 200000,
				Reviewer: config.ReviewerSettings{Frequency: "off"},
				Timeouts: config.Timeouts{ModelRequestSeconds: 1},
				Shell:    config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			},
			EnabledTools: []toolspec.ID{toolspec.ToolEdit},
			Source:       config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err == nil {
		t.Fatal("ActivateSessionRuntime accepted a managed Worktree outside the server namespace")
	}
}

func TestActivateSessionRuntimeUsesActiveShellPostprocessingWithSuppliedManager(t *testing.T) {
	fixture := newSessionRuntimeFixture(t)
	background, err := shelltool.NewManager(fixture.config.PersistenceRoot,
		shelltool.WithMinimumExecToBgTime(time.Second),
	)
	if err != nil {
		t.Fatalf("new background shell manager: %v", err)
	}
	t.Cleanup(func() { _ = background.Close() })
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver:            fixture.connections,
		OpenRunLog:                    testsetup.OpenMemoryRunLog,
		WorkspaceMembership:           fixture.metadata,
		ProjectWorkspaceContextReader: fixture.metadata,
		Background:                    background,
		StoreOptions:                  fixture.metadata.AuthoritativeSessionStoreOptions(),
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close active-shell runtime authority: %v", err)
		}
	})
	client := &sessionRuntimeTestLLMClient{responses: []llm.Response{
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("running"), Phase: textutil.Value(llm.MessagePhaseCommentary)},
			ToolCalls: []llm.ToolCall{{
				ID:    "call-active-shell",
				Name:  string(toolspec.ToolExecCommand),
				Input: json.RawMessage(`{"cmd":"printf '\\033[31mactive\\033[0m'; sleep 2","shell":"/bin/sh","login":false,"yield_time_ms":200}`),
			}},
			Usage: llm.Usage{WindowTokens: 200000},
		},
		{
			Assistant: llm.Message{Role: llm.RoleAssistant, Content: textutil.Value("done"), Phase: textutil.Value(llm.MessagePhaseFinal)},
			Usage:     llm.Usage{WindowTokens: 200000},
		},
	}}
	fixture.api = NewAPI(fixture.metadata, authority, APIOptions{
		RuntimeClientFactory: func(context.Context, runtimewire.RuntimeClientRequest) (llm.Client, error) {
			return client, nil
		},
	})
	sessionID := fixture.store.Meta().SessionID

	err = fixture.api.ActivateSessionRuntime(context.Background(), launch.SessionPlan{
		Descriptor: activationDescriptor(t, requestfixture.SessionID(t, sessionID)),
		RuntimeSettings: launch.RuntimeSettings{
			QuestionsEnabled:      true,
			AutoCompactionEnabled: true,
			ActiveSettings: testsetup.ProviderSettings(config.Settings{
				Model:                  "gpt-6-sol",
				ThinkingLevel:          "medium",
				ModelContextWindow:     200000,
				MinimumExecToBgSeconds: 1,
				ShellOutputMaxChars:    16_000,
				Reviewer:               config.ReviewerSettings{Frequency: "off"},
				Timeouts:               config.Timeouts{ModelRequestSeconds: 1},
				Shell:                  config.ShellSettings{PostprocessingMode: config.ShellPostprocessingModeBuiltin},
			}),
			EnabledTools: []toolspec.ID{toolspec.ToolExecCommand},
			Source:       config.SourceReport{Sources: map[string]config.Origin{}},
		},
	})
	if err != nil {
		t.Fatalf("ActivateSessionRuntime: %v", err)
	}

	id, err := runtimeids.ParseSessionID(sessionID)
	if err != nil {
		t.Fatalf("ParseSessionID: %v", err)
	}
	err = authority.WithCurrentRuntime(context.Background(), id, func(_ context.Context, engine *runtimepkg.Engine) error {
		_, submitErr := engine.SubmitUserMessage(context.Background(), "run active shell")
		return submitErr
	})
	if err != nil {
		t.Fatalf("SubmitUserMessage through activated runtime: %v", err)
	}

	processes := background.List()
	if len(processes) != 1 {
		t.Fatalf("supplied manager process count = %d, want 1 active background process", len(processes))
	}
	if processes[0].OwnerSessionID != sessionID {
		t.Fatalf("background process owner session = %q, want activated session %q", processes[0].OwnerSessionID, sessionID)
	}
	poll, err := background.WriteStdin(context.Background(), shelltool.WriteRequest{
		SessionID: processes[0].ID,
		YieldTime: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("poll shell through supplied manager: %v", err)
	}
	if !strings.Contains(poll.Output, "active") {
		t.Fatalf("polled shell output = %q, want active output from request shell settings", poll.Output)
	}
	if strings.Contains(poll.Output, "\x1b[") {
		t.Fatalf("polled shell output retained ANSI despite active builtin postprocessing: %q", poll.Output)
	}
}

type sessionRuntimeFixture struct {
	config      config.App
	metadata    *metadata.Store
	store       *session.Store
	api         *API
	authority   *Authority
	connections *authservice.ConnectionResolver
}

func newSessionRuntimeFixture(t *testing.T) sessionRuntimeFixture {
	t.Helper()
	return newSessionRuntimeFixtureWithPersistence(t, testsetup.OpenMemoryRunLog, false)
}

func newFileSessionRuntimeFixture(t *testing.T) sessionRuntimeFixture {
	t.Helper()
	return newSessionRuntimeFixtureWithPersistence(t, testsetup.OpenMemoryRunLog, true)
}

func newSessionRuntimeFixtureWithPersistence(t *testing.T, open runlog.OpenSink, files bool) sessionRuntimeFixture {
	t.Helper()
	home := t.TempDir()
	workspace := t.TempDir()
	t.Setenv("HOME", home)
	root := filepath.Join(home, config.ConfigDirName)
	appCfg := testsetup.ProgrammaticConfigAt(root, workspace, config.DefaultOnboardingSettings(), testsetup.OmitReviewerContextWindow)
	loaders := testsetup.StaticConfigLoaders(appCfg)
	openStore := testsetup.OpenMemoryRecordStore
	if files {
		var err error
		appCfg, err = config.Load(workspace, workspace, config.LoadOptions{})
		if err != nil {
			t.Fatalf("config.Load: %v", err)
		}
		appCfg.Settings = testsetup.WriteProviderSettings(t, appCfg.PersistenceRoot, appCfg.Settings)
		loaders = config.Loaders{}
		openStore = testsetup.OpenStore
	}
	metadataStore := openStore(t, appCfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, metadataStore, appCfg.WorkspaceRoot)

	projectSessionsDir := filepath.Join(filepath.Join(appCfg.PersistenceRoot, "projects"), binding.ProjectID, "sessions")
	store, err := session.Create(projectSessionsDir, filepath.Base(projectSessionsDir), appCfg.WorkspaceRoot, sessioncontract.SessionCategoryMain, metadataStore.AuthoritativeSessionStoreOptions()...)
	if err != nil {
		t.Fatalf("session.Create: %v", err)
	}
	if err := store.SetName(new("session-a")); err != nil {
		t.Fatalf("SetName: %v", err)
	}
	connections := authservice.NewConnectionResolver(appCfg.PersistenceRoot, nil, nil, loaders)
	authority := NewAuthority(AuthorityOptions{
		ConnectionResolver:            connections,
		OpenRunLog:                    open,
		WorkspaceMembership:           metadataStore,
		ProjectWorkspaceContextReader: metadataStore,
		StoreOptions:                  metadataStore.AuthoritativeSessionStoreOptions(),
	})
	t.Cleanup(func() {
		if err := authority.Close(context.Background()); err != nil {
			t.Errorf("close runtime authority: %v", err)
		}
	})
	api := NewAPI(metadataStore, authority, APIOptions{})
	return sessionRuntimeFixture{config: appCfg, metadata: metadataStore, store: store, api: api, authority: authority, connections: connections}
}
