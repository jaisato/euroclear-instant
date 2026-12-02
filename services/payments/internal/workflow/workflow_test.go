package workflow_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/serviceerror"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/jaisato/euroclear-instant/services/payments/internal/payments"
	wf "github.com/jaisato/euroclear-instant/services/payments/internal/workflow"
)

func sampleInput() wf.PaymentInput {
	return wf.PaymentInput{
		PaymentID:           uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		UETR:                uuid.MustParse("22222222-2222-4222-8222-222222222222"),
		EndToEndID:          "E2E-SCTINST-001",
		DebtorAccountID:     uuid.MustParse("33333333-3333-4333-8333-333333333333"),
		DebtorIBAN:          "ES7921000813610123456789",
		DebtorBIC:           "CAIXESBBXXX",
		DebtorName:          "María García López",
		CreditorIBAN:        "DE89370400440532013000",
		CreditorBIC:         "COBADEFFXXX",
		CreditorName:        "Jürgen Müller",
		AmountMinor:         15_000,
		Currency:            "EUR",
		RemittanceInfo:      "Invoice 42",
		SettlementAccountID: uuid.MustParse("44444444-4444-4444-8444-444444444444"),
	}
}

func TestWorkflowIDIsDeterministicAndCanonical(t *testing.T) {
	acctA := uuid.MustParse("33333333-3333-4333-8333-333333333333")
	acctB := uuid.MustParse("55555555-5555-4555-8555-555555555555")
	id1 := wf.ID("caixesbbxxx ", acctA, " E2E-123 ")
	id2 := wf.ID("CAIXESBBXXX", acctA, "E2E-123")
	id3 := wf.ID("COBADEFFXXX", acctA, "E2E-123")
	id4 := wf.ID("CAIXESBBXXX", acctB, "E2E-123")
	if id1 != id2 {
		t.Fatalf("ID must canonicalise BIC/E2E: %s vs %s", id1, id2)
	}
	if id1 == id3 || id1 == id4 || !strings.HasPrefix(id1, "sctinst:") || len(id1) != len("sctinst:")+64 {
		t.Fatalf("unexpected IDs: %s vs %s vs %s", id1, id3, id4)
	}
}

// Scenario 1 (Plan): Acceptance at 9.8 s (within the 10 s SEPA Instant SLA).
func TestSCTInstPayment_AcceptedAt9_8Seconds(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	in := sampleInput()
	var a *wf.Activities

	env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).Return(wf.PSPDispatchResult{
		Outcome: wf.StatusPending,
	}, nil).Once()
	env.OnActivity(a.SettlePayment, mock.Anything, mock.MatchedBy(func(si wf.SettleInput) bool {
		return si.PaymentID == in.PaymentID && si.SettlementAccountID == in.SettlementAccountID
	})).Return(nil).Once()

	// Ignore mismatched UETR signal at 5 s; deliver real ACCP at 9.8 s.
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(wf.SignalPSPResponse, wf.PSPResponseSignal{
			UETR:   uuid.New(),
			Status: wf.StatusACCP,
		})
	}, 5*time.Second)
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(wf.SignalPSPResponse, wf.PSPResponseSignal{
			UETR:       in.UETR,
			Status:     wf.StatusACCP,
			ReasonCode: "ACCP",
		})
	}, 9800*time.Millisecond)

	env.ExecuteWorkflow(wf.SCTInstPayment, in)
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("workflow failed: completed=%v err=%v", env.IsWorkflowCompleted(), env.GetWorkflowError())
	}

	var res wf.PaymentResult
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("get result: %v", err)
	}
	if res.Status != "settled" || res.LateAcceptance || res.ReturnRequested || res.InquiryAttempts != 0 {
		t.Fatalf("unexpected result at 9.8s: %+v", res)
	}

	val, err := env.QueryWorkflow(wf.QueryPaymentStatus)
	if err != nil {
		t.Fatalf("query status: %v", err)
	}
	var prog wf.Progress
	if err := val.Get(&prog); err != nil || prog.Status != "settled" || prog.Phase != "completed" {
		t.Fatalf("progress = %+v err=%v", prog, err)
	}
	env.AssertExpectations(t)
}

// Scenario 2 (Plan): Late ACK at 10.3 s (past strict 10 s deadline -> uncertain -> settle + pacs.004 return).
func TestSCTInstPayment_LateAckAt10_3SecondsTriggersUncertainSettleAndPacs004Return(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	in := sampleInput()
	var a *wf.Activities

	env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).Return(wf.PSPDispatchResult{
		Outcome: wf.StatusPending,
	}, nil).Once()
	env.OnActivity(a.MarkUncertain, mock.Anything, mock.MatchedBy(func(mi wf.MarkUncertainInput) bool {
		return mi.PaymentID == in.PaymentID && mi.Reason == wf.ReasonTimeoutInquiry
	})).Return(nil).Once()
	env.OnActivity(a.SettlePayment, mock.Anything, mock.Anything).Return(nil).Once()
	env.OnActivity(a.SendPacs004Return, mock.Anything, mock.MatchedBy(func(r wf.Pacs004Return) bool {
		return r.UETR == in.UETR && r.AmountMinor == in.AmountMinor && r.ReasonCode == wf.ReasonTimeoutInquiry
	})).Return(nil).Once()

	// Late ACCP arrives at 10.3 s — during the first 500 ms pacs.028 backoff window.
	env.RegisterDelayedCallback(func() {
		env.SignalWorkflow(wf.SignalPSPResponse, wf.PSPResponseSignal{
			UETR:   in.UETR,
			Status: wf.StatusACCP,
		})
	}, 10300*time.Millisecond)

	env.ExecuteWorkflow(wf.SCTInstPayment, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow err: %v", err)
	}
	var res wf.PaymentResult
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("get result: %v", err)
	}
	if res.Status != "settled" || !res.LateAcceptance || !res.ReturnRequested {
		t.Fatalf("expected settled + late acceptance + pacs.004 return, got %+v", res)
	}
	env.AssertExpectations(t)
}

// Scenario 3 (Plan): Duplicate ACKs — SettlePayment executes strictly once.
func TestSCTInstPayment_DuplicateAckSettlesExactlyOnce(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	in := sampleInput()
	var a *wf.Activities
	var settleCalls atomic.Int32

	env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).Return(wf.PSPDispatchResult{
		Outcome: wf.StatusPending,
	}, nil).Once()
	env.OnActivity(a.SettlePayment, mock.Anything, mock.Anything).Return(func(_ context.Context, _ wf.SettleInput) error {
		settleCalls.Add(1)
		return nil
	}).Once()

	env.RegisterDelayedCallback(func() {
		sig := wf.PSPResponseSignal{UETR: in.UETR, Status: wf.StatusACCP, ReasonCode: "ACCP"}
		env.SignalWorkflow(wf.SignalPSPResponse, sig)
		env.SignalWorkflow(wf.SignalPSPResponse, sig)
	}, 2*time.Second)

	env.ExecuteWorkflow(wf.SCTInstPayment, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow err: %v", err)
	}
	if settleCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 SettlePayment call, got %d", settleCalls.Load())
	}
	env.AssertExpectations(t)
}

// Scenario 4 (Plan): Network cut on pacs.008 -> NO blind retry, enters uncertain
// -> pacs.028 inquiry loop with backoff -> RJCT releases hold.
func TestSCTInstPayment_DispatchNetworkCutEntersPacs028LoopAndRevertsOnRJCT(t *testing.T) {
	var ts testsuite.WorkflowTestSuite
	env := ts.NewTestWorkflowEnvironment()
	in := sampleInput()
	in.InquiryInitialDelay = 100 * time.Millisecond
	var a *wf.Activities
	var dispatchCalls atomic.Int32

	env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).Return(func(_ context.Context, _ wf.Pacs008Dispatch) (wf.PSPDispatchResult, error) {
		dispatchCalls.Add(1)
		return wf.PSPDispatchResult{}, errors.New("tcp connection reset after write")
	}).Once()
	env.OnActivity(a.MarkUncertain, mock.Anything, mock.Anything).Return(nil).Once()
	// First inquiry still PENDING, second inquiry returns RJCT/TM01.
	env.OnActivity(a.InquirePacs028, mock.Anything, mock.MatchedBy(func(q wf.Pacs028Inquiry) bool { return q.Attempt == 1 })).
		Return(wf.PSPDispatchResult{Outcome: wf.StatusPending}, nil).Once()
	env.OnActivity(a.InquirePacs028, mock.Anything, mock.MatchedBy(func(q wf.Pacs028Inquiry) bool { return q.Attempt == 2 })).
		Return(wf.PSPDispatchResult{Outcome: wf.StatusRJCT, ReasonCode: "TM01"}, nil).Once()
	env.OnActivity(a.RevertPayment, mock.Anything, mock.MatchedBy(func(ri wf.RevertInput) bool {
		return ri.PaymentID == in.PaymentID && ri.Reason == "TM01"
	})).Return(nil).Once()

	env.ExecuteWorkflow(wf.SCTInstPayment, in)
	if err := env.GetWorkflowError(); err != nil {
		t.Fatalf("workflow err: %v", err)
	}
	if dispatchCalls.Load() != 1 {
		t.Fatalf("pacs.008 MUST NEVER be blindly retried; got %d calls", dispatchCalls.Load())
	}
	var res wf.PaymentResult
	if err := env.GetWorkflowResult(&res); err != nil {
		t.Fatalf("get result: %v", err)
	}
	if res.Status != "reverted" || res.ReasonCode != "TM01" || res.InquiryAttempts != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	env.AssertExpectations(t)
}

func TestSCTInstPayment_SyncOutcomesInquiryACCPAndExhaustion(t *testing.T) {
	t.Run("sync RJCT reverts immediately", func(t *testing.T) {
		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestWorkflowEnvironment()
		in := sampleInput()
		var a *wf.Activities

		env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).
			Return(wf.PSPDispatchResult{Outcome: wf.StatusRJCT, ReasonCode: "AC04"}, nil).Once()
		env.OnActivity(a.RevertPayment, mock.Anything, mock.Anything).Return(nil).Once()

		env.ExecuteWorkflow(wf.SCTInstPayment, in)
		var res wf.PaymentResult
		if err := env.GetWorkflowResult(&res); err != nil || res.Status != "reverted" || res.ReasonCode != "AC04" {
			t.Fatalf("got %+v err=%v", res, err)
		}
		env.AssertExpectations(t)
	})

	t.Run("pacs.028 resolves ACCP after dispatch uncertainty", func(t *testing.T) {
		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestWorkflowEnvironment()
		in := sampleInput()
		in.InquiryInitialDelay = 50 * time.Millisecond
		var a *wf.Activities

		env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).
			Return(wf.PSPDispatchResult{Outcome: wf.StatusUncertain, ReasonCode: "NET_CUT"}, nil).Once()
		env.OnActivity(a.MarkUncertain, mock.Anything, mock.Anything).Return(nil).Once()
		env.OnActivity(a.InquirePacs028, mock.Anything, mock.Anything).
			Return(wf.PSPDispatchResult{Outcome: wf.StatusACCP, ReasonCode: "ACCP"}, nil).Once()
		env.OnActivity(a.SettlePayment, mock.Anything, mock.Anything).Return(nil).Once()

		env.ExecuteWorkflow(wf.SCTInstPayment, in)
		var res wf.PaymentResult
		if err := env.GetWorkflowResult(&res); err != nil || res.Status != "settled" || res.LateAcceptance || res.InquiryAttempts != 1 {
			t.Fatalf("got %+v err=%v", res, err)
		}
		env.AssertExpectations(t)
	})

	t.Run("exhausted pacs.028 keeps hold uncertain", func(t *testing.T) {
		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestWorkflowEnvironment()
		in := sampleInput()
		in.InquiryMaxAttempts = 2
		in.InquiryInitialDelay = 50 * time.Millisecond
		var a *wf.Activities

		env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).
			Return(wf.PSPDispatchResult{Outcome: wf.StatusUncertain}, nil).Once()
		env.OnActivity(a.MarkUncertain, mock.Anything, mock.Anything).Return(nil).Once()
		env.OnActivity(a.InquirePacs028, mock.Anything, mock.MatchedBy(func(q wf.Pacs028Inquiry) bool {
			return q.Attempt == 1 && q.UETR == in.UETR
		})).Return(wf.PSPDispatchResult{}, errors.New("psp unreachable")).Once()
		env.OnActivity(a.InquirePacs028, mock.Anything, mock.MatchedBy(func(q wf.Pacs028Inquiry) bool {
			return q.Attempt == 2 && q.UETR == in.UETR
		})).Return(wf.PSPDispatchResult{}, errors.New("psp unreachable")).Once()

		env.ExecuteWorkflow(wf.SCTInstPayment, in)
		var res wf.PaymentResult
		if err := env.GetWorkflowResult(&res); err != nil || res.Status != "uncertain" || res.ReasonCode != wf.ReasonUncertainExhausted || res.InquiryAttempts != 2 {
			t.Fatalf("got %+v err=%v", res, err)
		}
		env.AssertExpectations(t)
	})

	t.Run("pacs.028 late ACCP after 10s settles and logs failed pacs.004 return", func(t *testing.T) {
		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestWorkflowEnvironment()
		in := sampleInput()
		in.InquiryMaxAttempts = 2
		in.InquiryInitialDelay = 100 * time.Millisecond
		var a *wf.Activities

		env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).
			Return(wf.PSPDispatchResult{Outcome: wf.StatusPending}, nil).Once()
		env.OnActivity(a.MarkUncertain, mock.Anything, mock.Anything).Return(nil).Once()
		env.OnActivity(a.InquirePacs028, mock.Anything, mock.MatchedBy(func(q wf.Pacs028Inquiry) bool {
			return q.Attempt == 1
		})).Return(wf.PSPDispatchResult{Outcome: wf.StatusACCP}, nil).Once()
		env.OnActivity(a.SettlePayment, mock.Anything, mock.MatchedBy(func(si wf.SettleInput) bool {
			return si.Reason == wf.ReasonLateAcceptance
		})).Return(nil).Once()
		env.OnActivity(a.SendPacs004Return, mock.Anything, mock.MatchedBy(func(r wf.Pacs004Return) bool {
			return r.Currency == "EUR" && r.UETR == in.UETR
		})).Return(errors.New("psp return endpoint down")).Times(10)

		env.ExecuteWorkflow(wf.SCTInstPayment, in)
		var res wf.PaymentResult
		if err := env.GetWorkflowResult(&res); err != nil || res.Status != "settled" || !res.LateAcceptance || res.ReturnRequested || res.ReasonCode != wf.ReasonLateAcceptance {
			t.Fatalf("got %+v err=%v", res, err)
		}
		env.AssertExpectations(t)
	})

	t.Run("workflow cancellation exits cleanly in wait and inquiry loops", func(t *testing.T) {
		for _, cancelAt := range []time.Duration{2 * time.Second, 10100 * time.Millisecond} {
			var ts testsuite.WorkflowTestSuite
			env := ts.NewTestWorkflowEnvironment()
			in := sampleInput()
			var a *wf.Activities

			env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).
				Return(wf.PSPDispatchResult{Outcome: wf.StatusPending}, nil).Once()
			if cancelAt > 10*time.Second {
				env.OnActivity(a.MarkUncertain, mock.Anything, mock.Anything).Return(nil).Once()
			}
			env.RegisterDelayedCallback(func() {
				env.CancelWorkflow()
			}, cancelAt)

			env.ExecuteWorkflow(wf.SCTInstPayment, in)
			if env.GetWorkflowError() == nil {
				t.Fatalf("cancelAt=%s: expected workflow cancellation error", cancelAt)
			}
		}
	})

	t.Run("late RJCT signal during uncertain backoff reverts hold", func(t *testing.T) {
		var ts testsuite.WorkflowTestSuite
		env := ts.NewTestWorkflowEnvironment()
		in := sampleInput()
		var a *wf.Activities

		env.OnActivity(a.SendPacs008, mock.Anything, mock.Anything).
			Return(wf.PSPDispatchResult{Outcome: wf.StatusPending}, nil).Once()
		env.OnActivity(a.MarkUncertain, mock.Anything, mock.Anything).Return(nil).Once()
		env.OnActivity(a.RevertPayment, mock.Anything, mock.Anything).Return(nil).Once()

		env.RegisterDelayedCallback(func() {
			env.SignalWorkflow(wf.SignalPSPResponse, wf.PSPResponseSignal{
				UETR: in.UETR, Status: wf.StatusRJCT, ReasonCode: "TM01",
			})
		}, 10200*time.Millisecond)

		env.ExecuteWorkflow(wf.SCTInstPayment, in)
		var res wf.PaymentResult
		if err := env.GetWorkflowResult(&res); err != nil || res.Status != "reverted" {
			t.Fatalf("got %+v err=%v", res, err)
		}
		env.AssertExpectations(t)
	})
}

// Scenario 5 (Plan): Worker crash / deterministic workflow replay check via
// Temporal's WorkflowReplayer against a recorded execution history.
func TestSCTInstPayment_WorkerReplayDeterminism(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	in := sampleInput()
	inPayloads, err := dc.ToPayloads(in)
	if err != nil {
		t.Fatalf("encode input: %v", err)
	}
	dispatchPayloads, err := dc.ToPayloads(wf.PSPDispatchResult{Outcome: wf.StatusACCP, ReasonCode: "ACCP"})
	if err != nil {
		t.Fatalf("encode dispatch result: %v", err)
	}
	t0 := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(100 * time.Millisecond)
	t2 := t0.Add(200 * time.Millisecond)
	resPayloads, err := dc.ToPayloads(wf.PaymentResult{
		PaymentID:   in.PaymentID,
		UETR:        in.UETR,
		Status:      "settled",
		ReasonCode:  "ACCP",
		CompletedAt: t2,
	})
	if err != nil {
		t.Fatalf("encode workflow result: %v", err)
	}

	hist := &historypb.History{
		Events: []*historypb.HistoryEvent{
			{
				EventId:   1,
				EventTime: timestamppb.New(t0),
				EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
					WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
						WorkflowType: &commonpb.WorkflowType{Name: "SCTInstPayment"},
						TaskQueue:    &taskqueuepb.TaskQueue{Name: wf.TaskQueue},
						Input:        inPayloads,
					},
				},
			},
			{
				EventId:    2,
				EventTime:  timestamppb.New(t0),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{}},
			},
			{
				EventId:    3,
				EventTime:  timestamppb.New(t0),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: 2}},
			},
			{
				EventId:    4,
				EventTime:  timestamppb.New(t0),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 2, StartedEventId: 3}},
			},
			{
				EventId:   5,
				EventTime: timestamppb.New(t0),
				EventType: enumspb.EVENT_TYPE_TIMER_STARTED,
				Attributes: &historypb.HistoryEvent_TimerStartedEventAttributes{
					TimerStartedEventAttributes: &historypb.TimerStartedEventAttributes{
						TimerId:                      "5",
						StartToFireTimeout:           durationpb.New(wf.DefaultExecutionDeadline),
						WorkflowTaskCompletedEventId: 4,
					},
				},
			},
			{
				EventId:   6,
				EventTime: timestamppb.New(t0),
				EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
				Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
					ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
						ActivityId:                   "6",
						ActivityType:                 &commonpb.ActivityType{Name: "SendPacs008"},
						TaskQueue:                    &taskqueuepb.TaskQueue{Name: wf.TaskQueue},
						WorkflowTaskCompletedEventId: 4,
					},
				},
			},
			{
				EventId:    7,
				EventTime:  timestamppb.New(t1),
				EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED,
				Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 6}},
			},
			{
				EventId:   8,
				EventTime: timestamppb.New(t1),
				EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
				Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
					ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{
						ScheduledEventId: 6,
						StartedEventId:   7,
						Result:           dispatchPayloads,
					},
				},
			},
			{
				EventId:    9,
				EventTime:  timestamppb.New(t1),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{}},
			},
			{
				EventId:    10,
				EventTime:  timestamppb.New(t1),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: 9}},
			},
			{
				EventId:    11,
				EventTime:  timestamppb.New(t1),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 9, StartedEventId: 10}},
			},
			{
				EventId:   12,
				EventTime: timestamppb.New(t1),
				EventType: enumspb.EVENT_TYPE_TIMER_CANCELED,
				Attributes: &historypb.HistoryEvent_TimerCanceledEventAttributes{
					TimerCanceledEventAttributes: &historypb.TimerCanceledEventAttributes{
						TimerId:                      "5",
						StartedEventId:               5,
						WorkflowTaskCompletedEventId: 11,
					},
				},
			},
			{
				EventId:   13,
				EventTime: timestamppb.New(t1),
				EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
				Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
					ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
						ActivityId:                   "13",
						ActivityType:                 &commonpb.ActivityType{Name: "SettlePayment"},
						TaskQueue:                    &taskqueuepb.TaskQueue{Name: wf.TaskQueue},
						WorkflowTaskCompletedEventId: 11,
					},
				},
			},
			{
				EventId:    14,
				EventTime:  timestamppb.New(t2),
				EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED,
				Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: 13}},
			},
			{
				EventId:    15,
				EventTime:  timestamppb.New(t2),
				EventType:  enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
				Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: 13, StartedEventId: 14}},
			},
			{
				EventId:    16,
				EventTime:  timestamppb.New(t2),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{}},
			},
			{
				EventId:    17,
				EventTime:  timestamppb.New(t2),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: 16}},
			},
			{
				EventId:    18,
				EventTime:  timestamppb.New(t2),
				EventType:  enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
				Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{ScheduledEventId: 16, StartedEventId: 17}},
			},
			{
				EventId:   19,
				EventTime: timestamppb.New(t2),
				EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
				Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
					WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{
						Result:                       resPayloads,
						WorkflowTaskCompletedEventId: 18,
					},
				},
			},
		},
	}

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(wf.SCTInstPayment)
	if err := replayer.ReplayWorkflowHistory(nil, hist); err != nil {
		t.Fatalf("ReplayWorkflowHistory failed (non-deterministic workflow): %v", err)
	}
}

type stubPSP struct {
	dispatchRes wf.PSPDispatchResult
	inquireRes  wf.PSPDispatchResult
	returnErr   error
}

func (s stubPSP) SendPacs008(context.Context, wf.Pacs008Dispatch) (wf.PSPDispatchResult, error) {
	return s.dispatchRes, nil
}
func (s stubPSP) InquirePacs028(context.Context, wf.Pacs028Inquiry) (wf.PSPDispatchResult, error) {
	return s.inquireRes, nil
}
func (s stubPSP) SendPacs004Return(context.Context, wf.Pacs004Return) error {
	return s.returnErr
}

type stubStateStore struct {
	err error
}

func (s stubStateStore) SettlePayment(context.Context, uuid.UUID, uuid.UUID, string, string) (payments.Payment, error) {
	return payments.Payment{CreatedAt: time.Now().Add(-50 * time.Millisecond)}, s.err
}
func (s stubStateStore) RevertPayment(context.Context, uuid.UUID, string, string) (payments.Payment, error) {
	return payments.Payment{}, s.err
}
func (s stubStateStore) MarkUncertain(context.Context, uuid.UUID, string, string) (payments.Payment, error) {
	return payments.Payment{}, s.err
}

func TestActivitiesDirectAndErrorPaths(t *testing.T) {
	ctx := context.Background()
	unwired := wf.NewActivities(nil, nil)
	if _, err := unwired.SendPacs008(ctx, wf.Pacs008Dispatch{}); err == nil {
		t.Fatal("expected error for nil psp")
	}
	if _, err := unwired.InquirePacs028(ctx, wf.Pacs028Inquiry{}); err == nil {
		t.Fatal("expected error for nil psp")
	}
	if err := unwired.SendPacs004Return(ctx, wf.Pacs004Return{}); err == nil {
		t.Fatal("expected error for nil psp")
	}
	if err := unwired.SettlePayment(ctx, wf.SettleInput{}); err == nil {
		t.Fatal("expected error for nil store")
	}
	if err := unwired.RevertPayment(ctx, wf.RevertInput{}); err == nil {
		t.Fatal("expected error for nil store")
	}
	if err := unwired.MarkUncertain(ctx, wf.MarkUncertainInput{}); err == nil {
		t.Fatal("expected error for nil store")
	}

	okAct := wf.NewActivities(stubStateStore{}, stubPSP{
		dispatchRes: wf.PSPDispatchResult{Outcome: wf.StatusACCP},
		inquireRes:  wf.PSPDispatchResult{Outcome: wf.StatusRJCT},
	})
	if res, err := okAct.SendPacs008(ctx, wf.Pacs008Dispatch{}); err != nil || res.Outcome != wf.StatusACCP {
		t.Fatalf("SendPacs008 = %+v %v", res, err)
	}
	if res, err := okAct.InquirePacs028(ctx, wf.Pacs028Inquiry{}); err != nil || res.Outcome != wf.StatusRJCT {
		t.Fatalf("InquirePacs028 = %+v %v", res, err)
	}
	if err := okAct.SendPacs004Return(ctx, wf.Pacs004Return{}); err != nil {
		t.Fatalf("SendPacs004Return = %v", err)
	}
	if err := okAct.SettlePayment(ctx, wf.SettleInput{PaymentID: uuid.New()}); err != nil {
		t.Fatalf("SettlePayment = %v", err)
	}
	if err := okAct.RevertPayment(ctx, wf.RevertInput{PaymentID: uuid.New()}); err != nil {
		t.Fatalf("RevertPayment = %v", err)
	}
	if err := okAct.MarkUncertain(ctx, wf.MarkUncertainInput{PaymentID: uuid.New()}); err != nil {
		t.Fatalf("MarkUncertain = %v", err)
	}

	failAct := wf.NewActivities(stubStateStore{err: errors.New("db down")}, stubPSP{})
	if err := failAct.SettlePayment(ctx, wf.SettleInput{}); err == nil {
		t.Fatal("expected settle error")
	}
	if err := failAct.RevertPayment(ctx, wf.RevertInput{}); err == nil {
		t.Fatal("expected revert error")
	}
	if err := failAct.MarkUncertain(ctx, wf.MarkUncertainInput{}); err == nil {
		t.Fatal("expected uncertain error")
	}

	permAct := wf.NewActivities(stubStateStore{err: payments.ErrInvalidTransition}, stubPSP{})
	if err := permAct.SettlePayment(ctx, wf.SettleInput{PaymentID: uuid.New()}); err == nil || !strings.Contains(err.Error(), "settle payment") {
		t.Fatalf("expected non-retryable domain error, got %v", err)
	}
}

type stubExecutor struct {
	gotOpts client.StartWorkflowOptions
	execErr error
	sigErr  error
}

func (s *stubExecutor) ExecuteWorkflow(_ context.Context, opts client.StartWorkflowOptions, _ any, _ ...any) (client.WorkflowRun, error) {
	s.gotOpts = opts
	return nil, s.execErr
}

func (s *stubExecutor) SignalWorkflow(_ context.Context, _, _, _ string, _ any) error {
	return s.sigErr
}

func TestStarterDeterministicIDRejectDuplicateAndSignal(t *testing.T) {
	ctx := context.Background()
	in := sampleInput()

	if _, err := wf.NewStarter(nil, "").StartPayment(ctx, in); err == nil {
		t.Fatal("expected error for nil executor")
	}
	if err := wf.NewStarter(nil, "").SignalPSPResponse(ctx, "wf-1", wf.PSPResponseSignal{}); err == nil {
		t.Fatal("expected error for nil executor")
	}

	exec := &stubExecutor{}
	starter := wf.NewStarter(exec, "")
	if _, err := starter.StartPayment(ctx, wf.PaymentInput{}); err == nil {
		t.Fatal("expected validation error for empty input")
	}
	id, err := starter.StartPayment(ctx, in)
	if err != nil || id != wf.ID(in.DebtorBIC, in.DebtorAccountID, in.EndToEndID) {
		t.Fatalf("StartPayment = %s %v", id, err)
	}
	if exec.gotOpts.TaskQueue != wf.TaskQueue || exec.gotOpts.WorkflowIDReusePolicy != enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE {
		t.Fatalf("unexpected opts: %+v", exec.gotOpts)
	}

	// Already-started duplicate is idempotent.
	exec.execErr = serviceerror.NewWorkflowExecutionAlreadyStarted("dup", "", "")
	if dupID, err := starter.StartPayment(ctx, in); err != nil || dupID != id {
		t.Fatalf("duplicate start = %s %v", dupID, err)
	}

	// Non-duplicate error propagates.
	exec.execErr = errors.New("temporal unavailable")
	if _, err := starter.StartPayment(ctx, in); err == nil {
		t.Fatal("expected error")
	}

	if err := starter.SignalPSPResponse(ctx, id, wf.PSPResponseSignal{UETR: in.UETR, Status: wf.StatusACCP}); err != nil {
		t.Fatalf("SignalPSPResponse = %v", err)
	}
	exec.sigErr = errors.New("not found")
	if err := starter.SignalPSPResponse(ctx, id, wf.PSPResponseSignal{}); err == nil {
		t.Fatal("expected signal error")
	}
}
