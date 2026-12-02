package ongoing

import (
	"fmt"
	"io"
	"strings"

	"core/cli/tui/transcriptrender"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/transcriptmodel"
)

type Size struct {
	Width  int
	Height int
}

type FrameInput struct {
	Size         Size
	Theme        string
	SpinnerFrame int
	Sections     []FrameSection
	Overlay      *FrameDemand
}

type Cursor struct {
	Visible bool
	Row     int
	Column  int
	Target  *CursorTarget
}

type CursorTarget struct {
	SectionKind FrameSectionKind
	Row         int
}

type FrameSection struct {
	Kind          FrameSectionKind
	Lines         []string
	StyledLines   []transcriptrender.Line
	Demand        *FrameDemand
	OutputIndexes []*int64
}

func (s FrameSection) outputIndex(row int) *int64 {
	if s.OutputIndexes == nil {
		return nil
	}
	return s.OutputIndexes[row]
}

// FrameDemand projects frame-local content only after the whole band's budget
// is known. Editor and selection state remain owned by the caller.
type FrameDemand struct {
	PreferredHeight int
	MinimumHeight   int
	Project         func(height int) SectionProjection
}

type SectionProjection struct {
	Lines       []string
	StyledLines []transcriptrender.Line
	Cursor      Cursor
}

type liveBandLine struct {
	text        string
	sectionKind FrameSectionKind
	sectionRow  int
	outputIndex *int64
}

type FrameSectionKind string

const (
	FrameSectionRuntimeActivity FrameSectionKind = "runtime_activity"
	FrameSectionQueuedOrSteered FrameSectionKind = "queued_or_steered"
	FrameSectionPendingPrompt   FrameSectionKind = "pending_prompt"
	FrameSectionContextUsage    FrameSectionKind = "context_usage"
	FrameSectionGoal            FrameSectionKind = "goal"
	FrameSectionStatus          FrameSectionKind = "status"
	FrameSectionInput           FrameSectionKind = "input"
	FrameSectionPendingTools    FrameSectionKind = "pending_tools"
	FrameSectionRunState        FrameSectionKind = "run_state"
	FrameSectionSessionStatus   FrameSectionKind = "session_status"
	FrameSectionSessionIdentity FrameSectionKind = "session_identity"
	FrameSectionCompaction      FrameSectionKind = "compaction"
)

type Result struct {
	Action ResultAction
	Reason RehydrateReason
}

type ResultAction string

const (
	ResultNoop                      ResultAction = ""
	ResultRequestScratchRehydration ResultAction = "request_scratch_rehydration"
	ResultScheduleResizeRehydration ResultAction = "schedule_resize_rehydration"
)

type RehydrateReason string

const (
	RehydrateReasonSequenceGap   RehydrateReason = "sequence_gap"
	RehydrateReasonQueueOverflow RehydrateReason = "queue_overflow"
	RehydrateReasonResize        RehydrateReason = "resize"
	RehydrateReasonMissingPrompt RehydrateReason = "missing_prompt"
)

type TerminalResizePolicy uint8

const (
	TerminalResizeSemanticPrompt TerminalResizePolicy = iota + 1
	TerminalResizeRehydration
)

func (p TerminalResizePolicy) usesResizeRehydration() bool {
	switch p {
	case TerminalResizeRehydration:
		return true
	case TerminalResizeSemanticPrompt:
		return false
	default:
		panic(fmt.Sprintf("ongoing surface received invalid terminal resize policy %d", p))
	}
}

type Surface struct {
	semanticPromptRedrawn func()
	writer                io.Writer
	retainedBandHeight    int
	source                sourceFormatter
	terminalResize        TerminalResizePolicy
	lastPaintedSize       *Size
	lastObservedSize      *Size
	viewportInvalid       bool
}

type sourceFormatter struct {
	groupRegister     *transcriptrender.Group
	activeAssistant   activeAssistantState
	pendingAssistants []activeAssistantState
	pendingTools      []*transcriptpb.CommittedRow
	markdownLinks     transcriptrender.MarkdownLinkPresentation
}

func (s *sourceFormatter) reset() {
	*s = sourceFormatter{markdownLinks: s.markdownLinks}
}

type activeAssistantState struct {
	sourceState            transcriptpb.AssistantSourceState
	outputIndex            *int64
	streamID               *string
	source                 string
	phase                  transcriptpb.AssistantPhase
	phaseSourceStart       int
	promotedSourceBoundary int
	rolePrefixState        assistantRolePrefixState
}

type assistantRolePrefixState uint8

const (
	assistantRolePrefixPending assistantRolePrefixState = iota
	assistantRolePrefixEmitted
)

func NewSurface(writers ...io.Writer) *Surface {
	writer := io.Discard
	if len(writers) > 0 && writers[0] != nil {
		writer = writers[0]
	}
	return NewSurfaceWithOptions(writer, SurfaceOptions{
		TerminalResize: TerminalResizeSemanticPrompt,
		MarkdownLinks:  transcriptrender.MarkdownLinkLabelOnly,
	})
}

type SurfaceOptions struct {
	TerminalResize        TerminalResizePolicy
	MarkdownLinks         transcriptrender.MarkdownLinkPresentation
	SemanticPromptRedrawn func()
}

func NewSurfaceWithOptions(writer io.Writer, options SurfaceOptions) *Surface {
	if writer == nil {
		writer = io.Discard
	}
	switch options.TerminalResize {
	case TerminalResizeSemanticPrompt, TerminalResizeRehydration:
	default:
		panic(fmt.Sprintf("ongoing surface received invalid terminal resize policy %d", options.TerminalResize))
	}
	if !options.MarkdownLinks.Valid() {
		panic(fmt.Sprintf("ongoing surface received invalid Markdown link presentation %d", options.MarkdownLinks))
	}
	return &Surface{
		semanticPromptRedrawn: options.SemanticPromptRedrawn,
		writer:                writer,
		terminalResize:        options.TerminalResize,
		source:                sourceFormatter{markdownLinks: options.MarkdownLinks},
	}
}

func (s *Surface) ApplyTerminalMessage(message *transcriptpb.Message, frame FrameInput) (Result, error) {
	s.validateRenderFrame(frame, "apply_terminal_message")
	content := s.source.prepareTerminalMessage(message, frame)
	if content == nil {
		return Result{}, nil
	}
	s.observeResize(frame.Size)
	return s.writeFrameTransaction(frame, s.AllocateFrame(frame), content.immutableRows)
}

type preparedSurfaceContent struct {
	immutableRows []string
}

func (s *Surface) ApplyHistoryRows(rows []*transcriptpb.CommittedRow, frame FrameInput) (Result, error) {
	s.validateRenderFrame(frame, "apply_history_rows")
	lines := s.source.historyImmutableLines(rows, frame.Size.Width, frame.Theme)
	s.observeResize(frame.Size)
	return s.writeFrameTransaction(frame, s.AllocateFrame(frame), lines)
}

func (s *sourceFormatter) prepareTerminalMessage(message *transcriptpb.Message, frame FrameInput) *preparedSurfaceContent {
	switch payload := message.GetEvent().GetPayload().(type) {
	case *transcriptpb.Event_Hydration:
		return s.prepareHydration(payload.Hydration, frame)
	case *transcriptpb.Event_AssistantDelta:
		delta := payload.AssistantDelta
		return s.prepareAssistantDelta(delta.StreamId, delta.Delta, delta.Phase, delta.OutputIndex, frame)
	case *transcriptpb.Event_AssistantStreamAbort:
		if payload.AssistantStreamAbort.SourceState == transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE {
			return &preparedSurfaceContent{}
		}
		return s.prepareAssistantAbort(payload.AssistantStreamAbort.StreamId, frame)
	case *transcriptpb.Event_AssistantSourceComplete:
		source := payload.AssistantSourceComplete
		return s.prepareAssistantSourceComplete(source, frame)
	case *transcriptpb.Event_StepState:
		return &preparedSurfaceContent{}
	case *transcriptpb.Event_CommittedRow:
		if call := payload.CommittedRow.GetToolCall(); call != nil {
			return nil
		}
		if payload.CommittedRow.GetTool() != nil && s.activeAssistant.streamID != nil {
			s.pendingTools = append(s.pendingTools, payload.CommittedRow)
			return &preparedSurfaceContent{}
		}
		if assistant := payload.CommittedRow.GetAssistant(); assistant != nil && assistant.StreamId != nil {
			if assistant.GetSourceState() == transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE {
				return nil
			}
			return s.prepareAssistantFinal(*assistant.StreamId, assistant.Text, frame)
		}
	}
	lines := s.immutableLines(message, frame.Size.Width, frame.Theme)
	if len(lines) == 0 {
		return nil
	}
	return &preparedSurfaceContent{immutableRows: lines}
}

func (s *sourceFormatter) prepareHydration(hydration *transcriptpb.Hydration, frame FrameInput) *preparedSurfaceContent {
	lines := s.historyImmutableLines(hydration.TailSegment.Entries, frame.Size.Width, frame.Theme)
	s.pendingTools = nil
	s.pendingAssistants = nil
	var first *transcriptpb.AssistantStream
	if len(hydration.ActiveAssistants) > 0 {
		first = hydration.ActiveAssistants[0]
		for _, stream := range hydration.ActiveAssistants[1:] {
			id := stream.StreamId
			s.pendingAssistants = append(s.pendingAssistants, activeAssistantState{
				streamID: &id, source: stream.Text, phase: stream.Phase, outputIndex: stream.OutputIndex,
				sourceState: stream.SourceState,
			})
		}
	}
	activeStreamHydrated := s.hydrateActiveAssistantStream(first)
	if activeStreamHydrated && s.activeAssistant.sourceState != transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE && !s.activeAssistantPromotionDeferred() {
		projection := newMarkdownProjector(nil, frame.Theme, s.markdownLinks).Project(markdownProjectionInput{
			Source:           s.activeAssistant.source,
			Width:            frameWidthOrDefault(frame),
			PromotedBoundary: s.activeAssistant.promotedSourceBoundary,
		})
		if projection.ProjectionFailure != nil {
			panicOngoingDeveloperError("assistant_hydration", "markdown projection instability", map[string]any{
				"source_boundary":    projection.ProjectionFailure.SourceBoundary,
				"candidate_boundary": projection.ProjectionFailure.CandidateBoundary,
				"row_index":          projection.ProjectionFailure.RowIndex,
				"width":              projection.ProjectionFailure.Width,
			})
		}
		promotedRows := s.renderAssistantPromotedRows(projection.PromotedRows, frame.Theme)
		s.activeAssistant.promotedSourceBoundary = projection.PromotedBoundary
		lines = append(lines, promotedRows...)
	}
	if len(lines) == 0 && !activeStreamHydrated && len(s.pendingAssistants) == 0 {
		return nil
	}
	if s.activeAssistant.sourceState == transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE {
		lines = append(lines, s.prepareNextAssistant(frame).immutableRows...)
	}
	return &preparedSurfaceContent{immutableRows: lines}
}

func (s *sourceFormatter) hydrateActiveAssistantStream(stream *transcriptpb.AssistantStream) bool {
	if stream == nil {
		s.activeAssistant = activeAssistantState{}
		return false
	}
	streamIDCopy := stream.StreamId
	s.activeAssistant = activeAssistantState{
		sourceState:      stream.SourceState,
		outputIndex:      stream.OutputIndex,
		streamID:         &streamIDCopy,
		source:           stream.Text,
		phase:            stream.Phase,
		phaseSourceStart: 0,
	}
	return stream.Text != ""
}

func (s *sourceFormatter) prepareAssistantSourceComplete(source *transcriptpb.AssistantStream, frame FrameInput) *preparedSurfaceContent {
	for index := range s.pendingAssistants {
		pending := &s.pendingAssistants[index]
		if *pending.streamID != source.StreamId {
			continue
		}
		if !strings.HasPrefix(source.Text, pending.source) {
			panicOngoingDeveloperError("assistant_source_complete", "complete source does not extend pending source", nil)
		}
		pending.source = source.Text
		pending.sourceState = transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE
		return &preparedSurfaceContent{}
	}
	return s.prepareAssistantFinal(source.StreamId, source.Text, frame)
}

func (s *sourceFormatter) prepareNextAssistant(frame FrameInput) *preparedSurfaceContent {
	if s.activeAssistant.streamID == nil {
		return &preparedSurfaceContent{}
	}
	if s.activeAssistant.sourceState == transcriptpb.AssistantSourceState_ASSISTANT_SOURCE_STATE_COMPLETE {
		return s.prepareAssistantFinal(*s.activeAssistant.streamID, s.activeAssistant.source, frame)
	}
	return s.prepareAssistantDelta(*s.activeAssistant.streamID, "", s.activeAssistant.phase, s.activeAssistant.outputIndex, frame)
}

func (s *sourceFormatter) prepareAssistantDelta(streamID string, delta string, phase transcriptpb.AssistantPhase, outputIndex *int64, frame FrameInput) *preparedSurfaceContent {
	if s.activeAssistant.streamID == nil {
		streamIDCopy := streamID
		s.activeAssistant.streamID = &streamIDCopy
		s.activeAssistant.outputIndex = outputIndex
	} else if *s.activeAssistant.streamID != streamID {
		for index := range s.pendingAssistants {
			stream := &s.pendingAssistants[index]
			if *stream.streamID == streamID {
				if stream.phase != phase {
					stream.phase = phase
					stream.phaseSourceStart = len(stream.source)
				}
				stream.source += delta
				return &preparedSurfaceContent{}
			}
		}
		id := streamID
		s.pendingAssistants = append(s.pendingAssistants, activeAssistantState{
			streamID: &id, source: delta, phase: phase, outputIndex: outputIndex,
		})
		return &preparedSurfaceContent{}
	}
	if s.activeAssistant.phase != phase {
		s.activeAssistant.phase = phase
		s.activeAssistant.phaseSourceStart = len(s.activeAssistant.source)
	}
	s.activeAssistant.source += delta
	if s.activeAssistantPromotionDeferred() {
		return &preparedSurfaceContent{}
	}
	projection := newMarkdownProjector(nil, frame.Theme, s.markdownLinks).Project(markdownProjectionInput{
		Source:           s.activeAssistant.source,
		Width:            frameWidthOrDefault(frame),
		PromotedBoundary: s.activeAssistant.promotedSourceBoundary,
	})
	if projection.ProjectionFailure != nil {
		panicOngoingDeveloperError("assistant_delta", "markdown projection instability", map[string]any{
			"source_boundary":    projection.ProjectionFailure.SourceBoundary,
			"candidate_boundary": projection.ProjectionFailure.CandidateBoundary,
			"row_index":          projection.ProjectionFailure.RowIndex,
			"width":              projection.ProjectionFailure.Width,
		})
	}
	s.activeAssistant.promotedSourceBoundary = projection.PromotedBoundary
	if len(projection.PromotedRows) == 0 {
		return &preparedSurfaceContent{}
	}
	promotedRows := s.renderAssistantPromotedRows(projection.PromotedRows, frame.Theme)
	return &preparedSurfaceContent{immutableRows: promotedRows}
}

func (s *sourceFormatter) activeAssistantPromotionDeferred() bool {
	if s.activeAssistant.phase != transcriptpb.AssistantPhase_ASSISTANT_PHASE_FINAL {
		return false
	}
	content := s.activeAssistant.source[s.activeAssistant.phaseSourceStart:]
	return transcript.IsBlankAssistantFinal(transcript.AssistantFinalCandidate{
		IsAssistant: true,
		IsFinal:     true,
		Content:     &content,
	})
}

func (s *sourceFormatter) prepareAssistantAbort(streamID string, frame FrameInput) *preparedSurfaceContent {
	if s.activeAssistant.streamID == nil {
		panicOngoingDeveloperError("assistant_abort", "stream id has no unfinished source", nil)
	}
	if s.activeAssistant.streamID != nil && *s.activeAssistant.streamID != streamID {
		for index, stream := range s.pendingAssistants {
			if *stream.streamID == streamID {
				s.pendingAssistants = append(s.pendingAssistants[:index], s.pendingAssistants[index+1:]...)
				return &preparedSurfaceContent{}
			}
		}
		panicOngoingDeveloperError("assistant_abort", "stream id does not match active streams", map[string]any{
			"active_stream_id":  *s.activeAssistant.streamID,
			"message_stream_id": streamID,
			"width":             frame.Size.Width,
			"height":            frame.Size.Height,
		})
	}
	rows := s.drainFinishedTools(frame)
	s.advanceAssistantStream()
	return &preparedSurfaceContent{immutableRows: append(rows, s.prepareNextAssistant(frame).immutableRows...)}
}

func (s *sourceFormatter) advanceAssistantStream() {
	s.activeAssistant = activeAssistantState{}
	if len(s.pendingAssistants) > 0 {
		s.activeAssistant = s.pendingAssistants[0]
		s.pendingAssistants = s.pendingAssistants[1:]
	}
}

func (s *sourceFormatter) prepareAssistantFinal(streamID string, text string, frame FrameInput) *preparedSurfaceContent {
	if s.activeAssistant.streamID == nil {
		return s.prepareAssistantFinalWithoutActiveStream(text, frame)
	}
	if *s.activeAssistant.streamID != streamID {
		panicOngoingDeveloperError("assistant_final", "stream id does not match active stream", map[string]any{
			"active_stream_id":  *s.activeAssistant.streamID,
			"message_stream_id": streamID,
			"width":             frame.Size.Width,
			"height":            frame.Size.Height,
		})
	}
	source := s.activeAssistant.source
	if !strings.HasPrefix(text, source) {
		panicOngoingDeveloperError("assistant_final", "final text does not extend active stream source", map[string]any{
			"stream_id":   streamID,
			"source_len":  len(source),
			"final_len":   len(text),
			"promoted_at": s.activeAssistant.promotedSourceBoundary,
			"width":       frame.Size.Width,
			"height":      frame.Size.Height,
		})
	}
	if suffix := text[len(source):]; suffix != "" {
		s.activeAssistant.source += suffix
	}
	unpromoted := s.activeAssistant.source[s.activeAssistant.promotedSourceBoundary:]
	var rows []string
	if unpromoted != "" {
		rows = newMarkdownProjector(nil, frame.Theme, s.markdownLinks).renderer.RenderStable(unpromoted, frameWidthOrDefault(frame))
	}
	promotedRows := s.renderAssistantPromotedRows(rows, frame.Theme)
	promotedRows = append(promotedRows, s.drainFinishedTools(frame)...)
	s.advanceAssistantStream()
	return &preparedSurfaceContent{immutableRows: append(promotedRows, s.prepareNextAssistant(frame).immutableRows...)}
}

func (s *sourceFormatter) drainFinishedTools(frame FrameInput) []string {
	var rows []string
	for _, row := range s.pendingTools {
		rows = append(rows, s.renderCommittedRow(row, frame.Size.Width, frame.Theme)...)
	}
	s.pendingTools = nil
	return rows
}

func (s *sourceFormatter) prepareAssistantFinalWithoutActiveStream(text string, frame FrameInput) *preparedSurfaceContent {
	if transcript.IsBlankAssistantFinal(transcript.AssistantFinalCandidate{
		IsAssistant: true,
		IsFinal:     true,
		Content:     &text,
	}) {
		return &preparedSurfaceContent{}
	}
	row := &transcriptpb.CommittedRow{
		Row: &transcriptpb.CommittedRow_Assistant{Assistant: &transcriptpb.AssistantRow{
			Text: text, Phase: transcriptpb.AssistantPhase_ASSISTANT_PHASE_FINAL,
		}},
	}
	return &preparedSurfaceContent{immutableRows: s.renderCommittedRow(row, frameWidthOrDefault(frame), frame.Theme)}
}

func (s *Surface) Render(frame FrameInput) (Result, error) {
	s.validateRenderFrame(frame, "render")
	s.observeResize(frame.Size)
	return s.writeFrameTransaction(frame, s.AllocateFrame(frame), nil)
}

func (s *Surface) SetNormalBufferOwned(_ bool, _ FrameInput) (Result, error) {
	return Result{}, nil
}

func (s *Surface) Resize(size Size, frame FrameInput) (Result, error) {
	result := s.observeResize(size)
	frame.Size = size
	if _, err := s.Render(frame); err != nil {
		return Result{}, err
	}
	return result, nil
}

func (s *Surface) ObserveResize(size Size) Result {
	return s.observeResize(size)
}

func (s *Surface) observeResize(size Size) Result {
	previous := s.lastObservedSize
	if size.Width <= 0 || size.Height <= 0 {
		s.lastObservedSize = nil
		if s.terminalResize.usesResizeRehydration() && s.lastPaintedSize != nil {
			s.viewportInvalid = true
		}
		return Result{}
	}
	s.lastObservedSize = &size
	if s.terminalResize.usesResizeRehydration() &&
		((previous != nil && *previous != size) || (previous == nil && s.viewportInvalid)) {
		if s.lastPaintedSize != nil {
			s.viewportInvalid = true
		}
		return Result{Action: ResultScheduleResizeRehydration, Reason: RehydrateReasonResize}
	}
	return Result{}
}

func (s *Surface) ResetForScratchHydration(reason RehydrateReason, frame FrameInput) (Result, error) {
	s.validateRenderFrame(frame, "reset_for_scratch_hydration")
	s.observeResize(frame.Size)
	s.source.reset()
	var transaction strings.Builder
	if s.viewportInvalid || reason == RehydrateReasonResize {
		writeFreshViewport(&transaction, frame.Size.Height)
	} else {
		transaction.WriteString(resetScrollRegionAndOriginMode())
		transaction.WriteString(semanticOutputSequence())
		writeMutableBandErase(&transaction, frame.Size.Height, s.previousMutableBandHeight(frame.Size))
	}
	writeCursor(&transaction, Cursor{})
	if err := s.writeTerminalFrame(transaction.String()); err != nil {
		return Result{}, err
	}
	s.retainedBandHeight = 0
	s.viewportInvalid = false
	paintedSize := frame.Size
	s.lastPaintedSize = &paintedSize
	return Result{Action: ResultRequestScratchRehydration, Reason: reason}, nil
}

func (s *sourceFormatter) immutableLines(message *transcriptpb.Message, width int, themeName string) []string {
	switch payload := message.GetEvent().GetPayload().(type) {
	case *transcriptpb.Event_Hydration:
		return s.historyImmutableLines(payload.Hydration.TailSegment.Entries, width, themeName)
	case *transcriptpb.Event_CommittedRow:
		row := payload.CommittedRow
		if !committedRowVisibleInOngoing(row) {
			return nil
		}
		return s.renderCommittedRow(row, width, themeName)
	default:
		return nil
	}
}

func (s *sourceFormatter) historyImmutableLines(rows []*transcriptpb.CommittedRow, width int, themeName string) []string {
	lines := make([]string, 0, len(rows))
	for _, row := range rows {
		if !committedRowVisibleInOngoing(row) {
			continue
		}
		lines = append(lines, s.renderHydratedCommittedRow(row, width, themeName)...)
	}
	return lines
}

func committedRowVisibleInOngoing(row *transcriptpb.CommittedRow) bool {
	switch row.Visibility {
	case transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING, transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED:
		return true
	case transcriptpb.EntryVisibility_ENTRY_VISIBILITY_DETAIL, transcriptpb.EntryVisibility_ENTRY_VISIBILITY_HIDDEN:
		return false
	default:
		panic(fmt.Sprintf("ongoing received committed row with unresolved visibility %q", row.Visibility))
	}
}

func (s *sourceFormatter) renderCommittedRow(row *transcriptpb.CommittedRow, width int, themeName string) []string {
	return s.renderCommittedRowWithMode(row, width, themeName, committedRowRenderMode(row))
}

func (s *sourceFormatter) renderHydratedCommittedRow(row *transcriptpb.CommittedRow, width int, themeName string) []string {
	return s.renderCommittedRowWithMode(row, width, themeName, committedRowRenderMode(row))
}

func (s *sourceFormatter) renderCommittedRowWithMode(row *transcriptpb.CommittedRow, width int, themeName string, mode transcriptrender.Mode) []string {
	group, lines := committedRowLines(row, width, themeName, mode, s.markdownLinks)
	return s.renderGroupedRows(group, lines, false)
}

// ongoingRenderMode selects the renderer mode for a committed row in the
// ongoing surface. O rows render their full ongoing preview; OC rows render
// the collapsed/short ongoing form per tui-transcript.md visibility rules.
// Verbose supervisor suggestions are an O-row exception: their complete
// typed suggestion list belongs in native scrollback. Answered questions are
// the other typed multi-line exception. D and X rows never reach this path.
func ongoingRenderMode(row *transcriptpb.CommittedRow) transcriptrender.Mode {
	if isFullOngoingRow(row) {
		return transcriptrender.ModeOngoingFull
	}
	switch row.Visibility {
	case transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING_COLLAPSED:
		return transcriptrender.ModeOngoingCollapsed
	case transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING:
		return transcriptrender.ModeOngoing
	default:
		panic(fmt.Sprintf("ongoing render received non-ongoing visibility %q", row.Visibility))
	}
}

func isFullOngoingRow(row *transcriptpb.CommittedRow) bool {
	if row.GetReviewerFeedback() != nil &&
		row.Visibility == transcriptpb.EntryVisibility_ENTRY_VISIBILITY_ONGOING {
		return true
	}
	if row.GetNotice() == nil || row.GetNotice().Diagnostic == nil {
		return false
	}
	if row.GetNotice().MessageType != nil && *row.GetNotice().MessageType == transcriptpb.NoticeMessageType_NOTICE_MESSAGE_TYPE_AGENT_STEER {
		return true
	}
	return transcript.EntryRole(row.GetNotice().Diagnostic.Code) == transcript.EntryRoleReviewerSuggestions
}

func committedRowRenderMode(row *transcriptpb.CommittedRow) transcriptrender.Mode {
	if row.GetUser() != nil {
		return transcriptrender.ModeOngoingStable
	}
	if row.GetAssistant() == nil {
		return ongoingRenderMode(row)
	}
	switch row.GetAssistant().Phase {
	case transcriptpb.AssistantPhase_ASSISTANT_PHASE_COMMENTARY, transcriptpb.AssistantPhase_ASSISTANT_PHASE_FINAL:
		return transcriptrender.ModeOngoingStable
	default:
		panic(fmt.Sprintf("ongoing committed row has unclassified assistant phase %q", row.GetAssistant().Phase))
	}
}

func (s *sourceFormatter) renderAssistantPromotedRows(rows []string, themeName string) []string {
	if len(rows) == 0 {
		return nil
	}
	decorated := rows
	if s.activeAssistant.rolePrefixState == assistantRolePrefixPending {
		decorated = append([]string(nil), rows...)
		decorated[0] = encodeTranscriptSpan(
			transcriptrender.SemanticSpan(
				transcriptrender.AssistantSymbol+" ",
				transcriptrender.StyleRoleAssistant,
			),
			themeName,
		) + rows[0]
		s.activeAssistant.rolePrefixState = assistantRolePrefixEmitted
	}
	return s.renderGroupedRows(transcriptrender.GroupAssistant, decorated, true)
}

func (s *sourceFormatter) renderGroupedRows(group transcriptrender.Group, rows []string, separatorWhenRegisterUnset bool) []string {
	if len(rows) == 0 {
		return nil
	}
	var output []string
	if (s.groupRegister == nil && separatorWhenRegisterUnset) || (s.groupRegister != nil && *s.groupRegister != group) {
		output = append(output, "")
	}
	groupCopy := group
	s.groupRegister = &groupCopy
	output = append(output, rows...)
	return output
}

func committedRowLines(
	row *transcriptpb.CommittedRow,
	width int,
	themeName string,
	mode transcriptrender.Mode,
	linkPresentation transcriptrender.MarkdownLinkPresentation,
) (transcriptrender.Group, []string) {
	switch row.GetRow().(type) {
	case *transcriptpb.CommittedRow_User,
		*transcriptpb.CommittedRow_Assistant,
		*transcriptpb.CommittedRow_Tool,
		*transcriptpb.CommittedRow_Notice,
		*transcriptpb.CommittedRow_ReviewerFeedback,
		*transcriptpb.CommittedRow_ReviewerError:
		rendered := transcriptrender.RenderCommittedRowWithLinkPresentation(
			row,
			width,
			themeName,
			mode,
			linkPresentation,
		)
		return rendered.Group, encodeTranscriptLines(rendered.Lines, themeName)
	case *transcriptpb.CommittedRow_ToolCall:
		return transcriptrender.GroupTool, nil
	default:
		panic(fmt.Sprintf("ongoing render unknown committed row payload %T", row.GetRow()))
	}
}

func encodeTranscriptLines(lines []transcriptrender.Line, themeName string) []string {
	if len(lines) == 0 {
		return nil
	}
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		out = append(out, encodeTranscriptLine(line, themeName))
	}
	return out
}

func encodeTranscriptLine(line transcriptrender.Line, themeName string) string {
	var out strings.Builder
	if line.LeadingSymbol != nil {
		out.WriteString(encodeTranscriptSpan(*line.LeadingSymbol, themeName))
	}
	for _, span := range line.Spans {
		out.WriteString(encodeTranscriptSpan(span, themeName))
	}
	return out.String()
}

func encodeTranscriptSpan(span transcriptrender.Span, themeName string) string {
	if span.Text == "" {
		return ""
	}
	resolved := transcriptrender.ResolveSpanStyle(span, themeName)
	color := resolved.Foreground.TrueColor()
	rendered := span.Text
	if color == "" && !resolved.Faint && !resolved.Bold && !resolved.Italic && !resolved.Underline && !resolved.Strikethrough {
		return transcriptrender.EncodeSpanHyperlink(span, rendered)
	}
	prefix := ansiTrueColorForeground(color)
	if resolved.Faint {
		prefix += "\x1b[2m"
	}
	if resolved.Bold {
		prefix += "\x1b[1m"
	}
	if resolved.Italic {
		prefix += "\x1b[3m"
	}
	if resolved.Underline {
		prefix += "\x1b[4m"
	}
	if resolved.Strikethrough {
		prefix += "\x1b[9m"
	}
	rendered = prefix + span.Text + "\x1b[0m"
	return transcriptrender.EncodeSpanHyperlink(span, rendered)
}

func ansiTrueColorForeground(hex string) string {
	r, g, b, ok := parseHexColor(hex)
	if !ok {
		return ""
	}
	return fmt.Sprintf("\x1b[38;2;%d;%d;%dm", r, g, b)
}

func parseHexColor(hex string) (int, int, int, bool) {
	hex = strings.TrimPrefix(strings.TrimSpace(hex), "#")
	if len(hex) != 6 {
		return 0, 0, 0, false
	}
	var values [3]int
	for idx := 0; idx < 3; idx++ {
		part := hex[idx*2 : idx*2+2]
		var value int
		if _, err := fmt.Sscanf(part, "%02x", &value); err != nil {
			return 0, 0, 0, false
		}
		values[idx] = value
	}
	return values[0], values[1], values[2], true
}
