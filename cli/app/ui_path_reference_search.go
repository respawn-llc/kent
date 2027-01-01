package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"core/shared/gitenv"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/sahilm/fuzzy"
)

var errPathReferenceWorkspaceUnavailable = errors.New("workspace root unavailable for path autocomplete")

type uiPathReferenceSearch interface {
	Events() <-chan uiPathReferenceSearchEvent
	StartPrewarm(workspaceRoot string)
	Search(req uiPathReferenceSearchRequest)
	Stop()
}

type uiPathReferenceCommandRunner interface {
	Output(ctx context.Context, dir string, name string, args ...string) ([]byte, error)
}

type uiPathReferenceMatcher interface {
	Match(query string, candidates []uiPathReferenceCandidate, limit int) []uiPathReferenceCandidate
}

type execUIPathReferenceCommandRunner struct{}

func (execUIPathReferenceCommandRunner) Output(ctx context.Context, dir string, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = gitenv.WithoutRepositoryOverrides(os.Environ())
	return cmd.Output()
}

type fuzzyUIPathReferenceMatcher struct{}

type uiPathReferenceCandidateSource []uiPathReferenceCandidate

func (s uiPathReferenceCandidateSource) String(i int) string {
	return s[i].Path
}

func (s uiPathReferenceCandidateSource) Len() int {
	return len(s)
}

func (fuzzyUIPathReferenceMatcher) Match(query string, candidates []uiPathReferenceCandidate, limit int) []uiPathReferenceCandidate {
	if strings.TrimSpace(query) == "" || len(candidates) == 0 || limit <= 0 {
		return nil
	}
	matches := fuzzy.FindFrom(query, uiPathReferenceCandidateSource(candidates))
	if len(matches) == 0 {
		return nil
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		left := candidates[matches[i].Index].Path
		right := candidates[matches[j].Index].Path
		if len([]rune(left)) != len([]rune(right)) {
			return len([]rune(left)) < len([]rune(right))
		}
		return left < right
	})
	results := make([]uiPathReferenceCandidate, 0, min(limit, len(matches)))
	for _, match := range matches {
		results = append(results, candidates[match.Index])
		if len(results) == limit {
			break
		}
	}
	return results
}

type uiPathReferenceCorpusSnapshot struct {
	Candidates []uiPathReferenceCandidate
}

type uiPathReferenceSearchService struct {
	events       chan uiPathReferenceSearchEvent
	requests     chan uiPathReferenceSearchRequestMessage
	runner       uiPathReferenceCommandRunner
	matcher      uiPathReferenceMatcher
	buildTimeout time.Duration
	loadingDelay time.Duration
	stop         chan struct{}
	stopped      chan struct{}
	stopOnce     sync.Once
}

type uiPathReferenceBuildDone struct {
	snapshot uiPathReferenceCorpusSnapshot
	err      error
}

type uiPathReferenceIndex struct {
	workspaceRoot *string
	build         <-chan uiPathReferenceBuildDone
	cancelBuild   context.CancelFunc
	snapshot      *uiPathReferenceCorpusSnapshot
	queued        *uiPathReferenceSearchRequest
	matching      <-chan uiPathReferenceMatchResultMsg
}

func (i *uiPathReferenceIndex) stopBuild() {
	if i.cancelBuild != nil {
		i.cancelBuild()
		i.cancelBuild = nil
	}
	i.build = nil
}

func newUIPathReferenceSearch() uiPathReferenceSearch {
	service := &uiPathReferenceSearchService{
		events:       make(chan uiPathReferenceSearchEvent, 64),
		requests:     make(chan uiPathReferenceSearchRequestMessage, 64),
		runner:       execUIPathReferenceCommandRunner{},
		matcher:      fuzzyUIPathReferenceMatcher{},
		buildTimeout: uiPathReferenceBuildTimeout,
		loadingDelay: uiPathReferenceLoadingDelay,
		stop:         make(chan struct{}),
		stopped:      make(chan struct{}),
	}
	go service.run()
	return service
}

func (s *uiPathReferenceSearchService) Events() <-chan uiPathReferenceSearchEvent {
	if s == nil {
		return nil
	}
	return s.events
}

func (s *uiPathReferenceSearchService) StartPrewarm(workspaceRoot string) {
	if s == nil {
		return
	}
	select {
	case <-s.stop:
		return
	case s.requests <- uiPathReferencePrewarmRequest{workspaceRoot: strings.TrimSpace(workspaceRoot)}:
	}
}

func (s *uiPathReferenceSearchService) Search(req uiPathReferenceSearchRequest) {
	if s == nil || strings.TrimSpace(req.NormalizedQuery) == "" {
		return
	}
	req.WorkspaceRoot = strings.TrimSpace(req.WorkspaceRoot)
	select {
	case <-s.stop:
		return
	case <-req.Context.Done():
		return
	case s.requests <- req:
	}
}

func (s *uiPathReferenceSearchService) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stop)
		<-s.stopped
	})
}

func (s *uiPathReferenceSearchService) run() {
	defer close(s.stopped)
	defer close(s.events)
	index := &uiPathReferenceIndex{}
	defer func() { index.stopBuild() }()
	for {
		select {
		case <-s.stop:
			return
		case raw := <-s.requests:
			switch msg := raw.(type) {
			case uiPathReferencePrewarmRequest:
				// Prewarm seeds the cache. An editor search chooses the actual Workspace.
				if index.workspaceRoot == nil {
					index.workspaceRoot = &msg.workspaceRoot
					s.ensureCorpus(index)
				}
			case uiPathReferenceSearchRequest:
				if msg.Context.Err() != nil {
					continue
				}
				if index.workspaceRoot == nil || *index.workspaceRoot != msg.WorkspaceRoot {
					index.stopBuild()
					index = &uiPathReferenceIndex{workspaceRoot: &msg.WorkspaceRoot}
				}
				index.queued = &msg
				go s.armLoadingDelay(msg)
				s.ensureCorpus(index)
				s.startQueuedSearch(index)
			case uiPathReferenceLoadingDelayMsg:
				s.publishSearchEvent(msg.Request.Context, msg)
			}
		case msg := <-index.build:
			index.stopBuild()
			if msg.err != nil {
				if index.queued != nil {
					s.publishSearchEvent(index.queued.Context, uiPathReferenceMatchResultMsg{Request: *index.queued, Err: msg.err})
					index.queued = nil
				}
				continue
			}
			index.snapshot = &msg.snapshot
			s.startQueuedSearch(index)
		case msg := <-index.matching:
			index.matching = nil
			s.publishSearchEvent(msg.Request.Context, msg)
			s.startQueuedSearch(index)
		}
	}
}

func (s *uiPathReferenceSearchService) armLoadingDelay(req uiPathReferenceSearchRequest) {
	if s.loadingDelay <= 0 {
		return
	}
	timer := time.NewTimer(s.loadingDelay)
	defer timer.Stop()
	select {
	case <-s.stop:
		return
	case <-req.Context.Done():
		return
	case <-timer.C:
	}
	select {
	case <-s.stop:
	case <-req.Context.Done():
	case s.requests <- uiPathReferenceLoadingDelayMsg{Request: req}:
	}
}

func (s *uiPathReferenceSearchService) publishSearchEvent(ctx context.Context, event uiPathReferenceSearchEvent) {
	if ctx.Err() != nil {
		return
	}
	select {
	case <-s.stop:
	case <-ctx.Done():
	case s.events <- event:
	}
}

func (s *uiPathReferenceSearchService) ensureCorpus(index *uiPathReferenceIndex) {
	if index.snapshot != nil || index.build != nil {
		return
	}
	var ctx context.Context
	var cancel context.CancelFunc
	if s.buildTimeout > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), s.buildTimeout)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	done := make(chan uiPathReferenceBuildDone, 1)
	index.build = done
	index.cancelBuild = cancel
	go func(workspaceRoot string) {
		if workspaceRoot == "" {
			done <- uiPathReferenceBuildDone{err: errPathReferenceWorkspaceUnavailable}
			return
		}
		snapshot, err := s.loadCorpusSnapshot(ctx, workspaceRoot)
		done <- uiPathReferenceBuildDone{snapshot: snapshot, err: err}
	}(*index.workspaceRoot)
}

func (s *uiPathReferenceSearchService) loadCorpusSnapshot(ctx context.Context, workspaceRoot string) (uiPathReferenceCorpusSnapshot, error) {
	output, err := s.runner.Output(ctx, workspaceRoot, "rg", "--no-config", "--files", "-0", "--hidden", "-g", "!.git")
	if err != nil {
		if isEmptyRipgrepFilesResult(err, output) {
			return uiPathReferenceCorpusSnapshot{}, nil
		}
		return uiPathReferenceCorpusSnapshot{}, err
	}
	lines := bytes.Split(output, []byte{0})
	fileSeen := make(map[string]struct{}, len(lines))
	dirSeen := make(map[string]struct{}, len(lines))
	candidates := make([]uiPathReferenceCandidate, 0, len(lines))
	for _, raw := range lines {
		candidate := normalizePathReferenceCandidate(string(raw))
		if candidate == "" {
			continue
		}
		if _, exists := fileSeen[candidate]; exists {
			continue
		}
		fileSeen[candidate] = struct{}{}
		candidates = append(candidates, uiPathReferenceCandidate{Path: candidate})
		for _, dir := range derivePathReferenceDirectories(candidate) {
			if _, exists := dirSeen[dir]; exists {
				continue
			}
			dirSeen[dir] = struct{}{}
			candidates = append(candidates, uiPathReferenceCandidate{Path: dir, Directory: true})
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Path < candidates[j].Path
	})
	return uiPathReferenceCorpusSnapshot{Candidates: terminalSafePathReferenceCandidates(candidates)}, nil
}

func isEmptyRipgrepFilesResult(err error, output []byte) bool {
	if err == nil || strings.TrimSpace(string(output)) != "" {
		return false
	}
	type exitCoder interface {
		ExitCode() int
	}
	var coded exitCoder
	if errors.As(err, &coded) {
		return coded.ExitCode() == 1
	}
	return false
}

func normalizePathReferenceCandidate(raw string) string {
	if raw == "" {
		return ""
	}
	normalized := filepath.ToSlash(raw)
	normalized = strings.TrimPrefix(normalized, "./")
	normalized = path.Clean(normalized)
	if normalized == "." || normalized == "" || normalized == ".git" || strings.HasPrefix(normalized, ".git/") {
		return ""
	}
	return normalized
}

func derivePathReferenceDirectories(filePath string) []string {
	seen := make(map[string]struct{})
	dirs := make([]string, 0, 8)
	for dir := path.Dir(filePath); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
		if _, exists := seen[dir]; exists {
			break
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	return dirs
}

func (s *uiPathReferenceSearchService) startQueuedSearch(index *uiPathReferenceIndex) {
	if index.snapshot == nil || index.matching != nil || index.queued == nil {
		return
	}
	req := *index.queued
	index.queued = nil
	if req.Context.Err() != nil {
		return
	}
	done := make(chan uiPathReferenceMatchResultMsg, 1)
	index.matching = done
	go func(snapshot uiPathReferenceCorpusSnapshot) {
		matches := s.matcher.Match(req.NormalizedQuery, snapshot.Candidates, slashCommandPickerLines)
		done <- uiPathReferenceMatchResultMsg{Request: req, Matches: matches}
	}(*index.snapshot)
}

func waitPathReferenceSearchEvent(ch <-chan uiPathReferenceSearchEvent) tea.Cmd {
	if ch == nil {
		return nil
	}
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

func loadPathReferenceCorpusSnapshotForWorkspace(ctx context.Context, workspaceRoot string) (uiPathReferenceCorpusSnapshot, error) {
	if _, err := exec.LookPath("rg"); err != nil {
		return uiPathReferenceCorpusSnapshot{}, err
	}
	if info, err := os.Stat(workspaceRoot); err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New("workspace root is not a directory")
		}
		return uiPathReferenceCorpusSnapshot{}, err
	}
	service := &uiPathReferenceSearchService{runner: execUIPathReferenceCommandRunner{}}
	return service.loadCorpusSnapshot(ctx, workspaceRoot)
}
