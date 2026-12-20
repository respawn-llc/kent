package runtime

import "strings"

func (s *compactionRuntimeState) QueueRequest(summarizerPrompt string, futureAgentMessage string) {

	s.mu.Lock()
	s.handoff = &handoffRequest{
		summarizerPrompt:   strings.TrimSpace(summarizerPrompt),
		futureAgentMessage: strings.TrimSpace(futureAgentMessage),
	}
	s.mu.Unlock()
}

func (s *compactionRuntimeState) ClearRequest() {

	s.mu.Lock()
	s.handoff = nil
	s.mu.Unlock()
}

func (s *compactionRuntimeState) RequestSnapshot() *handoffRequest {

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handoff == nil {
		return nil
	}
	req := *s.handoff
	return &req
}
