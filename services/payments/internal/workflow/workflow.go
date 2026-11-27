package workflow

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
)

// SCTInstPayment orchestrates a single SEPA Instant credit transfer from a
// reserved liquidity hold through receiving-PSP settlement, strict 10-second
// deadline enforcement, and uncertain-outcome pacs.028 inquiry resolution.
//
// Invariants enforced by this workflow (ADR-0003 & ADR-0004):
//  1. SendPacs008 is NEVER blindly retried (MaximumAttempts == 1).
//  2. No fallback to regular SEPA Credit Transfer (SCT) is ever attempted.
//  3. Duplicate or mismatched-UETR psp-response signals are ignored; Settle or
//     Revert executes at most once.
//  4. If the 10 s deadline elapses before finality is known, the workflow marks
//     the payment uncertain (keeping the hold active) and polls pacs.028 with
//     exponential backoff while still listening for late psp-response signals.
//  5. If an irrevocable late ACCP arrives after the 10 s SLA, the ledger hold
//     is settled exactly once (preserving clearing consistency) and a pacs.004
//     return request is issued with LateAcceptance=true.
func SCTInstPayment(ctx workflow.Context, in PaymentInput) (PaymentResult, error) {
	deadline := in.Deadline
	if deadline <= 0 {
		deadline = DefaultExecutionDeadline
	}
	maxInquiries := in.InquiryMaxAttempts
	if maxInquiries <= 0 {
		maxInquiries = DefaultInquiryMaxAttempts
	}
	inquiryDelay := in.InquiryInitialDelay
	if inquiryDelay <= 0 {
		inquiryDelay = DefaultInquiryInitialDelay
	}

	progress := Progress{
		Status: "reserved",
		Phase:  "dispatching",
	}
	if err := workflow.SetQueryHandler(ctx, QueryPaymentStatus, func() (Progress, error) {
		return progress, nil
	}); err != nil {
		return PaymentResult{}, fmt.Errorf("workflow: register query handler: %w", err)
	}

	signalCh := workflow.GetSignalChannel(ctx, SignalPSPResponse)

	// Start the strict 10-second SCT Inst SLA deadline timer before dispatching.
	startedAt := workflow.Now(ctx)
	timerCtx, cancelTimer := workflow.WithCancel(ctx)
	deadlineTimer := workflow.NewTimer(timerCtx, deadline)
	deadlineFired := false
	isLate := func() bool {
		return deadlineFired || workflow.Now(ctx).Sub(startedAt) >= deadline
	}

	// 1. Dispatch pacs.008 ONCE (MaximumAttempts = 1: never blindly retry!).
	dispatchTimeout := min(deadline, DefaultDispatchTimeout)
	if dispatchTimeout <= 0 {
		dispatchTimeout = DefaultDispatchTimeout
	}
	dispatchCtx := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: dispatchTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 1,
		},
	})

	var a *Activities
	dispatchFuture := workflow.ExecuteActivity(dispatchCtx, a.SendPacs008, Pacs008Dispatch{
		PaymentID:      in.PaymentID,
		UETR:           in.UETR,
		EndToEndID:     in.EndToEndID,
		DebtorIBAN:     in.DebtorIBAN,
		DebtorBIC:      in.DebtorBIC,
		DebtorName:     in.DebtorName,
		CreditorIBAN:   in.CreditorIBAN,
		CreditorBIC:    in.CreditorBIC,
		CreditorName:   in.CreditorName,
		AmountMinor:    in.AmountMinor,
		Currency:       in.Currency,
		RemittanceInfo: in.RemittanceInfo,
		TraceParent:    in.TraceParent,
	})

	var (
		finalOutcome string
		finalReason  string
		dispatchDone bool
	)

	// Race: pacs.008 dispatch vs asynchronous psp-response signal vs 10 s timer.
	for finalOutcome == "" && !deadlineFired {
		sel := workflow.NewSelector(ctx)
		if !dispatchDone {
			sel.AddFuture(dispatchFuture, func(f workflow.Future) {
				dispatchDone = true
				var res PSPDispatchResult
				if err := f.Get(ctx, &res); err != nil {
					// Transport / network error after sending pacs.008 -> outcome is UNCERTAIN.
					finalOutcome = StatusUncertain
					finalReason = "DISPATCH_UNCERTAIN"
					return
				}
				switch res.Outcome {
				case StatusACCP, StatusRJCT, StatusUncertain:
					finalOutcome = res.Outcome
					finalReason = res.ReasonCode
				default:
					// StatusPending: bank accepted message for async processing; keep waiting for signal/timer.
					progress.Phase = "awaiting_psp_response"
				}
			})
		}

		sel.AddReceive(signalCh, func(c workflow.ReceiveChannel, _ bool) {
			var sig PSPResponseSignal
			c.Receive(ctx, &sig)
			if sig.UETR != in.UETR {
				return
			}
			if sig.Status == StatusACCP || sig.Status == StatusRJCT {
				finalOutcome = sig.Status
				finalReason = sig.ReasonCode
			}
		})

		sel.AddFuture(deadlineTimer, func(f workflow.Future) {
			if err := f.Get(ctx, nil); err == nil {
				deadlineFired = true
			}
		})

		sel.Select(ctx)
	}

	cancelTimer()

	// 2. Fast path: definitive ACCP or RJCT received before the 10 s deadline.
	if finalOutcome == StatusACCP {
		return settleAndReturn(ctx, in, &progress, finalReason, false)
	}
	if finalOutcome == StatusRJCT {
		return revertAndReturn(ctx, in, &progress, finalReason)
	}

	// 3. Uncertain path (10 s timer fired OR dispatch failed over the wire):
	//    NEVER blind retry pacs.008, NEVER fall back to regular SCT.
	//    Hold remains active while pacs.028 inquiry loop resolves finality.
	uncertainReason := finalReason
	if deadlineFired && uncertainReason == "" {
		uncertainReason = ReasonTimeoutInquiry
	}
	progress.Status = "uncertain"
	progress.Phase = "inquiring_pacs028"
	progress.LastReason = uncertainReason

	idempotentOpts := idempotentActivityOptions()
	actCtx := workflow.WithActivityOptions(ctx, idempotentOpts)
	if err := workflow.ExecuteActivity(actCtx, a.MarkUncertain, MarkUncertainInput{
		PaymentID:   in.PaymentID,
		Reason:      uncertainReason,
		TraceParent: in.TraceParent,
	}).Get(ctx, nil); err != nil {
		return PaymentResult{}, fmt.Errorf("workflow: mark uncertain: %w", err)
	}

	// Drain any late signal that may have arrived while MarkUncertain executed.
	if sigOutcome, sigReason, ok := drainMatchingSignal(signalCh, in.UETR); ok {
		if sigOutcome == StatusACCP {
			return settleAndReturn(ctx, in, &progress, sigReason, isLate())
		}
		return revertAndReturn(ctx, in, &progress, sigReason)
	}

	backoff := inquiryDelay
	for attempt := 1; attempt <= maxInquiries; attempt++ {
		// Wait backoff while still racing against a late psp-response signal
		// (e.g. ACK arriving at 10.3 s).
		if sigOutcome, sigReason, ok := sleepOrSignal(ctx, signalCh, in.UETR, backoff); ok {
			if sigOutcome == StatusACCP {
				return settleAndReturn(ctx, in, &progress, sigReason, isLate())
			}
			return revertAndReturn(ctx, in, &progress, sigReason)
		}

		progress.InquiryAttempts = attempt
		var inqRes PSPDispatchResult
		inqErr := workflow.ExecuteActivity(actCtx, a.InquirePacs028, Pacs028Inquiry{
			PaymentID:   in.PaymentID,
			UETR:        in.UETR,
			EndToEndID:  in.EndToEndID,
			DebtorBIC:   in.DebtorBIC,
			CreditorBIC: in.CreditorBIC,
			Attempt:     attempt,
		}).Get(ctx, &inqRes)

		if inqErr == nil {
			switch inqRes.Outcome {
			case StatusACCP:
				return settleAndReturn(ctx, in, &progress, inqRes.ReasonCode, isLate())
			case StatusRJCT:
				return revertAndReturn(ctx, in, &progress, inqRes.ReasonCode)
			}
		}

		backoff = min(backoff*2, DefaultInquiryMaxDelay)
	}

	// Drain any signal that arrived while the final pacs.028 inquiry was in flight.
	if sigOutcome, sigReason, ok := drainMatchingSignal(signalCh, in.UETR); ok {
		if sigOutcome == StatusACCP {
			return settleAndReturn(ctx, in, &progress, sigReason, isLate())
		}
		return revertAndReturn(ctx, in, &progress, sigReason)
	}

	// Exhausted inquiry attempts without finality: keep hold active in uncertain
	// status for reconciliation / manual operator intervention.
	progress.Phase = "uncertain_exhausted"
	progress.LastReason = ReasonUncertainExhausted
	return PaymentResult{
		PaymentID:       in.PaymentID,
		UETR:            in.UETR,
		Status:          "uncertain",
		ReasonCode:      ReasonUncertainExhausted,
		InquiryAttempts: progress.InquiryAttempts,
		CompletedAt:     workflow.Now(ctx),
	}, nil
}

func settleAndReturn(
	ctx workflow.Context,
	in PaymentInput,
	progress *Progress,
	reason string,
	late bool,
) (PaymentResult, error) {
	actCtx := workflow.WithActivityOptions(ctx, idempotentActivityOptions())
	var a *Activities
	if err := workflow.ExecuteActivity(actCtx, a.SettlePayment, SettleInput{
		PaymentID:           in.PaymentID,
		SettlementAccountID: in.SettlementAccountID,
		Reason:              reason,
		TraceParent:         in.TraceParent,
	}).Get(ctx, nil); err != nil {
		return PaymentResult{}, fmt.Errorf("workflow: settle payment: %w", err)
	}

	returnRequested := false
	if late {
		// Late ACCP after the 10 s SCT Inst SLA: ledger is settled to match
		// irrevocable clearing, and a pacs.004 return request is emitted.
		if reason == "" {
			reason = ReasonLateAcceptance
		}
		if err := workflow.ExecuteActivity(actCtx, a.SendPacs004Return, Pacs004Return{
			PaymentID:   in.PaymentID,
			UETR:        in.UETR,
			EndToEndID:  in.EndToEndID,
			DebtorBIC:   in.DebtorBIC,
			CreditorBIC: in.CreditorBIC,
			AmountMinor: in.AmountMinor,
			ReasonCode:  ReasonTimeoutInquiry,
		}).Get(ctx, nil); err == nil {
			returnRequested = true
		}
	}

	progress.Status = "settled"
	progress.Phase = "completed"
	progress.LastReason = reason
	return PaymentResult{
		PaymentID:       in.PaymentID,
		UETR:            in.UETR,
		Status:          "settled",
		ReasonCode:      reason,
		LateAcceptance:  late,
		ReturnRequested: returnRequested,
		InquiryAttempts: progress.InquiryAttempts,
		CompletedAt:     workflow.Now(ctx),
	}, nil
}

func revertAndReturn(
	ctx workflow.Context,
	in PaymentInput,
	progress *Progress,
	reason string,
) (PaymentResult, error) {
	actCtx := workflow.WithActivityOptions(ctx, idempotentActivityOptions())
	var a *Activities
	if err := workflow.ExecuteActivity(actCtx, a.RevertPayment, RevertInput{
		PaymentID:   in.PaymentID,
		Reason:      reason,
		TraceParent: in.TraceParent,
	}).Get(ctx, nil); err != nil {
		return PaymentResult{}, fmt.Errorf("workflow: revert payment: %w", err)
	}
	progress.Status = "reverted"
	progress.Phase = "completed"
	progress.LastReason = reason
	return PaymentResult{
		PaymentID:       in.PaymentID,
		UETR:            in.UETR,
		Status:          "reverted",
		ReasonCode:      reason,
		InquiryAttempts: progress.InquiryAttempts,
		CompletedAt:     workflow.Now(ctx),
	}, nil
}

func drainMatchingSignal(ch workflow.ReceiveChannel, uetr interface{ String() string }) (string, string, bool) {
	for {
		var sig PSPResponseSignal
		if !ch.ReceiveAsync(&sig) {
			return "", "", false
		}
		if sig.UETR.String() == uetr.String() && (sig.Status == StatusACCP || sig.Status == StatusRJCT) {
			return sig.Status, sig.ReasonCode, true
		}
	}
}

func sleepOrSignal(
	ctx workflow.Context,
	ch workflow.ReceiveChannel,
	uetr interface{ String() string },
	d time.Duration,
) (string, string, bool) {
	timerCtx, cancel := workflow.WithCancel(ctx)
	defer cancel()
	timer := workflow.NewTimer(timerCtx, d)

	var (
		outcome string
		reason  string
		done    bool
	)
	for !done && outcome == "" {
		sel := workflow.NewSelector(ctx)
		sel.AddReceive(ch, func(c workflow.ReceiveChannel, _ bool) {
			var sig PSPResponseSignal
			c.Receive(ctx, &sig)
			if sig.UETR.String() == uetr.String() && (sig.Status == StatusACCP || sig.Status == StatusRJCT) {
				outcome = sig.Status
				reason = sig.ReasonCode
			}
		})
		sel.AddFuture(timer, func(f workflow.Future) {
			_ = f.Get(ctx, nil)
			done = true
		})
		sel.Select(ctx)
	}
	return outcome, reason, outcome != ""
}

func idempotentActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: DefaultActivityTimeout,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    200 * time.Millisecond,
			BackoffCoefficient: 2.0,
			MaximumInterval:    2 * time.Second,
			MaximumAttempts:    5,
		},
	}
}
