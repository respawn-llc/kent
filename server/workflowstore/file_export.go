package workflowstore

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"core/server/metadata"
	"core/server/workflow"
	f "core/server/workflowfile"
	"core/shared/config"
	"core/shared/fileinstall"
	"core/shared/runtimeids"
	"core/shared/textutil"
)

// ExportLegacyWorkflowFiles runs during gated startup, before Workflow work
// can change the applied definitions or their source allocations.
func (s *Store) ExportLegacyWorkflowFiles(ctx context.Context, persistenceRoot string) error {
	dir := f.GlobalDirectory(persistenceRoot)
	// Each published source leaves the result set, including across startup retries.
	for first := true; ; first = false {
		ids, err := s.queries.ListSourcelessWorkflowIDs(ctx, 64)
		if err != nil || len(ids) == 0 {
			return err
		}
		if first {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			dir, err = config.ResolveExistingPathRealPath(dir)
			if err != nil {
				return err
			}
		}
		for _, id := range ids {
			if err := s.exportLegacyWorkflowFile(ctx, dir, id); err != nil {
				return fmt.Errorf("export Workflow %s: %w", id, err)
			}
		}
	}
}

func (s *Store) exportLegacyWorkflowFile(ctx context.Context, dir string, id runtimeids.WorkflowID) error {
	def, record, err := s.GetDefinition(ctx, id)
	if err != nil {
		return err
	}
	authored, err := legacyWorkflowDocument(def, record)
	if err != nil {
		return err
	}
	raw, encoded, err := authored.Encode()
	if err != nil {
		return err
	}
	filename := f.Filename(record.Name)
	if filename == nil {
		filename = new(id.String() + f.Extension)
	}
	path := filepath.Join(dir, *filename)
	for next := 2; ; next++ {
		allocated, err := s.metadata.WorkflowSourcePathClaimed(ctx, path)
		if err != nil {
			return err
		}
		if !allocated {
			break
		}
		path = filepath.Join(dir, f.NumberedFilename(*filename, next))
	}
	if err := publishLegacyWorkflowFile(path, raw, encoded); err != nil {
		return err
	}
	hash := sha256.Sum256(raw)
	if err := (metadata.WorkflowLocation{Path: path}).Save(ctx, s.queries, id, hash[:]); err != nil {
		return fmt.Errorf("record Workflow source %q: %w", path, err)
	}
	return nil
}

func publishLegacyWorkflowFile(path string, raw []byte, encoded *f.Document) error {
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
	if info.Mode().IsRegular() && info.Size() == int64(len(raw)) {
		existing, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if encoded.Matches(existing) {
			return nil
		}
	}
	return &os.PathError{Op: "reuse exported Workflow", Path: path, Err: fmt.Errorf("existing file has different content: %w", os.ErrExist)}
}

func legacyWorkflowDocument(def workflow.Definition, record WorkflowRecord) (f.Definition, error) {
	doc := f.Definition{
		ID: def.ID, Revision: record.Version, Name: def.DisplayName, Description: record.Description,
		ExecutionTargetPolicy: new(f.ExecutionTarget(def.ExecutionTargetPolicy)),
		Groups:                make(f.Keyed[f.Group], len(def.NodeGroups)),
		Nodes:                 make(f.Keyed[f.Node], len(def.Nodes)),
		Transitions:           make(f.Keyed[f.Transition], len(def.TransitionGroups)),
	}
	groups := make(map[string]*f.Key, len(def.NodeGroups))
	nodes := make(map[workflow.NodeID]f.Key, len(def.Nodes))
	transitions := make(map[workflow.TransitionGroupID]f.Key, len(def.TransitionGroups))
	branches := make(map[workflow.EdgeID]f.BranchRef, len(def.Edges))
	for _, g := range def.NodeGroups {
		key := f.Key(g.Key)
		groups[g.ID] = &key
		doc.Groups[key] = f.Group{Name: g.DisplayName}
	}
	for _, n := range def.Nodes {
		id := n.Identity()
		nodes[id.ID] = f.Key(id.Key)
	}
	for _, t := range def.TransitionGroups {
		key := f.Key(t.TransitionID)
		from, ok := nodes[t.SourceNodeID]
		if !ok {
			return doc, fmt.Errorf("Transition %q references missing source Node %s", key, t.SourceNodeID)
		}
		transitions[t.ID] = key
		doc.Transitions[key] = f.Transition{Source: from, Name: textutil.OptionalExactString(t.DisplayName),
			Description: textutil.OptionalExactString(t.Description), Branches: f.Keyed[f.Branch]{}}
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
			b.ContextSource = &f.ContextSource{Kind: e.ContextSource.Kind, NodeKey: (*f.Key)(textutil.OptionalExactString(string(e.ContextSource.NodeKey)))}
		}
		if e.PromptTemplate != "" {
			b.Prompt = &f.InlinePrompt{Text: e.PromptTemplate}
		}
		for _, p := range e.Parameters {
			b.Parameters = append(b.Parameters, f.Parameter{Key: new(p.Key), Description: p.Description, Purpose: p.Purpose})
		}
		branches[e.ID] = f.BranchRef{Transition: parent, Branch: key}
		doc.Transitions[parent].Branches[key] = b
	}
	for _, n := range def.Nodes {
		id := n.Identity()
		key := nodes[id.ID]
		node := f.Node{Kind: n.Kind(), Name: textutil.OptionalExactString(id.DisplayName), ScriptPath: textutil.OptionalExactString(workflow.NodeScriptPath(n).String()),
			Assignee: textutil.OptionalExactString(workflow.NodeSubagentRole(n)), CompletionMode: textutil.OptionalExactString(workflow.NodeCompletionMode(n))}
		if id.GroupID != nil {
			node.Group = groups[*id.GroupID]
			if node.Group == nil {
				return doc, fmt.Errorf("Node %q references missing Group %s", key, *id.GroupID)
			}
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

func exportSelection[T ~string](value, configured T) f.Selection {
	if value == configured {
		return f.SelectionDefault
	}
	return f.Selection(value)
}
