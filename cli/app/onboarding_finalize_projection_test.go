package app

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"core/shared/apicontract"
	"core/shared/config"
	capabilitypb "core/shared/protoapi/gen/kent/api/capability"
	onboardingpb "core/shared/protoapi/gen/kent/api/onboarding"
	serverpb "core/shared/protoapi/gen/kent/api/server"
	"core/shared/serverapi"
	"core/shared/theme"
	"core/shared/toolspec"

	tea "github.com/charmbracelet/bubbletea"
	"google.golang.org/protobuf/proto"
)

type recordingOnboardingFinalizer struct {
	requests []*onboardingpb.FinalizeRequest
	response *onboardingpb.FinalizeSuccess
	err      error
}

func (f *recordingOnboardingFinalizer) Finalize(_ context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	f.requests = append(f.requests, req)
	return f.response, f.err
}

var _ apicontract.OnboardingFinalizeService = (*recordingOnboardingFinalizer)(nil)

type onboardingCapabilityFactsClientFunc func(context.Context, *capabilitypb.GetFactsRequest) (*capabilitypb.Facts, error)

func (fn onboardingCapabilityFactsClientFunc) GetFacts(ctx context.Context, req *capabilitypb.GetFactsRequest) (*capabilitypb.Facts, error) {
	return fn(ctx, req)
}

var _ apicontract.CapabilityFactsService = onboardingCapabilityFactsClientFunc(nil)

func TestOnboardingDefaultsFinalizeThroughServerAPI(t *testing.T) {
	finalizer := &recordingOnboardingFinalizer{response: &onboardingpb.FinalizeSuccess{
		SettingsPath: "/server/.kent/config.toml",
	}}
	state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.Theme = theme.Dark
	}, emptyOnboardingCapabilityFacts())
	model := newOnboardingModel(newOnboardingFinalization(finalizer, context.Background()), state)

	msg := model.finalizeCmd(true)()
	done, ok := msg.(onboardingFinalizeDoneMsg)
	if !ok {
		t.Fatalf("message = %T, want onboardingFinalizeDoneMsg", msg)
	}
	if done.err != nil {
		t.Fatalf("finalize defaults: %v", done.err)
	}
	if len(finalizer.requests) != 1 {
		t.Fatalf("finalize requests = %d, want 1", len(finalizer.requests))
	}
	request := finalizer.requests[0]
	if request.Theme == nil || *request.Theme != onboardingpb.Theme_THEME_DARK {
		t.Fatalf("theme = %+v, want dark", request.Theme)
	}
	if request.Model != nil || request.CommandsImport == nil || request.CommandsImport.Mode != onboardingpb.ImportMode_IMPORT_MODE_NONE {
		t.Fatalf("unexpected defaults request: %+v", request)
	}
	if !done.result.Completed || done.result.SettingsPath != "/server/.kent/config.toml" {
		t.Fatalf("unexpected result: %+v", done.result)
	}
}

func TestRunOnboardingFlowHonorsPreSubmissionParentCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	finalizer := &recordingOnboardingFinalizer{}
	_, err := runOnboardingFlow(
		ctx,
		config.Connection{},
		config.LocalPreferences{},
		onboardingCapabilityFactsClientFunc(func(context.Context, *capabilitypb.GetFactsRequest) (*capabilitypb.Facts, error) {
			return testOnboardingCapabilityFacts(), nil
		}),
		finalizer,
		nil,
	)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run onboarding error = %v, want context canceled", err)
	}
	if len(finalizer.requests) != 0 {
		t.Fatalf("finalize requests = %d, want no pre-submission write", len(finalizer.requests))
	}
}

func TestOnboardingFinalizationIgnoresEscapeAfterSubmission(t *testing.T) {
	state := newOnboardingFinalizeProjectionState(t, nil, emptyOnboardingCapabilityFacts())
	model := newOnboardingModel(nil, state)
	model.finalizing = true

	next, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	updated := next.(*onboardingModel)
	if updated.canceled {
		t.Fatal("escape must not cancel a submitted finalization")
	}
	if cmd != nil {
		t.Fatal("submitted finalization must not emit a quit command")
	}
}

type blockingOnboardingFinalizer struct{}

func (blockingOnboardingFinalizer) Finalize(ctx context.Context, _ *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestOnboardingFinalizationTimeoutIsTerminalAndIndeterminate(t *testing.T) {
	finalization := newOnboardingFinalization(blockingOnboardingFinalizer{}, context.Background())
	finalization.timeout = time.Millisecond
	state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.Theme = theme.Light
	}, emptyOnboardingCapabilityFacts())
	model := newOnboardingModel(finalization, state)

	msg := model.finalizeCmd(true)()
	done := msg.(onboardingFinalizeDoneMsg)
	if done.err == nil {
		t.Fatal("expected indeterminate timeout error")
	}
	next, cmd := model.Update(done)
	updated := next.(*onboardingModel)
	if updated.terminalErr == nil {
		t.Fatal("expected terminal indeterminate error")
	}
	if cmd == nil {
		t.Fatal("expected terminal quit command")
	}
}

func TestOnboardingFinalizationJoinsSubmittedResultAfterParentCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	finalizer := onboardingFinalizeClientFunc(func(context.Context, *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
		close(started)
		<-release
		return &onboardingpb.FinalizeSuccess{SettingsPath: "/server/config.toml"}, nil
	})
	finalization := newOnboardingFinalization(finalizer, parent)
	request := &onboardingpb.FinalizeRequest{}
	if err := finalization.start(request, true, theme.Dark); err != nil {
		t.Fatalf("start finalization: %v", err)
	}
	<-started
	cancelParent()

	type joinedFinalization struct {
		outcome   onboardingFinalizeDoneMsg
		submitted bool
	}
	joined := make(chan joinedFinalization, 1)
	go func() {
		outcome, submitted := finalization.waitIfSubmitted()
		joined <- joinedFinalization{outcome: outcome, submitted: submitted}
	}()
	select {
	case <-joined:
		t.Fatal("submitted finalization returned before the server result")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	completed := <-joined
	if !completed.submitted {
		t.Fatal("expected submitted finalization")
	}
	outcome := completed.outcome
	if outcome.err != nil || !outcome.result.Completed {
		t.Fatalf("joined outcome = %+v", outcome)
	}
}

func TestOnboardingTerminalActivationFailureKeepsCommittedOutcomeContext(t *testing.T) {
	activationFailure := &serverapi.ServerNotReadyError{
		Details: &serverpb.ServerNotReadyDetails{
			Reason:              serverpb.ServerNotReadyReason_SERVER_NOT_READY_REASON_ACTIVATION_FAILED,
			OnboardingCompleted: true,
		},
		Cause: errors.New("activation failed"),
	}
	finalization := newOnboardingFinalization(
		&recordingOnboardingFinalizer{err: activationFailure},
		context.Background(),
	)
	state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.Theme = theme.Light
	}, emptyOnboardingCapabilityFacts())
	model := newOnboardingModel(finalization, state)

	done := model.finalizeCmd(true)().(onboardingFinalizeDoneMsg)
	next, _ := model.Update(done)
	finalized := next.(*onboardingModel)
	if finalized.terminalErr == nil {
		t.Fatal("expected a terminal activation failure")
	}
	outcome, submitted := finalization.waitIfSubmitted()
	if !submitted {
		t.Fatal("expected submitted finalization")
	}
	if !errors.Is(outcome.err, activationFailure) {
		t.Fatalf("finalization outcome = %v, want activation failure", outcome.err)
	}
	if !errors.Is(finalized.terminalErr, activationFailure) {
		t.Fatalf("terminal error = %v, want activation failure", finalized.terminalErr)
	}
	if got := finalized.terminalErr.Error(); got == activationFailure.Error() {
		t.Fatalf("terminal error = %q, want committed-onboarding context", got)
	}
}

func TestOnboardingCustomProjectionPreservesTypedChoices(t *testing.T) {
	modelID := "gpt-6-sol"
	contextWindow := uint32(272_000)
	facts := emptyOnboardingCapabilityFacts()
	facts.Models.KnownModels = []*capabilitypb.ModelFact{{
		ModelId:             &modelID,
		Known:               true,
		ContextWindowTokens: &contextWindow,
		LargeWindow:         &capabilitypb.ModelLargeWindowFact{Tokens: 1_000_000},
		Verbosity:           &capabilitypb.ModelVerbosityFact{Source: "test"},
	}}
	state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.Theme = theme.Light
		cfg.Settings.Model = modelID
		cfg.Settings.ModelContextWindow = 1_000_000
		cfg.Settings.ThinkingLevel = "high"
		cfg.Settings.ModelVerbosity = config.ModelVerbosityHigh
		cfg.Settings.Timeouts = config.Timeouts{ModelRequestSeconds: 123}
		cfg.Settings.CompactionMode = config.CompactionModeNative
		cfg.Settings.EnabledTools = map[toolspec.ID]bool{
			toolspec.ToolAskQuestion: true,
			toolspec.ToolEdit:        true,
			toolspec.ToolPatch:       false,
		}
		cfg.Settings.Reviewer = config.ReviewerSettings{
			Frequency:     "all",
			Model:         "custom-reviewer",
			ThinkingLevel: "custom-think",
		}
		cfg.Source.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

		cfg.Source.Sources["reviewer.model"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.model"}}

		cfg.Source.Sources["reviewer.thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.thinking_level"}}

	}, facts)

	request, err := onboardingFinalizeRequest(state, false)
	if err != nil {
		t.Fatalf("project request: %v", err)
	}
	if request.Model == nil || request.Model.Kind != onboardingpb.ModelKind_MODEL_KIND_KNOWN {
		t.Fatalf("model = %+v", request.Model)
	}
	if request.ContextWindow == nil || request.ContextWindow.Kind != onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_LARGE {
		t.Fatalf("context window = %+v", request.ContextWindow)
	}
	if request.Supervisor == nil || request.Supervisor.Model == nil || request.Supervisor.Model.Kind != onboardingpb.ModelKind_MODEL_KIND_CUSTOM {
		t.Fatalf("supervisor = %+v", request.Supervisor)
	}
	if request.CommandsImport == nil || request.CommandsImport.Mode != onboardingpb.ImportMode_IMPORT_MODE_NONE {
		t.Fatalf("commands import = %+v", request.CommandsImport)
	}
}

func TestOnboardingFinalizeProjectionPreservesPrimaryThinkingVariants(t *testing.T) {
	tests := []struct {
		name      string
		configure func(*config.App)
		want      *onboardingpb.ThinkingChoice
	}{
		{
			name: "default",
			want: &onboardingpb.ThinkingChoice{Kind: onboardingpb.ThinkingKind_THINKING_KIND_DEFAULT},
		},
		{
			name: "explicit-supported-level",
			configure: func(cfg *config.App) {
				cfg.Settings.ThinkingLevel = "high"
				cfg.Source.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

			},
			want: &onboardingpb.ThinkingChoice{Kind: onboardingpb.ThinkingKind_THINKING_KIND_LEVEL, Level: ptrString("high")},
		},
		{
			name: "custom",
			configure: func(cfg *config.App) {
				cfg.Settings.ThinkingLevel = "ultra"
				cfg.Source.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

			},
			want: &onboardingpb.ThinkingChoice{Kind: onboardingpb.ThinkingKind_THINKING_KIND_CUSTOM, Value: ptrString("ultra")},
		},
		{
			name: "disabled",
			configure: func(cfg *config.App) {
				cfg.Settings.ThinkingLevel = ""
				cfg.Source.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

			},
			want: &onboardingpb.ThinkingChoice{Kind: onboardingpb.ThinkingKind_THINKING_KIND_DISABLED},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := newOnboardingFinalizeProjectionState(t, tt.configure, testOnboardingCapabilityFacts())
			request, err := onboardingFinalizeRequest(state, false)
			if err != nil {
				t.Fatalf("project request: %v", err)
			}
			if !proto.Equal(request.Thinking, tt.want) {
				t.Fatalf("thinking = %+v, want %+v", request.Thinking, tt.want)
			}
		})
	}
}

func TestOnboardingFinalizeProjectionPreservesReviewerInheritanceOverridesAndOff(t *testing.T) {
	t.Run("reset-baseline-overrides", func(t *testing.T) {
		facts := testOnboardingCapabilityFacts()
		state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
			cfg.Settings.Reviewer.Model = "gpt-5.4"
			cfg.Settings.Reviewer.ThinkingLevel = "low"
			for _, key := range []string{"reviewer.model", "reviewer.thinking_level"} {
				cfg.Source.Sources[key] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: key}}
			}
		}, facts)
		if err := state.selections.submitReviewerModel(state.selections.model.value, facts); err != nil {
			t.Fatal(err)
		}
		if err := state.selections.chooseReviewerThinking(state.selections.thinkingValue(), facts); err != nil {
			t.Fatal(err)
		}
		request, err := onboardingFinalizeRequest(state, false)
		if err != nil {
			t.Fatal(err)
		}
		if request.Supervisor == nil || request.Supervisor.Model != nil || request.Supervisor.Thinking != nil {
			t.Fatalf("reset should project inheritance: %+v", request.Supervisor)
		}
	})
	t.Run("inherited", func(t *testing.T) {
		state := newOnboardingFinalizeProjectionState(t, nil, testOnboardingCapabilityFacts())
		request, err := onboardingFinalizeRequest(state, false)
		if err != nil {
			t.Fatalf("project request: %v", err)
		}
		if request.Supervisor == nil || request.Supervisor.Model != nil || request.Supervisor.Thinking != nil {
			t.Fatalf("inherited supervisor projection = %+v", request.Supervisor)
		}
	})

	t.Run("explicit-same-values", func(t *testing.T) {
		state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
			cfg.Settings.Reviewer.Model = cfg.Settings.Model
			cfg.Settings.Reviewer.ThinkingLevel = cfg.Settings.ThinkingLevel
			cfg.Source.Sources["reviewer.model"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.model"}}

			cfg.Source.Sources["reviewer.thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.thinking_level"}}

		}, testOnboardingCapabilityFacts())
		request, err := onboardingFinalizeRequest(state, false)
		if err != nil {
			t.Fatalf("project request: %v", err)
		}
		if request.Supervisor == nil || request.Supervisor.Model == nil || request.Supervisor.Thinking == nil {
			t.Fatalf("explicit same-valued supervisor projection = %+v", request.Supervisor)
		}
		if request.Supervisor.Thinking.Kind != onboardingpb.ThinkingKind_THINKING_KIND_LEVEL {
			t.Fatalf("reviewer thinking = %+v, want explicit level", request.Supervisor.Thinking)
		}
	})

	t.Run("explicit-disabled", func(t *testing.T) {
		state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
			cfg.Settings.Reviewer.ThinkingLevel = ""
			cfg.Source.Sources["reviewer.thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.thinking_level"}}

		}, testOnboardingCapabilityFacts())
		request, err := onboardingFinalizeRequest(state, false)
		if err != nil {
			t.Fatalf("project request: %v", err)
		}
		if request.Supervisor == nil || request.Supervisor.Thinking == nil ||
			request.Supervisor.Thinking.Kind != onboardingpb.ThinkingKind_THINKING_KIND_DISABLED {
			t.Fatalf("disabled reviewer projection = %+v", request.Supervisor)
		}
	})

	t.Run("off-omits-latent-overrides", func(t *testing.T) {
		state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
			cfg.Settings.Reviewer.Frequency = "off"
			cfg.Settings.Reviewer.Model = cfg.Settings.Model
			cfg.Settings.Reviewer.ThinkingLevel = cfg.Settings.ThinkingLevel
			cfg.Source.Sources["reviewer.model"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.model"}}

			cfg.Source.Sources["reviewer.thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "reviewer.thinking_level"}}

		}, testOnboardingCapabilityFacts())
		request, err := onboardingFinalizeRequest(state, false)
		if err != nil {
			t.Fatalf("project request: %v", err)
		}
		if request.Supervisor == nil || request.Supervisor.Frequency != onboardingpb.SupervisorFrequency_SUPERVISOR_FREQUENCY_OFF ||
			request.Supervisor.Model != nil || request.Supervisor.Thinking != nil {
			t.Fatalf("off supervisor projection = %+v", request.Supervisor)
		}
	})
}

func TestOnboardingFinalizeProjectionPreservesModelContextAndVerbosityVariants(t *testing.T) {
	customState := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.Model = "team-alias"
		cfg.Settings.ModelContextWindow = 123_000
		cfg.Settings.ModelVerbosity = ""
	}, testOnboardingCapabilityFacts())
	customRequest, err := onboardingFinalizeRequest(customState, false)
	if err != nil {
		t.Fatalf("project custom request: %v", err)
	}
	if customRequest.Model == nil || customRequest.Model.Kind != onboardingpb.ModelKind_MODEL_KIND_CUSTOM ||
		customRequest.ContextWindow == nil || customRequest.ContextWindow.Kind != onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_CUSTOM ||
		customRequest.ContextWindow.GetTokens() != 123_000 || customRequest.Verbosity != nil {
		t.Fatalf("custom model/context/verbosity projection = %+v", customRequest)
	}

	knownState := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.ModelContextWindow = 272_000
	}, testOnboardingCapabilityFacts())
	knownRequest, err := onboardingFinalizeRequest(knownState, false)
	if err != nil {
		t.Fatalf("project known request: %v", err)
	}
	if knownRequest.Model == nil || knownRequest.Model.Kind != onboardingpb.ModelKind_MODEL_KIND_KNOWN ||
		knownRequest.ContextWindow == nil || knownRequest.ContextWindow.Kind != onboardingpb.ContextWindowKind_CONTEXT_WINDOW_KIND_DEFAULT ||
		knownRequest.Verbosity == nil {
		t.Fatalf("known model/default-context/present-verbosity projection = %+v", knownRequest)
	}
}

func TestOnboardingFinalizeProjectionPreservesImportAndDisabledSkills(t *testing.T) {
	root := t.TempDir()
	choice := skillSymlinkChoiceFact("codex", root, 2)
	facts := testOnboardingCapabilityFacts()
	facts.Imports = emptyOnboardingImportFacts()
	facts.Imports.Skills.Choices = []*capabilitypb.ImportChoiceFact{choice}
	facts.Imports.SkillEnablement = []*capabilitypb.SkillEnablementProjectionFact{{
		ChoiceRef: choice.Ref,
		Candidates: []*capabilitypb.ImportItemFact{
			skillItemFact("codex", root, root+"/one", "one", "one", nil, true),
			skillItemFact("codex", root, root+"/two", "two", "two", nil, true),
		},
	}}
	state := newOnboardingFinalizeProjectionState(t, nil, facts)
	importStep := findWorkflowStep(t, &state, onboardingStepSkillsImport)
	importOptionID := ""
	for _, candidate := range state.imports.skillChoices {
		if candidate.Mode == onboardingImportModeSymlinkSource {
			importOptionID = candidate.OptionID
		}
	}
	if err := importStep.apply(&state, importOptionID); err != nil {
		t.Fatalf("select import: %v", err)
	}
	candidates := skillSelectionCandidates(&state)
	if err := findWorkflowStep(t, &state, onboardingStepSkillsEnabled).applyMultiSelect(&state, map[string]bool{
		candidates[0].ID: true,
		candidates[1].ID: false,
	}); err != nil {
		t.Fatalf("select skills: %v", err)
	}
	request, err := onboardingFinalizeRequest(state, false)
	if err != nil {
		t.Fatalf("project request: %v", err)
	}
	if request.SkillsImport == nil || request.SkillsImport.Mode != onboardingpb.ImportMode_IMPORT_MODE_SYMLINK_SOURCE {
		t.Fatalf("skills import = %+v", request.SkillsImport)
	}
	if !reflect.DeepEqual(request.DisabledSkillNames, []string{"two"}) {
		t.Fatalf("disabled skills = %+v, want [two]", request.DisabledSkillNames)
	}
}

func TestOnboardingRecoverableRetrySubmitsUnchangedRequest(t *testing.T) {
	typedFailure := &serverapi.OnboardingFinalizeError{Failure: &onboardingpb.FinalizeError{
		Code: string(serverapi.ErrOnboardingFinalizeConfigWriteFailed),
		Detail: &onboardingpb.FinalizeError_ConfigWriteFailed{
			ConfigWriteFailed: &onboardingpb.ConfigWriteFailedDetails{
				SettingsPath: "/server/config.toml", Operation: "write", Cause: "write failed",
			},
		},
	}}
	finalizer := &recordingOnboardingFinalizer{err: typedFailure}
	state := newOnboardingFinalizeProjectionState(t, func(cfg *config.App) {
		cfg.Settings.ThinkingLevel = "high"
		cfg.Source.Sources["thinking_level"] = config.Origin{Kind: config.SourceInput, Property: config.PropertyAddress{Key: "thinking_level"}}

	}, testOnboardingCapabilityFacts())
	model := newOnboardingModel(newOnboardingFinalization(finalizer, context.Background()), state)

	first := model.finalizeCmd(false)().(onboardingFinalizeDoneMsg)
	next, _ := model.Update(first)
	model = next.(*onboardingModel)
	if model.errorText == "" {
		t.Fatal("typed finalization failure must be rendered in the wizard")
	}
	finalizer.err = nil
	finalizer.response = &onboardingpb.FinalizeSuccess{SettingsPath: "/server/config.toml"}
	second := model.finalizeCmd(false)().(onboardingFinalizeDoneMsg)
	if second.err != nil {
		t.Fatalf("retry finalization: %v", second.err)
	}
	if len(finalizer.requests) != 2 || !reflect.DeepEqual(finalizer.requests[0], finalizer.requests[1]) {
		t.Fatalf("retry requests changed without a user edit: %+v", finalizer.requests)
	}
}

func ptr(value int) *int { return &value }

func newOnboardingFinalizeProjectionState(t *testing.T, configure func(*config.App), facts *capabilitypb.Facts) onboardingFlowState {
	t.Helper()
	settings := config.DefaultOnboardingSettings()
	cfg := config.App{
		Settings: settings,
		Source: config.SourceReport{Sources: map[string]config.Origin{
			"thinking_level": {Kind: config.SourceDefault, Property: config.PropertyAddress{Key: "thinking_level"}},

			"reviewer.model": {Kind: config.SourceDefault, Property: config.PropertyAddress{Key: "reviewer.model"}},

			"reviewer.thinking_level": {Kind: config.SourceDefault, Property: config.PropertyAddress{Key: "reviewer.thinking_level"}},
		}},
	}
	if configure != nil {
		configure(&cfg)
	}
	normalizeOnboardingReviewerSeedInheritance(&cfg)
	state, err := testOnboardingStateFromServerConfig(t, cfg, facts)
	if err != nil {
		t.Fatalf("construct onboarding state: %v", err)
	}
	return state
}

type onboardingFinalizeClientFunc func(context.Context, *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error)

func (fn onboardingFinalizeClientFunc) Finalize(ctx context.Context, req *onboardingpb.FinalizeRequest) (*onboardingpb.FinalizeSuccess, error) {
	return fn(ctx, req)
}
