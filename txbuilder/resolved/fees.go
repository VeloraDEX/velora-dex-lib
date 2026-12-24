package resolved

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
)

type feePackParams struct {
	partner             Address
	feePercent          DecimalString
	isTakeSurplus       bool
	isCapSurplus        bool
	isSurplusToUser     bool
	isDirectFeeTransfer bool
	isReferral          bool
	isSkipBlacklist     bool
	// partnerShare is the partner's share of the fixed fee as a whole percent,
	// nil when the contract default split applies
	partnerShare *big.Int
}

const maxPartnerSharePercent = 100

func ParseFeeInput(input BuildInput) (FeeInput, error) {
	var fee *FeeInput
	if len(input.Fee) == 0 {
		return FeeInput{}, fmt.Errorf("fee is required")
	}
	if err := json.Unmarshal(input.Fee, &fee); err != nil {
		return FeeInput{}, fmt.Errorf("parse fee: %w", err)
	}
	if fee == nil {
		return FeeInput{}, fmt.Errorf("fee is required")
	}
	return *fee, nil
}

// BuildFeesV6 packs the partnerAndFee argument of the Augustus V6 swap methods.
// fee.PartnerShare is encoded only for the Pro contract methods and ignored for
// every other method.
func BuildFeesV6(fee FeeInput, contractMethod string) (*big.Int, error) {
	if fee.ReferrerAddress != nil {
		return packPartnerAndFeeData(feePackParams{
			partner:             *fee.ReferrerAddress,
			feePercent:          "0",
			isTakeSurplus:       fee.TakeSurplus,
			isCapSurplus:        fee.IsCapSurplus,
			isSurplusToUser:     fee.IsSurplusToUser,
			isDirectFeeTransfer: fee.IsDirectFeeTransfer,
			isReferral:          true,
			isSkipBlacklist:     fee.IsSkipBlacklist,
		})
	}

	var partnerShare *big.Int
	if fee.PartnerShare != nil && IsProContractMethod(contractMethod) {
		share, err := parsePartnerShare(*fee.PartnerShare)
		if err != nil {
			return nil, err
		}
		partnerShare = share
	}

	return packPartnerAndFeeData(feePackParams{
		partner:             fee.PartnerAddress,
		feePercent:          fee.PartnerFeePercent,
		isTakeSurplus:       fee.TakeSurplus,
		isCapSurplus:        fee.IsCapSurplus,
		isSurplusToUser:     fee.IsSurplusToUser,
		isDirectFeeTransfer: fee.IsDirectFeeTransfer,
		isReferral:          false,
		isSkipBlacklist:     fee.IsSkipBlacklist,
		partnerShare:        partnerShare,
	})
}

func packPartnerAndFeeData(params feePackParams) (*big.Int, error) {
	feePercent, err := parseDecimalBigInt(params.feePercent, "feePercent")
	if err != nil {
		return nil, err
	}

	partner := params.partner
	if feePercent.Sign() == 0 && !params.isTakeSurplus && !params.isReferral {
		partner = NullAddress
	}

	partnerAddress, err := parseAddressBigInt(partner, "partner")
	if err != nil {
		return nil, err
	}

	partnerBits := new(big.Int).Lsh(partnerAddress, 96)
	flagBits := new(big.Int)

	if feePercent.Sign() != 0 {
		if feePercent.Sign() < 0 {
			return nil, fmt.Errorf("feePercent bitwise operation requires non-negative value: %s", params.feePercent)
		}
		flagBits.And(feePercent, feePercentBasisPointsMask())
	} else {
		if params.isTakeSurplus {
			flagBits.Or(flagBits, oneShifted(95))
		} else if params.isReferral {
			flagBits.Or(flagBits, oneShifted(94))
		}
	}

	if params.isSkipBlacklist {
		flagBits.Or(flagBits, oneShifted(93))
	}
	if params.isCapSurplus {
		flagBits.Or(flagBits, oneShifted(92))
	}
	if params.isDirectFeeTransfer {
		flagBits.Or(flagBits, oneShifted(91))
	}
	if params.isSurplusToUser {
		flagBits.Or(flagBits, oneShifted(90))
	}
	// Pro methods only: bit 89 enables the custom fixed fee split and
	// bits 16-22 carry the partner share as a whole percent
	if params.partnerShare != nil {
		flagBits.Or(flagBits, oneShifted(89))
		flagBits.Or(flagBits, new(big.Int).Lsh(params.partnerShare, 16))
	}

	return partnerBits.Or(partnerBits, flagBits), nil
}

func parsePartnerShare(value DecimalString) (*big.Int, error) {
	if err := assertDecimalAmountString(value, "fee.partnerShare"); err != nil {
		return nil, err
	}
	share, err := parseDecimalBigInt(value, "fee.partnerShare")
	if err != nil {
		return nil, err
	}
	if share.Cmp(big.NewInt(maxPartnerSharePercent)) > 0 {
		return nil, fmt.Errorf("fee.partnerShare must be a whole percent between 0 and %d: %s", maxPartnerSharePercent, value)
	}
	return share, nil
}

func parseDecimalBigInt(value DecimalString, field string) (*big.Int, error) {
	out, ok := new(big.Int).SetString(string(value), 10)
	if !ok {
		return nil, fmt.Errorf("%s must be a decimal integer: %s", field, value)
	}
	return out, nil
}

func parseAddressBigInt(value Address, field string) (*big.Int, error) {
	// Address casing is validated by the resolved boundary before fee packing.
	raw := strings.TrimPrefix(string(value), "0x")
	if len(raw) != 40 {
		return nil, fmt.Errorf("%s must be a 20-byte hex address: %s", field, value)
	}
	out, ok := new(big.Int).SetString(raw, 16)
	if !ok {
		return nil, fmt.Errorf("%s must be a hex address: %s", field, value)
	}
	return out, nil
}

func feePercentBasisPointsMask() *big.Int {
	return big.NewInt(0x3fff)
}

func oneShifted(bits uint) *big.Int {
	return new(big.Int).Lsh(big.NewInt(1), bits)
}
