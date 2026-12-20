package prompts_test

import (
	"strings"
	"testing"

	"core/prompts"
)

func TestResponseChannelsSectionPlacement(t *testing.T) {
	args := prompts.SystemPromptTemplateArgs{EditingToolName: "patch"}
	render := func(template string, enabled bool) string {
		t.Helper()
		got, err := prompts.RenderCustomSystemPrompt(template, enabled, args)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	const section = "{{.DefaultSystemPromptResponseChannels}}"
	guidance := render(section, true)
	if guidance == "" {
		t.Fatal("response channel guidance is empty when enabled")
	}
	if got := render("before\n\n"+section+"\n\nafter", true); got != "before\n\n"+guidance+"\n\nafter" {
		t.Fatal("custom system prompt did not render guidance at the requested position")
	}
	for _, enabled := range []bool{false, true} {
		if got := render("custom", enabled); got != "custom" {
			t.Fatal("unexpected guidance outside a placeholder")
		}
	}
	if got := render(section, false); got != "" {
		t.Fatal("disabled response channels placeholder must render as empty")
	}
	const full = "{{.DefaultSystemPrompt}}"
	if got := render(full, true); got != strings.TrimSpace(render(full, false))+"\n\n"+guidance {
		t.Fatal("built-in system prompt did not include the enabled guidance exactly once at the end")
	}
}

func TestDelegationPlaceholderRendersEmpty(t *testing.T) {
	args := prompts.SystemPromptTemplateArgs{
		EstimatedToolCallsForContext: 252,
		EditingToolName:              "patch",
	}
	for _, fixture := range []struct {
		template string
		want     string
	}{
		{template: "{{.DefaultSystemPromptDelegation}}", want: ""},
		{template: "before{{.DefaultSystemPromptDelegation}}after", want: "beforeafter"},
		{template: "{{if .DefaultSystemPromptDelegation}}present{{else}}empty{{end}}", want: "empty"},
	} {
		got, err := prompts.RenderCustomSystemPrompt(fixture.template, false, args)
		if err != nil {
			t.Fatalf("render accepted placeholder: %v", err)
		}
		if got != fixture.want {
			t.Fatalf("rendered template = %q, want %q", got, fixture.want)
		}
	}
}
