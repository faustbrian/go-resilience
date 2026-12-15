# resilience

[![CI](https://github.com/faustbrian/go-resilience/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/faustbrian/go-resilience/actions/workflows/ci.yml)
[![CodeQL](https://img.shields.io/badge/CodeQL-required-blue)](https://github.com/faustbrian/go-resilience/actions/workflows/ci.yml)
[![Coverage](https://img.shields.io/badge/coverage-risk_selected-blue)](CONTRIBUTING.md#verification)
[![Mutation](https://img.shields.io/badge/mutation-optional_local%2Fselected_scheduled-blue)](CONTRIBUTING.md#verification)
[![Documentation](https://img.shields.io/badge/docs-checked_in_CI-blue)](docs/)
[![Go Reference](https://pkg.go.dev/badge/github.com/faustbrian/go-resilience/v2.svg)](https://pkg.go.dev/github.com/faustbrian/go-resilience/v2)
[![Release](https://img.shields.io/github/v/release/faustbrian/go-resilience?sort=semver)](https://github.com/faustbrian/go-resilience/releases)
[![Go](https://img.shields.io/badge/go-1.27.0-00ADD8?logo=go)](https://go.dev/)
[![License](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

`resilience` is a small composition foundation for focused resilience
libraries. It provides deterministic generic policy composition,
typed outcomes, caller-owned total deadlines, bounded observation, and one
process-local work budget shared by retry and hedge. It does not hide a default
policy stack or implement focused resilience algorithms.

For the common construction, ownership, lifecycle, and package-selection
vocabulary, see the versioned
[Golib ecosystem index](https://github.com/faustbrian/go-library-tools/blob/v1.4.0/docs/ecosystem/README.md)
and its [Resilience family](https://github.com/faustbrian/go-library-tools/blob/v1.4.0/docs/ecosystem/design-language.md#package-families-and-selection).

The supported stable major is v2; see the
[published releases](https://github.com/faustbrian/go-resilience/releases).
Source changes alone do not establish consumer adoption. Historical v1
remains an immutable, unsupported, distinct module identity. The
module requires Go 1.27.0 or newer, without sibling `replace` directives.

## Install

Install the supported published major:

```sh
go get github.com/faustbrian/go-resilience/v2@v2.0.1
```

Shared-budget compositions require compatible focused executors: published
Retry v2.1.0 (`github.com/faustbrian/go-retry/v2`) and Hedge v1.1.0
(`github.com/faustbrian/go-hedge`) consume v2 scopes. Changing only the
Resilience import does not migrate a v1-bound executor.

## Package map

- [`github.com/faustbrian/go-resilience/v2`](https://pkg.go.dev/github.com/faustbrian/go-resilience/v2)
  owns policy composition, outcomes, observation, and work budgets. Historical
  v1 remains available at the module path without a major-version suffix
  but is unsupported.

The repository has no nested modules or public subpackages. Focused algorithms
such as retry, hedge, circuit breaking, and concurrency limiting remain in
their independently versioned Golib repositories.

## Quick start

```go
metadata, err := resilience.NewMetadata(
    requestID,
    "app.search_postal_codes",
    "postal:FI",
)
if err != nil {
    return err
}

executor, err := resilience.NewExecutor[Response](
    retryPolicy,   // logical scope
    breakerPolicy, // attempt scope
    bulkheadPolicy,
)
if err != nil {
    return err
}

result := executor.Execute(ctx, metadata,
    func(ctx context.Context, attempt resilience.Attempt) (Response, error) {
        return client.Search(ctx, request)
    },
)
return result.Err
```

Policies are supplied outer-to-inner. All logical policies must precede all
attempt policies. This makes retries or hedges invoke the complete attempt
stack for every physical attempt instead of accidentally applying an
attempt-scoped policy only once.

## Shared work budget

Retry and hedge must use the same `WorkBudgetScope` for a logical call:

The following budget configuration targets the published v2 API.
Historical v1 does not provide `MaxScopes`; v1-bound focused executors also
require a compatible upgrade before accepting a v2 scope.

```go
budget, err := resilience.NewBudget(resilience.BudgetConfig{
    MaxResources:                 1_024,
    MaxScopes:                    8_192,
    MaxAdditionalPerExecution:    2,
    MaxConcurrentAdditional:      100,
    MaxAdditionalPerWindow:       1_000,
    AdditionalWindow:             time.Minute,
    PermitTTL:                    30 * time.Second,
    Clock:                        clock,
})
if err != nil {
    return err
}
scope, budgetContext, err := budget.Start(ctx, metadata)
if err != nil {
    return err
}
defer func() {
    if closeErr := scope.Close(); closeErr != nil {
        log.Printf("close resilience budget: %v", closeErr)
    }
}()

result := executor.Execute(budgetContext, metadata, operation)
return result.Err
```

The deferred close is required even when execution panics; replace the example
logging with the application's cleanup-error reporting policy.

The terminal stage admits every physical attempt centrally. Original work is
recorded once; retry and hedge attempts draw from the same per-execution,
concurrent, and rolling-window limits. A policy cannot classify budget denial
as downstream failure because it receives `OutcomeLocalRejection` and an error
matching `ErrBudgetRejected`.

Focused executors that do not run through `Executor` use `AdmitAttempt` before
starting physical work. It allocates a unique ordinal across nested retry and
hedge policies, validates parent lineage, admits the work, and returns a context
carrying the current attempt. `AttemptFromContext` lets an inner policy reuse
that current attempt instead of accounting for it twice.

The built-in budget is process-local. `N` additional permits on each of `R`
pods allow up to `N * R` concurrent additional attempts. Use a separate,
explicit distributed implementation of `WorkBudget` only when cluster-wide
coordination is actually required.

## Cancellation and ownership

An `Executor` is immutable, reusable, and starts no goroutines. A `Budget` owns
synchronized process-local accounting but no background work; the caller owns
each logical `BudgetScope` and must close it when that logical operation stops
admitting attempts. Policies, observers, clocks, and custom budget
implementations are borrowed and must remain concurrency-safe for their use.

The caller context is the total execution boundary. Policies may pass a
shorter child context but cannot extend or detach from the caller deadline.
The executor does not race operations against timers and does not create a
goroutine to invoke synchronous work. If an operation ignores cancellation,
the call remains blocked until that operation returns and a successful return
is reported honestly.

Operation panics release acquired work permits, emit terminal observer events,
and preserve the original panic. Observer panics are recovered after state
changes. Bounded observer events are delivered synchronously after the outcome
and accounting settle, outside policy locks. A slow observer delays return to
the caller but cannot consume the operation deadline or change its result.

## Outcomes

The common taxonomy is:

- `OutcomeSuccess`;
- `OutcomeOperationFailure`;
- `OutcomeLocalRejection`;
- `OutcomeCancellation`;
- `OutcomeDeadline`;
- `OutcomeIgnored`;
- `OutcomePolicyFailure`.

Constructors preserve typed values and causes. Errors remain usable through
`errors.Is` and `errors.As`; error strings contain only bounded policy, stage,
and reason identifiers.

V2 classifies only direct context sentinels and direct budget rejection values.
It never invokes arbitrary `Is` or `As` methods while determining an outcome.
An operation error returned after the attempt context ended is classified as
cancellation or deadline from that context's own `Err` value.

## Diagnostics

Plain execution retains no timeline and currently has a zero-allocation fast
path. Enable bounded events explicitly with `WithTimeline` or `WithObserver`.
Events never retain operation values, arbitrary errors, context values, URLs,
credentials, tenant IDs, or caller-provided maps.

## Documentation

- [Contributor verification](CONTRIBUTING.md#verification)
- [API reference](docs/api.md)
- [Composition and timing](docs/composition.md)
- [Budget accounting](docs/budgets.md)
- [Design and ownership](docs/design.md)
- [Errors and observation](docs/errors.md)
- [Kubernetes semantics](docs/kubernetes.md)
- [Operations and security](docs/operations.md)
- [Migration](docs/migration.md)
- [Performance](docs/performance.md)
- [FAQ](docs/faq.md)
- [Support](SUPPORT.md)
- [Security policy and reporting guidance](SECURITY.md)
- [Compatibility policy](COMPATIBILITY.md)
- [Release history](CHANGELOG.md)

## Documentation navigation

[Complete documentation map](docs/README.md#complete-documentation-map) · [Current source package map](docs/package-map.md)

Use the [versioned ecosystem entry](https://github.com/faustbrian/go-library-tools/blob/v1.4.0/docs/ecosystem/README.md) for package
selection. The [frozen compatibility cohort](https://github.com/faustbrian/go-library-tools/blob/v1.8.4/docs/ecosystem/compatibility-sets.md)
is separate from current package releases and unpublished source changes.
Adopting them does not silently update that cohort.
