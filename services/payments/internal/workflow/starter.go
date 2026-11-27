package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// Executor is the narrow subset of temporal/sdk/client.Client used to launch
// and signal SCTInstPayment workflows (keeps starter unit-testable without a
// live Temporal server).
type Executor interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions, workflow any, args ...any) (client.WorkflowRun, error)
	SignalWorkflow(ctx context.Context, workflowID, runID, signalName string, arg any) error
}

// Starter launches SCTInstPayment workflows using deterministic WorkflowIDs
// and WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE.
type Starter struct {
	exec      Executor
	taskQueue string
}

// NewStarter builds a Starter targeting taskQueue (defaults to TaskQueue).
func NewStarter(exec Executor, taskQueue string) *Starter {
	if taskQueue == "" {
		taskQueue = TaskQueue
	}
	return &Starter{exec: exec, taskQueue: taskQueue}
}

// StartPayment launches SCTInstPayment with deterministic WorkflowID
// ID(in.DebtorBIC, in.DebtorAccountID, in.EndToEndID) and RejectDuplicate
// reuse policy. Already-started duplicates are treated as idempotent success.
func (s *Starter) StartPayment(ctx context.Context, in PaymentInput) (string, error) {
	if s.exec == nil {
		return "", errors.New("workflow starter: temporal executor not configured")
	}
	if in.PaymentID == uuid.Nil || in.UETR == uuid.Nil || in.DebtorAccountID == uuid.Nil ||
		strings.TrimSpace(in.DebtorBIC) == "" || strings.TrimSpace(in.EndToEndID) == "" {
		return "", errors.New("workflow starter: payment_id, uetr, debtor_account_id, debtor_bic, and end_to_end_id are required")
	}
	wfID := ID(in.DebtorBIC, in.DebtorAccountID, in.EndToEndID)
	opts := client.StartWorkflowOptions{
		ID:                    wfID,
		TaskQueue:             s.taskQueue,
		WorkflowIDReusePolicy: enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}
	if _, err := s.exec.ExecuteWorkflow(ctx, opts, SCTInstPayment, in); err != nil {
		var alreadyStarted *serviceerror.WorkflowExecutionAlreadyStarted
		if errors.As(err, &alreadyStarted) {
			return wfID, nil
		}
		return "", fmt.Errorf("workflow starter: execute %s: %w", wfID, err)
	}
	return wfID, nil
}

// SignalPSPResponse delivers an asynchronous pacs.002 ACCP/RJCT signal to an
// existing SCTInstPayment workflow.
func (s *Starter) SignalPSPResponse(ctx context.Context, workflowID string, sig PSPResponseSignal) error {
	if s.exec == nil {
		return errors.New("workflow starter: temporal executor not configured")
	}
	if err := s.exec.SignalWorkflow(ctx, workflowID, "", SignalPSPResponse, sig); err != nil {
		return fmt.Errorf("workflow starter: signal %s: %w", workflowID, err)
	}
	return nil
}
