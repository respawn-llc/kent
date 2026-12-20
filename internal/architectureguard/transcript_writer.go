package architectureguard

import (
	"go/ast"
	"path"
)

// Inspect selections, including bound method values and method expressions.
// A check limited to calls would let a helper export the writer factory.
func CheckTranscriptWriterOwnership(root string) error {
	return checkProductionGo(root, goASTPolicy{
		errorHeading: "transcript mutations must go through steering",
		inspect: func(source goSourceFile) []string {
			var violations []string
			dir := path.Dir(source.relativePath)
			for _, decl := range source.file.Decls {
				fn, _ := decl.(*ast.FuncDecl)
				ast.Inspect(decl, func(node ast.Node) bool {
					if id, ok := node.(*ast.Ident); ok && dir == "server/sessionruntime" && id.Name == "appendRecoveredWarning" &&
						(fn == nil || id != fn.Name) && !(hasReceiver(fn, "Authority") && fn.Name.Name == "buildAgentResource") {
						violations = append(violations, source.detailedViolation(id, "recovery warnings belong to Session initialization"))
					}
					sel, ok := node.(*ast.SelectorExpr)
					if ok && !transcriptSelectionAllowed(dir, fn, sel.Sel.Name) {
						violations = append(violations, source.detailedViolation(sel, "unauthorized transcript mutation: "+sel.Sel.Name))
					}
					return true
				})
			}
			return violations
		},
	})
}

func transcriptSelectionAllowed(dir string, fn *ast.FuncDecl, name string) bool {
	switch name {
	case "BorrowTranscriptWriter":
		return dir == "server/agentruntime" && hasReceiver(fn, "Engine") && fn.Name.Name == "applySteering"
	case "AppendGeneratedRecoveredWarning":
		return dir == "server/sessionruntime" && fn != nil && fn.Recv == nil && fn.Name.Name == "appendRecoveredWarning"
	case "appendReplayRecords":
		return dir != "server/sessionstore" || fn != nil && fn.Recv == nil && fn.Name.Name == "streamChildFromParent"
	case "PrepareAppend":
		return dir == "server/sessionstore" && hasReceiver(fn, "MaterializedEventLog") && fn.Name.Name == "appendRecordInputsAtomic"
	case "appendRecordInputsAtomic":
		return dir == "server/sessionstore" && (hasReceiver(fn, "TranscriptWriter") && fn.Name.Name == "appendInputs" ||
			hasReceiver(fn, "MaterializedEventLog") && fn.Name.Name == "appendReplayRecords" ||
			hasReceiver(fn, "Store") && fn.Name.Name == "AppendGeneratedRecoveredWarning")
	case "appendRecords":
		return dir != "server/sessionstore" ||
			hasReceiver(fn, "fileRecordStorage") && fn.Name.Name == "InstallCreation" ||
			hasReceiver(fn, "fileRecordSnapshot") && fn.Name.Name == "PrepareAppend"
	default:
		return true
	}
}

func hasReceiver(fn *ast.FuncDecl, name string) bool {
	if fn == nil || fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	t := fn.Recv.List[0].Type
	if ptr, ok := t.(*ast.StarExpr); ok {
		t = ptr.X
	}
	id, ok := t.(*ast.Ident)
	return ok && id.Name == name
}
