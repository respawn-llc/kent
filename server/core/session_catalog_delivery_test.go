package core

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"core/internal/testharness/scriptedllm"
	"core/internal/testharness/testsetup"
	"core/server/agentruntime"
	"core/server/authservice"
	"core/server/launch"
	"core/server/operation"
	"core/server/projectview"
	"core/server/registry"
	"core/server/runtimewire"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/server/workflowstore"
	"core/shared/config"
	"core/shared/llmerrors"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	"core/shared/runtimeids"
	"core/shared/runtimeinput"
	"core/shared/sessioncontract"
	"core/shared/toolspec"
	"core/shared/workflowcontract"
)

// Replace only the instance-specific Store sink, after assembling the actual
// catalog producer and read side through the Core composition boundary.
type catalogDeliveryFault struct {
	entered  chan struct{}
	release  chan struct{}
	returned chan error
	err      error
}

type catalogDeliverySink struct {
	project string
	mu      sync.Mutex
	next    *catalogDeliveryFault
	seen    chan struct{}
}

func (s *catalogDeliverySink) arm(t *testing.T, err error) *catalogDeliveryFault {
	t.Helper()
	fault := &catalogDeliveryFault{
		entered: make(chan struct{}), release: make(chan struct{}),
		returned: make(chan error, 1), err: err,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.next != nil {
		t.Fatal("previous delivery fault not consumed")
	}
	s.next = fault
	return fault
}

func (s *catalogDeliverySink) PublishWorkflowEvent(ctx context.Context, event workflowcontract.Event) (err error) {
	if event.Resource != workflowcontract.EventResourceSessionCatalog ||
		event.Action != workflowcontract.EventActionUpdated ||
		event.ProjectID == nil || *event.ProjectID != s.project || event.PrimaryEntityID != s.project {
		return nil
	}
	s.mu.Lock()
	fault := s.next
	s.next = nil
	s.mu.Unlock()
	if fault == nil {
		select {
		case s.seen <- struct{}{}:
		default:
		}
		return nil
	}
	close(fault.entered)
	defer func() { fault.returned <- err }()
	if fault.err != nil {
		return fault.err
	}
	select {
	case <-fault.release:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

type catalogDeliveryFixture struct {
	authority *sessionruntime.Authority
	registry  *registry.RuntimeRegistry
	page      *projectview.Service
	sink      *catalogDeliverySink
	project   string
	workspace string
	id        runtimeids.SessionID
	plan      sessionruntime.AgentRuntimePlan
}

func newCatalogDeliveryFixture(t *testing.T, onEvent func(runtime.Event), steps ...scriptedllm.Step) *catalogDeliveryFixture {
	t.Helper()
	settings := config.DefaultOnboardingSettings()
	settings.Reviewer.Frequency = "off"
	cfg := testsetup.ProgrammaticConfig(t, settings, testsetup.OmitReviewerContextWindow)
	m := testsetup.OpenStore(t, cfg.PersistenceRoot)
	binding := testsetup.ProjectForWorkspace(t, m, cfg.WorkspaceRoot)
	options := m.AuthoritativeSessionStoreOptions()
	dir := filepath.Join(cfg.PersistenceRoot, "projects", binding.ProjectID, "sessions")
	s, err := session.Create(dir, filepath.Base(dir), cfg.WorkspaceRoot, sessioncontract.SessionCategoryMain, options...)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetName(new("Delivery fixture")); err != nil {
		t.Fatal(err)
	}
	id, err := runtimeids.ParseSessionID(s.Meta().SessionID)
	if err != nil {
		t.Fatal(err)
	}
	w, err := workflowstore.New(m)
	if err != nil {
		t.Fatal(err)
	}
	r := registry.NewRuntimeRegistry(m)
	owner := operation.NewOperationOwner()
	t.Cleanup(func() { _ = owner.Close() })
	p, err := projectview.NewMetadataService(m, owner)
	if err != nil {
		t.Fatal(err)
	}
	a := sessionruntime.NewAuthority(sessionruntime.AuthorityOptions{
		ConnectionResolver:  authservice.NewConnectionResolver(cfg.PersistenceRoot, nil, nil, testsetup.StaticConfigLoaders(cfg)),
		OpenRunLog:          testsetup.OpenMemoryRunLog,
		WorkspaceMembership: m, ProjectWorkspaceContextReader: m,
		StoreOptions: options,
		PromptFeed:   r, ResourceLifecycle: r, StepLifecycle: runtimewire.NewStepLifecycle(r),
		EventFeed: func(ref runtimeids.SessionResourceRef, event runtime.Event) {
			if err := r.PublishAuthorityRuntimeEvent(ref, event); err != nil {
				t.Errorf("publish actual runtime event: %v", err)
			}
		},
	})
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := a.Close(ctx); err != nil {
			t.Errorf("close Authority: %v", err)
		}
	})
	if _, err := bindSessionCatalog(p, r, w, a); err != nil {
		t.Fatal(err)
	}
	sink := &catalogDeliverySink{project: binding.ProjectID, seen: make(chan struct{}, 1)}
	w.SetWorkflowEventPublisher(sink)
	filesystem, err := runtimewire.NewFilesystemContext(cfg.WorkspaceRoot, cfg.WorkspaceRoot, binding.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := sessionruntime.NewAgentRuntimePlan(sessionruntime.AgentRuntimePlanOptions{
		RuntimeInputs: runtimewire.RuntimeInputs{
			MainWorkspaceRoot: cfg.WorkspaceRoot, FilesystemContext: filesystem,
			RuntimeSettings: launch.RuntimeSettings{
				ActiveSettings: cfg.Settings, QuestionsEnabled: true,
				EnabledTools: []toolspec.ID{toolspec.ToolAskQuestion},
			},
			Client: scriptedllm.NewClient(scriptedllm.Script{Steps: steps}),
		},
		OnEvent: onEvent,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &catalogDeliveryFixture{authority: a, registry: r, page: p, sink: sink, project: binding.ProjectID, workspace: cfg.WorkspaceRoot, id: id, plan: plan}
}

func (f *catalogDeliveryFixture) start(t *testing.T, ctx context.Context) sessionruntime.ExecutionHandle {
	t.Helper()
	return f.startWith(t, ctx, func(ctx context.Context, engine *runtime.Engine) error {
		_, err := engine.SubmitUserMessage(ctx, "execute")
		return err
	})
}

func (f *catalogDeliveryFixture) startWith(t *testing.T, ctx context.Context, run func(context.Context, *runtime.Engine) error) sessionruntime.ExecutionHandle {
	t.Helper()
	if _, err := f.authority.OpenRuntime(ctx, sessionruntime.RuntimeOpenRequest{SessionID: f.id, Runtime: &f.plan}); err != nil {
		t.Fatal(err)
	}
	descriptor, err := session.NewOpenSessionDescriptor(f.id)
	if err != nil {
		t.Fatal(err)
	}
	h, err := f.authority.StartAgentExecution(ctx, sessionruntime.AgentExecutionRequest{
		Descriptor: descriptor, Resource: sessionruntime.CurrentAgentResource{},
		Runner: func(ctx context.Context, _ sessionruntime.ExecutionScope, bridge sessionruntime.AgentRuntimeBridge) error {
			return bridge.WithEngine(ctx, run)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (f *catalogDeliveryFixture) status(t *testing.T, want projectpb.SessionStatus) {
	t.Helper()
	requireCatalogPageStatus(t, f.page, f.project, f.id.String(), projectpb.SessionCategory_SESSION_CATEGORY_MAIN, want)
}

func (f *catalogDeliveryFixture) capture(t *testing.T, ctx context.Context) *runtime.LiveRunWaitHandle {
	t.Helper()
	var waiter *runtime.LiveRunWaitHandle
	err := f.authority.WithCurrentRuntime(ctx, f.id, func(_ context.Context, engine *runtime.Engine) error {
		var err error
		waiter, err = engine.CaptureActiveRunResult()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return waiter
}

func (f *catalogDeliveryFixture) interrupt(t *testing.T, ctx context.Context) {
	t.Helper()
	stopped, err := f.authority.InterruptSession(ctx, f.id)
	if err != nil || !stopped {
		t.Fatalf("interrupt actual execution: stopped=%v, err=%v", stopped, err)
	}
}

func (f *catalogDeliveryFixture) retire(t *testing.T, ctx context.Context) {
	t.Helper()
	retired, err := f.authority.RetireIdleRuntime(ctx, f.id.String())
	if err != nil || !retired {
		t.Fatalf("retire idle Runtime: retired=%v, err=%v", retired, err)
	}
	if _, exists := f.registry.RuntimeMainViewSnapshot(f.id.String()); exists {
		t.Fatal("retired Runtime still published")
	}
}

func catalogDeliveryWait(t *testing.T, ch <-chan struct{}, what string) bool {
	t.Helper()
	select {
	case <-ch:
		return true
	case <-time.After(5 * time.Second):
		// Missing notifications are RED on the scaffold. Continue to prove the
		// actual execution and its result; never count missing delivery as isolation.
		t.Errorf("no %s observed", what)
		return false
	}
}

func requireCatalogProviderEntry(t *testing.T, ctx context.Context, h sessionruntime.ExecutionHandle, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-h.Done():
		t.Fatalf("execution finished before provider entry: %v", h.Wait(ctx))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func (f *catalogDeliveryFault) requireHeld(t *testing.T) {
	t.Helper()
	select {
	case err := <-f.returned:
		t.Fatalf("delivery returned before release: %v", err)
	default:
	}
}

func (f *catalogDeliveryFault) requireReturned(t *testing.T, want error) {
	t.Helper()
	select {
	case err := <-f.returned:
		if !errors.Is(err, want) {
			t.Fatalf("delivery returned %v, want %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sink did not finish consuming captured notification")
	}
}

func catalogDeliveryBarrier(failure error) (scriptedllm.Step, <-chan struct{}, func()) {
	barrier := testsetup.NewStartBarrier()
	step := scriptedllm.FinalAnswer("done")
	step.BeforeResponse = func(ctx context.Context) error {
		if err := barrier.ArriveAndWait(ctx); err != nil {
			return err
		}
		return failure
	}
	return step, barrier.Entered(), barrier.Unblock
}

func requireCatalogDeliveryRun(t *testing.T, waiter *runtime.LiveRunWaitHandle, want runtime.RunStatus) runtime.LiveRunResult {
	t.Helper()
	result, err := waiter.Wait(t.Context())
	if result.Status != want {
		t.Fatalf("captured live result = %+v (%v), want %v", result, err, want)
	}
	if (want == runtime.RunStatusCompleted) != (err == nil) {
		t.Fatalf("captured live result error = %v, status %v", err, want)
	}
	return result
}

func TestSessionCatalogDeliveryDoesNotOwnExecution(t *testing.T) {
	const working = projectpb.SessionStatus_SESSION_STATUS_WORKING
	const failed = projectpb.SessionStatus_SESSION_STATUS_ERROR
	const stopped = projectpb.SessionStatus_SESSION_STATUS_STOPPED
	const idle = projectpb.SessionStatus_SESSION_STATUS_IDLE
	providerErr := llmerrors.NewProviderContractError("scripted", nil, errors.New("controlled provider failure"))
	t.Run("delayed_error_and_successor", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			first, firstStarted, firstRelease := catalogDeliveryBarrier(providerErr)
			second, secondStarted, secondRelease := catalogDeliveryBarrier(nil)
			f := newCatalogDeliveryFixture(t, nil, first, second)
			defer firstRelease()
			defer secondRelease()
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			h := f.start(t, ctx)
			requireCatalogProviderEntry(t, ctx, h, firstStarted)
			f.status(t, working)
			// Settle every Working invalidation while the provider is still
			// gated, before the next delivery is armed to block or fail.
			synctest.Wait()
			select {
			case <-f.sink.seen:
			default:
				t.Fatal("missing Working notification")
			}
			waiter := f.capture(t, ctx)
			fault := f.sink.arm(t, nil)
			release := sync.OnceFunc(func() { close(fault.release) })
			defer release()
			firstRelease()
			if err := h.Wait(ctx); !errors.Is(err, providerErr) {
				t.Fatalf("operation did not return its provider failure: %v", err)
			}
			requireCatalogDeliveryRun(t, waiter, runtime.RunStatusFailed)
			entered := catalogDeliveryWait(t, fault.entered, "held Error notification")
			if entered {
				fault.requireHeld(t)
			}
			f.status(t, failed)
			f.retire(t, ctx)
			f.status(t, failed)
			next := f.start(t, ctx)
			requireCatalogProviderEntry(t, ctx, next, secondStarted)
			f.status(t, working)
			nextWaiter := f.capture(t, ctx)
			secondRelease()
			if err := next.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			requireCatalogDeliveryRun(t, nextWaiter, runtime.RunStatusCompleted)
			f.status(t, idle)
			if entered {
				fault.requireHeld(t)
			}
			release()
			if entered {
				fault.requireReturned(t, nil)
			}
			f.status(t, idle)
		})
	})
	t.Run("rejected_stop_delivery", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			first, started, unblock := catalogDeliveryBarrier(nil)
			f := newCatalogDeliveryFixture(t, nil, first)
			defer unblock()
			ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
			defer cancel()
			h := f.start(t, ctx)
			if !catalogDeliveryWait(t, started, "provider entry") {
				t.FailNow()
			}
			f.status(t, working)
			// Settle every Working invalidation while the provider is still
			// gated, before the next delivery is armed to block or fail.
			synctest.Wait()
			select {
			case <-f.sink.seen:
			default:
				t.Fatal("missing Working notification")
			}
			waiter := f.capture(t, ctx)
			deliveryErr := errors.New("catalog sink rejected delivery")
			fault := f.sink.arm(t, deliveryErr)
			f.interrupt(t, ctx)
			if err := h.Wait(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted operation = %v, want canceled", err)
			}
			requireCatalogDeliveryRun(t, waiter, runtime.RunStatusInterrupted)
			if catalogDeliveryWait(t, fault.entered, "attempted Stopped notification") {
				fault.requireReturned(t, deliveryErr)
			}
			f.status(t, stopped)
			f.retire(t, ctx)
			f.status(t, stopped)
		})
	})
	t.Run("queued_successor_and_old_working_notification", func(t *testing.T) {
		first, firstStarted, firstRelease := catalogDeliveryBarrier(nil)
		second, secondStarted, secondRelease := catalogDeliveryBarrier(nil)
		f := newCatalogDeliveryFixture(t, nil, first, second)
		defer firstRelease()
		defer secondRelease()
		ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
		defer cancel()
		fault := f.sink.arm(t, nil)
		release := sync.OnceFunc(func() { close(fault.release) })
		defer release()
		h := f.start(t, ctx)
		if !catalogDeliveryWait(t, firstStarted, "first provider entry") {
			t.FailNow()
		}
		entered := catalogDeliveryWait(t, fault.entered, "held Working notification")
		f.status(t, working)
		waiter := f.capture(t, ctx)
		itemID := runtimeids.NewQueueItemID()
		err := f.authority.WithCurrentRuntime(ctx, f.id, func(ctx context.Context, engine *runtime.Engine) error {
			item, err := engine.AdmitUserInput(ctx, runtimeinput.PendingWorkLaneQueue, runtime.QueuedUserInput{
				ID: itemID.String(), ExecutionText: "queued successor", CanonicalPresentation: "queued successor",
			}, nil)
			if err == nil && item.ID != itemID.String() {
				return errors.New("queue did not accept the requested item")
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		firstRelease()
		original := requireCatalogDeliveryRun(t, waiter, runtime.RunStatusCompleted)
		if !catalogDeliveryWait(t, secondStarted, "queued successor provider entry") {
			t.FailNow()
		}
		f.status(t, working)
		successor := f.capture(t, ctx)
		f.interrupt(t, ctx)
		if err := h.Close(ctx); err != nil {
			t.Fatal(err)
		}
		result := requireCatalogDeliveryRun(t, successor, runtime.RunStatusInterrupted)
		if result.GroupID == original.GroupID {
			t.Fatal("queued successor joined the original group")
		}
		f.status(t, stopped)
		if entered {
			fault.requireHeld(t)
		}
		release()
		if entered {
			fault.requireReturned(t, nil)
		}
		f.status(t, stopped)
	})
}
