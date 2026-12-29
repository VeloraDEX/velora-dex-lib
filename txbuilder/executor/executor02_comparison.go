package executor

import (
	"fmt"
	"strings"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

// Executor02BytecodeComparison is what the two Executor02 encoders produced
// for the same input. Only executor bytecode is compared: everything around
// it in the transaction is built once, from whichever bytecode is served.
type Executor02BytecodeComparison struct {
	// Input is what both encoders were given: enough to reproduce a mismatch.
	Input resolved.ExecutorBytecodeBuildInput

	Legacy    resolved.HexBytes
	LegacyErr error

	MultiRoute    resolved.HexBytes
	MultiRouteErr error
}

// Match reports whether the encoders agree: the same bytecode, or the same
// refusal to encode the input.
func (comparison Executor02BytecodeComparison) Match() bool {
	if comparison.LegacyErr != nil || comparison.MultiRouteErr != nil {
		return comparison.LegacyErr != nil &&
			comparison.MultiRouteErr != nil &&
			comparison.LegacyErr.Error() == comparison.MultiRouteErr.Error()
	}
	return strings.EqualFold(string(comparison.Legacy), string(comparison.MultiRoute))
}

// Executor02ComparisonOptions configures the comparison a Factory runs.
type Executor02ComparisonOptions struct {
	// ShouldCompare decides, per build, whether to spend the second encoding:
	// a sampling rate, a feature flag, a kill switch. Nil compares every
	// build.
	ShouldCompare func(input resolved.ExecutorBytecodeBuildInput) bool

	// OnComparison receives the outcome. It runs on the goroutine of the
	// build, before the build returns, so anything slow belongs on a
	// goroutine of its own. A panic in it is swallowed: reporting must not
	// be able to fail a build.
	OnComparison func(comparison Executor02BytecodeComparison)
}

// CompareExecutor02Bytecode encodes the input with both Executor02 encoders.
// The input must not have merged swaps: only one of the encoders knows them.
func CompareExecutor02Bytecode(
	context resolved.EncodingContext,
	input resolved.ExecutorBytecodeBuildInput,
) Executor02BytecodeComparison {
	comparison := Executor02BytecodeComparison{Input: input}
	comparison.Legacy, comparison.LegacyErr = buildBytecodeSafely(NewExecutor02Builder(context), input)
	comparison.MultiRoute, comparison.MultiRouteErr = buildBytecodeSafely(
		NewExecutor02MultiRouteBuilder(context),
		input,
	)
	return comparison
}

// buildBytecodeSafely turns a panic of the builder into an error.
func buildBytecodeSafely(
	builder resolved.ExecutorBytecodeBuilder,
	input resolved.ExecutorBytecodeBuildInput,
) (bytecode resolved.HexBytes, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			bytecode = ""
			err = fmt.Errorf("executor bytecode builder panicked: %v", recovered)
		}
	}()
	return builder.BuildBytecode(input)
}

// executor02Router picks the Executor02 encoder for a build.
type executor02Router struct {
	legacy          Executor02Builder
	multiRoute      Executor02MultiRouteBuilder
	serveMultiRoute bool
	comparison      *Executor02ComparisonOptions
}

func (router executor02Router) BuildBytecode(input resolved.ExecutorBytecodeBuildInput) (resolved.HexBytes, error) {
	// Merged swaps exist only in the multi-route encoding: there is nothing
	// to choose and nothing to compare against.
	if resolved.HasMergedSwaps(input.RoutePlan) {
		return router.multiRoute.BuildBytecode(input)
	}

	if !router.shouldCompare(input) {
		if router.serveMultiRoute {
			return router.multiRoute.BuildBytecode(input)
		}
		return router.legacy.BuildBytecode(input)
	}

	// The served encoder runs as it would without the comparison: its errors,
	// and its panics, are the caller's. Only the shadow one is contained.
	comparison := Executor02BytecodeComparison{Input: input}
	var bytecode resolved.HexBytes
	var err error
	if router.serveMultiRoute {
		bytecode, err = router.multiRoute.BuildBytecode(input)
		comparison.MultiRoute, comparison.MultiRouteErr = bytecode, err
		comparison.Legacy, comparison.LegacyErr = buildBytecodeSafely(router.legacy, input)
	} else {
		bytecode, err = router.legacy.BuildBytecode(input)
		comparison.Legacy, comparison.LegacyErr = bytecode, err
		comparison.MultiRoute, comparison.MultiRouteErr = buildBytecodeSafely(router.multiRoute, input)
	}

	router.report(comparison)
	return bytecode, err
}

func (router executor02Router) shouldCompare(input resolved.ExecutorBytecodeBuildInput) bool {
	if router.comparison == nil || router.comparison.OnComparison == nil {
		return false
	}
	if router.comparison.ShouldCompare == nil {
		return true
	}

	should := false
	func() {
		defer func() { _ = recover() }()
		should = router.comparison.ShouldCompare(input)
	}()
	return should
}

func (router executor02Router) report(comparison Executor02BytecodeComparison) {
	defer func() { _ = recover() }()
	router.comparison.OnComparison(comparison)
}
