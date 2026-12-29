package worktree

import (
	"context"
	"core/shared/runtimeids"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"core/internal/testharness/sessionfixture"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/metadata"
	"core/server/operation"
	"core/server/sessionruntime"
	"core/server/sessionservice"
	"core/server/sessionstore"
	shelltool "core/server/tools/shell"
	"core/shared/clientui"
	sessionlaunchpb "core/shared/protoapi/gen/kent/api/session_launch"
	sharedpb "core/shared/protoapi/gen/kent/api/shared"
	worktreepb "core/shared/protoapi/gen/kent/api/worktree"
	"core/shared/runtimeinput"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/worktreecontract"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
)

type externalIndeterminateWorktreeError struct{ error }

func (*externalIndeterminateWorktreeError) WorktreeTransitionIndeterminate() {}

type emptySessionRetargetProcessSource struct{}

func (emptySessionRetargetProcessSource) List() []shelltool.Snapshot { return nil }

type scheduledSessionRetargeterStub struct {
	request    metadata.SessionWorkspaceRetargetRequest
	resolve    func(context.Context) (metadata.SessionWorkspaceRetargetRequest, error)
	origin     *sessionlaunchpb.RuntimeStepOrigin
	operation  worktreecontract.OperationID
	completion func(error)
}

func (s *scheduledSessionRetargeterStub) RetargetWorkspace(
	_ operation.OperationScope,
	request metadata.SessionWorkspaceRetargetRequest,
	origin *sessionlaunchpb.RuntimeStepOrigin,
	operation worktreecontract.OperationID,
	resolve func(context.Context) (metadata.SessionWorkspaceRetargetRequest, error),
	scheduled func(*worktreepb.ScheduledAcknowledgement),
	completion func(error),
) (*sessionlaunchpb.SessionRetargetWorkspaceSuccess, error) {
	s.request = request
	s.resolve = resolve
	s.origin = origin
	s.operation = operation
	s.completion = completion
	scheduled(&worktreepb.ScheduledAcknowledgement{OperationId: operation.String()})
	return nil, nil
}

func TestEnterWorktreeSchedulesCrossWorkspaceResolutionBeforeSelectorExists(t *testing.T) {
	env := newEmulatedServiceTestEnv(t)
	sourceSession := createNonGitSourceSession(t, env)
	retargeter := &scheduledSessionRetargeterStub{}
	env.service.sessionRetargeter = retargeter
	operationID := clientui.NewWorktreeTransitionID()
	stepID := uuid.NewString()
	requestCtx, cancelRequest := context.WithCancel(t.Context())

	ack, err := env.service.EnterWorktree(requestCtx, &worktreepb.EnterRequest{
		OperationId: operationID.String(),
		SessionId:   &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sourceSession.Meta().SessionID}},
		Selector:    "feature/created-after-acceptance",
		TargetWorkspace: &worktreepb.TransitionWorkspace{
			WorkspaceId:   env.binding.WorkspaceID,
			WorkspaceRoot: env.workspaceRoot,
		},
		Origin: &worktreepb.TransitionRuntimeStepOrigin{SessionId: sourceSession.Meta().SessionID, StepId: stepID},
	})
	if err != nil {
		t.Fatalf("EnterWorktree before selector exists: %v", err)
	}
	if ack.GetOperationId() != operationID.String() {
		t.Fatalf("ack operation = %q, want %q", ack.GetOperationId(), operationID)
	}
	cancelRequest()
	next := mustCreateWorktree(t, env, "feature/created-after-acceptance")
	if retargeter.resolve == nil {
		t.Fatal("scheduled transition did not retain target resolution")
	}
	request, err := retargeter.resolve(context.Background())
	if err != nil {
		t.Fatalf("resolve scheduled target after caller cancellation: %v", err)
	}
	if request.SessionID != sourceSession.Meta().SessionID ||
		request.TargetWorktreeID == nil ||
		*request.TargetWorktreeID != next.WorktreeID {
		t.Fatalf("resolved Session retarget = %+v, want Worktree %q", request, next.WorktreeID)
	}
}

func TestEnterWorktreeSchedulesCrossProjectRetargetFromNonGitWorkspace(t *testing.T) {
	env := newEmulatedServiceTestEnv(t)
	next := mustCreateWorktree(t, env, "feature/scheduled-cross-project-enter")
	sourceSession := createNonGitSourceSession(t, env)
	retargeter := &scheduledSessionRetargeterStub{}
	env.service.sessionRetargeter = retargeter
	operationID := clientui.NewWorktreeTransitionID()
	stepID := uuid.NewString()

	ack, err := env.service.EnterWorktree(t.Context(), &worktreepb.EnterRequest{
		OperationId: operationID.String(),
		SessionId:   &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sourceSession.Meta().SessionID}},
		Selector:    next.DisplayName,
		TargetWorkspace: &worktreepb.TransitionWorkspace{
			WorkspaceId:   env.binding.WorkspaceID,
			WorkspaceRoot: env.workspaceRoot,
		},
		Origin: &worktreepb.TransitionRuntimeStepOrigin{SessionId: sourceSession.Meta().SessionID, StepId: stepID},
	})
	if err != nil {
		t.Fatalf("EnterWorktree: %v", err)
	}
	if ack.GetOperationId() != operationID.String() {
		t.Fatalf("ack operation = %q, want %q", ack.GetOperationId(), operationID)
	}
	if retargeter.resolve == nil {
		t.Fatal("scheduled transition did not retain target resolution")
	}
	retargeter.request, err = retargeter.resolve(t.Context())
	if err != nil {
		t.Fatalf("resolve scheduled Session retarget: %v", err)
	}
	if retargeter.request.SessionID != sourceSession.Meta().SessionID ||
		retargeter.request.WorkspaceRoot != env.workspaceRoot ||
		retargeter.request.ProjectID == nil ||
		*retargeter.request.ProjectID != env.binding.ProjectID ||
		retargeter.request.TargetWorktreeID == nil ||
		*retargeter.request.TargetWorktreeID != next.WorktreeID {
		t.Fatalf("scheduled Session retarget = %+v", retargeter.request)
	}
	if retargeter.origin.StepId != stepID ||
		retargeter.operation.String() != operationID.String() ||
		retargeter.completion == nil {
		t.Fatalf("scheduled transition context = origin:%+v operation:%s completion:%t", retargeter.origin, retargeter.operation.String(), retargeter.completion != nil)
	}
	retargeter.completion(nil)
	if len(env.publisher.outcomes) != 1 || env.publisher.outcomes[0].State != clientui.WorktreeTransitionCompleted {
		t.Fatalf("transition outcomes = %+v, want one completed outcome", env.publisher.outcomes)
	}
}

func TestEnterWorktreeMovesDormantSessionFromNonGitWorkspaceAcrossProjects(t *testing.T) {
	env := newEmulatedServiceTestEnv(t)
	next := mustCreateWorktree(t, env, "feature/cross-project-enter")
	sourceSession := createNonGitSourceSession(t, env)
	env.service.sessionRetargeter = sessionservice.NewSessionWorkspaceRetargeter(
		env.store,
		env.authority,
		env.publisher,
		emptySessionRetargetProcessSource{},
	)
	operationID := clientui.NewWorktreeTransitionID()

	ack, err := env.service.EnterWorktree(t.Context(), &worktreepb.EnterRequest{
		OperationId: operationID.String(),
		SessionId:   &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sourceSession.Meta().SessionID}},
		Selector:    next.DisplayName,
		TargetWorkspace: &worktreepb.TransitionWorkspace{
			WorkspaceId:   env.binding.WorkspaceID,
			WorkspaceRoot: env.workspaceRoot,
		},
	})
	if err != nil {
		t.Fatalf("EnterWorktree: %v", err)
	}
	if ack.GetOperationId() != operationID.String() {
		t.Fatalf("ack operation = %q, want %q", ack.GetOperationId(), operationID)
	}
	target, err := env.store.ResolveSessionExecutionTarget(t.Context(), sourceSession.Meta().SessionID)
	if err != nil {
		t.Fatalf("ResolveSessionExecutionTarget: %v", err)
	}
	if target.GetWorkspaceId() != env.binding.WorkspaceID || sessionTargetWorktreeID(target) != next.WorktreeID {
		t.Fatalf("retargeted execution target = %+v, want workspace %q worktree %q", target, env.binding.WorkspaceID, next.WorktreeID)
	}
	if target.EffectiveWorkdir != next.CanonicalRoot {
		t.Fatalf("effective workdir = %q, want %q", target.EffectiveWorkdir, next.CanonicalRoot)
	}
	belongs, err := env.store.SessionBelongsToProject(t.Context(), sourceSession.Meta().SessionID, env.binding.ProjectID)
	if err != nil {
		t.Fatalf("SessionBelongsToProject: %v", err)
	}
	if !belongs {
		t.Fatal("session did not move to the target project")
	}
	reopened, err := session.OpenByID(
		env.cfg.PersistenceRoot,
		sourceSession.Meta().SessionID,
		env.store.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.OpenByID retargeted session: %v", err)
	}
	if reopened.Meta().WorktreeReminder == nil ||
		reopened.Meta().WorktreeReminder.WorktreePath != next.CanonicalRoot {
		t.Fatalf("persisted worktree reminder = %+v, want target %q", reopened.Meta().WorktreeReminder, next.CanonicalRoot)
	}
	if len(env.publisher.outcomes) != 1 || env.publisher.outcomes[0].State != clientui.WorktreeTransitionCompleted {
		t.Fatalf("transition outcomes = %+v, want one completed outcome", env.publisher.outcomes)
	}
}

func createNonGitSourceSession(t *testing.T, env *serviceTestEnv) *session.Store {
	t.Helper()
	sourceRoot := t.TempDir()
	sourceBinding, err := env.store.CreateProjectForWorkspaceWithKey(t.Context(), sourceRoot, "Non Git Source", "")
	if err != nil {
		t.Fatalf("CreateProjectForWorkspace source: %v", err)
	}
	sourceSessionsDir := filepath.Join(env.cfg.PersistenceRoot, "projects", sourceBinding.ProjectID, "sessions")
	sourceSession, err := session.Create(
		sourceSessionsDir,
		filepath.Base(sourceSessionsDir),
		sourceRoot,
		sessioncontract.SessionCategoryMain,
		env.store.AuthoritativeSessionStoreOptions()...,
	)
	if err != nil {
		t.Fatalf("session.Create source: %v", err)
	}
	if err := sourceSession.EnsureDurable(); err != nil {
		t.Fatalf("EnsureDurable source: %v", err)
	}
	return sourceSession
}

func TestWorktreeTransitionTerminalCases(t *testing.T) {
	writeFailure, syncFailure, publicationFailure, rollbackFailure := errors.New("write target"), errors.New("synchronize target"), errors.New("publish Session identity"), errors.New("rollback target")
	selectorFailure := worktreecontract.NewSelectorError(worktreepb.SelectorErrorKind_WORKTREE_SELECTOR_ERROR_KIND_NOT_FOUND, "missing-worktree", nil)
	failed, completed := clientui.WorktreeTransitionFailed, clientui.WorktreeTransitionCompleted
	tests := []struct {
		name                                             string
		dormant, selector, linked                        bool
		write, finish, rollback, diagnostic, publication error
		outcome                                          *clientui.WorktreeTransitionState
	}{
		{name: "pre-write technical failure", write: writeFailure, outcome: &failed, diagnostic: writeFailure},
		{name: "successful rollback after target-sync failure", finish: syncFailure, outcome: &failed, diagnostic: syncFailure},
		{name: "active linked-to-linked rollback", linked: true, finish: syncFailure, outcome: &failed, diagnostic: syncFailure},
		{name: "dormant linked-to-linked rollback", dormant: true, linked: true, finish: syncFailure, outcome: &failed, diagnostic: syncFailure},
		{name: "selector user-correctable failure", selector: true, outcome: &failed, diagnostic: selectorFailure},
		{name: "dormant selector user-correctable failure", dormant: true, selector: true, outcome: &failed, diagnostic: selectorFailure},
		{name: "applied target then identity publication failure", outcome: &completed, publication: publicationFailure},
		{name: "active rollback failure", finish: syncFailure, rollback: rollbackFailure},
		{name: "runtime target rollback failure", finish: &externalIndeterminateWorktreeError{syncFailure}, rollback: worktreeApplied(rollbackFailure)},
		{name: "dormant rollback failure", dormant: true, finish: syncFailure, rollback: rollbackFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			env := newEmulatedServiceTestEnv(t)
			operationID := clientui.NewWorktreeTransitionID()
			next := mustCreateWorktree(t, env, "feature/terminal-"+operationID.String())
			sessionID := env.session.Meta().SessionID
			var previousReminder *session.WorktreeReminderState
			if test.linked {
				previous := mustCreateWorktree(t, env, "feature/previous-"+operationID.String())
				_, err := env.service.EnterWorktree(t.Context(), &worktreepb.EnterRequest{
					OperationId: clientui.NewWorktreeTransitionID().String(),
					SessionId:   &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: sessionID}},
					Selector:    previous.WorktreeID,
					TargetWorkspace: &worktreepb.TransitionWorkspace{
						WorkspaceId:   env.binding.WorkspaceID,
						WorkspaceRoot: env.workspaceRoot,
					},
				})
				requireTerminal(t, err == nil, "enter previous Worktree: %v", err)
				previousReminder = readDeleteActivityReminder(t, env, sessionID)
				requireTerminal(t, previousReminder != nil && previousReminder.WorktreePath == previous.CanonicalRoot,
					"previous reminder = %+v, want Worktree %q", previousReminder, previous.CanonicalRoot)
				env.publisher.outcomes = nil
			}
			previousTarget := mustResolveServiceTestTarget(t, env)
			restored, unavailable := make(chan runtimeinput.PendingWorkTechnicalRestoration, 1), make(chan string, 1)
			observe := func(event runtime.Event) {
				if event.PendingWorkRestoration != nil {
					restored <- *event.PendingWorkRestoration
				}
				if status := event.QueuedUserMessageStatus; status != nil && status.Status == runtime.QueuedUserMessageFailed &&
					status.FailureReason == runtime.QueuedUserMessageFailureRuntimeUnavailable {
					unavailable <- status.QueueItemID
				}
			}
			var attachment runtimeids.SessionResourceRef
			var engine *runtime.Engine
			var release func()
			if !test.dormant {
				options := deleteActivityOptions(t, env, previousTarget.EffectiveWorkdir, deleteActivityTestLLMClient{})
				options.OnEvent = observe
				plan := sessionfixture.Plan(t, options)
				var err error
				attachment, err = env.authority.OpenRuntime(t.Context(), sessionruntime.RuntimeOpenRequest{SessionID: openDeleteActivitySessionDescriptor(t, env.session.Meta().SessionID).SessionID(), Runtime: &plan})
				requireTerminal(t, err == nil, "open Runtime: %v", err)
				err = env.authority.WithRuntime(t.Context(), attachment, func(_ context.Context, current *runtime.Engine) error { engine = current; return nil })
				requireTerminal(t, err == nil, "capture Runtime: %v", err)
				started, unblock, done := make(chan struct{}, 1), make(chan struct{}), make(chan error, 1)
				go func() {
					done <- engine.RunWhenIdle(t.Context(), runtime.ActiveKindRuntimeMaintenance, func() error { started <- struct{}{}; <-unblock; return nil })
				}()
				_ = waitTerminal(t, started, "Runtime maintenance")
				release = func() { close(unblock); requireTerminal(t, <-done == nil, "release Runtime maintenance") }
			}
			env.publisher.identityErr = test.publication
			request := worktreeTransitionRequest{operationID: operationID, sessionID: env.session.Meta().SessionID, kind: clientui.WorktreeTransitionEnter, selector: next.WorktreeID}
			var ack *worktreepb.ScheduledAcknowledgement
			var runErr error
			terminal := make(chan error, 1)
			if test.selector {
				ack, runErr = env.service.EnterWorktree(t.Context(), &worktreepb.EnterRequest{
					OperationId: operationID.String(),
					SessionId:   &sharedpb.SessionSelector{Value: &sharedpb.SessionSelector_SessionId{SessionId: request.sessionID}},
					Selector:    "missing-worktree",
					TargetWorkspace: &worktreepb.TransitionWorkspace{
						WorkspaceId:   env.binding.WorkspaceID,
						WorkspaceRoot: env.workspaceRoot,
					},
				})
			} else {
				ack, runErr = env.service.runWorktreeTransition(t.Context(), request,
					runtimeinput.PendingWorkWorktreeTransition{Transition: runtimeinput.PendingWorkWorktreeTransitionEnter, Selector: &request.selector},
					func(ctx context.Context, authority transitionAuthority, sync transitionTargetSync) error {
						if test.write != nil {
							return authority(func(context.Context, *session.WorktreeReminderState) error {
								return worktreeUnappliedTechnical(test.write)
							})
						}
						err := env.service.executeEnterWorktree(ctx, request.sessionID, next.WorktreeID, authority,
							func(ctx context.Context, target *worktreepb.SessionExecutionTarget, reminder *session.WorktreeReminderState) error {
								if sessionTargetWorktreeID(target) == next.WorktreeID && test.finish != nil {
									return test.finish
								}
								if proto.Equal(target, previousTarget) && test.rollback != nil {
									return test.rollback
								}
								return sync(ctx, target, reminder)
							})
						terminal <- err
						return err
					})
			}
			if !test.dormant {
				requireTerminal(t, runErr == nil && ack.GetOperationId() == operationID.String(), "active acknowledgement = %+v, %v", ack, runErr)
				if test.rollback != nil {
					queued, err := engine.QueueUserMessage(t.Context(), "queued behind indeterminate transition")
					requireTerminal(t, err == nil, "queue human work: %v", err)
					release()
					failedID := waitTerminal(t, unavailable, "queued Runtime-unavailable failure")
					requireTerminal(t, failedID == queued.ID, "failed queued work = %s, want %s", failedID, queued.ID)
				} else {
					release()
					err := engine.RunWhenIdle(t.Context(), runtime.ActiveKindRuntimeMaintenance, func() error { return nil })
					requireTerminal(t, err == nil, "wait for terminal transition: %v", err)
				}
				if test.publication != nil || test.rollback != nil {
					diagnostic := waitTerminal(t, terminal, "transition diagnostic")
					if test.publication != nil {
						requireTerminal(t, errors.Is(diagnostic, test.publication), "publication diagnostic = %v", diagnostic)
					} else {
						requireTerminal(t, errors.Is(diagnostic, test.finish) && errors.Is(diagnostic, test.rollback), "rollback diagnostic = %v", diagnostic)
					}
					var page runtime.TranscriptSegmentPage
					var pageErr, retireErr error
					testsetup.RequireUntil(t, time.Now().Add(5*time.Second), time.Millisecond, func() bool {
						page, pageErr = engine.TranscriptNewestSegmentPage()
						if test.rollback == nil {
							return pageErr == nil && page.Snapshot.StreamingError == diagnostic.Error()
						}
						retireErr = env.authority.WithRuntime(t.Context(), attachment, func(context.Context, *runtime.Engine) error { return nil })
						return pageErr == nil && page.Snapshot.StreamingError == diagnostic.Error() && errors.Is(retireErr, serverapi.ErrRuntimeUnavailable)
					}, "Runtime diagnostic/retirement = %q/%v/%v, want %q/unavailable", page.Snapshot.StreamingError, pageErr, retireErr, diagnostic)
				}
			} else if test.rollback != nil {
				requireTerminal(t, ack == nil && errors.Is(runErr, test.finish) && errors.Is(runErr, test.rollback), "dormant rollback result = %+v, %v", ack, runErr)
			} else {
				requireTerminal(t, ack == nil && runErr != nil && runErr.Error() == test.diagnostic.Error(), "dormant result = %+v, %v", ack, runErr)
			}
			if test.outcome == nil {
				requireTerminal(t, len(env.publisher.outcomes) == 0, "Worktree outcomes = %+v, want none", env.publisher.outcomes)
			} else {
				outcomes := env.publisher.outcomes
				requireTerminal(t, len(outcomes) == 1 && outcomes[0].OperationID == operationID && outcomes[0].State == *test.outcome, "Worktree outcomes = %+v, want state=%v", outcomes, *test.outcome)
				if *test.outcome == failed {
					requireTerminal(t, outcomes[0].Failure != nil && (test.selector && outcomes[0].Failure.SelectorError != nil && outcomes[0].Failure.SelectorError.Kind == selectorFailure.Details.Kind && outcomes[0].Failure.SelectorError.Input == selectorFailure.Details.Input || !test.selector && outcomes[0].Failure.Diagnostic == test.diagnostic.Error()), "Worktree failure = %+v, want selector=%v diagnostic=%v", outcomes[0].Failure, selectorFailure.Details, test.diagnostic)
				}
			}
			failedOutcome := test.outcome != nil && *test.outcome == failed
			if test.publication != nil {
				target := mustResolveServiceTestTarget(t, env)
				requireTerminal(t, sessionTargetWorktreeID(target) == next.WorktreeID, "persisted target = %+v", target)
			} else if test.finish != nil {
				target := mustResolveServiceTestTarget(t, env)
				requireTerminal(t, proto.Equal(target, previousTarget), "rolled back target = %+v, want %+v", target, previousTarget)
				if test.linked {
					reminder := readDeleteActivityReminder(t, env, sessionID)
					requireTerminal(t, reminder != nil && session.WorktreeReminderStateEqual(*reminder, *previousReminder),
						"rolled back persisted reminder = %+v, want %+v", reminder, previousReminder)
					if engine != nil {
						reminder = engine.WorktreeReminderState()
						requireTerminal(t, reminder != nil && session.WorktreeReminderStateEqual(*reminder, *previousReminder),
							"rolled back Runtime reminder = %+v, want %+v", reminder, previousReminder)
						requireTerminal(t, engine.TranscriptWorkingDir() == previousTarget.EffectiveWorkdir,
							"rolled back Runtime working directory = %q, want %q", engine.TranscriptWorkingDir(), previousTarget.EffectiveWorkdir)
					}
				}
			}
			if failedOutcome && !test.selector && !test.dormant {
				requireTerminal(t, len(restored) == 1, "technical restoration count = %d", len(restored))
				got := <-restored
				requireTerminal(t, got.ItemID.String() == operationID.String() && got.Kind == runtimeinput.PendingWorkItemKindWorktreeTransition &&
					got.CanonicalInput == "/wt switch "+next.WorktreeID, "technical restoration = %+v", got)
			} else {
				requireTerminal(t, len(restored) == 0, "unexpected technical restoration count = %d", len(restored))
			}
		})
	}
}
func waitTerminal[T any](t *testing.T, ready <-chan T, name string) T {
	t.Helper()
	select {
	case value := <-ready:
		return value
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
		var empty T
		return empty
	}
}
func requireTerminal(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func createExternalWorktree(t *testing.T, env *serviceTestEnv, branch string) string {
	t.Helper()
	root := env.baseDir + "-external"
	runGit(t, env.workspaceRoot, "worktree", "add", "-b", branch, root, "HEAD")
	t.Cleanup(func() {
		if _, err := os.Stat(root); err == nil {
			runGit(t, env.workspaceRoot, "worktree", "remove", "--force", root)
		}
	})
	return root
}
