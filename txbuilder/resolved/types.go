package resolved

import (
	"encoding/json"

	ethabi "github.com/ethereum/go-ethereum/accounts/abi"
)

type Address string
type HexBytes string
type DecimalString string
type ExecutorType string
type Side string

const (
	Executor01   ExecutorType = "Executor01"
	Executor02   ExecutorType = "Executor02"
	Executor03   ExecutorType = "Executor03"
	ExecutorWETH ExecutorType = "WETH"
)

const (
	SideSell Side = "SELL"
	SideBuy  Side = "BUY"
)

const (
	ContractMethodSwapExactAmountIn     = "swapExactAmountIn"
	ContractMethodSwapExactAmountOut    = "swapExactAmountOut"
	ContractMethodSwapExactAmountInPro  = "swapExactAmountInPro"
	ContractMethodSwapExactAmountOutPro = "swapExactAmountOutPro"
)

const (
	ContractMethodSwapExactAmountInOnUniswapV2   = "swapExactAmountInOnUniswapV2"
	ContractMethodSwapExactAmountOutOnUniswapV2  = "swapExactAmountOutOnUniswapV2"
	ContractMethodSwapExactAmountInOnUniswapV3   = "swapExactAmountInOnUniswapV3"
	ContractMethodSwapExactAmountOutOnUniswapV3  = "swapExactAmountOutOnUniswapV3"
	ContractMethodSwapExactAmountInOnBalancerV2  = "swapExactAmountInOnBalancerV2"
	ContractMethodSwapExactAmountOutOnBalancerV2 = "swapExactAmountOutOnBalancerV2"
	ContractMethodSwapExactAmountInOnCurveV1     = "swapExactAmountInOnCurveV1"
	ContractMethodSwapExactAmountInOnCurveV2     = "swapExactAmountInOnCurveV2"
	ContractMethodSwapOnAugustusRFQTryBatchFill  = "swapOnAugustusRFQTryBatchFill"
	ContractMethodSwapExactAmountInOutOnMakerPSM = "swapExactAmountInOutOnMakerPSM"
)

const (
	NativeTokenAddress Address = "0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	NullAddress        Address = "0x0000000000000000000000000000000000000000"
)

type EncodingContext struct {
	Network                   int
	AugustusV6Address         Address
	WrappedNativeTokenAddress Address
	ExecutorsAddresses        map[ExecutorType]Address
}

type BuildDeps struct {
	EncodingContext                EncodingContext
	AugustusV6ABI                  *ethabi.ABI
	ExecutorBytecodeBuilderFactory ExecutorBytecodeBuilderFactory
}

type BuildInput struct {
	RoutePlan                 json.RawMessage   `json:"routePlan"`
	ResolvedLegs              []json.RawMessage `json:"resolvedLegs"`
	WethPlan                  *json.RawMessage  `json:"wethPlan,omitempty"`
	ExecutorType              ExecutorType      `json:"executorType"`
	ExecutorAddress           Address           `json:"executorAddress"`
	AugustusV6Address         Address           `json:"augustusV6Address"`
	WrappedNativeTokenAddress Address           `json:"wrappedNativeTokenAddress"`
	Network                   int               `json:"network"`
	SrcToken                  Address           `json:"srcToken"`
	DestToken                 Address           `json:"destToken"`
	SrcAmount                 DecimalString     `json:"srcAmount"`
	DestAmount                DecimalString     `json:"destAmount"`
	MinMaxAmount              DecimalString     `json:"minMaxAmount"`
	QuotedAmount              DecimalString     `json:"quotedAmount"`
	Side                      Side              `json:"side"`
	ContractMethod            string            `json:"contractMethod"`
	BlockNumber               int64             `json:"blockNumber"`
	UserAddress               Address           `json:"userAddress"`
	Beneficiary               Address           `json:"beneficiary"`
	Permit                    HexBytes          `json:"permit"`
	UUID                      string            `json:"uuid"`
	Fee                       json.RawMessage   `json:"fee"`
	Gas                       *GasInput         `json:"gas,omitempty"`
}

type DirectBuildInput struct {
	ContractMethod    string          `json:"contractMethod"`
	Params            json.RawMessage `json:"params"`
	UserAddress       Address         `json:"userAddress"`
	AugustusV6Address Address         `json:"augustusV6Address"`
	SrcToken          Address         `json:"srcToken"`
	SrcAmount         DecimalString   `json:"srcAmount"`
	MinMaxAmount      DecimalString   `json:"minMaxAmount"`
	Side              Side            `json:"side"`
	Network           int             `json:"network"`
	Gas               *GasInput       `json:"gas,omitempty"`
}

type GasInput struct {
	GasPrice             DecimalString `json:"gasPrice,omitempty"`
	MaxFeePerGas         DecimalString `json:"maxFeePerGas,omitempty"`
	MaxPriorityFeePerGas DecimalString `json:"maxPriorityFeePerGas,omitempty"`
}

type FeeInput struct {
	PartnerAddress      Address       `json:"partnerAddress"`
	PartnerFeePercent   DecimalString `json:"partnerFeePercent"`
	ReferrerAddress     *Address      `json:"referrerAddress,omitempty"`
	TakeSurplus         bool          `json:"takeSurplus"`
	IsCapSurplus        bool          `json:"isCapSurplus"`
	IsSurplusToUser     bool          `json:"isSurplusToUser"`
	IsDirectFeeTransfer bool          `json:"isDirectFeeTransfer"`
	IsSkipBlacklist     bool          `json:"isSkipBlacklist"`
	// PartnerShare is the partner's share of the fixed fee as a whole percent
	// (0-100). It is encoded only for the Pro contract methods; nil keeps the
	// contract default split (85% partner / 15% protocol).
	PartnerShare *DecimalString `json:"partnerShare,omitempty"`
}

type TxObject struct {
	From    Address       `json:"from"`
	To      Address       `json:"to"`
	Value   DecimalString `json:"value"`
	Data    HexBytes      `json:"data"`
	ChainID int           `json:"chainId"`

	GasPrice             DecimalString `json:"gasPrice,omitempty"`
	MaxFeePerGas         DecimalString `json:"maxFeePerGas,omitempty"`
	MaxPriorityFeePerGas DecimalString `json:"maxPriorityFeePerGas,omitempty"`

	// Gas is the gas limit an estimate produced, already carrying whatever
	// safety margin the caller applies. Empty when no estimate ran — the
	// caller asked to skip it, or the endpoint does not estimate at all —
	// and omitted from the wire in that case, because a gas limit of ""
	// is not a limit a wallet can use.
	//
	// Declared last on purpose. Key order here is the wire contract (see
	// TestTxObject_EmitsLegacyKeyOrder), so a field added anywhere else
	// would shift every key after it for a client reading this response as
	// an ordered map. Appending shifts nothing.
	Gas DecimalString `json:"gas,omitempty"`
}

type BuildOutput struct {
	Params       []any        `json:"params"`
	TxObject     TxObject     `json:"txObject"`
	ExecutorType ExecutorType `json:"executorType,omitempty"`
}

type DirectBuildDeps struct {
	AugustusV6ABI *ethabi.ABI
}

type DirectBuildOutput struct {
	ContractMethod string   `json:"contractMethod"`
	Params         []any    `json:"params"`
	TxObject       TxObject `json:"txObject"`
}
