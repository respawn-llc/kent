package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"core/shared/apicontract"
	"core/shared/config"
	"core/shared/protoapi"
	authpb "core/shared/protoapi/gen/kent/api/auth"

	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *remoteAppServer) EnsureConnectionSetup(ctx context.Context) error {
	catalog, err := runConnectionOperation(ctx, s.PresentationTheme(), func() (*authpb.ConnectionCatalog, error) {
		return s.remote.GetConnections(ctx, &authpb.GetConnectionsRequest{})
	})
	if err != nil {
		return err
	}
	for _, definition := range catalog.Connections {
		if !definition.GetGenerationEligible() {
			continue
		}
		status, err := s.remote.GetBootstrapStatus(ctx, &authpb.GetBootstrapStatusRequest{
			Target: &authpb.ConnectionTarget{Target: &authpb.ConnectionTarget_ConnectionId{ConnectionId: definition.Id}},
		})
		if err != nil {
			return err
		}
		if status.AuthReady || status.Method == authpb.AuthMethod_AUTH_METHOD_NONE {
			return nil
		}
	}
	return s.manageConnections(ctx, catalog, (*authpb.ConnectionDefinition).GetGenerationEligible)
}

func (s *remoteAppServer) manageConnections(ctx context.Context, catalog *authpb.ConnectionCatalog, eligible func(*authpb.ConnectionDefinition) bool) error {
	for {
		err := s.manageConnectionSelection(ctx, catalog, eligible)
		if !errors.Is(err, ErrAuthBack) {
			return err
		}
	}
}

func (s *remoteAppServer) manageConnectionSelection(ctx context.Context, catalog *authpb.ConnectionCatalog, eligible func(*authpb.ConnectionDefinition) bool) error {
	selectedTheme := s.PresentationTheme()
	var workspace *string
	if s.connection.WorkspaceRoot != "" {
		workspace = &s.connection.WorkspaceRoot
	}
	var err error
	options := []startupPickerOption{{ID: "add", Title: "Add connection"}}
	existing := map[string]*authpb.ConnectionDefinition{}
	for index, definition := range catalog.Connections {
		if eligible != nil && !eligible(definition) {
			continue
		}
		key := fmt.Sprintf("existing-%d", index)
		options = append(options, startupPickerOption{ID: key, Title: definition.Id})
		existing[key] = definition
	}
	choice := "add"
	if len(existing) > 0 {
		picked, err := runStartupPickerFlow(newStartupPickerModel("**Provider connections**", "Provider connections", selectedTheme, startupPickerNotice{}, options))
		if err != nil {
			return err
		}
		if picked.Canceled {
			return nil
		}
		choice = picked.ChoiceID
	}
	var selected *authpb.ConnectionDefinition
	if choice == "add" {
		form, model, err := newConnectionFormModel(selectedTheme, catalog, false)
		if err != nil {
			return err
		}
		err = runConnectionForm(ctx, model, func() error {
			draft := protoapi.ConnectionToProto(form.id, form.definition)
			if form.definition.Protocol.IsSubscription() {
				return signInConnection(ctx, s.remote, selectedTheme, &authpb.ConnectionTarget{Target: &authpb.ConnectionTarget_AddConnection{AddConnection: draft}}, false, form.authenticationMethod())
			}
			_, err := runConnectionOperation(ctx, selectedTheme, func() (*emptypb.Empty, error) {
				return s.remote.ConfigureConnection(ctx, &authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_Add{Add: draft}})
			})
			return err
		})
		if err != nil {
			return err
		}
		catalog, err = runConnectionOperation(ctx, selectedTheme, func() (*authpb.ConnectionCatalog, error) {
			return s.remote.GetConnections(ctx, &authpb.GetConnectionsRequest{WorkspaceRoot: workspace})
		})
		if err != nil {
			return err
		}
		index := slices.IndexFunc(catalog.Connections, func(entry *authpb.ConnectionDefinition) bool {
			return entry.GetId() == string(form.id)
		})
		if index < 0 {
			return fmt.Errorf("added connection %q is missing from the catalog", form.id)
		}
		selected = catalog.Connections[index]
	} else {
		selected = existing[choice]
		if selected == nil {
			return errors.New("selected connection is not in the catalog")
		}
		id, definition, decodeErr := protoapi.ConnectionFromProto(selected)
		if decodeErr != nil {
			return decodeErr
		}
		switch connectionTemplateFor(definition) {
		case connectionTemplateSubscription, connectionTemplateGrokSubscription, connectionTemplateGrokCLIProxy:
			err = signInConnection(ctx, s.remote, selectedTheme, protoapi.ExistingConnectionTarget(id), true, nil)
		case connectionTemplateAPI, connectionTemplateOpenAIAPI, connectionTemplateGrokAPI, connectionTemplateDeepSeekAPI,
			connectionTemplateOpenCodeGo, connectionTemplateOpenCodeConsole:
			err = editConnectionReference(ctx, s.remote, selectedTheme, id, definition)
		case connectionTemplateAnonymous:
			picked, infoErr := runStartupPickerFlow(newStartupPickerModel("**"+selected.Id+"**", selected.Id, selectedTheme,
				startupPickerNotice{Text: "This connection does not require sign-in.", Kind: startupPickerNoticeNeutral},
				[]startupPickerOption{{ID: "continue", Title: "Continue"}}))
			if infoErr != nil {
				return infoErr
			}
			if picked.Canceled {
				return nil
			}
		}
	}
	if err != nil {
		return err
	}
	if !selected.GetGenerationEligible() {
		return ErrAuthBack
	}
	if catalog.DefaultSelection != nil && len(catalog.DefaultSelection.Ids) == 1 && catalog.DefaultSelection.Ids[0] == selected.Id {
		return nil
	}
	defaultPicker := newStartupPickerModel("**Default connection**", "Default connection", selectedTheme,
		startupPickerNotice{Text: "Changing the global default preserves role assignments and saved Session connections.", Kind: startupPickerNoticeNeutral},
		[]startupPickerOption{{ID: "keep", Title: "Keep the current default"}, {ID: "default", Title: "Make " + selected.Id + " the global default"}})
	picked, err := runStartupPickerFlow(defaultPicker)
	if err != nil {
		return err
	}
	if picked.Canceled || picked.ChoiceID == "keep" {
		return nil
	}
	if picked.ChoiceID != "default" {
		return errors.New("invalid default connection choice")
	}
	catalog, err = runConnectionOperation(ctx, selectedTheme, func() (*authpb.ConnectionCatalog, error) {
		if _, err := s.remote.ConfigureConnection(ctx, &authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_DefaultConnectionId{DefaultConnectionId: selected.Id}}); err != nil {
			return nil, err
		}
		catalog, err := s.remote.GetConnections(ctx, &authpb.GetConnectionsRequest{WorkspaceRoot: workspace})
		if err != nil {
			return nil, fmt.Errorf("Global default saved, but workspace configuration could not be read: %w", err)
		}
		return catalog, nil
	})
	if err != nil {
		return err
	}
	if catalog.WorkspaceSelection != nil {
		_, err = runStartupPickerFlow(newStartupPickerModel("**Global default saved**", "Global default saved", selectedTheme,
			startupPickerNotice{Text: "This workspace still overrides the default with " + strings.Join(catalog.WorkspaceSelection.Ids, ", ") + ".", Kind: startupPickerNoticeNeutral},
			[]startupPickerOption{{ID: "done", Title: "Done"}}))
	}
	return err
}

func editConnectionReference(ctx context.Context, remote apicontract.ConnectionManagementService, selectedTheme string, id config.ConnectionID, definition config.ProviderConnection) error {
	form := &connectionForm{template: connectionTemplateFor(definition), id: id, definition: definition}
	theme, err := seedThemeSelection(selectedTheme)
	if err != nil {
		return err
	}
	state := onboardingFlowState{selections: onboardingSelections{theme: theme}}
	editSteps, err := referenceEditSteps(form)
	if err != nil {
		return err
	}
	model := newOnboardingFormModel(state, onboardingWorkflow{steps: editSteps})
	return runConnectionForm(ctx, model, func() error {
		reference := &authpb.ConnectionReferenceEdit{ConnectionId: string(id), EnvironmentVariable: *form.definition.EnvironmentVariable}
		if form.template == connectionTemplateDeepSeekAPI {
			choice := &authpb.DeepSeekEndpointChoice{}
			if form.definition.Endpoint == nil {
				choice.Choice = &authpb.DeepSeekEndpointChoice_Official{Official: &emptypb.Empty{}}
			} else {
				choice.Choice = &authpb.DeepSeekEndpointChoice_Endpoint{Endpoint: *form.definition.Endpoint}
			}
			reference.DeepseekEndpoint = choice
		}
		_, err := runConnectionOperation(ctx, selectedTheme, func() (*emptypb.Empty, error) {
			return remote.ConfigureConnection(ctx, &authpb.ConfigureConnectionRequest{Change: &authpb.ConfigureConnectionRequest_Reference{Reference: reference}})
		})
		return err
	})
}

func referenceEditSteps(form *connectionForm) ([]onboardingStepDefinition, error) {
	needed := []onboardingStepID{connectionStepEnvironment}
	if form.template == connectionTemplateDeepSeekAPI {
		needed = []onboardingStepID{connectionStepEndpoint, connectionStepEnvironment}
	}
	byID := make(map[onboardingStepID]onboardingStepDefinition, len(form.steps()))
	for _, step := range form.steps() {
		byID[step.id] = step
	}
	selected := make([]onboardingStepDefinition, 0, len(needed))
	for _, id := range needed {
		step, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("connection edit is missing step %s", id)
		}
		selected = append(selected, step)
	}
	return selected, nil
}
