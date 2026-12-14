package runtimeview

import (
	"core/server/agentruntime"
	transcriptpb "core/shared/protoapi/gen/kent/api/transcript"
	"core/shared/runtimeids"
)

type transcriptRows []runtime.TranscriptCommittedRowFact

type TranscriptSegment struct {
	transcriptRows
	page runtime.TranscriptSegmentPage
}

func PrepareTranscriptSegment(page runtime.TranscriptSegmentPage) TranscriptSegment {
	return TranscriptSegment{runtime.TranscriptCommittedRowFactsFromSnapshot(page.Snapshot), page}
}

func (s TranscriptSegment) Page(sessionID string, identities map[runtimeids.SessionID]runtimeids.SessionIdentity) (*transcriptpb.Page, error) {
	page := s.page
	segment, err := s.Tail(identities)
	if err != nil {
		return nil, err
	}
	var candidate *transcriptpb.RollbackCandidate
	if page.LatestRollbackCandidate != nil {
		candidate = &transcriptpb.RollbackCandidate{
			UserMessageSeq:       page.LatestRollbackCandidate.UserMessageSeq,
			CandidatePageEndByte: page.LatestRollbackCandidate.CandidatePageEndByte,
		}
	}
	return &transcriptpb.Page{
		SessionId:               sessionID,
		OlderCursor:             segment.OlderCursor,
		HasMoreAbove:            segment.HasMoreAbove,
		NewerCursor:             transcriptCursor(page.HasMoreBelow, page.NewerCursor),
		HasMoreBelow:            page.HasMoreBelow,
		LatestRollbackCandidate: candidate,
		Entries:                 segment.Entries,
	}, nil
}

func (s TranscriptSegment) Tail(identities map[runtimeids.SessionID]runtimeids.SessionIdentity) (*transcriptpb.TailSegment, error) {
	entries, err := s.project(identities)
	if err != nil {
		return nil, err
	}
	return &transcriptpb.TailSegment{
		OlderCursor:  transcriptCursor(s.page.HasMoreAbove, s.page.OlderCursor),
		HasMoreAbove: s.page.HasMoreAbove,
		Entries:      entries,
	}, nil
}

func (facts transcriptRows) ReferencedSessions() []runtimeids.SessionID {
	var ids []runtimeids.SessionID
	for _, fact := range facts {
		if fact.Tool != nil && fact.Tool.AnsweredBySessionID != nil {
			ids = append(ids, *fact.Tool.AnsweredBySessionID)
		}
	}
	return ids
}

func transcriptCursor(hasMore bool, cursor int64) *int64 {
	if !hasMore {
		return nil
	}
	return &cursor
}
