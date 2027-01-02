package session

// collectRecords accumulates the full typed event history for in-package tests.
func collectEvents(s *Store) ([]EventRecord, error) {
	log, err := s.MaterializeEventLog()
	if err != nil {
		return nil, err
	}
	window, err := log.ReadSegmentForward(0, nil)
	return window.Records, err
}
