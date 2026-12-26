package workflowstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"core/server/metadata/sqlitegen"
	"core/server/workflow"
	f "core/server/workflowfile"
	"core/shared/config"
	"core/shared/fileinstall"
	"core/shared/runtimeids"
)

// ExportLegacyWorkflowFiles runs during gated startup, before Workflow work
// can change the applied definitions or their source allocations.
func (s *Store) ExportLegacyWorkflowFiles(ctx context.Context, persistenceRoot string) error {
	dir := f.GlobalDirectory(persistenceRoot)
	page := sqlitegen.ListSourcelessWorkflowIDsParams{LimitRows: 64}
	for {
		ids, err := s.queries.ListSourcelessWorkflowIDs(ctx, page)
		if err != nil || len(ids) == 0 {
			return err
		}
		if page.AfterID == nil {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			dir, err = config.ResolveExistingAncestorRealPath(dir)
			if err != nil {
				return err
			}
		}
		for _, id := range ids {
			if err := s.exportLegacyWorkflowFile(ctx, dir, id); err != nil {
				return fmt.Errorf("export Workflow %s: %w", id, err)
			}
		}
		// The inclusive lower bound is safe: all IDs already visited have
		// their source rows and are excluded from subsequent pages.
		last, err := ids[len(ids)-1].Value()
		if err != nil {
			return err
		}
		page.AfterID = last.([]byte)
	}
}

func (s *Store) exportLegacyWorkflowFile(ctx context.Context, dir string, id runtimeids.WorkflowID) error {
	def, record, err := GetDefinitionWithQueries(ctx, s.queries, id)
	if err != nil {
		return err
	}
	doc, err := legacyWorkflowDocument(def, record)
	if err != nil {
		return err
	}
	raw, _, err := doc.Render(f.Renames{})
	if err != nil {
		return err
	}
	filename := id.String() + f.Extension
	if named := f.Filename(record.Name); named != nil {
		filename = *named
	}
	path, err := s.legacyWorkflowDestination(ctx, dir, filename)
	if err != nil {
		return err
	}
	if err := publishLegacyWorkflowFile(path, raw); err != nil {
		return err
	}
	hash := sha256.Sum256(raw)
	if err := s.queries.PutWorkflowSource(ctx, sqlitegen.PutWorkflowSourceParams{WorkflowID: id, Path: path, AppliedHash: hash[:]}); err != nil {
		return fmt.Errorf("record Workflow source %q: %w", path, err)
	}
	return nil
}

func publishLegacyWorkflowFile(path string, raw []byte) error {
	_, err := (fileinstall.Options{}).Write(path, raw, fileinstall.Create, nil)
	// A plain link collision can be an interrupted export. A joined
	// staging cleanup error still needs to be reported.
	if collision, ok := err.(*os.LinkError); !ok || !errors.Is(collision, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	conflict := &os.PathError{Op: "reuse exported Workflow", Path: path, Err: fmt.Errorf("existing file has different content: %w", os.ErrExist)}
	if !info.Mode().IsRegular() || info.Size() != int64(len(raw)) {
		return conflict
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	existing, err := io.ReadAll(io.LimitReader(file, int64(len(raw))+1))
	if err := errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("read Workflow export destination %q: %w", path, err)
	}
	if !bytes.Equal(existing, raw) {
		return conflict
	}
	return nil
}

func (s *Store) legacyWorkflowDestination(ctx context.Context, dir, filename string) (string, error) {
	path := filepath.Join(dir, filename)
	for next := 2; ; next++ {
		allocated, err := s.metadata.WorkflowSourcePathClaimed(ctx, path)
		if err != nil || !allocated {
			return path, err
		}
		path = filepath.Join(dir, f.NumberedFilename(filename, next))
	}
}

func legacyWorkflowDocument(def workflow.Definition, record WorkflowRecord) (f.Document, error) {
	doc := f.Document{Definition: f.Definition{
		ID: def.ID, Revision: record.Version, Name: def.DisplayName, Description: record.Description,
		ExecutionTargetPolicy: &f.ExecutionTarget{Mode: def.ExecutionTargetPolicy.Mode, CustomRef: def.ExecutionTargetPolicy.CustomRef},
		Groups:                make(f.Keyed[f.Group], len(def.NodeGroups)),
		Nodes:                 make(f.Keyed[f.Node], len(def.Nodes)),
		Transitions:           make(f.Keyed[f.Transition], len(def.TransitionGroups)),
	}}
	groups := make(map[string]f.Key, len(def.NodeGroups))
	nodes := make(map[workflow.NodeID]f.Key, len(def.Nodes))
	transitions := make(map[workflow.TransitionGroupID]f.Key, len(def.TransitionGroups))
	branches := make(map[workflow.EdgeID]f.BranchRef, len(def.Edges))
	for _, g := range def.NodeGroups {
		groups[g.ID] = f.Key(g.Key)
		doc.Groups[f.Key(g.Key)] = f.Group{Name: g.DisplayName}
	}
	for _, n := range def.Nodes {
		nodes[workflow.NodeIDOf(n)] = f.Key(workflow.NodeKey(n))
	}
	for _, t := range def.TransitionGroups {
		key := f.Key(t.TransitionID)
		from, ok := nodes[t.SourceNodeID]
		if !ok {
			return doc, fmt.Errorf("Transition %q references missing source Node %s", key, t.SourceNodeID)
		}
		transitions[t.ID] = key
		doc.Transitions[key] = f.Transition{Source: from, Name: optionalExportText(t.DisplayName),
			Description: optionalExportText(t.Description), Branches: f.Keyed[f.Branch]{}}
	}
	for _, e := range def.Edges {
		key := f.Key(e.Key)
		parent, ok := transitions[e.TransitionGroupID]
		if !ok {
			return doc, fmt.Errorf("Branch %q references missing Transition %s", key, e.TransitionGroupID)
		}
		to, ok := nodes[e.TargetNodeID]
		if !ok {
			return doc, fmt.Errorf("Branch %q.%q references missing target Node %s", parent, key, e.TargetNodeID)
		}
		b := f.Branch{Target: to, ContextMode: e.ContextMode, RequiresApproval: e.RequiresApproval,
			AssigneeSelection: exportSelection(e.AssigneeSelection, workflow.AssigneeSelectionConfigured),
			ThinkingSelection: exportSelection(e.ThinkingSelection, workflow.ThinkingSelectionConfigured)}
		if e.ContextSource.Kind != workflow.ContextSourceImmediateSource {
			b.ContextSource = &f.ContextSource{Kind: e.ContextSource.Kind, NodeKey: optionalExportText(f.Key(e.ContextSource.NodeKey))}
		}
		if e.PromptTemplate != "" {
			prompt := struct {
				Text string `yaml:"text"`
			}{Text: e.PromptTemplate}
			if err := b.Prompt.Encode(prompt); err != nil {
				return doc, fmt.Errorf("encode Branch %q.%q prompt: %w", parent, key, err)
			}
		}
		for _, p := range e.Parameters {
			b.Parameters = append(b.Parameters, f.Parameter{Key: new(p.Key), Description: p.Description, Purpose: p.Purpose})
		}
		branches[e.ID] = f.BranchRef{Transition: parent, Branch: key}
		doc.Transitions[parent].Branches[key] = b
	}
	for _, n := range def.Nodes {
		key := f.Key(workflow.NodeKey(n))
		node := f.Node{Kind: n.Kind(), Name: optionalExportText(workflow.NodeDisplayName(n)),
			Assignee: optionalExportText(workflow.NodeSubagentRole(n)), CompletionMode: optionalExportText(workflow.NodeCompletionMode(n))}
		if script, ok := workflow.NodeScriptPath(n).Value(); ok {
			node.ScriptPath = &script
		}
		if id, ok := workflow.NodeGroupID(n); ok {
			group, found := groups[id]
			if !found {
				return doc, fmt.Errorf("Node %q references missing Group %s", key, id)
			}
			node.Group = &group
		}
		for _, p := range workflow.NodeJoinInputProviders(n) {
			ref, ok := branches[p.ProviderEdgeID]
			if !ok {
				return doc, fmt.Errorf("Join %q input %q references missing Branch %s", key, p.InputName, p.ProviderEdgeID)
			}
			node.JoinInputProviders = append(node.JoinInputProviders, f.JoinProvider{InputName: p.InputName, Provider: ref})
		}
		doc.Nodes[key] = node
	}
	return doc, nil
}

func optionalExportText[T ~string](value T) *T {
	if value == "" {
		return nil
	}
	return &value
}

func exportSelection[T ~string](value, configured T) f.Selection {
	if value == configured {
		return f.SelectionDefault
	}
	return f.Selection(value)
}
