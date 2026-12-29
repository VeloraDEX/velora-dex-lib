package resolved

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// erToken is a readable token address: the symbol, as bytes, zero-padded.
func erToken(symbol string) Address {
	if symbol == "ETH" {
		return NativeTokenAddress
	}
	encoded := hex.EncodeToString([]byte(symbol))
	return Address("0x" + encoded + strings.Repeat("0", 40-len(encoded)))
}

func erSymbol(address Address) string {
	if address == NativeTokenAddress {
		return "ETH"
	}
	decoded, _ := hex.DecodeString(string(address)[2:])
	return string(bytes.TrimRight(decoded, "\x00"))
}

// erSwap builds a swap from "A>B"; "A>B*" is a swap pricing marked as merged.
// exchanges splits the swap over that many exchanges.
func erSwap(spec string, exchanges int) RoutePlanSwap {
	merged := strings.HasSuffix(spec, "*")
	pair := strings.TrimSuffix(spec, "*")
	tokens := strings.Split(pair, ">")

	swapExchanges := make([]RoutePlanSwapExchange, exchanges)
	for index := range swapExchanges {
		swapExchanges[index] = RoutePlanSwapExchange{
			Exchange:   fmt.Sprintf("%s#%d", pair, index),
			Percent:    100 / float64(exchanges),
			SrcAmount:  "100",
			DestAmount: "100",
		}
	}

	return RoutePlanSwap{
		SrcToken:      erToken(tokens[0]),
		DestToken:     erToken(tokens[1]),
		SrcAmount:     "100",
		DestAmount:    "100",
		SwapExchanges: swapExchanges,
		IsMergedSwap:  merged,
	}
}

func erRoute(percent float64, specs ...string) RoutePlanRoute {
	swaps := make([]RoutePlanSwap, len(specs))
	for index, spec := range specs {
		swaps[index] = erSwap(spec, 1)
	}
	return RoutePlanRoute{Percent: percent, Swaps: swaps}
}

func erMerged(specs ...string) []RoutePlanSwap {
	swaps := make([]RoutePlanSwap, len(specs))
	for index, spec := range specs {
		swaps[index] = erSwap(spec, 1)
	}
	return swaps
}

// erShape renders a tree as text: "A>B | fork(B>D , B>C C>D)" per route.
func erShape(routes []EncodingRoute) []string {
	describe := func(sequence SwapSequence) string {
		parts := make([]string, len(sequence.Swaps))
		for index, swap := range sequence.Swaps {
			parts[index] = erSymbol(swap.Swap.SrcToken) + ">" + erSymbol(swap.Swap.DestToken)
		}
		return strings.Join(parts, " ")
	}

	shape := make([]string, len(routes))
	for routeIndex, route := range routes {
		segments := make([]string, len(route.Segments))
		for segmentIndex, segment := range route.Segments {
			if !segment.IsFork {
				segments[segmentIndex] = describe(segment.Sequence)
				continue
			}
			branches := make([]string, len(segment.Branches))
			for branchIndex, branch := range segment.Branches {
				branches[branchIndex] = describe(branch.Sequence)
			}
			segments[segmentIndex] = "fork(" + strings.Join(branches, " , ") + ")"
		}
		shape[routeIndex] = strings.Join(segments, " | ")
	}
	return shape
}

func erBuild(t *testing.T, routePlan RoutePlan) []EncodingRoute {
	t.Helper()
	routes, err := BuildEncodingRoutes(routePlan)
	if err != nil {
		t.Fatalf("BuildEncodingRoutes() error = %v", err)
	}
	return routes
}

func erAssertShape(t *testing.T, routes []EncodingRoute, want ...string) {
	t.Helper()
	if got := erShape(routes); !reflect.DeepEqual(got, want) {
		t.Fatalf("tree shape = %q, want %q", got, want)
	}
}

func TestBuildEncodingRoutesMirrorsRoutesWithoutMergedSwaps(t *testing.T) {
	first := erRoute(40, "A>B", "B>C")
	first.Swaps[0] = erSwap("A>B", 2)
	routePlan := RoutePlan{Routes: []RoutePlanRoute{first, erRoute(60, "A>C")}}

	routes := erBuild(t, routePlan)
	erAssertShape(t, routes, "A>B B>C", "A>C")
	if HasMergedSwaps(routePlan) {
		t.Error("HasMergedSwaps() = true for a plan without merged swaps")
	}
	if routes[0].Percent != 40 || routes[1].Percent != 60 {
		t.Errorf("route percents = %v, %v", routes[0].Percent, routes[1].Percent)
	}

	// the exchanges come out exactly as WalkRoutePlan lists them
	exchanges, err := EncodingRouteExchanges(routePlan)
	if err != nil {
		t.Fatalf("EncodingRouteExchanges() error = %v", err)
	}
	if want := WalkRoutePlan(routePlan); !reflect.DeepEqual(exchanges, want) {
		t.Errorf("encoding order diverges from WalkRoutePlan:\n got: %+v\nwant: %+v", exchanges, want)
	}

	var indexes []int
	for _, route := range routes {
		for _, sequence := range route.Sequences() {
			for _, swap := range sequence.Swaps {
				indexes = append(indexes, swap.ExchangeParamIndexes...)
				if swap.MergedSwapIndex != -1 {
					t.Errorf("MergedSwapIndex = %d for a swap that is not merged", swap.MergedSwapIndex)
				}
			}
		}
	}
	if want := []int{0, 1, 2, 3}; !reflect.DeepEqual(indexes, want) {
		t.Errorf("exchange param indexes = %v, want %v", indexes, want)
	}
}

func TestBuildEncodingRoutesSharesMergedHeadAndForksAfterIt(t *testing.T) {
	mergedHead := erSwap("A>B", 2)
	second := erRoute(16, "A>B*", "B>D")
	second.Swaps[0] = erSwap("A>B*", 2)
	third := erRoute(64, "A>B*", "B>C", "C>D")
	third.Swaps[0] = erSwap("A>B*", 2)
	routePlan := RoutePlan{
		Routes:      []RoutePlanRoute{erRoute(20, "A>D"), second, third},
		MergedSwaps: []RoutePlanSwap{mergedHead},
	}

	routes := erBuild(t, routePlan)
	// plain routes first, then the multi-route
	erAssertShape(t, routes, "A>D", "A>B | fork(B>D , B>C C>D)")
	if !HasMergedSwaps(routePlan) {
		t.Error("HasMergedSwaps() = false")
	}
	if routes[0].Percent != 20 || routes[1].Percent != 80 {
		t.Errorf("route percents = %v, %v, want 20, 80", routes[0].Percent, routes[1].Percent)
	}

	head, fork := routes[1].Segments[0], routes[1].Segments[1]
	headSwap := head.Sequence.Swaps[0]

	// the shared swap comes from MergedSwaps (the amounts of both routes) and
	// has to hand its output over to the fork
	if !reflect.DeepEqual(headSwap.Swap, mergedHead) {
		t.Errorf("merged head = %+v, want the MergedSwaps entry", headSwap.Swap)
	}
	if !head.Sequence.FeedsNextSegment {
		t.Error("the merged head must feed the fork")
	}
	// its legs carry the position of its first occurrence
	if headSwap.RouteIndex != 1 || headSwap.SwapIndex != 0 || headSwap.MergedSwapIndex != 0 {
		t.Errorf("merged head position = %d:%d (merged %d), want 1:0 (merged 0)",
			headSwap.RouteIndex, headSwap.SwapIndex, headSwap.MergedSwapIndex)
	}

	// 16% and 64% of the trade are 20% and 80% of what the fork receives
	if !fork.IsFork || len(fork.Branches) != 2 {
		t.Fatalf("expected a fork of 2 branches, got %+v", fork)
	}
	if fork.Branches[0].Percent != 20 || fork.Branches[1].Percent != 80 {
		t.Errorf("branch percents = %v, %v, want 20, 80", fork.Branches[0].Percent, fork.Branches[1].Percent)
	}
	for _, branch := range fork.Branches {
		if branch.Sequence.FeedsNextSegment {
			t.Error("a fork branch ends its path: the fork measures the joint output")
		}
	}
	// branch swaps keep their own position
	lastBranch := fork.Branches[1].Sequence.Swaps
	if lastBranch[0].RouteIndex != 2 || lastBranch[0].SwapIndex != 1 ||
		lastBranch[1].RouteIndex != 2 || lastBranch[1].SwapIndex != 2 {
		t.Errorf("branch positions = %d:%d, %d:%d, want 2:1, 2:2",
			lastBranch[0].RouteIndex, lastBranch[0].SwapIndex,
			lastBranch[1].RouteIndex, lastBranch[1].SwapIndex)
	}

	// one param per exchange: the merged swap is counted once, and every
	// exchange has a route position of its own
	exchanges, err := EncodingRouteExchanges(routePlan)
	if err != nil {
		t.Fatalf("EncodingRouteExchanges() error = %v", err)
	}
	keys := make([]string, len(exchanges))
	names := make([]string, len(exchanges))
	for index, exchange := range exchanges {
		keys[index] = RoutePlanExchangeKey(exchange)
		names[index] = exchange.SwapExchange.Exchange
	}
	if want := []string{"0:0:0", "1:0:0", "1:0:1", "1:1:0", "2:1:0", "2:2:0"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("route positions = %v, want %v", keys, want)
	}
	if want := []string{"A>D#0", "A>B#0", "A>B#1", "B>D#0", "B>C#0", "C>D#0"}; !reflect.DeepEqual(names, want) {
		t.Errorf("exchanges = %v, want %v", names, want)
	}
}

func TestBuildEncodingRoutesForksFirstAndSharesMergedTail(t *testing.T) {
	routePlan := RoutePlan{
		Routes: []RoutePlanRoute{
			erRoute(25, "A>C", "C>D*"),
			erRoute(75, "A>B", "B>C", "C>D*"),
		},
		MergedSwaps: erMerged("C>D"),
	}

	routes := erBuild(t, routePlan)
	erAssertShape(t, routes, "fork(A>C , A>B B>C) | C>D")

	tail := routes[0].Segments[1]
	if tail.Sequence.FeedsNextSegment {
		t.Error("nothing follows the merged tail")
	}

	firstSwaps := routes[0].FirstSwaps()
	if len(firstSwaps) != 2 ||
		firstSwaps[0].Swap.DestToken != erToken("C") ||
		firstSwaps[1].Swap.DestToken != erToken("B") {
		t.Errorf("FirstSwaps() = %+v, want the first swap of each branch", firstSwaps)
	}
	if lastSwaps := routes[0].LastSwaps(); !reflect.DeepEqual(lastSwaps, tail.Sequence.Swaps) {
		t.Errorf("LastSwaps() = %+v, want the merged tail", lastSwaps)
	}
}

func TestBuildEncodingRoutesShapes(t *testing.T) {
	cases := []struct {
		name      string
		routePlan RoutePlan
		want      []string
	}{
		{
			name: "consecutive merged swaps stay in one sequence",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B*", "B>C*", "C>E"),
					erRoute(50, "A>B*", "B>C*", "C>D", "D>E"),
				},
				MergedSwaps: erMerged("A>B", "B>C"),
			},
			want: []string{"A>B B>C | fork(C>E , C>D D>E)"},
		},
		{
			name: "a shared head and a shared tail",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B*", "B>D", "D>E*"),
					erRoute(50, "A>B*", "B>C", "C>D", "D>E*"),
				},
				MergedSwaps: erMerged("A>B", "D>E"),
			},
			want: []string{"A>B | fork(B>D , B>C C>D) | D>E"},
		},
		{
			// same pair in both routes, but each route trades its own amount
			name: "swaps pricing did not mark are not merged",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B", "B>D"),
					erRoute(50, "A>B", "B>C", "C>D"),
				},
			},
			want: []string{"A>B B>D", "A>B B>C C>D"},
		},
		{
			name: "a lone route with a merged swap is a plain route",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B*", "B>D"),
					erRoute(50, "A>D"),
				},
			},
			want: []string{"A>B B>D", "A>D"},
		},
		{
			// head and tail differ, so there is no shared segment to hoist
			name: "a swap merged in the middle of the routes stays in their branches",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B", "B>C*", "C>E"),
					erRoute(50, "A>D", "D>B", "B>C*", "C>F"),
				},
				MergedSwaps: erMerged("B>C"),
			},
			want: []string{"fork(A>B B>C C>E , A>D D>B B>C C>F)"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			erAssertShape(t, erBuild(t, testCase.routePlan), testCase.want...)
		})
	}
}

func TestBuildEncodingRoutesRejectsUnsupportedShapes(t *testing.T) {
	cases := []struct {
		name      string
		routePlan RoutePlan
		wantError string
	}{
		{
			name: "a merged swap missing from MergedSwaps",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B*", "B>D"),
					erRoute(50, "A>B*", "B>C", "C>D"),
				},
			},
			wantError: "Merged swap not found",
		},
		{
			name: "a route that is nothing but merged swaps",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>B*"),
					erRoute(50, "A>B*", "B>C", "C>B"),
				},
				MergedSwaps: erMerged("A>B"),
			},
			wantError: "consists of merged swaps only",
		},
		{
			name: "a native token between a merged swap and the fork",
			routePlan: RoutePlan{
				Routes: []RoutePlanRoute{
					erRoute(50, "A>ETH*", "ETH>D"),
					erRoute(50, "A>ETH*", "ETH>C", "C>D"),
				},
				MergedSwaps: erMerged("A>ETH"),
			},
			wantError: "native token between merged and parallel swaps",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := BuildEncodingRoutes(testCase.routePlan)
			if err == nil || !strings.Contains(err.Error(), testCase.wantError) {
				t.Fatalf("BuildEncodingRoutes() error = %v, want %q", err, testCase.wantError)
			}
		})
	}
}

// The first two splits are priced routes that left 1 bps of the fork's input
// on the executor.
func TestForkPercentsAddUpToTheWholeInput(t *testing.T) {
	for _, test := range []struct{ routes, want []float64 }{
		{[]float64{56, 30, 6, 2}, []float64{59.58, 31.91, 6.38, 2.13}},
		{[]float64{48, 38, 4}, []float64{53.34, 42.22, 4.44}},
		{[]float64{20, 20, 20}, []float64{33.34, 33.33, 33.33}},
		{[]float64{16, 64}, []float64{20, 80}},
		{[]float64{33.33, 33.33, 33.34}, []float64{33.33, 33.33, 33.34}},
	} {
		routes, total := make([]RoutePlanRoute, len(test.routes)), 0.0
		for index, percent := range test.routes {
			routes[index].Percent = percent
			total += percent
		}
		if got := forkPercents(routes, total); !reflect.DeepEqual(got, test.want) {
			t.Errorf("forkPercents(%v) = %v, want %v", test.routes, got, test.want)
		}
	}

	random := rand.New(rand.NewSource(1))
	for range 100_000 {
		routes, total := make([]RoutePlanRoute, 2+random.Intn(9)), 0.0
		for index := range routes {
			routes[index].Percent = float64(1+random.Intn(1_000)) / 100
			total += routes[index].Percent
		}
		sum := 0
		for _, percent := range forkPercents(routes, total) {
			bps := math.Round(percent * 100)
			if bps < 1 {
				t.Fatalf("a branch of %v gets nothing", routes)
			}
			sum += int(bps)
		}
		if sum != 10_000 {
			t.Fatalf("branches of %v add up to %d bps", routes, sum)
		}
	}
}
