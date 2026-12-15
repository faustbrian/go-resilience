package resilience

import (
	"context"
	"reflect"
	"slices"
	"time"
)

// MaxPolicies bounds composition-time work and retained policy metadata.
const MaxPolicies = 64

// PolicyID is a bounded stable policy identity used by errors and diagnostics.
type PolicyID string

// PolicyDescriptor makes ordering and execution scope inspectable.
type PolicyDescriptor struct {
	// ID is nonempty printable UTF-8, at most MaxIdentityLength bytes.
	ID PolicyID
	// Scope controls valid outer-to-inner order, not automatic repetition.
	Scope Scope
	// Repeatable allows duplicate IDs only when every descriptor agrees on scope
	// and repeatability. It does not cause the executor to retry work.
	Repeatable bool
}

// Operation is caller-owned synchronous work for one physical attempt. It must
// cooperate with context cancellation; the executor cannot preempt it. Values,
// errors and panics retain caller ownership, including their diagnostic safety.
type Operation[T any] func(context.Context, Attempt) (T, error)

// Stage is the explicit policy composition boundary. A policy may invoke its
// next stage zero or more times and must supply valid attempt lineage and a
// consistent Result. Policies, not scope labels, implement repetition.
type Stage[T any] func(context.Context, Execution, Operation[T]) Result[T]

// Policy wraps the next stage without hidden registration or discovery.
type Policy[T any] interface {
	// Descriptor supplies construction-time identity, scope and repeatability.
	// NewExecutor calls it once per policy and turns panics into configuration errors.
	Descriptor() PolicyDescriptor
	// Wrap returns a nonnil stage around next. It is called during construction;
	// the returned stage and captured state must support the caller's concurrency.
	// Descriptor/Wrap panics are caught, but execution-stage panics propagate.
	Wrap(Stage[T]) Stage[T]
}

// Clock supplies attempt, event and budget timestamps. Callers own its state;
// concurrent use requires a concurrency-safe implementation. For predictable
// rolling windows and expiry, budget time should not move backward.
type Clock interface {
	// Now returns the current time; attempt creation requires a nonzero value.
	// Budget calls occur outside its accounting lock, so reentry is possible but
	// must terminate. Blocking or panicking clocks are not isolated.
	Now() time.Time
}

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

// Execution is call metadata passed by value through policy stages. Use
// WithAttempt to derive a copy; copies share their internal event recorder and
// caller-total context. Constructed literals do not have those internal owners.
type Execution struct {
	// Metadata identifies the logical execution and must match an attached scope.
	Metadata Metadata
	// Attempt identifies the physical work carried by this stage invocation.
	Attempt  Attempt
	recorder *recorder
	total    context.Context
}

// WithAttempt returns a copy with structurally valid attempt metadata, preserving
// the logical metadata, recorder and total context. It does not allocate ordinals
// or admit work; original as well as additional attempt shapes are accepted.
func (execution Execution) WithAttempt(attempt Attempt) (Execution, error) {
	if _, err := NewAttempt(attempt.Ordinal, attempt.Origin, attempt.ParentOrdinal, attempt.StartedAt); err != nil {
		return Execution{}, err
	}
	execution.Attempt = attempt
	return execution, nil
}

// Emit records diagnostic metadata when a recorder exists; otherwise it is a
// no-op. Kind, policy and reason are sanitized to MaxIdentityLength bytes of
// printable UTF-8. Events beyond the retained capacity are dropped. Emit does not
// call the observer; execution delivers the retained timeline after it settles.
func (execution Execution) Emit(kind EventKind, policy PolicyID, reason string) {
	if execution.recorder == nil {
		return
	}
	kind = EventKind(bounded(string(kind)))
	reason = bounded(reason)
	policy = PolicyID(bounded(string(policy)))
	execution.recorder.emit(Event{Kind: kind, Policy: policy, Reason: reason, LogicalID: execution.Metadata.logicalID, Attempt: execution.Attempt})
}

// Executor is a reusable policy composition constructed by NewExecutor; its
// zero value is not ready to execute. Configuration methods return copies, but
// those copies share policy stages, clocks and observers. Concurrent Execute
// calls require these caller-provided collaborators to be concurrency-safe.
type Executor[T any] struct {
	policies  []PolicyDescriptor
	stage     Stage[T]
	clock     Clock
	observer  Observer
	maxEvents int
}

// NewExecutor composes up to MaxPolicies policies in outer-to-inner order.
// Logical scopes must precede attempt scopes; duplicate IDs require identical
// scope and explicit repeatability. Nil policies/stages and Descriptor or Wrap
// panics return errors wrapping ErrInvalidComposition. No policies yields a
// plain executor. Policies are wrapped once, not cloned or independently owned.
func NewExecutor[T any](policies ...Policy[T]) (Executor[T], error) {
	if len(policies) > MaxPolicies {
		return Executor[T]{}, invalid(ErrInvalidComposition, "policies", "exceeds maximum count")
	}
	descriptors := make([]PolicyDescriptor, 0, len(policies))
	seen := make(map[PolicyID]PolicyDescriptor, len(policies))
	attemptScopeSeen := false
	for _, policy := range policies {
		if nilInterface(policy) {
			return Executor[T]{}, invalid(ErrInvalidComposition, "policy", "must not be nil")
		}
		descriptor, err := describePolicy(policy)
		if err != nil {
			return Executor[T]{}, err
		}
		if descriptor.ID == "" {
			return Executor[T]{}, invalid(ErrInvalidComposition, "policy_id", "must be bounded printable text")
		}
		if PolicyID(bounded(string(descriptor.ID))) != descriptor.ID {
			return Executor[T]{}, invalid(ErrInvalidComposition, "policy_id", "must be bounded and non-empty")
		}
		if descriptor.Scope != ScopeLogical && descriptor.Scope != ScopeAttempt {
			return Executor[T]{}, invalid(ErrInvalidComposition, "policy_scope", "is unknown")
		}
		if descriptor.Scope == ScopeAttempt {
			attemptScopeSeen = true
		} else if attemptScopeSeen {
			return Executor[T]{}, invalid(ErrInvalidComposition, "policy_scope", "logical policies must wrap attempt policies")
		}
		if previous, exists := seen[descriptor.ID]; exists && (!previous.Repeatable || !descriptor.Repeatable || previous.Scope != descriptor.Scope) {
			return Executor[T]{}, invalid(ErrInvalidComposition, "policy", "duplicate policies are incompatible")
		}
		seen[descriptor.ID] = descriptor
		descriptors = append(descriptors, descriptor)
	}

	stage := Stage[T](terminalStage[T])
	for _, policy := range slices.Backward(policies) {
		wrapped, err := wrapPolicy(policy, stage)
		if err != nil {
			return Executor[T]{}, err
		}
		stage = wrapped
	}
	return Executor[T]{policies: descriptors, stage: stage, clock: systemClock{}}, nil
}

func describePolicy[T any](policy Policy[T]) (descriptor PolicyDescriptor, err error) {
	defer func() {
		if recover() != nil {
			descriptor = PolicyDescriptor{}
			err = invalid(ErrInvalidComposition, "policy", "panicked while describing itself")
		}
	}()
	return policy.Descriptor(), nil
}

func wrapPolicy[T any](policy Policy[T], next Stage[T]) (wrapped Stage[T], err error) {
	defer func() {
		if recover() != nil {
			wrapped = nil
			err = invalid(ErrInvalidComposition, "policy", "panicked during composition")
		}
	}()
	wrapped = policy.Wrap(next)
	if nilInterface(wrapped) {
		return nil, invalid(ErrInvalidComposition, "policy", "returned a nil stage")
	}
	return wrapped, nil
}

func nilInterface(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	case reflect.Invalid, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128,
		reflect.Array, reflect.String, reflect.Struct, reflect.UnsafePointer:
	}
	return false
}

// WithObserver returns a copy retaining and delivering at most maxEvents events
// per call, with maxEvents in [1, 1024] and a nonnil observer. Delivery runs
// synchronously after the result and built-in attempt accounting settle, outside
// internal locks. Observer panics are recovered; blocking delays Execute return.
// Early input validation or already-canceled calls do not produce a timeline.
func (executor Executor[T]) WithObserver(observer Observer, maxEvents int) (Executor[T], error) {
	if nilInterface(observer) {
		return Executor[T]{}, invalid(ErrInvalidComposition, "observer", "must not be nil")
	}
	if maxEvents < 1 {
		return Executor[T]{}, invalid(ErrInvalidComposition, "max_events", "must be between 1 and 1024")
	}
	if maxEvents > 1024 {
		return Executor[T]{}, invalid(ErrInvalidComposition, "max_events", "must be between 1 and 1024")
	}
	executor.observer = observer
	executor.maxEvents = maxEvents
	return executor, nil
}

// WithTimeline returns a copy retaining the first maxEvents events per call,
// where maxEvents is in [1, 1024]. It keeps any installed observer and changes
// its delivery bound too; it does not create one. The default retains no events.
func (executor Executor[T]) WithTimeline(maxEvents int) (Executor[T], error) {
	if maxEvents < 1 {
		return Executor[T]{}, invalid(ErrInvalidComposition, "max_events", "must be between 1 and 1024")
	}
	if maxEvents > 1024 {
		return Executor[T]{}, invalid(ErrInvalidComposition, "max_events", "must be between 1 and 1024")
	}
	executor.maxEvents = maxEvents
	return executor, nil
}

// WithClock returns a copy borrowing a nonnil clock for attempts and events.
// It does not replace the separately configured BudgetConfig.Clock.
func (executor Executor[T]) WithClock(clock Clock) (Executor[T], error) {
	if nilInterface(clock) {
		return Executor[T]{}, invalid(ErrInvalidComposition, "clock", "must not be nil")
	}
	executor.clock = clock
	return executor, nil
}

// Policies returns a caller-owned copy in outer-to-inner order.
func (executor Executor[T]) Policies() []PolicyDescriptor {
	return append([]PolicyDescriptor(nil), executor.policies...)
}

// Execute invokes work synchronously through the composed stages. Nil context,
// invalid metadata, nil operation or invalid policy results yield policy failures.
// An already-canceled context returns without invoking work. The terminal stage
// constrains a policy-proposed context to the caller's total deadline/cancellation,
// but does not force uncooperative work to return or replace a late success.
// An operation error returned after the attempt context ended is classified as
// cancellation or deadline from that context's Err value; Result.Err remains the
// operation's original error.
//
// A scope attached to the terminal context must match metadata; each such
// invocation acquires and completes its own permit, including on panic. Policies
// must preserve budget context attachment: constraining total cancellation does
// not restore dropped context values. Execute never closes the scope.
// It propagates operation and stage panics after recording retained completion
// events and notifying observers. Callers own recovery and scope cleanup.
func (executor Executor[T]) Execute(ctx context.Context, metadata Metadata, operation Operation[T]) (result Result[T]) {
	var zero T
	if ctx == nil {
		return configurationFailure[T](invalid(ErrInvalidMetadata, "context", "must not be nil"))
	}
	if err := metadata.validate(); err != nil {
		return configurationFailure[T](err)
	}
	if operation == nil {
		return configurationFailure[T](ErrNilOperation)
	}
	if err := ctx.Err(); err != nil {
		return resultFrom(zero, err, Attempt{})
	}
	attempt, err := NewAttempt(1, OriginOriginal, 0, executor.clock.Now())
	if err != nil {
		return configurationFailure[T](err)
	}
	var callRecorder *recorder
	if executor.maxEvents != 0 || executor.observer != nil {
		callRecorder = &recorder{max: executor.maxEvents, clock: executor.clock, observer: executor.observer}
	}
	execution := Execution{Metadata: metadata, Attempt: attempt, recorder: callRecorder, total: ctx}
	execution.Emit(EventExecutionStarted, "", "")
	defer func() {
		recovered := recover()
		if recovered != nil {
			execution.Emit(EventExecutionCompleted, "", "panic")
		} else {
			if result.Outcome.Kind == OutcomeCancellation || result.Outcome.Kind == OutcomeDeadline {
				execution.Emit(EventExecutionCanceled, "", string(result.Outcome.Kind))
			}
			execution.Emit(EventExecutionCompleted, "", string(result.Outcome.Kind))
		}
		if callRecorder != nil {
			result.Events = callRecorder.snapshot()
			callRecorder.notify(result.Events)
		}
		if recovered != nil {
			panic(recovered)
		}
	}()
	result = normalizeResult(executor.stage(ctx, execution, operation), execution.Attempt)
	return result
}

func configurationFailure[T any](err error) Result[T] {
	return Result[T]{Err: err, Outcome: Outcome{Kind: OutcomePolicyFailure}}
}

func normalizeResult[T any](result Result[T], fallback Attempt) Result[T] {
	validKind := false
	switch result.Outcome.Kind {
	case OutcomeSuccess:
		validKind = result.Err == nil
	case OutcomeOperationFailure, OutcomeLocalRejection, OutcomeCancellation, OutcomeDeadline, OutcomeIgnored, OutcomePolicyFailure:
		validKind = result.Err != nil
	}
	if _, err := NewAttempt(result.Outcome.Attempt.Ordinal, result.Outcome.Attempt.Origin, result.Outcome.Attempt.ParentOrdinal, result.Outcome.Attempt.StartedAt); err != nil {
		validKind = false
	}
	if validKind {
		return result
	}
	return PolicyFailure[T](fallback, "executor", "invalid_result", ErrPolicyFailure)
}

func terminalStage[T any](ctx context.Context, execution Execution, operation Operation[T]) (result Result[T]) {
	ctx, releaseContext := constrainContext(execution.total, ctx)
	defer releaseContext()
	execution.Emit(EventAttemptStarted, "", "")
	defer func() {
		if recovered := recover(); recovered != nil {
			execution.Emit(EventAttemptCompleted, "", "panic")
			panic(recovered)
		}
		execution.Emit(EventAttemptCompleted, "", string(result.Outcome.Kind))
	}()
	if scope, ok := BudgetScopeFromContext(ctx); ok {
		if !scope.Matches(execution.Metadata) {
			return Result[T]{Err: ErrBudgetScopeMismatch, Outcome: Outcome{Kind: OutcomeLocalRejection, Attempt: execution.Attempt}}
		}
		state, _ := ctx.Value(budgetContextKey{}).(*budgetExecutionState)
		attemptCtx, _, permit, err := admitKnownAttempt(ctx, state, execution.Attempt)
		if err != nil {
			var zero T
			execution.Emit(EventWorkRejected, "", string(RejectionReasonOf(err)))
			return Result[T]{Value: zero, Err: err, Outcome: Outcome{Kind: OutcomeLocalRejection, Attempt: execution.Attempt}}
		}
		ctx = attemptCtx
		execution.Emit(EventWorkAdmitted, "", "")
		defer func() { _ = permit.Complete() }()
	}
	value, err := operation(ctx, execution.Attempt)
	result = resultFrom(value, err, execution.Attempt)
	if result.Outcome.Kind == OutcomeOperationFailure {
		// A failure returned after the attempt context ended is classified from
		// that context's own error, so caller error methods are never invoked.
		if kind := errorKind(ctx.Err()); kind == OutcomeCancellation || kind == OutcomeDeadline {
			result.Outcome.Kind = kind
		}
	}
	return result
}

func constrainContext(total, proposed context.Context) (context.Context, func()) {
	if proposed == nil {
		proposed = total
	}
	if proposed == total {
		return total, func() {}
	}
	manualContext, cancelManual := context.WithCancel(proposed)
	var boundedContext context.Context
	boundedContext = manualContext
	cancelDeadline := func() {}
	if deadline, ok := total.Deadline(); ok {
		boundedContext, cancelDeadline = context.WithDeadline(manualContext, deadline)
	}
	stop := context.AfterFunc(total, func() {
		if total.Err() != context.DeadlineExceeded {
			cancelManual()
		}
	})
	if total.Err() == context.Canceled {
		cancelManual()
	}
	return boundedContext, func() {
		stop()
		cancelDeadline()
		cancelManual()
	}
}
