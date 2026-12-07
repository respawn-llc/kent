package workflowsvc

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"core/shared/apicontract"
	"core/shared/protoapi"
	projectpb "core/shared/protoapi/gen/kent/api/project"
	pb "core/shared/protoapi/gen/kent/api/workflow_definition"
	"core/shared/runtimeids"
	"core/shared/serverapi"
	"core/shared/sessioncontract"
	"core/shared/workflowcontract"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const workflowProjectEventBufferSize = 64

type sessionGroupEntryKey struct {
	projectID string
	category  sessioncontract.SessionCategory
}

type workflowProjectEventBroker struct {
	mu                  sync.Mutex
	nextID              uint64
	closed              atomic.Bool
	publisherID         string
	entryMu             sync.RWMutex
	sessionGroupEntries map[sessionGroupEntryKey]uint64
	subscribers         map[uint64]*workflowProjectSubscription
}

type workflowProjectSubscription struct {
	projectID  *string
	workflowID *runtimeids.WorkflowID
	ch         chan *pb.ProjectEvent
	onClose    func()

	mu   sync.Mutex
	err  error
	done bool
}

func newWorkflowProjectEventBroker() *workflowProjectEventBroker {
	return &workflowProjectEventBroker{
		publisherID:         uuid.NewString(),
		sessionGroupEntries: make(map[sessionGroupEntryKey]uint64),
		subscribers:         make(map[uint64]*workflowProjectSubscription),
	}
}

func (b *workflowProjectEventBroker) subscribe(projectID *string, workflowID *runtimeids.WorkflowID) (*workflowProjectSubscription, error) {
	sub := &workflowProjectSubscription{
		projectID:  projectID,
		workflowID: workflowID,
		ch:         make(chan *pb.ProjectEvent, workflowProjectEventBufferSize),
	}
	b.mu.Lock()
	if b.closed.Load() {
		b.mu.Unlock()
		sub.closeWithError(io.EOF)
		return sub, nil
	}
	id := b.nextID
	b.nextID++
	sub.onClose = func() {
		b.mu.Lock()
		delete(b.subscribers, id)
		b.mu.Unlock()
	}
	b.subscribers[id] = sub
	b.mu.Unlock()
	return sub, nil
}

func (b *workflowProjectEventBroker) PublishWorkflowEvent(_ context.Context, event workflowcontract.Event) error {
	if b == nil {
		return nil
	}
	occurredAt := event.OccurredAtUnixMs
	if occurredAt == 0 {
		occurredAt = time.Now().UTC().UnixMilli()
	}
	resource, err := protoapi.WorkflowEventResource.Encode(string(event.Resource))
	if err != nil {
		return err
	}
	action, err := protoapi.WorkflowEventAction.Encode(string(event.Action))
	if err != nil {
		return err
	}
	var workflowID *string
	if event.WorkflowID != nil {
		value := event.WorkflowID.String()
		workflowID = &value
	}
	groupEntry, err := b.projectSessionGroupEntry(event)
	if err != nil {
		return err
	}
	projected := &pb.ProjectEvent{
		ProjectId: event.ProjectID, WorkflowId: workflowID,
		Resource: resource, Action: action, PrimaryEntityId: event.PrimaryEntityID,
		RelatedIds:        append([]string(nil), event.RelatedIDs...),
		OccurredAt:        timestamppb.New(time.UnixMilli(occurredAt)),
		SessionGroupEntry: groupEntry,
	}
	b.publish(projected)
	return nil
}

// projectSessionGroupEntry assigns the publication version to a status group
// change before recipients are selected. Entries into Needs Attention advance
// the count for their (Project, category) even when nobody observes the event.
func (b *workflowProjectEventBroker) projectSessionGroupEntry(event workflowcontract.Event) (*projectpb.SessionGroupEntry, error) {
	entry := event.SessionGroupEntry
	if entry == nil {
		return nil, nil
	}
	if event.Resource != workflowcontract.EventResourceSessionCatalog {
		return nil, errors.New("session group entry is only valid for session catalog events")
	}
	if event.ProjectID == nil {
		return nil, errors.New("session group entry requires a project")
	}
	category, err := protoapi.SessionCategoryToProto(entry.Category)
	if err != nil {
		return nil, err
	}
	group, err := sessionGroupToProto(entry.Group)
	if err != nil {
		return nil, err
	}
	projected := &projectpb.SessionGroupEntry{Category: category, Group: group}
	if entry.Group != sessioncontract.SessionGroupNeedsAttention {
		return projected, nil
	}
	key := sessionGroupEntryKey{projectID: *event.ProjectID, category: entry.Category}
	b.entryMu.Lock()
	var entries uint64
	if !b.closed.Load() {
		b.sessionGroupEntries[key]++
		entries = b.sessionGroupEntries[key]
	}
	publisherID := b.publisherID
	b.entryMu.Unlock()
	projected.EntryVersion = &projectpb.SessionGroupEntryVersion{PublisherId: publisherID, Entries: entries}
	return projected, nil
}

func sessionGroupToProto(group sessioncontract.SessionGroup) (projectpb.SessionGroup, error) {
	switch group {
	case sessioncontract.SessionGroupNeedsAttention:
		return projectpb.SessionGroup_SESSION_GROUP_NEEDS_ATTENTION, nil
	case sessioncontract.SessionGroupActive:
		return projectpb.SessionGroup_SESSION_GROUP_ACTIVE, nil
	case sessioncontract.SessionGroupInactive:
		return projectpb.SessionGroup_SESSION_GROUP_INACTIVE, nil
	default:
		return projectpb.SessionGroup_SESSION_GROUP_UNSPECIFIED, errors.New("unknown session group")
	}
}

func (b *workflowProjectEventBroker) sessionGroupEntryVersion(projectID string, category sessioncontract.SessionCategory) *projectpb.SessionGroupEntryVersion {
	b.entryMu.RLock()
	defer b.entryMu.RUnlock()
	return &projectpb.SessionGroupEntryVersion{
		PublisherId: b.publisherID,
		Entries:     b.sessionGroupEntries[sessionGroupEntryKey{projectID: projectID, category: category}],
	}
}

func (b *workflowProjectEventBroker) releaseSessionGroupEntries(projectID string) {
	b.entryMu.Lock()
	defer b.entryMu.Unlock()
	for key := range b.sessionGroupEntries {
		if key.projectID == projectID {
			delete(b.sessionGroupEntries, key)
		}
	}
}

func (b *workflowProjectEventBroker) publish(event *pb.ProjectEvent) {
	b.mu.Lock()
	if b.closed.Load() {
		b.mu.Unlock()
		return
	}
	subs := make([]*workflowProjectSubscription, 0, len(b.subscribers))
	for _, sub := range b.subscribers {
		if workflowSubscriptionMatches(sub, event) {
			subs = append(subs, sub)
		}
	}
	b.mu.Unlock()
	for _, sub := range subs {
		if !sub.publish(event) {
			sub.closeWithError(serverapi.ErrStreamGap)
		}
	}
}

func workflowProjectEventMatches(subscribedProjectID *string, eventProjectID *string) bool {
	return subscribedProjectID == nil || (eventProjectID != nil && *subscribedProjectID == *eventProjectID)
}

func workflowSubscriptionMatches(sub *workflowProjectSubscription, event *pb.ProjectEvent) bool {
	if sub.workflowID != nil {
		return event.ProjectId == nil && event.WorkflowId != nil && sub.workflowID.String() == *event.WorkflowId
	}
	return workflowProjectEventMatches(sub.projectID, event.ProjectId)
}

func (b *workflowProjectEventBroker) Close(err error) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if b.closed.Load() {
		b.mu.Unlock()
		return
	}
	b.closed.Store(true)
	b.entryMu.Lock()
	clear(b.sessionGroupEntries)
	b.entryMu.Unlock()
	subs := make([]*workflowProjectSubscription, 0, len(b.subscribers))
	for id, sub := range b.subscribers {
		subs = append(subs, sub)
		delete(b.subscribers, id)
	}
	b.mu.Unlock()
	for _, sub := range subs {
		sub.closeWithError(err)
	}
}

func (s *workflowProjectSubscription) publish(event *pb.ProjectEvent) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return false
	}
	select {
	case s.ch <- event:
		return true
	default:
		return false
	}
}

func (s *workflowProjectSubscription) Next(ctx context.Context) (*pb.ProjectEvent, error) {
	if s == nil {
		return nil, io.EOF
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case event, ok := <-s.ch:
		if ok {
			return event, nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.err != nil {
			return nil, serverapi.NormalizeStreamError(s.err)
		}
		return nil, io.EOF
	}
}

func (s *workflowProjectSubscription) Close() error {
	if s == nil {
		return nil
	}
	s.closeWithError(io.EOF)
	return nil
}

func (s *workflowProjectSubscription) closeWithError(err error) {
	if s == nil {
		return
	}
	var onClose func()
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	s.err = err
	close(s.ch)
	onClose = s.onClose
	s.mu.Unlock()
	if onClose != nil {
		onClose()
	}
}

var _ apicontract.WorkflowEventSubscription = (*workflowProjectSubscription)(nil)
