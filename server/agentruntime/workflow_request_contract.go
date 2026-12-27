package runtime

import (
	"errors"
	"sync"

	"core/server/llm"
	"core/server/workflowruntime"
	"core/shared/jsoncontract"
)

// Each binding owns its frozen transitions. Compile only the form actually
// requested, and return values so a client cannot edit the next request.
type workflowRequestContract struct {
	function   func() (jsoncontract.Function, error)
	structured func() (llm.StructuredOutput, error)
}

func newWorkflowRequestContract(contract workflowruntime.CompletionContract, debug bool) *workflowRequestContract {
	return &workflowRequestContract{
		function: sync.OnceValues(func() (jsoncontract.Function, error) {
			document, err := workflowruntime.CompletionJSONSchema(contract)
			if err != nil {
				return jsoncontract.Function{}, err
			}
			return jsoncontract.NewPreparer(debug).FunctionDocument("workflow completion function", document)
		}),
		structured: sync.OnceValues(func() (llm.StructuredOutput, error) {
			output, err := workflowruntime.StructuredOutput(contract)
			if err != nil {
				return llm.StructuredOutput{}, err
			}
			return *output, nil
		}),
	}
}

func (e *Engine) workflowCompletionContract() (*workflowRequestContract, error) {
	if active := e.currentNodeExecutionSnapshot(); active.contract != nil {
		return active.contract, nil
	}
	if e != nil && e.workflowPromptContract != nil {
		return e.workflowPromptContract, nil
	}
	return nil, errors.New("workflow completion contract is unavailable")
}
