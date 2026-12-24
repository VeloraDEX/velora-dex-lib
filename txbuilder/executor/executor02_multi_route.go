package executor

import (
	"fmt"
	"math"
	"strings"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

// Executor02MultiRouteBuilder encodes Executor02 bytecode by walking the tree
// resolved.BuildEncodingRoutes produces rather than the route plan itself,
// which is what lets several routes of a megaswap share a swap (multi-route).
//
// A swap is always encoded relative to the sequence it sits in: for a plain
// route that is the whole route, for a multi-route it is the shared head, the
// shared tail or one branch of the fork. The exchange params stay a flat
// slice; every swap carries the indexes of its exchanges in it.
//
// For a route plan without merged swaps the output is byte-identical to
// Executor02Builder, which is kept alongside so the two can be compared on
// live traffic (see Executor02BytecodeComparison).
type Executor02MultiRouteBuilder struct {
	context resolved.EncodingContext
}

func NewExecutor02MultiRouteBuilder(context resolved.EncodingContext) Executor02MultiRouteBuilder {
	return Executor02MultiRouteBuilder{context: context}
}

// sequenceState is the wrap/unwrap bookkeeping of one sequence of swaps. Kept
// per sequence: the swap indexes are positions inside the sequence, and what a
// branch of a fork wraps is of no concern to its siblings.
type sequenceState struct {
	// swapIndex -> a wrap was appended after the swap
	wrapToSwapMap map[int]bool
	// swapIndex -> the swap unwrapped its output
	unwrapToSwapMap map[int]bool
	// exchangeParamIndex -> the exchange wrapped its own input
	wrapToSwapExchangeMap map[int]bool
}

func newSequenceState() sequenceState {
	return sequenceState{
		wrapToSwapMap:         make(map[int]bool),
		unwrapToSwapMap:       make(map[int]bool),
		wrapToSwapExchangeMap: make(map[int]bool),
	}
}

func (state sequenceState) wrapWasAdded() bool {
	return anyBoolValue(state.wrapToSwapMap) || anyBoolValue(state.wrapToSwapExchangeMap)
}

func isSimpleSwapRoute(priceRoute executorRoute) bool {
	return len(priceRoute.BestRoute) == 1 && len(priceRoute.BestRoute[0].Swaps) == 1
}

func isMegaSwapRoute(priceRoute executorRoute) bool {
	return len(priceRoute.BestRoute) > 1
}

func isMultiSwapRoute(priceRoute executorRoute) bool {
	return !isMegaSwapRoute(priceRoute) && len(priceRoute.BestRoute[0].Swaps) > 1
}

// isLastSwapOfPath reports whether nothing in the route consumes the output of
// the swap.
func isLastSwapOfPath(sequence resolved.SwapSequence, swapIndex int) bool {
	return swapIndex == len(sequence.Swaps)-1 && !sequence.FeedsNextSegment
}

func swapExchangeParams(
	encodingSwap resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
) []resolved.DexExchangeBuildParam {
	params := make([]resolved.DexExchangeBuildParam, len(encodingSwap.ExchangeParamIndexes))
	for index, exchangeParamIndex := range encodingSwap.ExchangeParamIndexes {
		params[index] = exchangeParams[exchangeParamIndex]
	}
	return params
}

func (b Executor02MultiRouteBuilder) BuildBytecode(input resolved.ExecutorBytecodeBuildInput) (resolved.HexBytes, error) {
	priceRoute := buildExecutorRoute(input)
	routes, err := resolved.BuildEncodingRoutes(input.RoutePlan)
	if err != nil {
		return "", err
	}
	orderedLegs, err := orderLegs(resolved.RouteExchangesOf(input.RoutePlan, routes), input.ResolvedLegs)
	if err != nil {
		return "", err
	}
	exchangeParams := make([]resolved.DexExchangeBuildParam, len(orderedLegs))
	for index, orderedLeg := range orderedLegs {
		exchangeParams[index] = orderedLeg.ResolvedLeg.ExchangeParam
	}
	if len(exchangeParams) == 0 {
		return "", fmt.Errorf("Executor02 requires at least one exchange param")
	}
	if err := b.validateInput(exchangeParams); err != nil {
		return "", err
	}

	maybeWethCallData := input.WethPlan
	isMegaSwap := isMegaSwapRoute(priceRoute)
	isMultiSwap := isMultiSwapRoute(priceRoute)
	needWrapEth := maybeWethCallData != nil &&
		maybeWethCallData.Deposit != nil &&
		isETHAddress(priceRoute.SrcToken)
	needUnwrapEth := maybeWethCallData != nil &&
		maybeWethCallData.Withdraw != nil &&
		isETHAddress(priceRoute.DestToken)
	needSendNativeEth := isETHAddress(priceRoute.DestToken)
	routeNeedsRootWrapEth := b.doesRouteNeedsRootWrapEth(priceRoute, routes, exchangeParams)
	routeNeedsRootUnwrapEth := b.doesRouteNeedsRootUnwrapEth(priceRoute, routes, exchangeParams)

	flags := b.buildFlags(priceRoute, routes, exchangeParams, maybeWethCallData)

	swapsCalldata := resolved.HexBytes("0x")
	for _, route := range routes {
		routeCallData, err := b.buildSingleRouteCallData(
			priceRoute,
			routes,
			exchangeParams,
			route,
			flags,
			maybeWethCallData,
		)
		if err != nil {
			return "", err
		}
		swapsCalldata, err = concatHex(string(swapsCalldata), string(routeCallData))
		if err != nil {
			return "", err
		}
	}

	if isMegaSwap && (needWrapEth || needUnwrapEth) {
		var lastSwaps []resolved.EncodingSwap
		for _, route := range routes {
			lastSwaps = append(lastSwaps, route.LastSwaps()...)
		}
		rootFlag := dontInsertFromAmountDontCheckBalanceAfterSwap
		if !needWrapEth {
			rootFlag = dontInsertFromAmountCheckSrcTokenBalanceAfterSwap
		}
		swapsCalldata, err = b.buildVerticalBranchingCallData(
			routes,
			exchangeParams,
			lastSwaps[len(lastSwaps)-1],
			swapsCalldata,
			rootFlag,
			true,
		)
		if err != nil {
			return "", err
		}
	}

	if needWrapEth && routeNeedsRootWrapEth {
		depositCallData, err := buildWrapEthCallData(
			b.context.WrappedNativeTokenAddress,
			maybeWethCallData.Deposit.Calldata,
			sendEthEqualToFromAmountDontCheckBalanceAfterSwap,
			0,
		)
		if err != nil {
			return "", err
		}

		// Single-swap routes prefix the deposit with [len(16)][percent*100(16)]
		// so the executor can slice the wrapped amount for partial-wrap splits.
		if !isMegaSwap && !isMultiSwap {
			swap := priceRoute.BestRoute[0].Swaps[0]
			everyExchangeNeedsWrapNative := true
			for _, exchangeParam := range exchangeParams {
				if !exchangeParam.NeedWrapNative.Value {
					everyExchangeNeedsWrapNative = false
					break
				}
			}
			percent := 100.0
			if !everyExchangeNeedsWrapNative {
				percent = 0
				for index, swapExchange := range swap.SwapExchanges {
					if index < len(exchangeParams) && exchangeParams[index].NeedWrapNative.Value {
						percent += swapExchange.Percent
					}
				}
			}

			depositLength, err := hexDataLength(string(depositCallData))
			if err != nil {
				return "", err
			}
			lengthField, err := leftPadUint(depositLength, 16)
			if err != nil {
				return "", err
			}
			percentField, err := leftPadUint(int(math.Round(100*percent)), 16)
			if err != nil {
				return "", err
			}
			prefixed, err := concatHex(lengthField, percentField, string(depositCallData))
			if err != nil {
				return "", err
			}
			depositCallData = prefixed
		}

		swapsCalldata, err = concatHex(string(depositCallData), string(swapsCalldata))
		if err != nil {
			return "", err
		}
	}

	if needUnwrapEth && routeNeedsRootUnwrapEth && (isMultiSwap || isMegaSwap) {
		withdrawCallData, err := buildUnwrapEthCallData(
			b.context.WrappedNativeTokenAddress,
			maybeWethCallData.Withdraw.Calldata,
		)
		if err != nil {
			return "", err
		}
		swapsCalldata, err = concatHex(string(swapsCalldata), string(withdrawCallData))
		if err != nil {
			return "", err
		}
	}

	if needSendNativeEth && routeNeedsRootUnwrapEth && (isMultiSwap || isMegaSwap) {
		finalSpecialFlagCalldata, err := buildFinalSpecialFlagCalldata(b.context)
		if err != nil {
			return "", err
		}
		swapsCalldata, err = concatHex(string(swapsCalldata), string(finalSpecialFlagCalldata))
		if err != nil {
			return "", err
		}
	}

	if ((needWrapEth || needUnwrapEth) && isMegaSwap) || isMultiSwap {
		swapsCalldata, err = b.addMultiSwapMetadata(
			exchangeParams,
			swapsCalldata,
			swapExchange100Percentage,
			routes[0].FirstSwaps()[0],
			notExistingExchangeParamIndex,
			false,
			false,
		)
		if err != nil {
			return "", err
		}
	}

	return buildExecutor01TopLevelBytecode(swapsCalldata)
}

func (b Executor02MultiRouteBuilder) validateInput(
	exchangeParams []resolved.DexExchangeBuildParam,
) error {
	for _, exchangeParam := range exchangeParams {
		if exchangeParam.Spender != nil {
			if exchangeParam.ApproveData == nil &&
				!boolValue(exchangeParam.SkipApproval) {
				return fmt.Errorf("Executor02 spender requires approveData or skipApproval after approval planning")
			}
		}
		if err := validateReturnAmountPosOverride("Executor02", exchangeParam.ReturnAmountPos); err != nil {
			return err
		}
		if err := validateInsertFromAmountPosOverride("Executor02", exchangeParam.InsertFromAmountPos); err != nil {
			return err
		}
		if err := validateSpecialDexFlagOverride("Executor02", exchangeParam.SpecialDexFlag); err != nil {
			return err
		}
	}
	return nil
}

// buildFlags computes the flags of every exchange, indexed like exchangeParams.
func (b Executor02MultiRouteBuilder) buildFlags(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	exchangeParams []resolved.DexExchangeBuildParam,
	maybeWethCallData *resolved.WethPlan,
) executor02Flags {
	isSimpleSwap := isSimpleSwapRoute(priceRoute)

	dexes := make([]flag, len(exchangeParams))
	approves := make([]flag, len(exchangeParams))
	for _, route := range routes {
		for _, sequence := range route.Sequences() {
			for swapIndex, encodingSwap := range sequence.Swaps {
				for swapExchangeIndex, exchangeParamIndex := range encodingSwap.ExchangeParamIndexes {
					var dexFlag, approveFlag flag
					if isSimpleSwap {
						dexFlag, approveFlag = b.buildSimpleSwapFlags(
							encodingSwap.Swap,
							exchangeParams[exchangeParamIndex],
							maybeWethCallData,
						)
					} else {
						dexFlag, approveFlag = b.buildMultiMegaSwapFlags(
							priceRoute,
							sequence,
							swapIndex,
							swapExchangeIndex,
							exchangeParams,
							maybeWethCallData,
						)
					}
					dexes[exchangeParamIndex] = dexFlag
					approves[exchangeParamIndex] = approveFlag
				}
			}
		}
	}

	wrapFlag := insertFromAmountCheckEthBalanceAfterSwap
	if isETHAddress(priceRoute.SrcToken) && maybeWethCallData != nil && maybeWethCallData.Deposit != nil {
		wrapFlag = sendEthEqualToFromAmountDontCheckBalanceAfterSwap
	}
	return executor02Flags{approves: approves, dexes: dexes, wrap: wrapFlag}
}

func (b Executor02MultiRouteBuilder) buildSimpleSwapFlags(
	swap resolved.RoutePlanSwap,
	exchangeParam resolved.DexExchangeBuildParam,
	maybeWethCallData *resolved.WethPlan,
) (flag, flag) {
	isEthSrc := isETHAddress(swap.SrcToken)
	isEthDest := isETHAddress(swap.DestToken)

	isWETHSrc := boolValue(exchangeParam.NeedUnwrapNative) && isWETHAddress(swap.SrcToken, b.context)
	isWETHDest := boolValue(exchangeParam.NeedUnwrapNative) && isWETHAddress(swap.DestToken, b.context)
	isSpecialDex := exchangeParam.SpecialDexFlag != nil &&
		*exchangeParam.SpecialDexFlag != int(specialDexDefault)
	forcePreventInsertFromAmount :=
		boolValue(exchangeParam.SwappedAmountNotPresentInExchangeData) ||
			(isSpecialDex && !boolValue(exchangeParam.SpecialDexSupportsInsertFromAmount))
	needWrap := exchangeParam.NeedWrapNative.Value &&
		isEthSrc &&
		maybeWethCallData != nil &&
		maybeWethCallData.Deposit != nil
	needUnwrap := exchangeParam.NeedWrapNative.Value &&
		isEthDest &&
		maybeWethCallData != nil &&
		maybeWethCallData.Withdraw != nil

	dexFlag := insertFromAmountDontCheckBalanceAfterSwap
	if forcePreventInsertFromAmount {
		dexFlag = dontInsertFromAmountDontCheckBalanceAfterSwap
	}
	approveFlag := dontInsertFromAmountDontCheckBalanceAfterSwap
	if isEthSrc && !needWrap {
		if exchangeParam.DexFuncHasRecipient {
			if boolValue(exchangeParam.SendEthButSupportsInsertFromAmount) {
				dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountDontCheckBalanceAfterSwap
			} else {
				dexFlag = sendEthEqualToFromAmountDontCheckBalanceAfterSwap
			}
		} else if boolValue(exchangeParam.SendEthButSupportsInsertFromAmount) {
			dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountCheckSrcTokenBalanceAfterSwap
		} else {
			dexFlag = sendEthEqualToFromAmountCheckSrcTokenBalanceAfterSwap
		}
	} else if isEthDest && !needUnwrap {
		if forcePreventInsertFromAmount {
			dexFlag = dontInsertFromAmountCheckEthBalanceAfterSwap
		} else {
			dexFlag = insertFromAmountCheckEthBalanceAfterSwap
		}
	} else if !exchangeParam.DexFuncHasRecipient || (isEthDest && needUnwrap) {
		if forcePreventInsertFromAmount {
			dexFlag = dontInsertFromAmountCheckSrcTokenBalanceAfterSwap
		} else {
			dexFlag = insertFromAmountCheckSrcTokenBalanceAfterSwap
		}
	}

	if isWETHSrc {
		// Also insert the runtime fromAmount into the dex calldata when the dex
		// supports it: msg.value is the threaded amount, and split slicing can
		// drift a wei from the quoted amount — dexes that require
		// msg.value == amountIn (e.g. FluidDex) revert on the mismatch otherwise.
		if boolValue(exchangeParam.SendEthButSupportsInsertFromAmount) && !forcePreventInsertFromAmount {
			dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountCheckSrcTokenBalanceAfterSwap
		} else {
			dexFlag = sendEthEqualToFromAmountCheckSrcTokenBalanceAfterSwap
		}
	} else if isWETHDest {
		if forcePreventInsertFromAmount {
			dexFlag = dontInsertFromAmountCheckEthBalanceAfterSwap
		} else {
			dexFlag = insertFromAmountCheckEthBalanceAfterSwap
		}
	}

	return dexFlag, approveFlag
}

func (b Executor02MultiRouteBuilder) buildMultiMegaSwapFlags(
	priceRoute executorRoute,
	sequence resolved.SwapSequence,
	swapIndex int,
	swapExchangeIndex int,
	exchangeParams []resolved.DexExchangeBuildParam,
	maybeWethCallData *resolved.WethPlan,
) (flag, flag) {
	encodingSwap := sequence.Swaps[swapIndex]
	swap := encodingSwap.Swap
	exchangeParamIndex := encodingSwap.ExchangeParamIndexes[swapExchangeIndex]
	exchangeParam := exchangeParams[exchangeParamIndex]

	applyVerticalBranching := b.doesSwapNeedToApplyVerticalBranching(priceRoute, swap)
	isHorizontalSequence := len(sequence.Swaps) > 1
	isFirstSwap := swapIndex == 0
	isLastSwap := !isFirstSwap && swapIndex == len(sequence.Swaps)-1

	isEthSrc := isETHAddress(swap.SrcToken)
	isEthDest := isETHAddress(swap.DestToken)
	isWETHSrc := boolValue(exchangeParam.NeedUnwrapNative) && isWETHAddress(swap.SrcToken, b.context)
	isWETHDest := boolValue(exchangeParam.NeedUnwrapNative) && isWETHAddress(swap.DestToken, b.context)
	isSpecialDex := exchangeParam.SpecialDexFlag != nil &&
		*exchangeParam.SpecialDexFlag != int(specialDexDefault)
	forcePreventInsertFromAmount :=
		boolValue(exchangeParam.SwappedAmountNotPresentInExchangeData) ||
			(isSpecialDex && !boolValue(exchangeParam.SpecialDexSupportsInsertFromAmount))
	needUnwrap := exchangeParam.NeedWrapNative.Value &&
		isEthDest &&
		maybeWethCallData != nil &&
		maybeWethCallData.Withdraw != nil
	needSendEth := isEthSrc && !exchangeParam.NeedWrapNative.Value
	needCheckEthBalance := isEthDest && !exchangeParam.NeedWrapNative.Value
	anyDexOnSwapDoesntNeedWrapNative := b.anyDexOnSwapDoesntNeedWrapNative(encodingSwap, exchangeParams)
	isLastExchangeWithNeedWrapNative := b.isLastExchangeWithNeedWrapNative(
		encodingSwap,
		exchangeParams,
		exchangeParamIndex,
	)

	// The next segment of a multi-route takes its input from what this swap
	// left on the executor, so the swap has to measure it.
	feedsNextSegment := sequence.FeedsNextSegment && swapIndex == len(sequence.Swaps)-1

	forceBalanceOfCheck :=
		(isSpecialDex && isHorizontalSequence && !applyVerticalBranching && !isLastSwap) ||
			!exchangeParam.DexFuncHasRecipient ||
			feedsNextSegment
	needCheckSrcTokenBalanceOf :=
		(needUnwrap &&
			(!applyVerticalBranching ||
				(applyVerticalBranching && anyDexOnSwapDoesntNeedWrapNative)) &&
			(isLastExchangeWithNeedWrapNative || exchangeParam.WethAddress != nil)) ||
			(isHorizontalSequence && !applyVerticalBranching && !isLastSwap)

	dexFlag := insertFromAmountDontCheckBalanceAfterSwap
	approveFlag := dontInsertFromAmountDontCheckBalanceAfterSwap
	if needSendEth {
		preventInsertForSendEth :=
			forcePreventInsertFromAmount ||
				!boolValue(exchangeParam.SendEthButSupportsInsertFromAmount)
		if needCheckSrcTokenBalanceOf || forceBalanceOfCheck {
			if preventInsertForSendEth {
				dexFlag = sendEthEqualToFromAmountCheckSrcTokenBalanceAfterSwap
			} else {
				dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountCheckSrcTokenBalanceAfterSwap
			}
		} else if exchangeParam.DexFuncHasRecipient {
			if preventInsertForSendEth {
				dexFlag = sendEthEqualToFromAmountDontCheckBalanceAfterSwap
			} else {
				dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountDontCheckBalanceAfterSwap
			}
		} else if preventInsertForSendEth {
			dexFlag = sendEthEqualToFromAmountCheckSrcTokenBalanceAfterSwap
		} else {
			dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountCheckSrcTokenBalanceAfterSwap
		}
	} else if needCheckEthBalance {
		if needCheckSrcTokenBalanceOf || forceBalanceOfCheck {
			if forcePreventInsertFromAmount && exchangeParam.DexFuncHasRecipient {
				dexFlag = dontInsertFromAmountCheckEthBalanceAfterSwap
			} else {
				dexFlag = insertFromAmountCheckEthBalanceAfterSwap
			}
		} else if forcePreventInsertFromAmount && exchangeParam.DexFuncHasRecipient {
			dexFlag = dontInsertFromAmountDontCheckBalanceAfterSwap
		} else {
			dexFlag = insertFromAmountDontCheckBalanceAfterSwap
		}
	} else {
		if needCheckSrcTokenBalanceOf || forceBalanceOfCheck {
			if forcePreventInsertFromAmount {
				dexFlag = dontInsertFromAmountCheckSrcTokenBalanceAfterSwap
			} else {
				dexFlag = insertFromAmountCheckSrcTokenBalanceAfterSwap
			}
		} else if forcePreventInsertFromAmount {
			dexFlag = dontInsertFromAmountDontCheckBalanceAfterSwap
		} else {
			dexFlag = insertFromAmountDontCheckBalanceAfterSwap
		}
	}

	if isWETHSrc {
		// Also insert the runtime fromAmount into the dex calldata when the dex
		// supports it: msg.value is the threaded amount, and split slicing can
		// drift a wei from the quoted amount — dexes that require
		// msg.value == amountIn (e.g. FluidDex) revert on the mismatch otherwise.
		if boolValue(exchangeParam.SendEthButSupportsInsertFromAmount) && !forcePreventInsertFromAmount {
			dexFlag = sendEthEqualToFromAmountPlusInsertFromAmountCheckSrcTokenBalanceAfterSwap
		} else {
			dexFlag = sendEthEqualToFromAmountCheckSrcTokenBalanceAfterSwap
		}
	} else if isWETHDest {
		if forcePreventInsertFromAmount {
			dexFlag = dontInsertFromAmountCheckEthBalanceAfterSwap
		} else {
			dexFlag = insertFromAmountCheckEthBalanceAfterSwap
		}
	}

	return dexFlag, approveFlag
}

func (b Executor02MultiRouteBuilder) buildDexCallData(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	encodingSwap resolved.EncodingSwap,
	swapExchangeIndex int,
	exchangeParams []resolved.DexExchangeBuildParam,
	exchangeParamIndex int,
	dexFlag flag,
	carryDestToken bool,
) (resolved.HexBytes, error) {
	swap := encodingSwap.Swap
	swapExchange := swap.SwapExchanges[swapExchangeIndex]
	exchangeParam := exchangeParams[exchangeParamIndex]
	exchangeData := resolved.HexBytes(lowerHex(string(exchangeParam.ExchangeData)))
	routeNeedsRootUnwrapEth := b.doesRouteNeedsRootUnwrapEth(priceRoute, routes, exchangeParams)
	needUnwrap := b.isLastExchangeWithNeedWrapNative(
		encodingSwap,
		exchangeParams,
		exchangeParamIndex,
	) || exchangeParam.WethAddress != nil
	needUnwrapAfterLastSwapInRoute :=
		needUnwrap &&
			isETHAddress(swap.DestToken) &&
			b.anyDexOnSwapDoesntNeedWrapNative(encodingSwap, exchangeParams)

	returnAmountPos := defaultReturnAmountPos
	if exchangeParam.ReturnAmountPos != nil &&
		!routeNeedsRootUnwrapEth &&
		!needUnwrapAfterLastSwapInRoute {
		returnAmountPos = *exchangeParam.ReturnAmountPos
	}

	applyVerticalBranching := b.doesSwapNeedToApplyVerticalBranching(priceRoute, swap)
	// Executor flags pack balance-check behavior in flag%3 and amount insertion
	// behavior in flag%4. Keep this arithmetic aligned with TS Executor02.
	dontCheckBalanceAfterSwap := int(dexFlag)%3 == 0
	checkDestTokenBalanceAfterSwap := int(dexFlag)%3 == 2
	insertFromAmount := int(dexFlag)%4 == 3 || int(dexFlag)%4 == 2

	srcTokenAddress := resolved.Address(lowerHex(string(swap.SrcToken)))
	if isETHAddress(swap.SrcToken) && exchangeParam.NeedWrapNative.Value {
		srcTokenAddress = resolved.Address(lowerHex(string(getWETHAddress(exchangeParam, b.context))))
	}
	destTokenAddress := resolved.Address(lowerHex(string(swap.DestToken)))
	if isETHAddress(swap.DestToken) && exchangeParam.NeedWrapNative.Value {
		destTokenAddress = resolved.Address(lowerHex(string(getWETHAddress(exchangeParam, b.context))))
	}

	var err error
	exchangeData, err = addTokenAddressToCallData(exchangeData, srcTokenAddress)
	if err != nil {
		return "", err
	}
	if carryDestToken || applyVerticalBranching || (checkDestTokenBalanceAfterSwap && !dontCheckBalanceAfterSwap) {
		exchangeData, err = addTokenAddressToCallData(exchangeData, destTokenAddress)
		if err != nil {
			return "", err
		}
	}

	destTokenPos := 0
	if checkDestTokenBalanceAfterSwap && !dontCheckBalanceAfterSwap {
		destTokenAddrIndex := strings.Index(
			strip0x(string(exchangeData)),
			strip0x(string(destTokenAddress)),
		)
		if destTokenAddrIndex == -1 {
			return "", fmt.Errorf("destination token address not found in exchangeData")
		}
		destTokenPos = (destTokenAddrIndex - 24) / 2
	}

	fromAmountPos := 0
	if insertFromAmount {
		// Zero is falsy in the legacy truthiness check, so it falls through
		// to the calldata search.
		if exchangeParam.InsertFromAmountPos != nil && *exchangeParam.InsertFromAmountPos != 0 {
			fromAmountPos = *exchangeParam.InsertFromAmountPos
		} else {
			fromAmountPos, err = findAmountPosWithFallback(
				exchangeData,
				swapExchange.SrcAmount,
				boolValue(exchangeParam.AmountsPacked128),
			)
			if err != nil {
				return "", err
			}
		}
	}

	specialFlag := specialDexDefault
	if exchangeParam.SpecialDexFlag != nil {
		specialFlag = specialDex(*exchangeParam.SpecialDexFlag)
	}

	finalFlag := dexFlag
	if boolValue(exchangeParam.AmountsPacked128) {
		finalFlag = flag(int(dexFlag) | 0x8000)
	}

	return buildExecutor0102CallData(
		exchangeParam.TargetExchange,
		exchangeData,
		fromAmountPos,
		destTokenPos,
		specialFlag,
		finalFlag,
		returnAmountPos,
	)
}

// wrapInRevertableGroup wraps an already-assembled per-exchange unit in a
// revertable fallback group (specialDex 0xFF). The step's calldata payload is
// [28-byte padding][tryLen(4)][fallbackLen(4)][try block][fallback block];
// the try block is the unit as it would have run inline, the fallback block
// is the alternative's unit. On-chain, Executor02 runs the try block in a
// self-call and, on revert, runs the fallback block from the same input.
//
// Threading: when the group sits directly in a horizontal sequence
// (insidePath = false) it must thread the running amount to the next step, so
// it uses the vertical-branching wrapper's flag/destTokenPos semantics. When
// it is a member of a split (insidePath = true), the vertical-branching
// wrapper above it does the threading, so the group skips the balance check.
func (b Executor02MultiRouteBuilder) wrapInRevertableGroup(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	sequence resolved.SwapSequence,
	swapIndex int,
	swapExchangeIndex int,
	exchangeParams []resolved.DexExchangeBuildParam,
	exchangeParamIndex int,
	tryBlock resolved.HexBytes,
	allowToAddWrap bool,
	prevBranchWasWrapped bool,
	insidePath bool,
	wrapAddedInsideTry bool,
	tryEndState groupBranchEndState,
	maybeWethCallData *resolved.WethPlan,
	applyVerticalBranching bool,
) (resolved.HexBytes, error) {
	swap := sequence.Swaps[swapIndex].Swap
	swapExchange := swap.SwapExchanges[swapExchangeIndex]
	fallbackParam := exchangeParams[exchangeParamIndex].FallbackParam
	if fallbackParam == nil {
		return tryBlock, nil
	}

	// fallback block: substitute the fallback param at this hop and recompute
	// flags for it. Fresh wrap maps: the fallback is an independent
	// alternative whose own wrap/approve must be encoded inside its block.
	fallbackExchangeParams := make([]resolved.DexExchangeBuildParam, len(exchangeParams))
	copy(fallbackExchangeParams, exchangeParams)
	fallbackExchangeParams[exchangeParamIndex] = *fallbackParam
	fallbackFlags := b.buildFlags(priceRoute, routes, fallbackExchangeParams, maybeWethCallData)
	fallbackEndState := groupBranchEndState{}
	fallbackWrapMap := make(map[int]bool)
	fallbackBlock, err := b.buildSingleSwapExchangeCallData(
		priceRoute,
		routes,
		sequence,
		swapIndex,
		swapExchangeIndex,
		fallbackExchangeParams,
		fallbackFlags,
		fallbackWrapMap,
		allowToAddWrap,
		prevBranchWasWrapped,
		make(map[int]bool),
		maybeWethCallData,
		false, // the path metadata wraps the group, not the block
		applyVerticalBranching,
		&fallbackEndState,
	)
	if err != nil {
		return "", err
	}

	// Normalize the fallback block's INPUT. When the primary's wrap lives
	// outside the try block (root/shared wrap), it persists after a try
	// revert, so the branch holds its slice as WETH — unlike a try-internal
	// wrap, which rolls back leaving raw ETH (that case the fallback unit
	// already handles by adding its own approve+deposit).
	if isETHAddress(swap.SrcToken) &&
		exchangeParams[exchangeParamIndex].NeedWrapNative.Value &&
		!wrapAddedInsideTry {
		if !fallbackParam.NeedWrapNative.Value {
			// WETH in hand, fallback consumes raw ETH: unwrap the slice first
			// (the running amount is inserted at runtime; rolls back with the
			// block).
			withdrawRawCalldata, err := buildERC20WithdrawCalldata(swapExchange.SrcAmount)
			if err != nil {
				return "", err
			}
			withdrawCallData, err := buildUnwrapEthCallData(
				getWETHAddress(*fallbackParam, b.context),
				withdrawRawCalldata,
			)
			if err != nil {
				return "", err
			}
			fallbackBlock, err = concatHex(string(withdrawCallData), string(fallbackBlock))
			if err != nil {
				return "", err
			}
		} else if fallbackParam.ApproveData != nil && !boolValue(fallbackParam.SkipApproval) {
			// WETH in hand, fallback also consumes WETH: no deposit needed,
			// but the unit skipped its approve (it only rides with the deposit
			// branch, which the external wrap suppresses) — prepend it.
			approveCallData, err := buildApproveCallData(
				b.context,
				fallbackParam.ApproveData.Target,
				fallbackParam.ApproveData.Token,
				fallbackFlags.approves[exchangeParamIndex],
				boolValue(fallbackParam.Permit2Approval),
				maxUint,
			)
			if err != nil {
				return "", err
			}
			fallbackBlock, err = concatHex(string(approveCallData), string(fallbackBlock))
			if err != nil {
				return "", err
			}
		}
	}

	// Raw-native primary + wrap-needing fallback on a native-src hop: no wrap
	// exists on the primary path, and the fallback unit can wrongly skip its
	// own deposit — root-wrap detection runs on the SUBSTITUTED params
	// (doesRouteNeedsRootWrapEth), not the real route. If the unit didn't
	// wrap, prepend the approve+deposit.
	if isETHAddress(swap.SrcToken) &&
		!exchangeParams[exchangeParamIndex].NeedWrapNative.Value &&
		fallbackParam.NeedWrapNative.Value &&
		maybeWethCallData != nil && maybeWethCallData.Deposit != nil &&
		!fallbackWrapMap[exchangeParamIndex] {
		approveCallData := resolved.HexBytes("0x")
		if fallbackParam.ApproveData != nil && !boolValue(fallbackParam.SkipApproval) {
			approveCallData, err = buildApproveCallData(
				b.context,
				fallbackParam.ApproveData.Target,
				fallbackParam.ApproveData.Token,
				fallbackFlags.approves[exchangeParamIndex],
				boolValue(fallbackParam.Permit2Approval),
				maxUint,
			)
			if err != nil {
				return "", err
			}
		}
		depositRawCalldata, err := buildERC20DepositCalldata()
		if err != nil {
			return "", err
		}
		depositCallData, err := buildWrapEthCallData(
			getWETHAddress(*fallbackParam, b.context),
			depositRawCalldata,
			sendEthEqualToFromAmountDontCheckBalanceAfterSwap,
			0,
		)
		if err != nil {
			return "", err
		}
		fallbackBlock, err = concatHex(string(approveCallData), string(depositCallData), string(fallbackBlock))
		if err != nil {
			return "", err
		}
	}

	// Normalize the fallback block's OUTPUT on an ETH-dest final hop: the
	// post-group machinery was shaped by the primary, so the fallback must end
	// where the try block would — wrap raw ETH when the try ends in WETH,
	// unwrap a WETH-holding fallback (and send if the try would have)
	// otherwise; already-delivered ('sent') is terminal.
	isLastSwap := isLastSwapOfPath(sequence, swapIndex)
	if isETHAddress(swap.DestToken) && isLastSwap {
		tryOutcome := branchEthDestOutcome(exchangeParams[exchangeParamIndex], tryEndState, true)
		fallbackOutcome := branchEthDestOutcome(*fallbackParam, fallbackEndState, false)

		if fallbackOutcome != tryOutcome && fallbackOutcome != ethDestOutcomeSent {
			if tryOutcome == ethDestOutcomeWeth {
				depositRawCalldata, err := buildERC20DepositCalldata()
				if err != nil {
					return "", err
				}
				depositCallData, err := buildWrapEthCallData(
					getWETHAddress(*fallbackParam, b.context),
					depositRawCalldata,
					sendEthEqualToFromAmountDontCheckBalanceAfterSwap,
					0,
				)
				if err != nil {
					return "", err
				}
				fallbackBlock, err = concatHex(string(fallbackBlock), string(depositCallData))
				if err != nil {
					return "", err
				}
			} else {
				if fallbackOutcome == ethDestOutcomeWeth {
					withdrawRawCalldata, err := buildERC20WithdrawCalldata(swapExchange.DestAmount)
					if err != nil {
						return "", err
					}
					withdrawCallData, err := buildUnwrapEthCallData(
						getWETHAddress(*fallbackParam, b.context),
						withdrawRawCalldata,
					)
					if err != nil {
						return "", err
					}
					fallbackBlock, err = concatHex(string(fallbackBlock), string(withdrawCallData))
					if err != nil {
						return "", err
					}
				}
				if tryOutcome == ethDestOutcomeSent {
					finalSpecialFlagCalldata, err := buildFinalSpecialFlagCalldata(b.context)
					if err != nil {
						return "", err
					}
					fallbackBlock, err = concatHex(string(fallbackBlock), string(finalSpecialFlagCalldata))
					if err != nil {
						return "", err
					}
				}
			}
		}
	}

	// payload = [padding(28)][tryLen(4)][fallbackLen(4)][try][fallback]
	tryLength, err := hexDataLength(string(tryBlock))
	if err != nil {
		return "", err
	}
	fallbackLength, err := hexDataLength(string(fallbackBlock))
	if err != nil {
		return "", err
	}
	tryLengthField, err := leftPadUint(tryLength, 4)
	if err != nil {
		return "", err
	}
	fallbackLengthField, err := leftPadUint(fallbackLength, 4)
	if err != nil {
		return "", err
	}
	payload, err := concatHex(
		zeroBytes(bytes28Length),
		tryLengthField,
		fallbackLengthField,
		string(tryBlock),
		string(fallbackBlock),
	)
	if err != nil {
		return "", err
	}

	groupFlag := dontInsertFromAmountDontCheckBalanceAfterSwap
	if !insidePath {
		groupFlag = b.buildVerticalBranchingFlag(priceRoute, sequence, swapIndex, exchangeParams)
	}

	// Locate the dest token in the payload for the post-group balance check
	// (append it if absent — trailing bytes after the blocks are ignored
	// on-chain).
	destTokenPos := 0
	if int(groupFlag)%3 == 2 {
		destTokenAddr := resolved.Address(lowerHex(string(swap.DestToken)))
		if isETHAddress(swap.DestToken) {
			destTokenAddr = resolved.Address(lowerHex(string(b.context.WrappedNativeTokenAddress)))
		}
		payload, err = addTokenAddressToCallData(payload, destTokenAddr)
		if err != nil {
			return "", err
		}
		destTokenAddrIndex := strings.Index(strip0x(string(payload)), strip0x(string(destTokenAddr)))
		destTokenPos = destTokenAddrIndex/2 - 40
		if destTokenPos < 0 {
			destTokenPos = 0
		}
	}

	return b.packRevertableGroupCallData(payload, destTokenPos, groupFlag)
}

// packRevertableGroupCallData packs the group step header around a payload
// that already carries the 28-byte padding: [target=zeros(20)][len(4)]
// [fromAmountPos(2)][destTokenPos(2)][returnAmountPos(1)][0xFF(1)][flag(2)]
// [payload].
func (b Executor02MultiRouteBuilder) packRevertableGroupCallData(
	payload resolved.HexBytes,
	destTokenPos int,
	dexFlag flag,
) (resolved.HexBytes, error) {
	// fromAmountPos is unused by the group branch, and the contract forces
	// the group's returnAmountPos to 0xFF; both fields are packed as zero.
	return b.packStepCallData(payload, 0, destTokenPos, specialDexRevertableFallbackGroup, dexFlag)
}

// packStepCallData packs a step that calls no target and carries its own
// steps as the payload: [target=zeros(20)][len(4)][fromAmountPos(2)]
// [destTokenPos(2)][returnAmountPos(1)=0][special(1)][flag(2)][payload].
func (b Executor02MultiRouteBuilder) packStepCallData(
	payload resolved.HexBytes,
	fromAmountPos int,
	destTokenPos int,
	special specialDex,
	dexFlag flag,
) (resolved.HexBytes, error) {
	payloadLength, err := hexDataLength(string(payload))
	if err != nil {
		return "", err
	}
	lengthField, err := leftPadUint(payloadLength, 4)
	if err != nil {
		return "", err
	}
	fromAmountField, err := leftPadUint(fromAmountPos, 2)
	if err != nil {
		return "", err
	}
	destTokenField, err := leftPadUint(destTokenPos, 2)
	if err != nil {
		return "", err
	}
	returnAmountField, err := leftPadUint(0, 1)
	if err != nil {
		return "", err
	}
	specialField, err := leftPadUint(int(special), 1)
	if err != nil {
		return "", err
	}
	flagField, err := leftPadUint(int(dexFlag), 2)
	if err != nil {
		return "", err
	}
	return concatHex(
		zeroBytes(20),
		lengthField,
		fromAmountField,
		destTokenField,
		returnAmountField,
		specialField,
		flagField,
		string(payload),
	)
}

func (b Executor02MultiRouteBuilder) buildSingleSwapExchangeCallData(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	sequence resolved.SwapSequence,
	swapIndex int,
	swapExchangeIndex int,
	exchangeParams []resolved.DexExchangeBuildParam,
	flags executor02Flags,
	addedWrapToSwapExchangeMap map[int]bool,
	allowToAddWrap bool,
	prevBranchWasWrapped bool,
	unwrapToSwapMap map[int]bool,
	maybeWethCallData *resolved.WethPlan,
	shouldAddMultiSwapMetadata bool,
	applyVerticalBranching bool,
	endStateOut *groupBranchEndState,
) (resolved.HexBytes, error) {
	isSimpleSwap := isSimpleSwapRoute(priceRoute)
	encodingSwap := sequence.Swaps[swapIndex]
	swap := encodingSwap.Swap
	swapExchange := swap.SwapExchanges[swapExchangeIndex]
	exchangeParamIndex := encodingSwap.ExchangeParamIndexes[swapExchangeIndex]
	// What this unit appends for ETH-dest endings — a revertable group's
	// fallback block must end in the same state as its try block, so both
	// sides report what they did (see wrapInRevertableGroup).
	endState := groupBranchEndState{}
	if exchangeParamIndex < 0 || exchangeParamIndex >= len(exchangeParams) {
		return "", fmt.Errorf(
			"missing exchange param for route position %d:%d:%d",
			encodingSwap.RouteIndex,
			encodingSwap.SwapIndex,
			swapExchangeIndex,
		)
	}
	curExchangeParam := exchangeParams[exchangeParamIndex]

	var prevSwap, nextSwap *resolved.EncodingSwap
	if swapIndex > 0 {
		prevSwap = &sequence.Swaps[swapIndex-1]
	}
	if swapIndex+1 < len(sequence.Swaps) {
		nextSwap = &sequence.Swaps[swapIndex+1]
	}

	dexCallData, err := b.buildDexCallData(
		priceRoute,
		routes,
		encodingSwap,
		swapExchangeIndex,
		exchangeParams,
		exchangeParamIndex,
		flags.dexes[exchangeParamIndex],
		sequence.CarriesDestToken && swapIndex == len(sequence.Swaps)-1,
	)
	if err != nil {
		return "", err
	}

	swapExchangeCallData := dexCallData
	isLastSwap := isLastSwapOfPath(sequence, swapIndex)
	isWETHSrcUnwrap :=
		boolValue(curExchangeParam.NeedUnwrapNative) &&
			isWETHAddress(swap.SrcToken, b.context)
	isWETHDestWrap :=
		boolValue(curExchangeParam.NeedUnwrapNative) &&
			isWETHAddress(swap.DestToken, b.context)

	if isWETHSrcUnwrap {
		withdrawRawCalldata, err := buildERC20WithdrawCalldata(swapExchange.SrcAmount)
		if err != nil {
			return "", err
		}
		withdrawCallData, err := buildUnwrapEthCallData(
			getWETHAddress(curExchangeParam, b.context),
			withdrawRawCalldata,
		)
		if err != nil {
			return "", err
		}
		swapExchangeCallData, err = concatHex(string(withdrawCallData), string(swapExchangeCallData))
		if err != nil {
			return "", err
		}
	}

	if isWETHDestWrap {
		depositRawCalldata, err := buildERC20DepositCalldata()
		if err != nil {
			return "", err
		}
		depositCallData, err := buildWrapEthCallData(
			getWETHAddress(curExchangeParam, b.context),
			depositRawCalldata,
			sendEthEqualToFromAmountDontCheckBalanceAfterSwap,
			0,
		)
		if err != nil {
			return "", err
		}
		swapExchangeCallData, err = concatHex(string(swapExchangeCallData), string(depositCallData))
		if err != nil {
			return "", err
		}
	}

	if curExchangeParam.TransferSrcTokenBeforeSwap != nil {
		transferCallData, err := buildERC20TransferCalldata(
			*curExchangeParam.TransferSrcTokenBeforeSwap,
			swapExchange.SrcAmount,
		)
		if err != nil {
			return "", err
		}
		tokenAddress := resolved.Address(lowerHex(string(swap.SrcToken)))
		if isETHAddress(swap.SrcToken) {
			tokenAddress = getWETHAddress(curExchangeParam, b.context)
		}
		wrappedTransferCallData, err := buildTransferCallData(transferCallData, tokenAddress)
		if err != nil {
			return "", err
		}
		swapExchangeCallData, err = concatHex(string(wrappedTransferCallData), string(swapExchangeCallData))
		if err != nil {
			return "", err
		}
	}

	if !isETHAddress(swap.SrcToken) &&
		curExchangeParam.TransferSrcTokenBeforeSwap == nil &&
		!boolValue(curExchangeParam.SkipApproval) &&
		curExchangeParam.ApproveData != nil {
		approveCallData, err := buildApproveCallData(
			b.context,
			curExchangeParam.ApproveData.Target,
			curExchangeParam.ApproveData.Token,
			flags.approves[exchangeParamIndex],
			boolValue(curExchangeParam.Permit2Approval),
			maxUint,
		)
		if err != nil {
			return "", err
		}
		swapExchangeCallData, err = concatHex(string(approveCallData), string(swapExchangeCallData))
		if err != nil {
			return "", err
		}
	}

	if curExchangeParam.NeedWrapNative.Value && isETHAddress(swap.SrcToken) {
		approveWethCallData := resolved.HexBytes("0x")
		if curExchangeParam.ApproveData != nil &&
			curExchangeParam.TransferSrcTokenBeforeSwap == nil &&
			!boolValue(curExchangeParam.SkipApproval) {
			approveWethCallData, err = buildApproveCallData(
				b.context,
				curExchangeParam.ApproveData.Target,
				curExchangeParam.ApproveData.Token,
				flags.approves[exchangeParamIndex],
				boolValue(curExchangeParam.Permit2Approval),
				maxUint,
			)
			if err != nil {
				return "", err
			}
		}

		skipWrap := false
		if prevSwap != nil {
			skipWrap = !b.anyDexOnSwapDoesntNeedWrapNative(*prevSwap, exchangeParams)
		}

		depositCallData := resolved.HexBytes("0x")
		if maybeWethCallData != nil &&
			maybeWethCallData.Deposit != nil &&
			!b.doesRouteNeedsRootWrapEth(priceRoute, routes, exchangeParams) &&
			allowToAddWrap &&
			!addedWrapToSwapExchangeMap[exchangeParamIndex] &&
			!skipWrap {
			depositCallData, err = buildWrapEthCallData(
				getWETHAddress(curExchangeParam, b.context),
				maybeWethCallData.Deposit.Calldata,
				sendEthEqualToFromAmountDontCheckBalanceAfterSwap,
				0,
			)
			if err != nil {
				return "", err
			}
			addedWrapToSwapExchangeMap[exchangeParamIndex] = true
		}

		swapExchangeCallData, err = concatHex(
			string(approveWethCallData),
			string(depositCallData),
			string(swapExchangeCallData),
		)
		if err != nil {
			return "", err
		}
	}

	if curExchangeParam.NeedWrapNative.Value &&
		maybeWethCallData != nil &&
		maybeWethCallData.Withdraw != nil &&
		((!applyVerticalBranching && isETHAddress(swap.DestToken)) ||
			(applyVerticalBranching &&
				isETHAddress(swap.DestToken) &&
				b.anyDexOnSwapDoesntNeedWrapNative(encodingSwap, exchangeParams))) {
		withdrawCallData := resolved.HexBytes("0x")
		needUnwrapAll := isSimpleSwap
		if !needUnwrapAll {
			if isLastSwap {
				needUnwrapAll = !b.doesRouteNeedsRootUnwrapEth(priceRoute, routes, exchangeParams)
			} else {
				needUnwrapAll =
					b.everyDexOnSwapNeedWrapNative(nextSwap, exchangeParams) ||
						b.everyDexOnSwapDoesntNeedWrapNative(nextSwap, exchangeParams)
			}
		}
		needUnwrap := needUnwrapAll &&
			b.isLastExchangeWithNeedWrapNative(encodingSwap, exchangeParams, exchangeParamIndex)
		if curExchangeParam.WethAddress != nil || needUnwrap {
			unwrapToSwapMap[swapIndex] = true
			endState.unwrapped = true
			withdrawCallData, err = buildUnwrapEthCallData(
				getWETHAddress(curExchangeParam, b.context),
				maybeWethCallData.Withdraw.Calldata,
			)
			if err != nil {
				return "", err
			}
		}
		swapExchangeCallData, err = concatHex(string(swapExchangeCallData), string(withdrawCallData))
		if err != nil {
			return "", err
		}
		if isSimpleSwap && (curExchangeParam.WethAddress != nil || needUnwrap) {
			endState.sentNative = true
			finalSpecialFlagCalldata, err := buildFinalSpecialFlagCalldata(b.context)
			if err != nil {
				return "", err
			}
			swapExchangeCallData, err = concatHex(string(swapExchangeCallData), string(finalSpecialFlagCalldata))
			if err != nil {
				return "", err
			}
		}
	}

	addedUnwrapForDexWithNoNeedWrapNative := false
	if isETHAddress(swap.SrcToken) &&
		maybeWethCallData != nil &&
		maybeWethCallData.Withdraw != nil &&
		!curExchangeParam.NeedWrapNative.Value &&
		!unwrapToSwapMap[swapIndex-1] {
		var eachDexOnPrevSwapReturnsWeth bool
		if prevSwap != nil && !prevBranchWasWrapped {
			eachDexOnPrevSwapReturnsWeth = b.eachDexOnSwapNeedsWrapNative(*prevSwap, exchangeParams)
		}
		if prevBranchWasWrapped || eachDexOnPrevSwapReturnsWeth {
			withdrawCallData, err := buildUnwrapEthCallData(
				getWETHAddress(curExchangeParam, b.context),
				maybeWethCallData.Withdraw.Calldata,
			)
			if err != nil {
				return "", err
			}
			swapExchangeCallData, err = concatHex(string(withdrawCallData), string(swapExchangeCallData))
			if err != nil {
				return "", err
			}
			addedUnwrapForDexWithNoNeedWrapNative = true
		}
	}

	if isLastSwap &&
		!curExchangeParam.DexFuncHasRecipient &&
		!isETHAddress(swap.DestToken) &&
		priceRoute.DestToken == swap.DestToken {
		transferCallData, err := buildERC20TransferCalldata(
			b.context.AugustusV6Address,
			swapExchange.DestAmount,
		)
		if err != nil {
			return "", err
		}
		wrappedTransferCallData, err := buildTransferCallData(transferCallData, swap.DestToken)
		if err != nil {
			return "", err
		}
		swapExchangeCallData, err = concatHex(string(swapExchangeCallData), string(wrappedTransferCallData))
		if err != nil {
			return "", err
		}
	}

	if !curExchangeParam.DexFuncHasRecipient &&
		isETHAddress(swap.DestToken) &&
		isLastSwap &&
		!b.doesRouteNeedsRootUnwrapEth(priceRoute, routes, exchangeParams) {
		endState.sentNative = true
		finalSpecialFlagCalldata, err := buildFinalSpecialFlagCalldata(b.context)
		if err != nil {
			return "", err
		}
		swapExchangeCallData, err = concatHex(string(swapExchangeCallData), string(finalSpecialFlagCalldata))
		if err != nil {
			return "", err
		}
	}

	if endStateOut != nil {
		*endStateOut = endState
	}

	// In a fallback-block build the substituted param carries no fallback of
	// its own, so the recursion from wrapInRevertableGroup closes here.
	if fallbackParam := curExchangeParam.FallbackParam; fallbackParam != nil &&
		// Mixed wrap-ness on a MID-ROUTE ETH-dest hop is not normalized (raw
		// ETH as an intermediate threading token is flag-7 territory the
		// group's balance check doesn't model) — run plain. Final-hop
		// mismatches are normalized inside wrapInRevertableGroup (input and
		// output side).
		!(isETHAddress(swap.DestToken) &&
			!isLastSwap &&
			curExchangeParam.NeedWrapNative.Value != fallbackParam.NeedWrapNative.Value) {
		swapExchangeCallData, err = b.wrapInRevertableGroup(
			priceRoute,
			routes,
			sequence,
			swapIndex,
			swapExchangeIndex,
			exchangeParams,
			exchangeParamIndex,
			swapExchangeCallData,
			allowToAddWrap,
			prevBranchWasWrapped,
			shouldAddMultiSwapMetadata,
			// Whether the primary's wrap sits INSIDE the try block (rolls back
			// with it) or outside (root/shared — persists after a try revert).
			addedWrapToSwapExchangeMap[exchangeParamIndex],
			endState,
			maybeWethCallData,
			applyVerticalBranching,
		)
		if err != nil {
			return "", err
		}
	}

	if shouldAddMultiSwapMetadata {
		return b.addMultiSwapMetadata(
			exchangeParams,
			swapExchangeCallData,
			swapExchange.Percent,
			encodingSwap,
			exchangeParamIndex,
			addedWrapToSwapExchangeMap[exchangeParamIndex],
			addedUnwrapForDexWithNoNeedWrapNative,
		)
	}

	return swapExchangeCallData, nil
}

func (b Executor02MultiRouteBuilder) appendWrapEthCallData(
	accumulator resolved.HexBytes,
	maybeWethCallData *resolved.WethPlan,
	checkWethBalanceAfter bool,
) (resolved.HexBytes, error) {
	if maybeWethCallData == nil || maybeWethCallData.Deposit == nil {
		return accumulator, nil
	}

	depositInput := maybeWethCallData.Deposit.Calldata
	destTokenPos := 0
	wrapFlag := sendEthEqualToFromAmountDontCheckBalanceAfterSwap
	if checkWethBalanceAfter {
		var err error
		depositInput, err = addTokenAddressToCallData(
			depositInput,
			b.context.WrappedNativeTokenAddress,
		)
		if err != nil {
			return "", err
		}
		wrapFlag = sendEthEqualToFromAmountCheckSrcTokenBalanceAfterSwap
		destTokenPos = 4
	}

	wrappedDeposit, err := buildWrapEthCallData(
		b.context.WrappedNativeTokenAddress,
		depositInput,
		wrapFlag,
		destTokenPos,
	)
	if err != nil {
		return "", err
	}
	return concatHex(string(accumulator), string(wrappedDeposit))
}

func (b Executor02MultiRouteBuilder) buildSingleSwapCallData(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	sequence resolved.SwapSequence,
	swapIndex int,
	exchangeParams []resolved.DexExchangeBuildParam,
	flags executor02Flags,
	state sequenceState,
	maybeWethCallData *resolved.WethPlan,
) (resolved.HexBytes, error) {
	encodingSwap := sequence.Swaps[swapIndex]
	swap := encodingSwap.Swap
	isLastSwap := isLastSwapOfPath(sequence, swapIndex)
	isMegaSwap := isMegaSwapRoute(priceRoute)
	isMultiSwap := isMultiSwapRoute(priceRoute)
	applyVerticalBranching := b.doesSwapNeedToApplyVerticalBranching(priceRoute, swap)
	anyDexOnSwapDoesntNeedWrapNative := b.anyDexOnSwapDoesntNeedWrapNative(encodingSwap, exchangeParams)
	needToAppendWrapCallData :=
		isETHAddress(swap.DestToken) &&
			anyDexOnSwapDoesntNeedWrapNative &&
			!isLastSwap &&
			maybeWethCallData != nil &&
			maybeWethCallData.Deposit != nil

	swapCallData := resolved.HexBytes("0x")
	for swapExchangeIndex := range swap.SwapExchanges {
		part, err := b.buildSingleSwapExchangeCallData(
			priceRoute,
			routes,
			sequence,
			swapIndex,
			swapExchangeIndex,
			exchangeParams,
			flags,
			state.wrapToSwapExchangeMap,
			!state.wrapToSwapMap[swapIndex-1],
			state.wrapToSwapMap[swapIndex-1],
			state.unwrapToSwapMap,
			maybeWethCallData,
			len(swap.SwapExchanges) > 1,
			applyVerticalBranching,
			nil,
		)
		if err != nil {
			return "", err
		}
		swapCallData, err = concatHex(string(swapCallData), string(part))
		if err != nil {
			return "", err
		}
	}

	if needToAppendWrapCallData {
		state.wrapToSwapMap[swapIndex] = true
	}

	if !isMultiSwap && !isMegaSwap {
		if needToAppendWrapCallData {
			return b.appendWrapEthCallData(swapCallData, maybeWethCallData, false)
		}
		return swapCallData, nil
	}

	if applyVerticalBranching {
		vertBranchingCallData, err := b.buildVerticalBranchingCallData(
			routes,
			exchangeParams,
			encodingSwap,
			swapCallData,
			b.buildVerticalBranchingFlag(priceRoute, sequence, swapIndex, exchangeParams),
			false,
		)
		if err != nil {
			return "", err
		}
		if needToAppendWrapCallData {
			return b.appendWrapEthCallData(vertBranchingCallData, maybeWethCallData, true)
		}
		return vertBranchingCallData, nil
	}

	if needToAppendWrapCallData {
		return b.appendWrapEthCallData(swapCallData, maybeWethCallData, false)
	}
	return swapCallData, nil
}

func (b Executor02MultiRouteBuilder) buildSequenceCallData(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	sequence resolved.SwapSequence,
	exchangeParams []resolved.DexExchangeBuildParam,
	flags executor02Flags,
	state sequenceState,
	maybeWethCallData *resolved.WethPlan,
) (resolved.HexBytes, error) {
	callData := resolved.HexBytes("0x")
	for swapIndex := range sequence.Swaps {
		swapCallData, err := b.buildSingleSwapCallData(
			priceRoute,
			routes,
			sequence,
			swapIndex,
			exchangeParams,
			flags,
			state,
			maybeWethCallData,
		)
		if err != nil {
			return "", err
		}
		callData, err = concatHex(string(callData), string(swapCallData))
		if err != nil {
			return "", err
		}
	}
	return callData, nil
}

func (b Executor02MultiRouteBuilder) buildSingleRouteCallData(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	exchangeParams []resolved.DexExchangeBuildParam,
	route resolved.EncodingRoute,
	flags executor02Flags,
	maybeWethCallData *resolved.WethPlan,
) (resolved.HexBytes, error) {
	wrapWasAddedInRoute := false
	callData := resolved.HexBytes("0x")

	for segmentIndex, segment := range route.Segments {
		if !segment.IsFork {
			state := newSequenceState()
			sequenceCallData, err := b.buildSequenceCallData(
				priceRoute,
				routes,
				segment.Sequence,
				exchangeParams,
				flags,
				state,
				maybeWethCallData,
			)
			if err != nil {
				return "", err
			}
			wrapWasAddedInRoute = wrapWasAddedInRoute || state.wrapWasAdded()
			callData, err = concatHex(string(callData), string(sequenceCallData))
			if err != nil {
				return "", err
			}
			continue
		}

		// every branch ends in the same token
		firstBranch := segment.Branches[0].Sequence
		forkDestToken := firstBranch.Swaps[len(firstBranch.Swaps)-1].Swap.DestToken
		forkFlag := insertFromAmountCheckSrcTokenBalanceAfterSwap
		if segmentIndex == len(route.Segments)-1 {
			forkFlag = insertFromAmountDontCheckBalanceAfterSwap
		}

		buildBranches := func(carryDestToken bool) (resolved.HexBytes, error) {
			branchesCallData, wrapWasAdded, err := b.buildForkBranchesCallData(
				priceRoute,
				routes,
				segment.Branches,
				exchangeParams,
				flags,
				maybeWethCallData,
				carryDestToken,
			)
			wrapWasAddedInRoute = wrapWasAddedInRoute || wrapWasAdded
			return branchesCallData, err
		}
		branchesCallData, err := buildBranches(false)
		if err == nil && int(forkFlag)%3 == 2 &&
			!strings.Contains(lowerHex(string(branchesCallData)), strip0x(lowerHex(string(forkDestToken)))) {
			// A dex that reports its own output, or pays it in without naming the
			// token, leaves the fork nothing to read the balance of.
			branchesCallData, err = buildBranches(true)
		}
		if err != nil {
			return "", err
		}

		forkCallData, err := b.buildForkCallData(forkDestToken, branchesCallData, forkFlag)
		if err != nil {
			return "", err
		}
		callData, err = concatHex(string(callData), string(forkCallData))
		if err != nil {
			return "", err
		}
	}

	if isMegaSwapRoute(priceRoute) {
		return b.addMultiSwapMetadata(
			exchangeParams,
			callData,
			route.Percent,
			route.FirstSwaps()[0],
			notExistingExchangeParamIndex,
			wrapWasAddedInRoute,
			false,
		)
	}

	return callData, nil
}

// buildForkBranchesCallData encodes the branches of a fork one after another.
// It also reports whether any of them wrapped the native token.
func (b Executor02MultiRouteBuilder) buildForkBranchesCallData(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	branches []resolved.ForkBranch,
	exchangeParams []resolved.DexExchangeBuildParam,
	flags executor02Flags,
	maybeWethCallData *resolved.WethPlan,
	carryDestToken bool,
) (resolved.HexBytes, bool, error) {
	wrapWasAdded := false
	branchesCallData := resolved.HexBytes("0x")
	for _, branch := range branches {
		sequence := branch.Sequence
		sequence.CarriesDestToken = carryDestToken
		state := newSequenceState()
		branchCallData, err := b.buildSequenceCallData(
			priceRoute,
			routes,
			sequence,
			exchangeParams,
			flags,
			state,
			maybeWethCallData,
		)
		if err != nil {
			return "", false, err
		}
		wrapWasAdded = wrapWasAdded || state.wrapWasAdded()

		branchCallData, err = b.addMultiSwapMetadata(
			exchangeParams,
			branchCallData,
			branch.Percent,
			sequence.Swaps[0],
			notExistingExchangeParamIndex,
			state.wrapWasAdded(),
			false,
		)
		if err != nil {
			return "", false, err
		}
		branchesCallData, err = concatHex(string(branchesCallData), string(branchCallData))
		if err != nil {
			return "", false, err
		}
	}
	return branchesCallData, wrapWasAdded, nil
}

// addMultiSwapMetadata prefixes a branch of a vertical split (an exchange of
// a swap, a route of a megaswap, a branch of a multi-route fork) with its
// size, its share of the input and the position of the token that share is
// taken in.
func (b Executor02MultiRouteBuilder) addMultiSwapMetadata(
	exchangeParams []resolved.DexExchangeBuildParam,
	callData resolved.HexBytes,
	percentage float64,
	encodingSwap resolved.EncodingSwap,
	exchangeParamIndex int,
	wrapWasAddedInSwapExchange bool,
	addedUnwrapForDexWithNoNeedWrapNative bool,
) (resolved.HexBytes, error) {
	srcTokenAddress := encodingSwap.Swap.SrcToken

	var doesAnyDexOnSwapNeedsWrapNative bool
	if exchangeParamIndex >= 0 {
		exchangeParam := exchangeParams[exchangeParamIndex]
		doesAnyDexOnSwapNeedsWrapNative =
			isETHAddress(srcTokenAddress) &&
				(exchangeParam.NeedWrapNative.Value ||
					(!exchangeParam.NeedWrapNative.Value && addedUnwrapForDexWithNoNeedWrapNative))
	} else {
		doesAnyDexOnSwapNeedsWrapNative =
			isETHAddress(srcTokenAddress) &&
				b.anyDexOnSwapNeedsWrapNative(encodingSwap, exchangeParams)
	}

	if doesAnyDexOnSwapNeedsWrapNative &&
		isETHAddress(srcTokenAddress) &&
		!wrapWasAddedInSwapExchange {
		if exchangeParamIndex >= 0 {
			srcTokenAddress = getWETHAddress(exchangeParams[exchangeParamIndex], b.context)
		} else {
			srcTokenAddress = b.context.WrappedNativeTokenAddress
		}
	}

	srcTokenAddressLowered := resolved.Address(lowerHex(string(srcTokenAddress)))
	var srcTokenPos string
	if percentage == swapExchange100Percentage {
		srcTokenPos = zeroBytes(8)
	} else if isETHAddress(srcTokenAddressLowered) {
		srcTokenPos = ethSrcTokenPosForMultiswapMetadata
	} else {
		srcTokenAddrIndex := strings.Index(
			strings.ToLower(strip0x(string(callData))),
			strip0x(string(srcTokenAddressLowered)),
		)
		if srcTokenAddrIndex < 0 {
			return "", fmt.Errorf("source token address not found in multiswap calldata")
		}
		var err error
		srcTokenPos, err = leftPadUint(srcTokenAddrIndex/2, 8)
		if err != nil {
			return "", err
		}
	}

	callDataLength, err := hexDataLength(string(callData))
	if err != nil {
		return "", err
	}
	callDataSize, err := leftPadUint(callDataLength, 16)
	if err != nil {
		return "", err
	}
	percentageField, err := leftPadUint(int(math.Round(percentage*100)), 8)
	if err != nil {
		return "", err
	}

	return concatHex(callDataSize, srcTokenPos, percentageField, string(callData))
}

func (b Executor02MultiRouteBuilder) packVerticalBranchingData(
	swapCallData resolved.HexBytes,
) (resolved.HexBytes, error) {
	callDataLength, err := hexDataLength(string(swapCallData))
	if err != nil {
		return "", err
	}
	offset, err := leftPadUint(32, 32)
	if err != nil {
		return "", err
	}
	length, err := leftPadUint(callDataLength, 32)
	if err != nil {
		return "", err
	}
	return concatHex(zeroBytes(28), zeroBytes(4), offset, length, string(swapCallData))
}

func (b Executor02MultiRouteBuilder) packVerticalBranchingCallData(
	verticalBranchingData resolved.HexBytes,
	destTokenPos int,
	dexFlag flag,
) (resolved.HexBytes, error) {
	dataLength, err := hexDataLength(string(verticalBranchingData))
	if err != nil {
		return "", err
	}
	// 64 (position), 28 (selector padding)
	fromAmountPos := dataLength - 64 - 28
	return b.packStepCallData(
		verticalBranchingData,
		fromAmountPos,
		destTokenPos,
		specialDexExecuteVerticalBranching,
		dexFlag,
	)
}

func (b Executor02MultiRouteBuilder) buildVerticalBranchingCallData(
	routes []resolved.EncodingRoute,
	exchangeParams []resolved.DexExchangeBuildParam,
	encodingSwap resolved.EncodingSwap,
	swapCallData resolved.HexBytes,
	dexFlag flag,
	isRoot bool,
) (resolved.HexBytes, error) {
	data, err := b.packVerticalBranchingData(swapCallData)
	if err != nil {
		return "", err
	}

	destTokenAddrLowered := resolved.Address(lowerHex(string(encodingSwap.Swap.DestToken)))
	isEthDest := isETHAddress(destTokenAddrLowered)
	anyDexOnSwapNeedsWrapNative := false
	anyDexOnSwapDoesntNeedWrapNative := false
	if isEthDest {
		swaps := []resolved.EncodingSwap{encodingSwap}
		if isRoot {
			swaps = swaps[:0]
			for _, route := range routes {
				swaps = append(swaps, route.LastSwaps()...)
			}
		}
		for _, swap := range swaps {
			if b.anyDexOnSwapNeedsWrapNative(swap, exchangeParams) {
				anyDexOnSwapNeedsWrapNative = true
			}
			if b.anyDexOnSwapDoesntNeedWrapNative(swap, exchangeParams) {
				anyDexOnSwapDoesntNeedWrapNative = true
			}
		}
	}

	destTokenPos := 0
	if !(isEthDest && anyDexOnSwapDoesntNeedWrapNative && !anyDexOnSwapNeedsWrapNative) {
		searchToken := destTokenAddrLowered
		if isEthDest {
			searchToken = resolved.Address(lowerHex(string(b.context.WrappedNativeTokenAddress)))
		}
		destTokenAddrIndex := strings.Index(
			strip0x(string(data)),
			strip0x(string(searchToken)),
		)
		destTokenPos = destTokenAddrIndex/2 - 40
		// TS clamps negative positions, including not-found indexes, to zero
		// for vertical-branch wrappers.
		if destTokenPos < 0 {
			destTokenPos = 0
		}
	}

	return b.packVerticalBranchingCallData(data, destTokenPos, dexFlag)
}

// buildForkCallData encodes the fork of a multi-route: its branches run side
// by side, each on its own share of the fork's input, and all deliver the
// same token.
func (b Executor02MultiRouteBuilder) buildForkCallData(
	destToken resolved.Address,
	branchesCallData resolved.HexBytes,
	dexFlag flag,
) (resolved.HexBytes, error) {
	data, err := b.packVerticalBranchingData(branchesCallData)
	if err != nil {
		return "", err
	}

	destTokenAddrIndex := strings.Index(
		strip0x(string(data)),
		strip0x(lowerHex(string(destToken))),
	)
	// The executor asks this token for the output of the fork: a position that
	// points elsewhere makes it spend an arbitrary amount in the next swap.
	if destTokenAddrIndex < 0 && int(dexFlag)%3 == 2 {
		return "", fmt.Errorf("fork output token %s not found in the calldata of its branches", destToken)
	}
	destTokenPos := destTokenAddrIndex/2 - 40
	if destTokenPos < 0 {
		destTokenPos = 0
	}

	return b.packVerticalBranchingCallData(data, destTokenPos, dexFlag)
}

func (b Executor02MultiRouteBuilder) buildVerticalBranchingFlag(
	priceRoute executorRoute,
	sequence resolved.SwapSequence,
	swapIndex int,
	exchangeParams []resolved.DexExchangeBuildParam,
) flag {
	encodingSwap := sequence.Swaps[swapIndex]
	dexFlag := insertFromAmountCheckSrcTokenBalanceAfterSwap
	if isLastSwapOfPath(sequence, swapIndex) {
		isEthDest := isETHAddress(priceRoute.DestToken)
		anyDexLastSwapNeedUnwrap := b.anyDexOnSwapNeedsWrapNative(encodingSwap, exchangeParams)
		noNeedUnwrap := isEthDest && !anyDexLastSwapNeedUnwrap
		if noNeedUnwrap || !isEthDest {
			dexFlag = insertFromAmountDontCheckBalanceAfterSwap
		}
	} else if isETHAddress(encodingSwap.Swap.DestToken) &&
		b.anyDexOnSwapDoesntNeedWrapNative(encodingSwap, exchangeParams) {
		dexFlag = insertFromAmountCheckEthBalanceAfterSwap
	}
	return dexFlag
}

func (b Executor02MultiRouteBuilder) eachDexOnSwapNeedsWrapNative(
	encodingSwap resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	params := swapExchangeParams(encodingSwap, exchangeParams)
	if len(params) == 0 {
		return false
	}
	for _, exchangeParam := range params {
		if !exchangeParam.NeedWrapNative.Value || exchangeParam.WethAddress != nil {
			return false
		}
	}
	return true
}

func (b Executor02MultiRouteBuilder) anyDexOnSwapNeedsWrapNative(
	encodingSwap resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	for _, exchangeParam := range swapExchangeParams(encodingSwap, exchangeParams) {
		if exchangeParam.NeedWrapNative.Value && exchangeParam.WethAddress == nil {
			return true
		}
	}
	return false
}

func (b Executor02MultiRouteBuilder) anyDexOnSwapDoesntNeedWrapNative(
	encodingSwap resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	for _, exchangeParam := range swapExchangeParams(encodingSwap, exchangeParams) {
		if !exchangeParam.NeedWrapNative.Value {
			return true
		}
	}
	return false
}

// everyDexOnSwapNeedWrapNative is false for a swap that does not exist (the
// one after the last of a sequence).
func (b Executor02MultiRouteBuilder) everyDexOnSwapNeedWrapNative(
	encodingSwap *resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	if encodingSwap == nil || len(encodingSwap.ExchangeParamIndexes) == 0 {
		return false
	}
	for _, exchangeParam := range swapExchangeParams(*encodingSwap, exchangeParams) {
		if !exchangeParam.NeedWrapNative.Value {
			return false
		}
	}
	return true
}

func (b Executor02MultiRouteBuilder) everyDexOnSwapDoesntNeedWrapNative(
	encodingSwap *resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	if encodingSwap == nil || len(encodingSwap.ExchangeParamIndexes) == 0 {
		return false
	}
	for _, exchangeParam := range swapExchangeParams(*encodingSwap, exchangeParams) {
		if exchangeParam.NeedWrapNative.Value {
			return false
		}
	}
	return true
}

// isLastExchangeWithNeedWrapNative reports whether exchangeParamIndex is the
// last exchange of the swap that needs the native token wrapped.
func (b Executor02MultiRouteBuilder) isLastExchangeWithNeedWrapNative(
	encodingSwap resolved.EncodingSwap,
	exchangeParams []resolved.DexExchangeBuildParam,
	exchangeParamIndex int,
) bool {
	indexes := encodingSwap.ExchangeParamIndexes
	for i := len(indexes) - 1; i >= 0; i-- {
		index := indexes[i]
		if exchangeParams[index].NeedWrapNative.Value {
			return index == exchangeParamIndex
		}
	}
	return false
}

func (b Executor02MultiRouteBuilder) doesSwapNeedToApplyVerticalBranching(
	priceRoute executorRoute,
	swap resolved.RoutePlanSwap,
) bool {
	return (isMultiSwapRoute(priceRoute) || isMegaSwapRoute(priceRoute)) && len(swap.SwapExchanges) > 1
}

func (b Executor02MultiRouteBuilder) doesRouteNeedsRootWrapEth(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	if !isETHAddress(priceRoute.SrcToken) {
		return false
	}
	for _, route := range routes {
		firstSwaps := route.FirstSwaps()
		if len(firstSwaps) == 0 {
			return false
		}
		for _, firstSwap := range firstSwaps {
			if !b.eachDexOnSwapNeedsWrapNative(firstSwap, exchangeParams) {
				return false
			}
		}
	}
	return true
}

func (b Executor02MultiRouteBuilder) doesRouteNeedsRootUnwrapEth(
	priceRoute executorRoute,
	routes []resolved.EncodingRoute,
	exchangeParams []resolved.DexExchangeBuildParam,
) bool {
	if !isETHAddress(priceRoute.DestToken) {
		return false
	}
	for _, route := range routes {
		for _, lastSwap := range route.LastSwaps() {
			if b.anyDexOnSwapNeedsWrapNative(lastSwap, exchangeParams) {
				return true
			}
		}
	}
	return false
}
