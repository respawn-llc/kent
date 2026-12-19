package app

import (
	"reflect"
	"testing"

	"core/shared/config"
	authpb "core/shared/protoapi/gen/kent/api/auth"
)

func TestOpenCodeConnectionPickerConfiguresBothModes(t *testing.T) {
	form, err := newConnectionForm(&authpb.ConnectionCatalog{})
	if err != nil {
		t.Fatal(err)
	}
	steps := make(map[onboardingStepID]onboardingStepDefinition)
	for _, step := range form.steps() {
		steps[step.id] = step
	}
	state := &onboardingFlowState{}
	picker := steps[connectionStepTemplate]
	options := picker.build(state).Options
	for i := 1; i < len(options)-2; i++ {
		if options[i-1].ID != string(connectionTemplateDeepSeekAPI) {
			continue
		}
		goOption, consoleOption := options[i], options[i+1]
		if goOption.Group == "" || goOption.Group != consoleOption.Group ||
			goOption.Group == options[i-1].Group || goOption.Group == options[i+2].Group ||
			options[i+2].ID != string(connectionTemplateAPI) ||
			goOption.Description == "" || consoleOption.Description == "" || goOption.Description == consoleOption.Description {
			t.Fatalf("picker should put two separately explained OpenCode modes between DeepSeek and Generic: %+v", options[i-1:i+3])
		}
		for i, protocol := range []config.ConnectionProtocol{"opencode-go", "opencode-console"} {
			t.Run(string(protocol), func(t *testing.T) {
				state := &onboardingFlowState{}
				if err := picker.apply(state, []onboardingOption{goOption, consoleOption}[i].ID); err != nil {
					t.Fatal(err)
				}
				if form.definition.Protocol != protocol || string(form.id) != string(protocol)+"-1" {
					t.Fatalf("picked mode = %s; proposed connection ID = %s", form.definition.Protocol, form.id)
				}
				if steps[connectionStepEndpoint].visible(state) || !steps[connectionStepEnvironment].visible(state) {
					t.Fatal("OpenCode setup must take the environment reference and use its official endpoint")
				}
				if err := steps[connectionStepEnvironment].apply(state, " "); err == nil {
					t.Error("setup accepted a blank environment reference")
				}
				if err := steps[connectionStepEnvironment].apply(state, "KENT_TEST_OPENCODE_KEY"); err != nil {
					t.Fatal(err)
				}
				if form.definition.Endpoint != nil || form.authenticationMethod() != nil ||
					state.pendingAction != onboardingPendingActionConnectionComplete {
					t.Fatalf("finished OpenCode form = %+v, pending action %v", form.definition, state.pendingAction)
				}
				edit, err := referenceEditSteps(form)
				if err != nil || !reflect.DeepEqual(stepIDs(edit), []onboardingStepID{connectionStepEnvironment}) {
					t.Fatalf("reference editor steps = %v; error = %v", stepIDs(edit), err)
				}
			})
		}
		return
	}
	t.Fatal("provider picker offers neither OpenCode Go nor OpenCode Console")
}
