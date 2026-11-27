package workflow

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
)

// PSPClient abstracts ISO 20022 network communication with the receiving PSP
// (implemented by bankclient targeting bank-simulator in PR 3.2).
type PSPClient interface {
	SendPacs008(ctx context.Context, req Pacs008Dispatch) (PSPDispatchResult, error)
	InquirePacs028(ctx context.Context, req Pacs028Inquiry) (PSPDispatchResult, error)
	SendPacs004Return(ctx context.Context, req Pacs004Return) error
}

// PaymentStateStore abstracts the atomic ledger + payment status transitions
// performed by workflow activities (implemented by *payments.Service).
type PaymentStateStore interface {
	SettlePayment(ctx context.Context, paymentID, settlementAccountID uuid.UUID, reason, traceParent string) (payments.Payment, error)
	RevertPayment(ctx context.Context, paymentID uuid.UUID, reason, traceParent string) (payments.Payment, error)
	MarkUncertain(ctx context.Context, paymentID uuid.UUID, reason, traceParent string) (payments.Payment, error)
}

// Activities hosts the Temporal activity methods registered on the worker.
type Activities struct {
	store PaymentStateStore
	psp   PSPClient
}

// NewActivities builds an Activities instance backed by store and psp.
func NewActivities(store PaymentStateStore, psp PSPClient) *Activities {
	return &Activities{store: store, psp: psp}
}

// SendPacs008 transmits an ISO 20022 pacs.008.001.08 credit transfer to the
// receiving PSP. Configured with MaximumAttempts=1 in the workflow so it is
// never blindly retried on network failure.
func (a *Activities) SendPacs008(ctx context.Context, req Pacs008Dispatch) (PSPDispatchResult, error) {
	if a.psp == nil {
		return PSPDispatchResult{}, errors.New("activities: PSP client not configured")
	}
	return a.psp.SendPacs008(ctx, req)
}

// InquirePacs028 queries the receiving PSP for the status of an uncertain
// transfer (idempotent read-only pacs.028.001.03 inquiry).
func (a *Activities) InquirePacs028(ctx context.Context, req Pacs028Inquiry) (PSPDispatchResult, error) {
	if a.psp == nil {
		return PSPDispatchResult{}, errors.New("activities: PSP client not configured")
	}
	return a.psp.InquirePacs028(ctx, req)
}

// SendPacs004Return sends a pacs.004.001.09 return request when an irrevocable
// late ACCP arrives after the 10 s SCT Inst SLA.
func (a *Activities) SendPacs004Return(ctx context.Context, req Pacs004Return) error {
	if a.psp == nil {
		return errors.New("activities: PSP client not configured")
	}
	return a.psp.SendPacs004Return(ctx, req)
}

// SettlePayment atomically settles the active ledger hold and marks the payment
// settled (idempotent across activity retries).
func (a *Activities) SettlePayment(ctx context.Context, in SettleInput) error {
	if a.store == nil {
		return errors.New("activities: payment state store not configured")
	}
	if _, err := a.store.SettlePayment(ctx, in.PaymentID, in.SettlementAccountID, in.Reason, in.TraceParent); err != nil {
		return fmt.Errorf("activities: settle payment %s: %w", in.PaymentID, err)
	}
	return nil
}

// RevertPayment atomically releases the active ledger hold and marks the
// payment reverted (idempotent across activity retries).
func (a *Activities) RevertPayment(ctx context.Context, in RevertInput) error {
	if a.store == nil {
		return errors.New("activities: payment state store not configured")
	}
	if _, err := a.store.RevertPayment(ctx, in.PaymentID, in.Reason, in.TraceParent); err != nil {
		return fmt.Errorf("activities: revert payment %s: %w", in.PaymentID, err)
	}
	return nil
}

// MarkUncertain records uncertain status and emits PaymentUncertain while
// keeping the debtor liquidity hold active.
func (a *Activities) MarkUncertain(ctx context.Context, in MarkUncertainInput) error {
	if a.store == nil {
		return errors.New("activities: payment state store not configured")
	}
	if _, err := a.store.MarkUncertain(ctx, in.PaymentID, in.Reason, in.TraceParent); err != nil {
		return fmt.Errorf("activities: mark uncertain %s: %w", in.PaymentID, err)
	}
	return nil
}
