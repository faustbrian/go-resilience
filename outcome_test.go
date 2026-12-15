package resilience_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/faustbrian/go-resilience/v2"
)

type collectingObserver struct {
	mu     sync.Mutex
	events []resilience.Event
	panic  bool
}

func (observer *collectingObserver) Observe(event resilience.Event) {
	observer.mu.Lock()
	observer.events = append(observer.events, event)
	shouldPanic := observer.panic
	observer.mu.Unlock()
	if shouldPanic {
		panic("observer failure")
	}
}

func (observer *collectingObserver) Events() []resilience.Event {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return append([]resilience.Event(nil), observer.events...)
}

type nilStagePolicy struct{}

func (nilStagePolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "nil-stage", Scope: resilience.ScopeLogical}
}

func (nilStagePolicy) Wrap(resilience.Stage[int]) resilience.Stage[int] { return nil }

type panickingDescriptorPolicy struct{}

func (panickingDescriptorPolicy) Descriptor() resilience.PolicyDescriptor { panic("descriptor") }
func (panickingDescriptorPolicy) Wrap(next resilience.Stage[int]) resilience.Stage[int] {
	return next
}

type detachedContextPolicy struct{}

func (detachedContextPolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "detached", Scope: resilience.ScopeAttempt}
}

func (detachedContextPolicy) Wrap(next resilience.Stage[string]) resilience.Stage[string] {
	return func(_ context.Context, execution resilience.Execution, operation resilience.Operation[string]) resilience.Result[string] {
		return next(context.Background(), execution, operation) //nolint:contextcheck // this fixture deliberately detaches the attempt context so the executor's rejection is tested.
	}
}

type retryOncePolicy struct{ clock resilience.Clock }

func (retryOncePolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "retry-once", Scope: resilience.ScopeLogical}
}

type emittingPolicy struct {
	kind   resilience.EventKind
	policy resilience.PolicyID
	reason string
}

func (emittingPolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "emitter", Scope: resilience.ScopeLogical}
}

func (policy emittingPolicy) Wrap(next resilience.Stage[string]) resilience.Stage[string] {
	return func(ctx context.Context, execution resilience.Execution, operation resilience.Operation[string]) resilience.Result[string] {
		execution.Emit(policy.kind, policy.policy, policy.reason)
		return next(ctx, execution, operation)
	}
}

type nilContextPolicy struct{}

func (nilContextPolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "nil-context", Scope: resilience.ScopeAttempt}
}

func (nilContextPolicy) Wrap(next resilience.Stage[string]) resilience.Stage[string] {
	return func(_ context.Context, execution resilience.Execution, operation resilience.Operation[string]) resilience.Result[string] {
		return next(nil, execution, operation) //nolint:contextcheck // this fixture deliberately passes a nil context so the executor's rejection is tested.
	}
}

type cancelingDetachedPolicy struct{ cancel context.CancelFunc }

func (cancelingDetachedPolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "cancel-detached", Scope: resilience.ScopeAttempt}
}

func (policy cancelingDetachedPolicy) Wrap(next resilience.Stage[string]) resilience.Stage[string] {
	return func(_ context.Context, execution resilience.Execution, operation resilience.Operation[string]) resilience.Result[string] {
		policy.cancel()
		return next(context.Background(), execution, operation) //nolint:contextcheck // this fixture deliberately detaches the attempt context so the executor's rejection is tested.
	}
}

func (policy retryOncePolicy) Wrap(next resilience.Stage[string]) resilience.Stage[string] {
	return func(ctx context.Context, execution resilience.Execution, operation resilience.Operation[string]) resilience.Result[string] {
		first := next(ctx, execution, operation)
		if first.Err == nil {
			return first
		}
		attempt, err := resilience.NewAttempt(2, resilience.OriginRetry, 1, policy.clock.Now())
		if err != nil {
			return resilience.PolicyFailure[string](execution.Attempt, "retry-once", "attempt", err)
		}
		retryExecution, err := execution.WithAttempt(attempt)
		if err != nil {
			return resilience.PolicyFailure[string](execution.Attempt, "retry-once", "attempt", err)
		}
		return next(ctx, retryExecution, operation)
	}
}

func TestResultConstructorsKeepFailureClassesDistinct(t *testing.T) {
	t.Parallel()

	attempt, err := resilience.NewAttempt(2, resilience.OriginRetry, 1, time.Unix(1, 0))
	if err != nil {
		t.Fatalf("new attempt: %v", err)
	}
	cause := errors.New("downstream")
	tests := []struct {
		name string
		got  resilience.Result[int]
		kind resilience.OutcomeKind
		is   error
	}{
		{name: "success", got: resilience.Success(7, attempt), kind: resilience.OutcomeSuccess},
		{name: "operation", got: resilience.Failure(7, cause, attempt), kind: resilience.OutcomeOperationFailure, is: cause},
		{name: "rejection", got: resilience.LocalRejection[int](attempt, "bulkhead", "full", cause), kind: resilience.OutcomeLocalRejection, is: resilience.ErrLocalRejection},
		{name: "ignored", got: resilience.Ignored[int](attempt, "not eligible"), kind: resilience.OutcomeIgnored, is: resilience.ErrIgnored},
		{name: "policy", got: resilience.PolicyFailure[int](attempt, "retry", "classifier", cause), kind: resilience.OutcomePolicyFailure, is: resilience.ErrPolicyFailure},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if test.got.Outcome.Kind != test.kind {
				t.Fatalf("kind = %q, want %q", test.got.Outcome.Kind, test.kind)
			}
			if test.is != nil && !errors.Is(test.got.Err, test.is) {
				t.Fatalf("error = %v, want errors.Is %v", test.got.Err, test.is)
			}
		})
	}
	var rejection *resilience.LocalRejectionError
	if !errors.As(tests[2].got.Err, &rejection) || rejection.Policy != "bulkhead" || rejection.Reason != "full" || !errors.Is(rejection, cause) {
		t.Fatalf("local rejection = %#v", tests[2].got.Err)
	}
	var policy *resilience.PolicyExecutionError
	if !errors.As(tests[4].got.Err, &policy) || policy.Policy != "retry" || policy.Stage != "classifier" || !errors.Is(policy, cause) {
		t.Fatalf("policy failure = %#v", tests[4].got.Err)
	}
}

func TestObserverPanicCannotChangeResultAndTimelineIsBounded(t *testing.T) {
	t.Parallel()

	observer := &collectingObserver{panic: true}
	executor, err := resilience.NewExecutor[string]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithObserver(observer, 3)
	if err != nil {
		t.Fatalf("with observer: %v", err)
	}
	metadata := metadataFor(t, "logical", "resource")
	result := executor.Execute(context.Background(), metadata, func(context.Context, resilience.Attempt) (string, error) {
		return "ok", nil
	})
	if result.Value != "ok" || result.Err != nil || len(result.Events) != 3 {
		t.Fatalf("result = %+v", result)
	}
	if got := len(observer.Events()); got != 3 {
		t.Fatalf("observer events = %d, want bounded 3", got)
	}

	execution := resilience.Execution{}
	execution.Emit(resilience.EventPolicyEntered, "ignored", strings.Repeat("x", resilience.MaxIdentityLength+1))
}

func TestOperationPanicReleasesBudgetAndPreservesPanic(t *testing.T) {
	t.Parallel()

	clock := &manualClock{now: time.Unix(600, 0)}
	budget, err := resilience.NewBudget(validBudgetConfig(clock))
	if err != nil {
		t.Fatalf("new budget: %v", err)
	}
	metadata := metadataFor(t, "logical", "resource")
	scope, ctx, err := budget.Start(context.Background(), metadata)
	if err != nil {
		t.Fatalf("start scope: %v", err)
	}
	observer := &collectingObserver{}
	executor, err := resilience.NewExecutor[string]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithClock(clock)
	if err != nil {
		t.Fatalf("with clock: %v", err)
	}
	executor, err = executor.WithObserver(observer, 8)
	if err != nil {
		t.Fatalf("with observer: %v", err)
	}

	func() {
		defer func() {
			if recovered := recover(); recovered != "operation panic" {
				t.Fatalf("recovered = %v", recovered)
			}
		}()
		executor.Execute(ctx, metadata, func(context.Context, resilience.Attempt) (string, error) {
			panic("operation panic")
		})
	}()
	if got := scope.Snapshot().AdditionalActive; got != 0 {
		t.Fatalf("active work after panic = %d", got)
	}
	events := observer.Events()
	if events[len(events)-2].Kind != resilience.EventAttemptCompleted || events[len(events)-2].Reason != "panic" || events[len(events)-1].Kind != resilience.EventExecutionCompleted {
		t.Fatalf("panic events = %+v", events)
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("close scope: %v", err)
	}
}

func TestExecutionAttemptCopiesPreserveMetadataAndValidateLineage(t *testing.T) {
	t.Parallel()

	metadata := metadataFor(t, "logical", "resource")
	original, err := resilience.NewAttempt(1, resilience.OriginOriginal, 0, time.Unix(1, 0))
	if err != nil {
		t.Fatalf("new original: %v", err)
	}
	execution := resilience.Execution{Metadata: metadata, Attempt: original}
	retry, err := resilience.NewAttempt(2, resilience.OriginRetry, 1, time.Unix(2, 0))
	if err != nil {
		t.Fatalf("new retry: %v", err)
	}
	next, err := execution.WithAttempt(retry)
	if err != nil || next.Metadata != metadata || next.Attempt != retry || execution.Attempt != original {
		t.Fatalf("next = %+v, original = %+v, err = %v", next, execution, err)
	}
	if _, err := execution.WithAttempt(resilience.Attempt{}); !errors.Is(err, resilience.ErrInvalidAttempt) {
		t.Fatalf("invalid attempt error = %v", err)
	}
	if metadata.LogicalID() != "logical" || metadata.Operation() != "lookup" || metadata.Resource() != "resource" {
		t.Fatalf("metadata getters returned unexpected values")
	}
}

func TestExecutorRejectsPolicyConstructionFailures(t *testing.T) {
	t.Parallel()

	for _, policy := range []resilience.Policy[int]{nilStagePolicy{}, panickingDescriptorPolicy{}} {
		if _, err := resilience.NewExecutor[int](policy); !errors.Is(err, resilience.ErrInvalidComposition) {
			t.Fatalf("construction error = %v", err)
		}
	}
	executor, err := resilience.NewExecutor[int]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	if _, err := executor.WithObserver(nil, 1); !errors.Is(err, resilience.ErrInvalidComposition) {
		t.Fatalf("nil observer error = %v", err)
	}
	if _, err := executor.WithObserver(&collectingObserver{}, 0); !errors.Is(err, resilience.ErrInvalidComposition) {
		t.Fatalf("event bound error = %v", err)
	}
	if _, err := executor.WithObserver(&collectingObserver{}, 1025); !errors.Is(err, resilience.ErrInvalidComposition) {
		t.Fatalf("large observer bound error = %v", err)
	}
	if _, err := executor.WithObserver(&collectingObserver{}, 1024); err != nil {
		t.Fatalf("maximum observer bound error = %v", err)
	}
	if _, err := executor.WithObserver(&collectingObserver{}, 1); err != nil {
		t.Fatalf("minimum observer bound error = %v", err)
	}
	if _, err := executor.WithTimeline(0); !errors.Is(err, resilience.ErrInvalidComposition) {
		t.Fatalf("timeline bound error = %v", err)
	}
	if _, err := executor.WithTimeline(1025); !errors.Is(err, resilience.ErrInvalidComposition) {
		t.Fatalf("large timeline bound error = %v", err)
	}
	if _, err := executor.WithTimeline(1024); err != nil {
		t.Fatalf("maximum timeline bound error = %v", err)
	}
	if _, err := executor.WithTimeline(1); err != nil {
		t.Fatalf("minimum timeline bound error = %v", err)
	}
	if _, err := executor.WithClock(nil); !errors.Is(err, resilience.ErrInvalidComposition) {
		t.Fatalf("nil clock error = %v", err)
	}
}

func TestExecutorPreventsPoliciesFromExtendingCallerDeadline(t *testing.T) {
	t.Parallel()

	executor, err := resilience.NewExecutor[string](detachedContextPolicy{})
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := executor.Execute(ctx, metadataFor(t, "logical", "resource"), func(ctx context.Context, _ resilience.Attempt) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(time.Second):
			return "wrong", nil
		}
	})
	if !errors.Is(result.Err, context.DeadlineExceeded) || result.Outcome.Kind != resilience.OutcomeDeadline {
		t.Fatalf("result = %+v", result)
	}
}

func TestRetryPolicyUsesTheSameCentralBudgetScope(t *testing.T) {
	t.Parallel()

	clock := &manualClock{now: time.Unix(700, 0)}
	budget, err := resilience.NewBudget(validBudgetConfig(clock))
	if err != nil {
		t.Fatalf("new budget: %v", err)
	}
	metadata := metadataFor(t, "logical", "resource")
	scope, ctx, err := budget.Start(context.Background(), metadata)
	if err != nil {
		t.Fatalf("start scope: %v", err)
	}
	executor, err := resilience.NewExecutor[string](retryOncePolicy{clock: clock})
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithClock(clock)
	if err != nil {
		t.Fatalf("with clock: %v", err)
	}
	calls := 0
	result := executor.Execute(ctx, metadata, func(context.Context, resilience.Attempt) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("retryable")
		}
		return "ok", nil
	})
	if result.Value != "ok" || result.Err != nil || calls != 2 {
		t.Fatalf("result = %+v, calls = %d", result, calls)
	}
	snapshot := scope.Snapshot()
	if snapshot.AdditionalAdmitted != 1 || snapshot.AdditionalActive != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("close scope: %v", err)
	}
}

func TestExecutionBoundsEventsAndDetachedCancellation(t *testing.T) {
	t.Parallel()

	longReason := "\n" + strings.Repeat("x", resilience.MaxIdentityLength)
	observer := &collectingObserver{}
	executor, err := resilience.NewExecutor[string](emittingPolicy{kind: resilience.EventKind(longReason), policy: resilience.PolicyID(longReason), reason: longReason}, nilContextPolicy{})
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithObserver(observer, 8)
	if err != nil {
		t.Fatalf("with observer: %v", err)
	}
	result := executor.Execute(context.Background(), metadataFor(t, "logical", "resource"), func(context.Context, resilience.Attempt) (string, error) {
		return "ok", nil
	})
	if result.Err != nil {
		t.Fatalf("nil proposed context did not inherit total context: %v", result.Err)
	}
	events := observer.Events()
	if len(events[1].Kind) != resilience.MaxIdentityLength || len(events[1].Policy) != resilience.MaxIdentityLength || len(events[1].Reason) != resilience.MaxIdentityLength {
		t.Fatalf("bounded event identity = (%d, %d, %d)", len(events[1].Kind), len(events[1].Policy), len(events[1].Reason))
	}
	if strings.ContainsAny(string(events[1].Kind), "\r\n\t") || strings.ContainsAny(string(events[1].Policy), "\r\n\t") || strings.ContainsAny(events[1].Reason, "\r\n\t") {
		t.Fatalf("unsafe event identity = %+v", events[1])
	}

	total, cancel := context.WithCancel(context.Background())
	canceledExecutor, err := resilience.NewExecutor[string](cancelingDetachedPolicy{cancel: cancel})
	if err != nil {
		t.Fatalf("new canceled executor: %v", err)
	}
	result = canceledExecutor.Execute(total, metadataFor(t, "logical-2", "resource"), func(ctx context.Context, _ resilience.Attempt) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	if !errors.Is(result.Err, context.Canceled) || result.Outcome.Kind != resilience.OutcomeCancellation {
		t.Fatalf("detached cancellation result = %+v", result)
	}
}

func TestExecutorTimelineRecordsCallerCancellation(t *testing.T) {
	t.Parallel()

	executor, err := resilience.NewExecutor[int]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithTimeline(8)
	if err != nil {
		t.Fatalf("with timeline: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := executor.Execute(ctx, metadataFor(t, "canceled", "resource"), func(ctx context.Context, _ resilience.Attempt) (int, error) {
		cancel()
		return 0, ctx.Err()
	})
	if !errors.Is(result.Err, context.Canceled) || result.Outcome.Kind != resilience.OutcomeCancellation {
		t.Fatalf("result = %+v", result)
	}
	if len(result.Events) != 5 || result.Events[3].Kind != resilience.EventExecutionCanceled || result.Events[3].Reason != string(resilience.OutcomeCancellation) {
		t.Fatalf("events = %+v", result.Events)
	}
}

func TestExecutorRejectsMismatchedBudgetMetadataBeforeOperation(t *testing.T) {
	t.Parallel()

	clock := &manualClock{now: time.Unix(900, 0)}
	budget, err := resilience.NewBudget(validBudgetConfig(clock))
	if err != nil {
		t.Fatalf("new budget: %v", err)
	}
	scope, ctx, err := budget.Start(context.Background(), metadataFor(t, "logical-a", "resource"))
	if err != nil {
		t.Fatalf("start scope: %v", err)
	}
	executor, err := resilience.NewExecutor[string]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithClock(clock)
	if err != nil {
		t.Fatalf("with clock: %v", err)
	}
	result := executor.Execute(ctx, metadataFor(t, "logical-b", "resource"), func(context.Context, resilience.Attempt) (string, error) {
		t.Fatal("operation ran with mismatched budget metadata")
		return "", nil
	})
	if !errors.Is(result.Err, resilience.ErrBudgetScopeMismatch) || result.Outcome.Kind != resilience.OutcomeLocalRejection {
		t.Fatalf("result = %+v", result)
	}
	if err := scope.Close(); err != nil {
		t.Fatalf("close scope: %v", err)
	}
}

func TestExecutorClassifiesOperationErrorsAfterContextEnds(t *testing.T) {
	t.Parallel()

	operationErr := errors.New("operation")
	for _, test := range []struct {
		name     string
		deadline bool
		wrap     func(error) error
		want     resilience.OutcomeKind
	}{
		{"direct canceled", false, func(err error) error { return err }, resilience.OutcomeCancellation},
		{"wrapped canceled", false, func(err error) error { return fmt.Errorf("fetch: %w", err) }, resilience.OutcomeCancellation},
		{"url error canceled", false, func(err error) error { return &url.Error{Op: "Get", URL: "https://example.invalid", Err: err} }, resilience.OutcomeCancellation},
		{"unrelated after cancel", false, func(error) error { return operationErr }, resilience.OutcomeCancellation},
		{"direct deadline", true, func(err error) error { return err }, resilience.OutcomeDeadline},
		{"wrapped deadline", true, func(err error) error { return fmt.Errorf("fetch: %w", err) }, resilience.OutcomeDeadline},
		{"joined deadline", true, func(err error) error { return errors.Join(operationErr, err) }, resilience.OutcomeDeadline},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			executor, err := resilience.NewExecutor[int]()
			if err != nil {
				t.Fatalf("new executor: %v", err)
			}
			executor, err = executor.WithTimeline(8)
			if err != nil {
				t.Fatalf("with timeline: %v", err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.deadline {
				ctx, cancel = context.WithTimeout(ctx, time.Millisecond)
				defer cancel()
			}
			var returned error
			result := executor.Execute(ctx, metadataFor(t, "classified", "resource"), func(ctx context.Context, _ resilience.Attempt) (int, error) {
				if !test.deadline {
					cancel()
				}
				<-ctx.Done()
				returned = test.wrap(ctx.Err())
				return 0, returned
			})
			if result.Err != returned || result.Outcome.Kind != test.want { //nolint:errorlint // The original operation error must be preserved by identity.
				t.Fatalf("kind=%s want=%s original preserved=%v", result.Outcome.Kind, test.want, result.Err == returned) //nolint:errorlint // Same identity oracle.
			}
			if len(result.Events) != 5 || result.Events[3].Kind != resilience.EventExecutionCanceled || result.Events[3].Reason != string(test.want) {
				t.Fatalf("events = %+v", result.Events)
			}
		})
	}
}

func TestExecutorClassifiesCanceledHTTPRequestAsCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(started)
		<-request.Context().Done()
	}))
	defer server.Close()
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	executor, err := resilience.NewExecutor[int]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithTimeline(8)
	if err != nil {
		t.Fatalf("with timeline: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var returned error
	result := executor.Execute(ctx, metadataFor(t, "http", "resource"), func(ctx context.Context, _ resilience.Attempt) (int, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, http.NoBody)
		if err != nil {
			return 0, err
		}
		go func() {
			<-started
			cancel()
		}()
		response, err := client.Do(request)
		if response != nil {
			_ = response.Body.Close()
			return response.StatusCode, errors.New("request completed before cancellation")
		}
		returned = err
		return 0, err
	})
	if _, ok := errors.AsType[*url.Error](returned); !ok {
		t.Fatalf("operation error = %T %v, want *url.Error", returned, returned)
	}
	if result.Err != returned || result.Outcome.Kind != resilience.OutcomeCancellation { //nolint:errorlint // The original operation error must be preserved by identity.
		t.Fatalf("kind=%s want=%s original preserved=%v", result.Outcome.Kind, resilience.OutcomeCancellation, result.Err == returned) //nolint:errorlint // Same identity oracle.
	}
	if len(result.Events) != 5 || result.Events[3].Kind != resilience.EventExecutionCanceled || result.Events[3].Reason != string(resilience.OutcomeCancellation) {
		t.Fatalf("events = %+v", result.Events)
	}
}

func TestExecutorKeepsOperationErrorsAsFailuresWhileContextIsLive(t *testing.T) {
	t.Parallel()

	executor, err := resilience.NewExecutor[int]()
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	for _, returned := range []error{errors.New("operation"), fmt.Errorf("fetch: %w", context.Canceled), errors.Join(errors.New("operation"), context.DeadlineExceeded)} {
		result := executor.Execute(context.Background(), metadataFor(t, "live", "resource"), func(context.Context, resilience.Attempt) (int, error) {
			return 0, returned
		})
		if result.Err != returned || result.Outcome.Kind != resilience.OutcomeOperationFailure { //nolint:errorlint // The original operation error must be preserved by identity.
			t.Fatalf("kind=%s want=%s", result.Outcome.Kind, resilience.OutcomeOperationFailure)
		}
	}
}

type shortAttemptDeadlinePolicy struct {
	timeout  time.Duration
	received *resilience.OutcomeKind
}

func (shortAttemptDeadlinePolicy) Descriptor() resilience.PolicyDescriptor {
	return resilience.PolicyDescriptor{ID: "short-attempt", Scope: resilience.ScopeAttempt}
}

func (policy shortAttemptDeadlinePolicy) Wrap(next resilience.Stage[int]) resilience.Stage[int] {
	return func(ctx context.Context, execution resilience.Execution, operation resilience.Operation[int]) resilience.Result[int] {
		attemptCtx, cancel := context.WithTimeout(ctx, policy.timeout)
		defer cancel()
		result := next(attemptCtx, execution, operation)
		*policy.received = result.Outcome.Kind
		return result
	}
}

func TestExecutorClassifiesFromAttemptContextNotTotalContext(t *testing.T) {
	t.Parallel()

	var received resilience.OutcomeKind
	executor, err := resilience.NewExecutor[int](shortAttemptDeadlinePolicy{timeout: time.Millisecond, received: &received})
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	executor, err = executor.WithTimeline(16)
	if err != nil {
		t.Fatalf("with timeline: %v", err)
	}
	total := t.Context()
	var returned error
	result := executor.Execute(total, metadataFor(t, "attempt-deadline", "resource"), func(ctx context.Context, _ resilience.Attempt) (int, error) {
		select {
		case <-ctx.Done():
			returned = fmt.Errorf("fetch: %w", ctx.Err())
		case <-time.After(2 * time.Second):
			returned = errors.New("attempt context did not end")
		}
		return 0, returned
	})
	if total.Err() != nil {
		t.Fatalf("total context ended: %v", total.Err())
	}
	if received != resilience.OutcomeDeadline {
		t.Fatalf("policy received kind = %s, want %s", received, resilience.OutcomeDeadline)
	}
	if result.Err != returned || result.Outcome.Kind != resilience.OutcomeDeadline { //nolint:errorlint // The original operation error must be preserved by identity.
		t.Fatalf("result kind = %s, original preserved = %v", result.Outcome.Kind, result.Err == returned) //nolint:errorlint // Same identity oracle.
	}
	var attemptCompleted *resilience.Event
	for index := range result.Events {
		if result.Events[index].Kind == resilience.EventAttemptCompleted {
			attemptCompleted = &result.Events[index]
		}
	}
	if attemptCompleted == nil || attemptCompleted.Reason != string(resilience.OutcomeDeadline) {
		t.Fatalf("attempt completed event = %+v in %+v", attemptCompleted, result.Events)
	}
}

func TestExecutorHonorsPolicyProposedAttemptDeadline(t *testing.T) {
	t.Parallel()

	var received resilience.OutcomeKind
	executor, err := resilience.NewExecutor[int](shortAttemptDeadlinePolicy{timeout: 10 * time.Millisecond, received: &received})
	if err != nil {
		t.Fatalf("new executor: %v", err)
	}
	errAttemptNotBounded := errors.New("attempt context did not end")
	result := executor.Execute(t.Context(), metadataFor(t, "proposed-deadline", "resource"), func(ctx context.Context, _ resilience.Attempt) (int, error) {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(2 * time.Second):
			return 0, errAttemptNotBounded
		}
	})
	if errors.Is(result.Err, errAttemptNotBounded) {
		t.Fatal("the operation did not receive the policy-proposed attempt deadline")
	}
	if !errors.Is(result.Err, context.DeadlineExceeded) || result.Outcome.Kind != resilience.OutcomeDeadline || received != resilience.OutcomeDeadline {
		t.Fatalf("result = %+v, policy received %s", result, received)
	}
}
