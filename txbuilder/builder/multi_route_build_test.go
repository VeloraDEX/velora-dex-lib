package builder_test

import (
	"context"
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/builder"
	"github.com/VeloraDEX/velora-dex-lib/txbuilder/executor"
	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

const (
	mrTokenA resolved.Address = "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	mrTokenB resolved.Address = "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mrTokenC resolved.Address = "0xcccccccccccccccccccccccccccccccccccccccc"
	mrTokenD resolved.Address = "0xdddddddddddddddddddddddddddddddddddddddd"

	mrAugustus   resolved.Address = "0x6a000f20005980200259b80c5102003040001068"
	mrWETH       resolved.Address = "0xc02aaa39b223fe8d0a0e5c4f27ead9083c756cc2"
	mrExecutor02 resolved.Address = "0x0000000000000000000000000000000000000e02"
	mrUser       resolved.Address = "0x00000000000000000000000000000000000000bb"
)

// mrEncoder is a dex that records what it was asked to encode and answers
// with calldata nobody could mistake for another dex's.
type mrEncoder struct {
	target          resolved.Address
	returnAmountPos *int
	calls           []builder.DexParamInput
}

func (e *mrEncoder) NeedWrapNative(context.Context, builder.NeedWrapNativeInput) (bool, error) {
	return true, nil
}

func (e *mrEncoder) GetDexParam(_ context.Context, input builder.DexParamInput) (builder.DexExchangeParam, error) {
	e.calls = append(e.calls, input)
	return builder.DexExchangeParam{
		NeedWrapNative:      true,
		ExchangeData:        resolved.HexBytes("0x12345678" + strings.TrimPrefix(string(e.target), "0x")),
		TargetExchange:      e.target,
		DexFuncHasRecipient: true,
		ReturnAmountPos:     e.returnAmountPos,
	}, nil
}

type mrRegistry map[string]*mrEncoder

func (registry mrRegistry) GetDexEncoder(_ context.Context, _ int, dexKey string) (builder.DexEncoder, error) {
	return registry[dexKey], nil
}

func mrSwap(src, dest resolved.Address, merged bool, exchange string, srcAmount resolved.DecimalString) builder.PriceRouteSwap {
	decimals := 18
	return builder.PriceRouteSwap{
		SrcToken:     src,
		DestToken:    dest,
		SrcDecimals:  &decimals,
		DestDecimals: &decimals,
		IsMergedSwap: merged,
		SwapExchanges: []builder.PriceRouteSwapExchange{
			{Exchange: exchange, Percent: 100, SrcAmount: srcAmount, DestAmount: srcAmount},
		},
	}
}

// Three routes, two of which start with the same A->B swap:
//
//	20%  A -> D
//	16%  A -> B -> D
//	64%  A -> B -> C -> D
//
// Pricing merges A->B: it is quoted once, for the 80% the two routes move.
func mrRequest() builder.BuildRequest {
	mergedSwap := mrSwap(mrTokenA, mrTokenB, false, "dexMerged", "800")
	mergedSwap.SwapExchanges[0].Fallback = &builder.PriceRouteSwapExchange{
		Exchange: "dexFallback", Percent: 100, SrcAmount: "800", DestAmount: "800",
	}

	return builder.BuildRequest{
		PriceRoute: builder.PriceRoute{
			Network:        1,
			BlockNumber:    1,
			ContractMethod: resolved.ContractMethodSwapExactAmountIn,
			Side:           resolved.SideSell,
			SrcToken:       mrTokenA,
			DestToken:      mrTokenD,
			SrcAmount:      "1000",
			DestAmount:     "1000",
			BestRoute: []builder.PriceRouteRoute{
				{Percent: 20, Swaps: []builder.PriceRouteSwap{
					mrSwap(mrTokenA, mrTokenD, false, "dexPlain", "200"),
				}},
				{Percent: 16, Swaps: []builder.PriceRouteSwap{
					mrSwap(mrTokenA, mrTokenB, true, "dexMerged", "160"),
					mrSwap(mrTokenB, mrTokenD, false, "dexShort", "160"),
				}},
				{Percent: 64, Swaps: []builder.PriceRouteSwap{
					mrSwap(mrTokenA, mrTokenB, true, "dexMerged", "640"),
					mrSwap(mrTokenB, mrTokenC, false, "dexLongFirst", "640"),
					mrSwap(mrTokenC, mrTokenD, false, "dexLongLast", "640"),
				}},
			},
			MergedSwaps: []builder.PriceRouteSwap{mergedSwap},
		},
		MinMaxAmount:      "1",
		UserAddress:       mrUser,
		PartnerAddress:    resolved.NullAddress,
		PartnerFeePercent: "0",
		Deadline:          "0",
		UUID:              "6f6f1b6c-3f6d-4c59-9f0e-2f3d7b2d9c11",
	}
}

func mrDeps(registry mrRegistry, factory executor.Factory) builder.Deps {
	return builder.Deps{
		EncodingContext: resolved.EncodingContext{
			Network:                   1,
			AugustusV6Address:         mrAugustus,
			WrappedNativeTokenAddress: mrWETH,
			ExecutorsAddresses: map[resolved.ExecutorType]resolved.Address{
				resolved.Executor02: mrExecutor02,
			},
		},
		AugustusV6ABI:   resolved.MustLoadAugustusV6ABI(),
		ExecutorFactory: factory,
		DexRegistry:     registry,
		Options:         builder.Options{SkipApprovalCheck: true},
	}
}

func mrNewRegistry() mrRegistry {
	registry := mrRegistry{}
	for index, dexKey := range []string{
		"dexPlain", "dexMerged", "dexFallback", "dexShort", "dexLongFirst", "dexLongLast",
	} {
		// a repeated digit: an address no padding or length in the calldata
		// can be mistaken for
		registry[dexKey] = &mrEncoder{
			target: resolved.Address("0x" + strings.Repeat(string("123456"[index]), 40)),
		}
	}
	return registry
}

var mrGroupStep = regexp.MustCompile(`0{40}[0-9a-f]{8}0000[0-9a-f]{4}00ff([0-9a-f]{4})`)

func TestBuildGenericEncodesMergedSwapOnce(t *testing.T) {
	registry := mrNewRegistry()
	out, err := builder.BuildGeneric(context.Background(), mrRequest(), mrDeps(registry, executor.NewFactory()))
	if err != nil {
		t.Fatalf("BuildGeneric() error = %v", err)
	}
	if out.ExecutorType != resolved.Executor02 {
		t.Fatalf("executor = %s, want Executor02", out.ExecutorType)
	}

	// A->B sits in two routes but is quoted once, for the amount of both,
	// and leaves its output on the executor for the fork to pick up.
	merged := registry["dexMerged"].calls
	if len(merged) != 1 {
		t.Fatalf("merged dex was asked for %d params, want 1", len(merged))
	}
	if merged[0].SrcAmount != "800" {
		t.Errorf("merged dex srcAmount = %s, want the merged 800", merged[0].SrcAmount)
	}
	if merged[0].Recipient != mrExecutor02 {
		t.Errorf("merged dex recipient = %s, want the executor", merged[0].Recipient)
	}

	// so is the fallback pricing attached to the merged swap
	fallback := registry["dexFallback"].calls
	if len(fallback) != 1 || fallback[0].SrcAmount != "800" || fallback[0].Recipient != mrExecutor02 {
		t.Errorf("fallback dex calls = %+v, want one for the merged 800 with the executor as recipient", fallback)
	}

	for _, dexKey := range []string{"dexPlain", "dexShort", "dexLongFirst", "dexLongLast"} {
		if calls := len(registry[dexKey].calls); calls != 1 {
			t.Errorf("%s was asked for %d params, want 1", dexKey, calls)
		}
	}

	// the merged swap and its fallback are one revertable group, which
	// measures its output: the fork that follows runs on it
	data := strings.TrimPrefix(string(out.TxObject.Data), "0x")
	groups := mrGroupStep.FindAllStringSubmatch(data, -1)
	if len(groups) != 1 {
		t.Fatalf("found %d revertable groups in the calldata, want 1", len(groups))
	}
	if flag := groups[0][1]; flag != "000b" {
		t.Errorf("group flag = 0x%s, want 0x000b (check the output balance)", flag)
	}
	if !strings.Contains(data, strings.TrimPrefix(string(registry["dexFallback"].target), "0x")) {
		t.Error("the fallback target is missing from the calldata")
	}
}

// The transaction around the bytecode does not depend on which Executor02
// encoder is served, and a merged route is never handed to the legacy one.
func TestBuildGenericMergedRouteIgnoresEncoderChoice(t *testing.T) {
	var transactions []resolved.HexBytes
	compared := 0

	for _, factory := range []executor.Factory{
		executor.NewFactory(),
		executor.NewFactory(executor.WithExecutor02MultiRouteEncoding()),
		executor.NewFactory(executor.WithExecutor02Comparison(executor.Executor02ComparisonOptions{
			OnComparison: func(executor.Executor02BytecodeComparison) { compared++ },
		})),
	} {
		out, err := builder.BuildGeneric(context.Background(), mrRequest(), mrDeps(mrNewRegistry(), factory))
		if err != nil {
			t.Fatalf("BuildGeneric() error = %v", err)
		}
		transactions = append(transactions, out.TxObject.Data)
	}

	if transactions[0] != transactions[1] || transactions[0] != transactions[2] {
		t.Error("the same merged route encodes differently under different factories")
	}
	if compared != 0 {
		t.Errorf("a merged route was compared %d times", compared)
	}
}

// Without merged swaps the same request is three independent routes: every
// exchange is quoted on its own, in BestRoute order, and both encoders agree.
func TestBuildGenericWithoutMergedSwapsComparesEncoders(t *testing.T) {
	req := mrRequest()
	req.PriceRoute.MergedSwaps = nil
	for routeIndex := range req.PriceRoute.BestRoute {
		for swapIndex := range req.PriceRoute.BestRoute[routeIndex].Swaps {
			req.PriceRoute.BestRoute[routeIndex].Swaps[swapIndex].IsMergedSwap = false
		}
	}

	var comparisons []executor.Executor02BytecodeComparison
	registry := mrNewRegistry()
	out, err := builder.BuildGeneric(context.Background(), req, mrDeps(registry, executor.NewFactory(
		executor.WithExecutor02Comparison(executor.Executor02ComparisonOptions{
			OnComparison: func(comparison executor.Executor02BytecodeComparison) {
				comparisons = append(comparisons, comparison)
			},
		}),
	)))
	if err != nil {
		t.Fatalf("BuildGeneric() error = %v", err)
	}

	if calls := registry["dexMerged"].calls; len(calls) != 2 ||
		calls[0].SrcAmount != "160" || calls[1].SrcAmount != "640" {
		t.Errorf("A->B calls = %+v, want one per route, for 160 and 640", calls)
	}
	if len(comparisons) != 1 || !comparisons[0].Match() {
		t.Fatalf("comparisons = %+v, want one that matches", comparisons)
	}
	if !strings.Contains(string(out.TxObject.Data), strings.TrimPrefix(string(comparisons[0].Legacy), "0x")) {
		t.Error("the served transaction does not carry the legacy bytecode")
	}

	// the legs handed to the encoders follow BestRoute
	positions := make([]string, len(comparisons[0].Input.ResolvedLegs))
	for index, leg := range comparisons[0].Input.ResolvedLegs {
		positions[index] = resolved.ResolvedLegRoutePositionKey(leg)
	}
	if want := []string{"0:0:0", "1:0:0", "1:1:0", "2:0:0", "2:1:0", "2:2:0"}; !reflect.DeepEqual(positions, want) {
		t.Errorf("leg positions = %v, want %v", positions, want)
	}
}

func TestPriceRouteKeepsMergedSwapsOnTheWire(t *testing.T) {
	encoded, err := json.Marshal(mrRequest().PriceRoute)
	if err != nil {
		t.Fatalf("marshal price route: %v", err)
	}

	var decoded builder.PriceRoute
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal price route: %v", err)
	}
	if len(decoded.MergedSwaps) != 1 || decoded.MergedSwaps[0].SwapExchanges[0].Fallback == nil {
		t.Errorf("mergedSwaps did not survive a round trip: %s", encoded)
	}
	if !decoded.BestRoute[1].Swaps[0].IsMergedSwap || decoded.BestRoute[0].Swaps[0].IsMergedSwap {
		t.Errorf("isMergedSwap did not survive a round trip: %s", encoded)
	}
}

var mrForkStep = regexp.MustCompile(`0{40}[0-9a-f]{12}([0-9a-f]{4})000a000b`)

// Routes that end in the same merged swap fork first, and the executor asks the
// token at the position in the fork's step how much of it the branches bought.
// Dexes that report their own output do not name that token, so the encoder has
// to: position 0 made the executor spend an arbitrary amount in the merged swap.
func TestBuildGenericForkPointsAtTheTokenItsBranchesBuy(t *testing.T) {
	for name, returnAmountPos := range map[string]*int{
		"branches report their output":  new(int),
		"branches measure their output": nil,
	} {
		t.Run(name, func(t *testing.T) {
			req := mrRequest()
			req.PriceRoute.BestRoute = []builder.PriceRouteRoute{
				{Percent: 40, Swaps: []builder.PriceRouteSwap{
					mrSwap(mrTokenA, mrTokenB, false, "dexShort", "400"),
					mrSwap(mrTokenB, mrTokenD, true, "dexMerged", "400"),
				}},
				{Percent: 60, Swaps: []builder.PriceRouteSwap{
					mrSwap(mrTokenA, mrTokenC, false, "dexLongFirst", "600"),
					mrSwap(mrTokenC, mrTokenB, false, "dexLongLast", "600"),
					mrSwap(mrTokenB, mrTokenD, true, "dexMerged", "600"),
				}},
			}
			req.PriceRoute.MergedSwaps = []builder.PriceRouteSwap{
				mrSwap(mrTokenB, mrTokenD, false, "dexMerged", "1000"),
			}
			registry := mrNewRegistry()
			registry["dexShort"].returnAmountPos = returnAmountPos
			registry["dexLongLast"].returnAmountPos = returnAmountPos

			out, err := builder.BuildGeneric(context.Background(), req, mrDeps(registry, executor.NewFactory()))
			if err != nil {
				t.Fatalf("BuildGeneric() error = %v", err)
			}

			data := strings.TrimPrefix(string(out.TxObject.Data), "0x")
			step := mrForkStep.FindStringSubmatchIndex(data)
			if step == nil {
				t.Fatal("no fork step in the calldata")
			}
			position, err := strconv.ParseInt(data[step[2]:step[3]], 16, 32)
			if err != nil {
				t.Fatal(err)
			}
			// the position counts from the 32-byte word that ends with the token
			token := data[step[1]:][(int(position)+40)*2:][:40]
			if want := strings.TrimPrefix(string(mrTokenB), "0x"); token != want {
				t.Errorf("the fork reads the balance of 0x%s, want 0x%s", token, want)
			}
		})
	}
}
