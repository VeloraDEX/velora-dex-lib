package executor

import (
	"errors"
	"strings"
	"testing"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

func buildWithFactory(
	t *testing.T,
	factory Factory,
	vector tsVector,
) (resolved.HexBytes, error) {
	t.Helper()
	builder, err := factory.CreateExecutorBytecodeBuilder(resolved.Executor02, vector.encodingContext())
	if err != nil {
		t.Fatalf("CreateExecutorBytecodeBuilder() error = %v", err)
	}
	return builder.BuildBytecode(vector.multiRouteBuildInput(t))
}

// Every route the legacy encoder can encode: the two encoders must agree on
// all of them, which is what running the comparison on live traffic checks.
func TestExecutor02ComparisonAgreesOnEveryRouteWithoutMergedSwaps(t *testing.T) {
	vectors := loadTSVectors(t, "executor02_encoding_matrix_vectors.json.gz")

	var comparisons []Executor02BytecodeComparison
	factory := NewFactory(WithExecutor02Comparison(Executor02ComparisonOptions{
		OnComparison: func(comparison Executor02BytecodeComparison) {
			comparisons = append(comparisons, comparison)
		},
	}))

	for _, vector := range vectors.Vectors {
		bytecode, err := buildWithFactory(t, factory, vector)
		// what is served is unaffected by the comparison
		assertTSBytecode(t, vectors.TsCommit, vector, bytecode, err)
	}

	if len(comparisons) != len(vectors.Vectors) {
		t.Fatalf("OnComparison ran %d times for %d builds", len(comparisons), len(vectors.Vectors))
	}
	for index, comparison := range comparisons {
		if !comparison.Match() {
			t.Errorf("encoders disagree on %s:\n    legacy: %s (%v)\nmultiRoute: %s (%v)",
				vectors.Vectors[index].Name,
				comparison.Legacy, comparison.LegacyErr,
				comparison.MultiRoute, comparison.MultiRouteErr)
		}
		if comparison.Legacy == "" || comparison.MultiRoute == "" {
			t.Errorf("%s: a comparison must carry both bytecodes", vectors.Vectors[index].Name)
		}
	}
}

func TestExecutor02FactoryServesTheConfiguredEncoder(t *testing.T) {
	plain := loadTSVectors(t, "executor02_encoding_matrix_vectors.json.gz").Vectors[0]
	merged := loadTSVectors(t, "multi_route_encoding_vectors.json.gz")

	t.Run("routes with merged swaps always go to the multi-route encoder", func(t *testing.T) {
		var compared []Executor02BytecodeComparison
		factories := map[string]Factory{
			"default":     NewFactory(),
			"multi-route": NewFactory(WithExecutor02MultiRouteEncoding()),
			"comparison": NewFactory(WithExecutor02Comparison(Executor02ComparisonOptions{
				OnComparison: func(comparison Executor02BytecodeComparison) {
					compared = append(compared, comparison)
				},
			})),
		}

		// one fixture of the set is a plain megaswap, kept as a control
		withoutMergedSwaps := 0
		for _, vector := range merged.Vectors {
			if !resolved.HasMergedSwaps(vector.multiRouteBuildInput(t).RoutePlan) {
				withoutMergedSwaps++
			}
		}
		if withoutMergedSwaps == len(merged.Vectors) {
			t.Fatal("the multi-route vectors carry no merged swaps")
		}

		for name, factory := range factories {
			for _, vector := range merged.Vectors {
				bytecode, err := buildWithFactory(t, factory, vector)
				if err != nil {
					t.Fatalf("%s factory: %s: BuildBytecode() error = %v", name, vector.Name, err)
				}
				if !strings.EqualFold(string(bytecode), string(vector.Bytecode)) {
					t.Errorf("%s factory: %s: bytecode diverges from the TS builder", name, vector.Name)
				}
			}
		}

		// the legacy encoder has no say on a merged route, so only the routes
		// both encoders know are compared
		if len(compared) != withoutMergedSwaps {
			t.Fatalf("OnComparison ran %d times, want %d: once per route without merged swaps",
				len(compared), withoutMergedSwaps)
		}
		for _, comparison := range compared {
			if resolved.HasMergedSwaps(comparison.Input.RoutePlan) {
				t.Error("a route with merged swaps was compared")
			}
			if !comparison.Match() {
				t.Errorf("encoders disagree: %+v", comparison)
			}
		}
	})

	t.Run("the comparison labels the encoders the same whichever is served", func(t *testing.T) {
		for name, options := range map[string][]FactoryOption{
			"legacy served":      nil,
			"multi-route served": {WithExecutor02MultiRouteEncoding()},
		} {
			var got *Executor02BytecodeComparison
			factory := NewFactory(append(options, WithExecutor02Comparison(Executor02ComparisonOptions{
				OnComparison: func(comparison Executor02BytecodeComparison) { got = &comparison },
			}))...)

			bytecode, err := buildWithFactory(t, factory, plain)
			if err != nil {
				t.Fatalf("%s: BuildBytecode() error = %v", name, err)
			}
			if got == nil {
				t.Fatalf("%s: OnComparison did not run", name)
			}
			if !got.Match() || got.Legacy != bytecode || got.MultiRoute != bytecode {
				t.Errorf("%s: comparison = %+v, want both encoders at the served bytecode", name, *got)
			}
		}
	})

	t.Run("ShouldCompare decides per build", func(t *testing.T) {
		enabled := false
		compared := 0
		factory := NewFactory(WithExecutor02Comparison(Executor02ComparisonOptions{
			ShouldCompare: func(resolved.ExecutorBytecodeBuildInput) bool { return enabled },
			OnComparison:  func(Executor02BytecodeComparison) { compared++ },
		}))

		if _, err := buildWithFactory(t, factory, plain); err != nil {
			t.Fatalf("BuildBytecode() error = %v", err)
		}
		if compared != 0 {
			t.Fatalf("compared %d builds while ShouldCompare said no", compared)
		}

		enabled = true
		if _, err := buildWithFactory(t, factory, plain); err != nil {
			t.Fatalf("BuildBytecode() error = %v", err)
		}
		if compared != 1 {
			t.Fatalf("compared %d builds after ShouldCompare said yes, want 1", compared)
		}
	})

	t.Run("a panic in the hooks cannot fail a build", func(t *testing.T) {
		for name, options := range map[string]Executor02ComparisonOptions{
			"OnComparison": {
				OnComparison: func(Executor02BytecodeComparison) { panic("observer bug") },
			},
			"ShouldCompare": {
				ShouldCompare: func(resolved.ExecutorBytecodeBuildInput) bool { panic("sampler bug") },
				OnComparison:  func(Executor02BytecodeComparison) {},
			},
		} {
			bytecode, err := buildWithFactory(t, NewFactory(WithExecutor02Comparison(options)), plain)
			if err != nil {
				t.Fatalf("%s panic: BuildBytecode() error = %v", name, err)
			}
			if !strings.EqualFold(string(bytecode), string(plain.Bytecode)) {
				t.Errorf("%s panic: bytecode diverges from the TS builder", name)
			}
		}
	})
}

func TestCompareExecutor02Bytecode(t *testing.T) {
	vector := loadTSVectors(t, "executor02_encoding_matrix_vectors.json.gz").Vectors[0]

	comparison := CompareExecutor02Bytecode(vector.encodingContext(), vector.multiRouteBuildInput(t))
	if !comparison.Match() {
		t.Fatalf("encoders disagree: %+v", comparison)
	}
	if !strings.EqualFold(string(comparison.Legacy), string(vector.Bytecode)) {
		t.Errorf("legacy bytecode diverges from the TS builder")
	}

	// both encoders refuse the same input the same way
	empty := CompareExecutor02Bytecode(vector.encodingContext(), resolved.ExecutorBytecodeBuildInput{})
	if empty.LegacyErr == nil || empty.MultiRouteErr == nil {
		t.Fatalf("expected both encoders to reject an empty input, got %+v", empty)
	}
	if !empty.Match() {
		t.Errorf("encoders reject an empty input differently: %v vs %v", empty.LegacyErr, empty.MultiRouteErr)
	}
}

func TestExecutor02BytecodeComparisonMatch(t *testing.T) {
	boom := errors.New("boom")

	cases := []struct {
		name       string
		comparison Executor02BytecodeComparison
		want       bool
	}{
		{"same bytecode", Executor02BytecodeComparison{Legacy: "0xabcd", MultiRoute: "0xabcd"}, true},
		{"same bytecode in different case", Executor02BytecodeComparison{Legacy: "0xABCD", MultiRoute: "0xabcd"}, true},
		{"different bytecode", Executor02BytecodeComparison{Legacy: "0xabcd", MultiRoute: "0xabce"}, false},
		{"same error", Executor02BytecodeComparison{LegacyErr: boom, MultiRouteErr: errors.New("boom")}, true},
		{"different errors", Executor02BytecodeComparison{LegacyErr: boom, MultiRouteErr: errors.New("bang")}, false},
		{"only the legacy encoder fails", Executor02BytecodeComparison{LegacyErr: boom, MultiRoute: "0xabcd"}, false},
		{"only the multi-route encoder fails", Executor02BytecodeComparison{Legacy: "0xabcd", MultiRouteErr: boom}, false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := testCase.comparison.Match(); got != testCase.want {
				t.Errorf("Match() = %t, want %t", got, testCase.want)
			}
		})
	}
}
