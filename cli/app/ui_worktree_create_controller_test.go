package app

import (
	"errors"
	"strings"
	"testing"

	"core/cli/app/internal/worktreeui"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/worktreecontract"

	tea "github.com/charmbracelet/bubbletea"
)

func newWorktreeControllerTestModel(t *testing.T, client *worktreeCommandTestClient, phase uiWorktreeOverlayPhase) *uiModel {
	t.Helper()
	if client == nil {
		client = &worktreeCommandTestClient{workspaceResp: workspaceListFixture(testMainWorktreeListResponse())}
	}
	model := newWorktreeTestModel(t, client)
	model.worktrees.open = true
	model.worktrees.phase = phase
	return model
}

func newWorktreeCreateControllerTestModel(t *testing.T, client *worktreeCommandTestClient) *uiModel {
	t.Helper()
	model := newWorktreeControllerTestModel(t, client, uiWorktreeOverlayPhaseCreate)
	model.worktrees.create = newWorktreeCreateDialog("")
	return model
}

func applyWorktreeCreateControllerKey(model *uiModel, key tea.KeyMsg) (*uiModel, tea.Cmd) {
	next, cmd := uiInputController{model: model}.handleWorktreeCreateDialogKey(key)
	return next.(*uiModel), cmd
}

func TestWorktreeCreateControllerEscapeAndCancelCloseDialog(t *testing.T) {
	model := newWorktreeCreateControllerTestModel(t, nil)
	updated, cmd := applyWorktreeCreateControllerKey(model, tea.KeyMsg{Type: tea.KeyEsc})
	if cmd != nil {
		t.Fatal("escape should not return command")
	}
	if updated.worktrees.phase != uiWorktreeOverlayPhaseList {
		t.Fatalf("phase after escape = %q, want list", updated.worktrees.phase)
	}

	model = newWorktreeCreateControllerTestModel(t, nil)
	model.worktrees.create.focus = uiWorktreeCreateFieldActions
	model.worktrees.create.action = uiWorktreeCreateActionCancel
	updated, cmd = applyWorktreeCreateControllerKey(model, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd != nil {
		t.Fatal("cancel should not return command")
	}
	if updated.worktrees.phase != uiWorktreeOverlayPhaseList {
		t.Fatalf("phase after cancel = %q, want list", updated.worktrees.phase)
	}
}

func TestWorktreeCreateControllerNavigatesFields(t *testing.T) {
	model := newWorktreeCreateControllerTestModel(t, nil)
	updated, _ := applyWorktreeCreateControllerKey(model, tea.KeyMsg{Type: tea.KeyTab})
	if updated.worktrees.create.focus != uiWorktreeCreateFieldActions {
		t.Fatalf("focus after tab = %v, want actions", updated.worktrees.create.focus)
	}
	updated, _ = applyWorktreeCreateControllerKey(updated, tea.KeyMsg{Type: tea.KeyShiftTab})
	if updated.worktrees.create.focus != uiWorktreeCreateFieldBranchTarget {
		t.Fatalf("focus after shift+tab = %v, want branch target", updated.worktrees.create.focus)
	}

	updated.worktrees.create.resolution = &worktreepb.CreateTargetResolution{Kind: worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH}
	updated, _ = applyWorktreeCreateControllerKey(updated, tea.KeyMsg{Type: tea.KeyDown})
	if updated.worktrees.create.focus != uiWorktreeCreateFieldBaseRef {
		t.Fatalf("focus after down with new branch = %v, want base ref", updated.worktrees.create.focus)
	}
}

func TestWorktreeCreateControllerCyclesActions(t *testing.T) {
	model := newWorktreeCreateControllerTestModel(t, nil)
	model.worktrees.create.focus = uiWorktreeCreateFieldActions
	model.worktrees.create.action = uiWorktreeCreateActionCreate

	updated, _ := applyWorktreeCreateControllerKey(model, tea.KeyMsg{Type: tea.KeyRight})
	if updated.worktrees.create.action != uiWorktreeCreateActionCancel {
		t.Fatalf("action after right = %v, want cancel", updated.worktrees.create.action)
	}
	updated, _ = applyWorktreeCreateControllerKey(updated, tea.KeyMsg{Type: tea.KeyLeft})
	if updated.worktrees.create.action != uiWorktreeCreateActionCreate {
		t.Fatalf("action after left = %v, want create", updated.worktrees.create.action)
	}
}

func TestWorktreeCreateControllerSubmitStartsResolution(t *testing.T) {
	client := &worktreeCommandTestClient{
		workspaceResp: workspaceListFixture(testMainWorktreeListResponse()),
		resolveResp:   &worktreepb.CreateTargetResolveSuccess{Resolution: &worktreepb.CreateTargetResolution{Input: "feature/new", Kind: worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH}},
	}
	model := newWorktreeCreateControllerTestModel(t, client)
	model.worktrees.create.branchTarget.Replace(strings.NewReplacer("\r", "", "\n", "").Replace("feature/new"))
	model.worktrees.create.focus = uiWorktreeCreateFieldActions
	model.worktrees.create.action = uiWorktreeCreateActionCreate

	updated, cmd := applyWorktreeCreateControllerKey(model, tea.KeyMsg{Type: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("expected resolve command")
	}
	if !updated.worktrees.create.resolving || !updated.worktrees.create.submitPending {
		t.Fatalf("create state = %+v, want resolving submit-pending", updated.worktrees.create)
	}
	result := cmd()
	msg, ok := result.(worktreeCreateTargetResolveDoneMsg)
	if !ok {
		t.Fatalf("command message type = %T, want worktreeCreateTargetResolveDoneMsg", result)
	}
	if msg.query != "feature/new" || msg.err != nil {
		t.Fatalf("resolve message = %+v", msg)
	}
	if len(client.resolveRequests) != 1 || client.resolveRequests[0].Target != "feature/new" {
		t.Fatalf("resolve requests = %+v, want feature/new", client.resolveRequests)
	}
}

func TestWorktreeCreateSetupEventUpdatesPendingOperationState(t *testing.T) {
	model := newWorktreeCreateControllerTestModel(t, &worktreeCommandTestClient{workspaceResp: workspaceListFixture(testMainWorktreeListResponse())})
	setup := &uiWorktreeSetupProgressState{}
	model.worktrees.create.setupProgress = setup
	event := &worktreepb.SetupEvent{
		SetupOperationId: worktreecontract.NewSetupOperationID().String(),
		Phase: &worktreepb.SetupEvent_Started{
			Started: &worktreepb.SetupStarted{
				SourceWorkspaceRoot: "/repo",
				WorktreeRoot:        "/repo/.worktrees/feature",
				ScriptPath:          "/repo/scripts/setup.sh",
			},
		},
	}

	updated := model.reduceWorktreeMessage(worktreeSetupEventMsg{setup: setup, event: event}).model

	if updated.worktrees.create.setupEvent == nil {
		t.Fatal("setup event was not reduced into create state")
	}
	if updated.worktrees.create.setupEvent.GetStarted() == nil ||
		updated.worktrees.create.setupEvent.GetStarted().ScriptPath != event.GetStarted().ScriptPath ||
		updated.worktrees.create.setupEvent.GetStarted().WorktreeRoot != event.GetStarted().WorktreeRoot {
		t.Fatalf("setup event state = %+v, want script/worktree paths", updated.worktrees.create.setupEvent)
	}
	if updated.worktrees.create.setupProgress == nil {
		t.Fatal("create operation stopped submitting before create response")
	}
}

func TestWorktreeCreateCompletionSwitchesByStableWorktreeID(t *testing.T) {
	client := &worktreeCommandTestClient{workspaceResp: workspaceListFixture(testMainWorktreeListResponse())}
	model := newWorktreeCreateControllerTestModel(t, client)
	created := testRegisteredWorktreeListEntry(
		"wt-created",
		"created",
		"/wt/created",
		"feature/created",
		false,
		false,
		true,
		true,
	)

	client.createResp = &worktreepb.CreateSuccess{Worktree: created}
	next, cmd := model.Update(runWorktreeCreate(t, model))
	_ = next.(*uiModel)
	_ = collectCmdMessages(t, cmd)

	if len(client.enterRequests) != 1 || client.enterRequests[0].Selector != "wt-created" {
		t.Fatalf("enter requests = %+v, want created worktree ID", client.enterRequests)
	}
}

func runWorktreeCreate(t *testing.T, model *uiModel) worktreeCreateDoneMsg {
	t.Helper()
	req, err := worktreeui.Request("feature/entered", "HEAD", worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range collectCmdMessages(t, model.worktreeCreateCmd(req)) {
		if done, ok := msg.(worktreeCreateDoneMsg); ok {
			return done
		}
	}
	t.Fatal("create did not complete")
	return worktreeCreateDoneMsg{}
}

func TestWorktreeCreateErrorOwnershipStopsSpinnerAndPreservesForm(t *testing.T) {
	baseError := &worktreecontract.CreateError{
		Owner:      worktreecontract.CreateErrorOwnerBaseRef,
		Diagnostic: "base ref diagnostic",
	}
	model := newWorktreeCreateControllerTestModel(t, &worktreeCommandTestClient{createErr: baseError})
	model.worktrees.create.resolution = &worktreepb.CreateTargetResolution{Kind: worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH}
	model.worktrees.create.branchTarget.Replace("feature/entered")
	model.worktrees.create.baseRef.Replace("HEAD")

	updated := model.reduceWorktreeMessage(runWorktreeCreate(t, model)).model

	if updated.worktrees.create.setupProgress != nil {
		t.Fatal("create spinner remained active after failure")
	}
	if updated.worktrees.create.baseRefErrorText != baseError.Diagnostic {
		t.Fatalf("base-ref error = %q, want %q", updated.worktrees.create.baseRefErrorText, baseError.Diagnostic)
	}
	if updated.worktrees.create.errorText != "" {
		t.Fatalf("form error = %q, want empty for Base-ref-owned failure", updated.worktrees.create.errorText)
	}
	if updated.worktrees.create.branchTarget.Text() != "feature/entered" || updated.worktrees.create.baseRef.Text() != "HEAD" {
		t.Fatalf("entered values changed: branch=%q base=%q", updated.worktrees.create.branchTarget.Text(), updated.worktrees.create.baseRef.Text())
	}
}

func TestWorktreeCreateFormErrorsUseDialogErrorRegion(t *testing.T) {
	formError := &worktreecontract.CreateError{
		Owner:      worktreecontract.CreateErrorOwnerForm,
		Diagnostic: "form diagnostic",
	}
	model := newWorktreeCreateControllerTestModel(t, &worktreeCommandTestClient{createErr: formError})

	updated := model.reduceWorktreeMessage(runWorktreeCreate(t, model)).model

	if updated.worktrees.create.setupProgress != nil {
		t.Fatal("create spinner remained active after failure")
	}
	if updated.worktrees.create.errorText != formError.Diagnostic {
		t.Fatalf("form error = %q, want %q", updated.worktrees.create.errorText, formError.Diagnostic)
	}
	if updated.worktrees.create.baseRefErrorText != "" {
		t.Fatalf("base-ref error = %q, want empty for form-owned failure", updated.worktrees.create.baseRefErrorText)
	}
}

func TestWorktreeCreateNonTypedAndSetupRetainedErrorsUseFormRegion(t *testing.T) {
	for _, source := range []error{
		errors.New("transport failed"),
		&worktreecontract.SetupRetainedError{Details: &worktreepb.SetupRetainedDetails{Diagnostic: "setup retained"}},
		&worktreecontract.CreateContractError{Cause: errors.New("invalid contract")},
	} {
		model := newWorktreeCreateControllerTestModel(t, &worktreeCommandTestClient{createErr: source})

		updated := model.reduceWorktreeMessage(runWorktreeCreate(t, model)).model

		if updated.worktrees.create.setupProgress != nil || updated.worktrees.create.errorText == "" || updated.worktrees.create.baseRefErrorText != "" {
			t.Fatalf("source %T placed incorrectly: state=%+v", source, updated.worktrees.create)
		}
	}
}

func TestWorktreeCreateFieldErrorClearsWhenBaseRefIsEdited(t *testing.T) {
	model := newWorktreeCreateControllerTestModel(t, nil)
	model.worktrees.create.resolution = &worktreepb.CreateTargetResolution{Kind: worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH}
	model.worktrees.create.focus = uiWorktreeCreateFieldBaseRef
	model.worktrees.create.baseRefErrorText = "old base ref error"

	updated, _ := applyWorktreeCreateControllerKey(model, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'H'}})

	if updated.worktrees.create.baseRefErrorText != "" {
		t.Fatalf("base-ref error = %q, want cleared after edit", updated.worktrees.create.baseRefErrorText)
	}
}

func TestWorktreeCreateFieldErrorClearsWhenBaseRefBecomesHidden(t *testing.T) {
	model := newWorktreeCreateControllerTestModel(t, nil)
	model.worktrees.create.baseRefErrorText = "old base ref error"
	model.worktrees.create.resolution = &worktreepb.CreateTargetResolution{Kind: worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_NEW_BRANCH}

	model.worktrees.create.applyResolveState(worktreeui.State{
		Resolution: &worktreepb.CreateTargetResolution{Kind: worktreepb.CreateTargetResolutionKind_WORKTREE_CREATE_TARGET_RESOLUTION_KIND_EXISTING_BRANCH},
	})

	if model.worktrees.create.baseRefErrorText != "" {
		t.Fatalf("base-ref error = %q, want cleared when field is hidden", model.worktrees.create.baseRefErrorText)
	}
}
