package sessionnaming

import (
	"context"
	"errors"
	"log/slog"

	"core/server/agentruntime"
	"core/server/llm"
	"core/server/nano"
	"core/server/sessionruntime"
	"core/server/sessionstore"
	"core/shared/config"
	"core/shared/runtimeids"
	"core/shared/sessioncontract"
)

type Service struct {
	nano                   *nano.Service
	authority              *sessionruntime.Authority
	resolveConfig          func(string) (config.App, error)
	sessionHasWorkflowTask func(context.Context, string) (bool, error)
	publish                func(context.Context, string)
	failure                func(context.Context, string, error)
}

func NewService(
	inference *nano.Service,
	authority *sessionruntime.Authority,
	resolveConfig func(string) (config.App, error),
	sessionHasWorkflowTask func(context.Context, string) (bool, error),
	publish func(context.Context, string),
	failure func(context.Context, string, error),
) *Service {
	return &Service{
		nano: inference, authority: authority, resolveConfig: resolveConfig,
		sessionHasWorkflowTask: sessionHasWorkflowTask, publish: publish, failure: failure,
	}
}

func (s *Service) Submit(id runtimeids.SessionID, root string, input runtime.SessionNamingInput) {
	app, err := s.resolveConfig(root)
	if err != nil {
		s.report(context.Background(), id.String(), err, input.Headless)
		return
	}
	settings := app.Settings
	if settings.Nano == nil || !settings.Nano.SessionNaming {
		return
	}
	invoke, admissionErr := s.nano.Admit()
	prepare := func(target llm.NanoTarget) (llm.Request, error) {
		return PrepareRequest(target, input.Task, input.Commentary)
	}
	work := func(ctx context.Context) error {
		var summary *string
		namingErr := admissionErr
		if namingErr == nil {
			response, _, err := invoke(ctx, settings, prepare)
			namingErr = err
			if namingErr == nil && response.Assistant.Content == nil {
				namingErr = errors.New("session-naming result has no text")
			} else if namingErr == nil {
				summary = response.Assistant.Content
			}
		}
		err := s.save(ctx, id.String(), summary, namingErr)
		if err != nil {
			s.report(ctx, id.String(), err, input.Headless)
		}
		return err
	}
	if _, err := s.authority.AcceptLifecycleTask(work); err != nil {
		var releaseErr error
		if admissionErr == nil {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			// An accepted admission always runs, including rejected shutdown work,
			// so its waiting reservation or active permit is released.
			_, _, releaseErr = invoke(ctx, settings, prepare)
		}
		s.report(context.Background(), id.String(), errors.Join(err, admissionErr, releaseErr), input.Headless)
	}
}

func (s *Service) save(ctx context.Context, id string, summary *string, namingErr error) error {
	var mutation session.NameMutationResult
	writeErr := s.authority.WithSessionChatSettings(ctx, id, func(
		ctx context.Context,
		store *session.Store,
		_ *runtime.Engine,
	) (bool, error) {
		meta := store.Meta()
		var title string
		if namingErr == nil {
			if summary == nil {
				return false, errors.New("successful Session naming requires a Nano title")
			}
			var err error
			title, err = InterpretTitle(*summary, meta.EffectiveCategory(), store.Identity().ShortID)
			if err != nil {
				namingErr = err
			}
		}
		if namingErr != nil {
			formattedTitle, eligible, err := s.formattedName(ctx, id, store)
			if err != nil {
				return false, err
			}
			if !eligible {
				return false, nil
			}
			title = formattedTitle
		}
		result, err := store.MutateNameIfUnnamed(title)
		mutation = result
		return false, err
	})
	if mutation.Committed {
		s.publish(context.WithoutCancel(ctx), id)
	}
	return errors.Join(namingErr, writeErr)
}

func (s *Service) formattedName(
	ctx context.Context,
	id string,
	store *session.Store,
) (string, bool, error) {
	meta := store.Meta()
	if meta.EffectiveCategory() == sessioncontract.SessionCategorySubagent && meta.ParentAgentSessionID != nil {
		return "", false, nil
	}
	hasWorkflowTask, err := s.sessionHasWorkflowTask(ctx, id)
	if err != nil {
		return "", false, err
	}
	if hasWorkflowTask {
		return "", false, nil
	}
	role := config.DefaultSubagentRole
	if selected := session.ContinuationAgentRole(meta); selected != nil {
		role = *selected
	}
	return session.FormatAutomaticSessionName(role, store.Identity()), true, nil
}

func (s *Service) report(ctx context.Context, id string, err error, headless bool) {
	slog.ErrorContext(ctx, "Automatic Session naming failed", "session_id", id, "error", err)
	if !headless && s.failure != nil {
		s.failure(ctx, id, err)
	}
}
