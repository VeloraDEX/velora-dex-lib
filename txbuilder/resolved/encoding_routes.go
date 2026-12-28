package resolved

import (
	"fmt"
	"math"
	"strings"
)

// Multi-route = several routes of a megaswap that share a swap. Pricing marks
// the shared swaps with IsMergedSwap and ships them, with the amounts of all
// the routes summed, in RoutePlan.MergedSwaps. Instead of running the shared
// swap once per route, the executor runs it once for all of them:
//
//	routes:  A -> B -> D            encoded as:  A -> B -+-> D
//	         A -> B -> C -> D                            +-> C -> D
//
// BuildEncodingRoutes turns a route plan into the tree the encoder walks. It
// is the single source of the order of the exchange params, so the builder
// that resolves them and the executor that encodes them cannot disagree on
// it. For a route plan without merged swaps the tree mirrors Routes one to
// one and the order is the plain WalkRoutePlan order.

// EncodingSwap is one swap of the tree.
type EncodingSwap struct {
	Swap RoutePlanSwap
	// ExchangeParamIndexes[i] is the position of Swap.SwapExchanges[i] in the
	// encoding-ordered list of exchange params.
	ExchangeParamIndexes []int
	// Where the swap sits in RoutePlan.Routes. A merged swap sits in several
	// routes at once; this is its first occurrence, and together with the
	// index of an exchange it is the route position its resolved leg carries.
	RouteIndex int
	SwapIndex  int
	// Index in RoutePlan.MergedSwaps, or -1 for a swap that is not merged.
	MergedSwapIndex int
}

// SwapSequence is swaps executed one after another, each consuming the output
// of the previous.
type SwapSequence struct {
	Swaps []EncodingSwap
	// True when another segment of the same route consumes the output of the
	// last swap, so that swap has to measure what it received. False for a
	// sequence that ends its path: a whole route, the shared tail of a
	// multi-route, or a branch of a fork (the fork measures the joint output).
	FeedsNextSegment bool
	// True when the calldata of the last swap has to carry the address of the
	// token it delivers, for the fork around the sequence to find it there.
	CarriesDestToken bool
}

type ForkBranch struct {
	// Share of the fork's input, 0-100.
	Percent  float64
	Sequence SwapSequence
}

// RouteSegment is either a sequence or, when IsFork is set, parallel branches.
type RouteSegment struct {
	IsFork   bool
	Sequence SwapSequence
	Branches []ForkBranch
}

type EncodingRoute struct {
	// Share of the trade's input, 0-100.
	Percent float64
	// A plain route is a single sequence. A multi-route is
	// [shared head] [fork] [shared tail], each part optional.
	Segments []RouteSegment
}

// Sequences lists the sequences of the route in encoding order.
func (route EncodingRoute) Sequences() []SwapSequence {
	var sequences []SwapSequence
	for _, segment := range route.Segments {
		if !segment.IsFork {
			sequences = append(sequences, segment.Sequence)
			continue
		}
		for _, branch := range segment.Branches {
			sequences = append(sequences, branch.Sequence)
		}
	}
	return sequences
}

// FirstSwaps are the swaps that receive the route's input: one for a route
// that starts with a sequence, one per branch for a route that starts with a
// fork.
func (route EncodingRoute) FirstSwaps() []EncodingSwap {
	if len(route.Segments) == 0 {
		return nil
	}
	return route.Segments[0].edgeSwaps(func(sequence SwapSequence) int { return 0 })
}

// LastSwaps are the swaps that produce the route's output.
func (route EncodingRoute) LastSwaps() []EncodingSwap {
	if len(route.Segments) == 0 {
		return nil
	}
	return route.Segments[len(route.Segments)-1].edgeSwaps(
		func(sequence SwapSequence) int { return len(sequence.Swaps) - 1 },
	)
}

func (segment RouteSegment) edgeSwaps(index func(SwapSequence) int) []EncodingSwap {
	sequences := []SwapSequence{segment.Sequence}
	if segment.IsFork {
		sequences = sequences[:0]
		for _, branch := range segment.Branches {
			sequences = append(sequences, branch.Sequence)
		}
	}

	swaps := make([]EncodingSwap, 0, len(sequences))
	for _, sequence := range sequences {
		if len(sequence.Swaps) == 0 {
			continue
		}
		swaps = append(swaps, sequence.Swaps[index(sequence)])
	}
	return swaps
}

// EncodingRouteExchanges lists every exchange the encoder emits, in the order
// of the exchange params. Each carries the route position of its resolved leg.
func EncodingRouteExchanges(routePlan RoutePlan) ([]RoutePlanExchange, error) {
	routes, err := BuildEncodingRoutes(routePlan)
	if err != nil {
		return nil, err
	}
	return RouteExchangesOf(routePlan, routes), nil
}

// RouteExchangesOf is EncodingRouteExchanges for a tree that is already built.
func RouteExchangesOf(routePlan RoutePlan, routes []EncodingRoute) []RoutePlanExchange {
	var exchanges []RoutePlanExchange
	for _, route := range routes {
		for _, sequence := range route.Sequences() {
			for _, swap := range sequence.Swaps {
				for swapExchangeIndex, swapExchange := range swap.Swap.SwapExchanges {
					exchanges = append(exchanges, RoutePlanExchange{
						RouteIndex:        swap.RouteIndex,
						SwapIndex:         swap.SwapIndex,
						SwapExchangeIndex: swapExchangeIndex,
						Route:             routePlan.Routes[swap.RouteIndex],
						Swap:              swap.Swap,
						SwapExchange:      swapExchange,
					})
				}
			}
		}
	}
	return exchanges
}

// HasMergedSwaps reports whether the route plan has routes to merge: at least
// two of them carry a merged swap.
func HasMergedSwaps(routePlan RoutePlan) bool {
	return len(mergedRouteIndexes(routePlan)) > 1
}

func mergedRouteIndexes(routePlan RoutePlan) []int {
	var indexes []int
	for routeIndex, route := range routePlan.Routes {
		for _, swap := range route.Swaps {
			if swap.IsMergedSwap {
				indexes = append(indexes, routeIndex)
				break
			}
		}
	}
	return indexes
}

func isSameSwap(a, b RoutePlanSwap) bool {
	return strings.EqualFold(string(a.SrcToken), string(b.SrcToken)) &&
		strings.EqualFold(string(a.DestToken), string(b.DestToken))
}

// BuildEncodingRoutes folds the routes that carry a merged swap into one
// multi-route, placed after the plain routes. Everything else stays as it is
// in Routes.
func BuildEncodingRoutes(routePlan RoutePlan) ([]EncodingRoute, error) {
	mergedIndexes := mergedRouteIndexes(routePlan)
	if len(mergedIndexes) < 2 {
		// a lone route with a merged swap has nothing to share it with
		mergedIndexes = nil
	}
	isMerged := make(map[int]bool, len(mergedIndexes))
	for _, routeIndex := range mergedIndexes {
		isMerged[routeIndex] = true
	}

	exchangeParamIndex := 0
	newSwap := func(swap RoutePlanSwap, routeIndex, swapIndex, mergedSwapIndex int) EncodingSwap {
		indexes := make([]int, len(swap.SwapExchanges))
		for index := range indexes {
			indexes[index] = exchangeParamIndex
			exchangeParamIndex++
		}
		return EncodingSwap{
			Swap:                 swap,
			ExchangeParamIndexes: indexes,
			RouteIndex:           routeIndex,
			SwapIndex:            swapIndex,
			MergedSwapIndex:      mergedSwapIndex,
		}
	}

	routes := make([]EncodingRoute, 0, len(routePlan.Routes))
	for routeIndex, route := range routePlan.Routes {
		if isMerged[routeIndex] {
			continue
		}
		swaps := make([]EncodingSwap, len(route.Swaps))
		for swapIndex, swap := range route.Swaps {
			swaps[swapIndex] = newSwap(swap, routeIndex, swapIndex, -1)
		}
		routes = append(routes, EncodingRoute{
			Percent:  route.Percent,
			Segments: []RouteSegment{{Sequence: SwapSequence{Swaps: swaps}}},
		})
	}

	if len(mergedIndexes) > 0 {
		multiRoute, err := buildMultiRoute(routePlan, mergedIndexes, newSwap)
		if err != nil {
			return nil, err
		}
		routes = append(routes, multiRoute)
	}

	return routes, nil
}

// countSharedSwaps reports how many swaps all the routes share at their start
// and at their end. Only swaps pricing marked as merged count: two routes
// that merely happen to trade the same pair keep their own swaps.
func countSharedSwaps(routes []RoutePlanRoute) (head, tail int) {
	shortest := len(routes[0].Swaps)
	for _, route := range routes {
		if len(route.Swaps) < shortest {
			shortest = len(route.Swaps)
		}
	}

	isShared := func(swapAt func(RoutePlanRoute) RoutePlanSwap) bool {
		first := swapAt(routes[0])
		for _, route := range routes {
			swap := swapAt(route)
			if !swap.IsMergedSwap || !isSameSwap(swap, first) {
				return false
			}
		}
		return true
	}

	for head < shortest && isShared(func(route RoutePlanRoute) RoutePlanSwap {
		return route.Swaps[head]
	}) {
		head++
	}
	for head+tail < shortest && isShared(func(route RoutePlanRoute) RoutePlanSwap {
		return route.Swaps[len(route.Swaps)-1-tail]
	}) {
		tail++
	}
	return head, tail
}

// forkPercents turns route percents, which are shares of the whole trade, into
// shares of the fork's own input: [16%, 64%] -> [20%, 80%].
//
// They are encoded in bps and have to add up to 100% there: the executor swaps
// no more than they add up to, and what is left of the fork's input stays on
// it. So the largest branch takes what rounding leaves over.
func forkPercents(routes []RoutePlanRoute, percentSum float64) []float64 {
	bps := make([]float64, len(routes))
	largest, left := 0, 10_000.0
	for index, route := range routes {
		bps[index] = math.Round((route.Percent / percentSum) * 100 * 100)
		left -= bps[index]
		if bps[index] > bps[largest] {
			largest = index
		}
	}
	bps[largest] += left

	percents := make([]float64, len(bps))
	for index := range bps {
		percents[index] = bps[index] / 100
	}
	return percents
}

func buildMultiRoute(
	routePlan RoutePlan,
	routeIndexes []int,
	newSwap func(swap RoutePlanSwap, routeIndex, swapIndex, mergedSwapIndex int) EncodingSwap,
) (EncodingRoute, error) {
	routes := make([]RoutePlanRoute, len(routeIndexes))
	for index, routeIndex := range routeIndexes {
		routes[index] = routePlan.Routes[routeIndex]
	}
	head, tail := countSharedSwaps(routes)

	fullyShared := 0
	for _, route := range routes {
		if len(route.Swaps) == head+tail {
			fullyShared++
		}
	}
	hasFork := fullyShared != len(routes)

	// Routes of different lengths where the shorter one is nothing but shared
	// swaps: its branch of the fork would be empty.
	if hasFork && fullyShared > 0 {
		return EncodingRoute{}, fmt.Errorf(
			"Multi-route is not supported: a route consists of merged swaps only while another one does not",
		)
	}

	firstRouteIndex := routeIndexes[0]
	firstRoute := routes[0]
	newMergedSwap := func(swapIndex int) (EncodingSwap, error) {
		routeSwap := firstRoute.Swaps[swapIndex]
		for mergedSwapIndex, mergedSwap := range routePlan.MergedSwaps {
			if isSameSwap(mergedSwap, routeSwap) {
				return newSwap(mergedSwap, firstRouteIndex, swapIndex, mergedSwapIndex), nil
			}
		}
		return EncodingSwap{}, fmt.Errorf(
			"Merged swap not found for %s -> %s",
			routeSwap.SrcToken,
			routeSwap.DestToken,
		)
	}

	percentSum := 0.0
	for _, route := range routes {
		percentSum += route.Percent
	}

	var segments []RouteSegment

	if head > 0 {
		swaps := make([]EncodingSwap, head)
		for index := range swaps {
			swap, err := newMergedSwap(index)
			if err != nil {
				return EncodingRoute{}, err
			}
			swaps[index] = swap
		}
		segments = append(segments, RouteSegment{
			Sequence: SwapSequence{Swaps: swaps, FeedsNextSegment: hasFork || tail > 0},
		})
	}

	if hasFork {
		percents := forkPercents(routes, percentSum)
		branches := make([]ForkBranch, len(routes))
		for index, route := range routes {
			routeSwaps := route.Swaps[head : len(route.Swaps)-tail]
			swaps := make([]EncodingSwap, len(routeSwaps))
			for offset, swap := range routeSwaps {
				swaps[offset] = newSwap(swap, routeIndexes[index], head+offset, -1)
			}
			branches[index] = ForkBranch{
				Percent:  percents[index],
				Sequence: SwapSequence{Swaps: swaps},
			}
		}
		segments = append(segments, RouteSegment{IsFork: true, Branches: branches})
	}

	if tail > 0 {
		swaps := make([]EncodingSwap, tail)
		for index := range swaps {
			swap, err := newMergedSwap(len(firstRoute.Swaps) - tail + index)
			if err != nil {
				return EncodingRoute{}, err
			}
			swaps[index] = swap
		}
		segments = append(segments, RouteSegment{Sequence: SwapSequence{Swaps: swaps}})
	}

	multiRoute := EncodingRoute{Percent: percentSum, Segments: segments}

	// The executor threads amounts between segments by token balance, and the
	// wrap/unwrap bookkeeping of the encoder does not cross a segment
	// boundary. Pricing only joins routes on wrapped tokens, so this never
	// triggers.
	for index := 0; index < len(segments)-1; index++ {
		for _, lastSwap := range (EncodingRoute{Segments: segments[index : index+1]}).LastSwaps() {
			if strings.EqualFold(string(lastSwap.Swap.DestToken), string(NativeTokenAddress)) {
				return EncodingRoute{}, fmt.Errorf(
					"Multi-route is not supported: native token between merged and parallel swaps",
				)
			}
		}
	}

	return multiRoute, nil
}
