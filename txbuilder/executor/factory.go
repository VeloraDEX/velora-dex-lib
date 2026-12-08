package executor

import (
	"fmt"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

// Factory creates the executor bytecode builders.
//
// Executor02 has two encoders. Executor02Builder is the original one;
// Executor02MultiRouteBuilder also encodes routes that share a merged swap and
// is meant to replace it. Until it does, the factory serves the original
// encoder for every route it can encode and the multi-route one only for the
// routes it cannot, so adopting this version changes no bytecode on its own.
// The options move a deployment the rest of the way:
// WithExecutor02Comparison runs both encoders and reports whether they agree,
// and WithExecutor02MultiRouteEncoding makes the multi-route encoder the one
// that is served.
type Factory struct {
	executor02MultiRouteEncoding bool
	executor02Comparison         *Executor02ComparisonOptions
}

type FactoryOption func(*Factory)

// WithExecutor02MultiRouteEncoding serves Executor02MultiRouteBuilder for
// every Executor02 route, not only for the ones with merged swaps.
func WithExecutor02MultiRouteEncoding() FactoryOption {
	return func(factory *Factory) {
		factory.executor02MultiRouteEncoding = true
	}
}

// WithExecutor02Comparison also encodes Executor02 routes with the encoder
// that is not being served and hands both results to options.OnComparison.
func WithExecutor02Comparison(options Executor02ComparisonOptions) FactoryOption {
	return func(factory *Factory) {
		factory.executor02Comparison = &options
	}
}

func NewFactory(options ...FactoryOption) Factory {
	factory := Factory{}
	for _, option := range options {
		option(&factory)
	}
	return factory
}

func (factory Factory) CreateExecutorBytecodeBuilder(
	executorType resolved.ExecutorType,
	context resolved.EncodingContext,
) (resolved.ExecutorBytecodeBuilder, error) {
	switch executorType {
	case resolved.Executor01:
		return NewExecutor01Builder(context), nil
	case resolved.Executor02:
		return executor02Router{
			legacy:          NewExecutor02Builder(context),
			multiRoute:      NewExecutor02MultiRouteBuilder(context),
			serveMultiRoute: factory.executor02MultiRouteEncoding,
			comparison:      factory.executor02Comparison,
		}, nil
	case resolved.Executor03:
		return NewExecutor03Builder(context), nil
	case resolved.ExecutorWETH:
		return NewWETHBuilder(), nil
	default:
		return nil, fmt.Errorf("executor type not supported by Go bytecode factory: %s", executorType)
	}
}
