package executor

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

// Encoder test vectors exported from the TypeScript builder
// (paraswap-dex-lib, tests/v6, DUMP_VECTORS=<dir>): the executor route, the
// exchange params in the order the encoder indexes them, the WETH plan and
// the bytecode the TypeScript Executor02 builder produced for exactly that
// input. The file header records the TS commit.
type tsVectorFile struct {
	TsCommit string     `json:"tsCommit"`
	Vectors  []tsVector `json:"vectors"`
}

type tsVector struct {
	Name    string `json:"name"`
	Context struct {
		Network                   int              `json:"network"`
		AugustusV6Address         resolved.Address `json:"augustusV6Address"`
		WrappedNativeTokenAddress resolved.Address `json:"wrappedNativeTokenAddress"`
	} `json:"context"`
	PriceRoute struct {
		SrcToken    resolved.Address          `json:"srcToken"`
		DestToken   resolved.Address          `json:"destToken"`
		DestAmount  resolved.DecimalString    `json:"destAmount"`
		BestRoute   []resolved.RoutePlanRoute `json:"bestRoute"`
		MergedSwaps []resolved.RoutePlanSwap  `json:"mergedSwaps"`
	} `json:"priceRoute"`
	ExchangeParams    []resolved.DexExchangeBuildParam `json:"exchangeParams"`
	MaybeWethCallData *resolved.WethPlan               `json:"maybeWethCallData"`
	Bytecode          resolved.HexBytes                `json:"bytecode"`
}

func loadTSVectors(t *testing.T, name string) tsVectorFile {
	t.Helper()

	file, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("open TS vectors: %v", err)
	}
	defer file.Close()

	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("decompress TS vectors: %v", err)
	}
	defer reader.Close()

	var vectors tsVectorFile
	if err := json.NewDecoder(reader).Decode(&vectors); err != nil {
		t.Fatalf("decode TS vectors: %v", err)
	}
	if len(vectors.Vectors) == 0 {
		t.Fatalf("TS vector file %s carries no vectors", name)
	}
	return vectors
}

func (vector tsVector) encodingContext() resolved.EncodingContext {
	return resolved.EncodingContext{
		Network:                   vector.Context.Network,
		AugustusV6Address:         vector.Context.AugustusV6Address,
		WrappedNativeTokenAddress: vector.Context.WrappedNativeTokenAddress,
	}
}

func (vector tsVector) executorRoute() executorRoute {
	return executorRoute{
		SrcToken:   vector.PriceRoute.SrcToken,
		DestToken:  vector.PriceRoute.DestToken,
		DestAmount: vector.PriceRoute.DestAmount,
		BestRoute:  vector.PriceRoute.BestRoute,
	}
}

func assertTSBytecode(t *testing.T, tsCommit string, vector tsVector, bytecode resolved.HexBytes, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("BuildBytecode() error = %v", err)
	}
	want := strings.ToLower(string(vector.Bytecode))
	if got := strings.ToLower(string(bytecode)); got != want {
		t.Errorf("bytecode diverges from the TS builder (tsCommit %s)\n got: %s\nwant: %s", tsCommit, got, want)
	}
}

// The legacy builder on every route shape it supports — simple, multi and
// mega swaps, with and without revertable fallbacks.
func TestExecutor02TSVectors(t *testing.T) {
	vectors := loadTSVectors(t, "executor02_encoding_matrix_vectors.json.gz")

	for _, vector := range vectors.Vectors {
		t.Run(vector.Name, func(t *testing.T) {
			input := testBytecodeBuildInput(vector.executorRoute(), vector.ExchangeParams)
			input.WethPlan = vector.MaybeWethCallData

			bytecode, err := NewExecutor02Builder(vector.encodingContext()).BuildBytecode(input)
			assertTSBytecode(t, vectors.TsCommit, vector, bytecode, err)
		})
	}
}

// multiRouteBuildInput lays the exchange params of a vector, which are in
// encoding order, on the route positions their resolved legs carry.
func (vector tsVector) multiRouteBuildInput(t *testing.T) resolved.ExecutorBytecodeBuildInput {
	t.Helper()

	routePlan := resolved.RoutePlan{
		Routes:      vector.PriceRoute.BestRoute,
		MergedSwaps: vector.PriceRoute.MergedSwaps,
	}
	exchanges, err := resolved.EncodingRouteExchanges(routePlan)
	if err != nil {
		t.Fatalf("EncodingRouteExchanges() error = %v", err)
	}
	if len(exchanges) != len(vector.ExchangeParams) {
		t.Fatalf("vector carries %d exchange params for %d encoded exchanges", len(vector.ExchangeParams), len(exchanges))
	}

	resolvedLegs := make([]resolved.ResolvedLeg, len(exchanges))
	for index, exchange := range exchanges {
		resolvedLegs[index] = resolved.ResolvedLeg{
			RouteIndex:        exchange.RouteIndex,
			SwapIndex:         exchange.SwapIndex,
			SwapExchangeIndex: exchange.SwapExchangeIndex,
			ExchangeParam:     vector.ExchangeParams[index],
		}
	}

	return resolved.ExecutorBytecodeBuildInput{
		RoutePlan:    routePlan,
		ResolvedLegs: resolvedLegs,
		SrcToken:     vector.PriceRoute.SrcToken,
		DestToken:    vector.PriceRoute.DestToken,
		DestAmount:   vector.PriceRoute.DestAmount,
		WethPlan:     vector.MaybeWethCallData,
	}
}

// The multi-route builder on the same route shapes as the legacy builder,
// plus the ones only it can encode: routes that share a merged swap, with and
// without revertable fallbacks.
func TestExecutor02MultiRouteTSVectors(t *testing.T) {
	for _, file := range []string{
		"executor02_encoding_matrix_vectors.json.gz",
		"multi_route_encoding_vectors.json.gz",
		"multi_route_fallback_encoding_vectors.json.gz",
	} {
		vectors := loadTSVectors(t, file)

		for _, vector := range vectors.Vectors {
			t.Run(file+"/"+vector.Name, func(t *testing.T) {
				bytecode, err := NewExecutor02MultiRouteBuilder(vector.encodingContext()).
					BuildBytecode(vector.multiRouteBuildInput(t))
				assertTSBytecode(t, vectors.TsCommit, vector, bytecode, err)
			})
		}
	}
}
