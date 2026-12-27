package main

import (
	"fmt"
	"io"
	"strings"

	"core/cli/app"
	"core/prompts"
	"core/shared/protoapi"
	runpromptpb "core/shared/protoapi/gen/kent/api/run_prompt"
)

type runProgressRenderer struct {
	stdout               io.Writer
	stderr               io.Writer
	wroteStdoutBlock     bool
	finalResponseEmitted bool
	lastFinalSequence    *int64
	mode                 runProgressMode
	agentFlag            app.RunAgentFlag
}

func newRunProgressRenderer(stdout io.Writer, stderr io.Writer) *runProgressRenderer {
	return &runProgressRenderer{stdout: stdout, stderr: stderr, mode: runProgressModeStderr}
}

func (r *runProgressRenderer) PublishRunPromptProgress(progress *runpromptpb.ProgressEvent) {
	if r == nil {
		return
	}
	if accepted := progress.GetActiveSteerAccepted(); accepted != nil {
		warnings, err := app.RunAdmissionWarnings(accepted, r.agentFlag)
		if err != nil {
			fmt.Fprintln(r.stderr, err)
			return
		}
		emitWarnings(r.stderr, warnings)
		return
	}
	if r.mode == runProgressModeQuiet {
		return
	}
	switch event := progress.GetPayload().(type) {
	case *runpromptpb.ProgressEvent_SessionStarted:
		identity := protoapi.SessionIdentityFromProto(event.SessionStarted.SessionId, event.SessionStarted.ShortId)
		_, _ = fmt.Fprintf(
			r.stderr,
			"Started a new session, `%s run steer %s \"prompt\"` to send messages while it runs\n",
			prompts.LaunchCommand(),
			identity.String(),
		)
	case *runpromptpb.ProgressEvent_AssistantMessage:
		r.writeStdoutBlock(event.AssistantMessage.Content)
		if event.AssistantMessage.Phase == runpromptpb.MessagePhase_MESSAGE_PHASE_FINAL {
			r.finalResponseEmitted = true
			r.lastFinalSequence = event.AssistantMessage.ResponseSequence
		}
	case *runpromptpb.ProgressEvent_CompactionStarted:
		_, _ = fmt.Fprintln(r.stderr, "Compacting context")
	case *runpromptpb.ProgressEvent_CompactionFailed:
		r.writeFailure("Context compaction failed", event.CompactionFailed)
	case *runpromptpb.ProgressEvent_RunLoggingFailed:
		r.writeFailure("Run logging degraded", event.RunLoggingFailed)
	case *runpromptpb.ProgressEvent_RunCleanupFailed:
		r.writeFailure("Run cleanup failed", event.RunCleanupFailed)
	}
}

func (r *runProgressRenderer) writeFailure(summary string, failure *runpromptpb.ProgressFailure) {
	if failure.Error == nil {
		_, _ = fmt.Fprintln(r.stderr, summary)
		return
	}
	_, _ = fmt.Fprintf(r.stderr, "%s: %s\n", summary, strings.TrimSpace(*failure.Error))
}

func (r *runProgressRenderer) Complete(result app.RunPromptFinalAnswer, warnings []string, continueHint string) {
	if r == nil {
		return
	}
	emitWarnings(r.stderr, warnings)
	alreadyPrinted := r.finalResponseEmitted
	if seq := result.EscapeResponseSequence; seq != nil {
		alreadyPrinted = r.lastFinalSequence != nil && *seq == *r.lastFinalSequence
	}
	if !alreadyPrinted {
		r.writeStdoutBlock(result.Text)
	}
	r.writeStdoutBlock(continueHint)
}

func (r *runProgressRenderer) writeStdoutBlock(content string) {
	if r == nil || r.stdout == nil || strings.TrimSpace(content) == "" {
		return
	}
	if r.wroteStdoutBlock {
		_, _ = fmt.Fprintln(r.stdout)
	}
	_, _ = fmt.Fprintln(r.stdout, strings.TrimRight(content, "\r\n"))
	r.wroteStdoutBlock = true
}
