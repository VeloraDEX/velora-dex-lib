package resolved

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"
)

const testPartnerAddress Address = "0x1230000000000000000000000000000000000123"

func testPartnerShare(value string) *DecimalString {
	share := DecimalString(value)
	return &share
}

// expectedPartnerAndFee builds the packed value by hand from the Augustus V6
// bit layout: partner in bits 96-255, fee percent in bits 0-13, flags in bits
// 89-95 and the partner share of the fixed fee in bits 16-22.
func expectedPartnerAndFee(t *testing.T, feePercent int64, flagBits []uint, partnerShare int64) *big.Int {
	t.Helper()
	partner, ok := new(big.Int).SetString(strings.TrimPrefix(string(testPartnerAddress), "0x"), 16)
	if !ok {
		t.Fatalf("parse test partner address")
	}
	out := new(big.Int).Lsh(partner, 96)
	out.Or(out, big.NewInt(feePercent))
	for _, bit := range flagBits {
		out.Or(out, new(big.Int).Lsh(big.NewInt(1), bit))
	}
	out.Or(out, new(big.Int).Lsh(big.NewInt(partnerShare), 16))
	return out
}

func TestBuildFeesV6_PartnerShareEncodedForProMethods(t *testing.T) {
	cases := []struct {
		name         string
		partnerShare string
	}{
		{name: "default split value", partnerShare: "85"},
		{name: "protocol takes all", partnerShare: "0"},
		{name: "partner keeps all", partnerShare: "100"},
		{name: "custom split", partnerShare: "37"},
	}
	for _, method := range []string{ContractMethodSwapExactAmountInPro, ContractMethodSwapExactAmountOutPro} {
		for _, tc := range cases {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				got, err := BuildFeesV6(FeeInput{
					PartnerAddress:      testPartnerAddress,
					PartnerFeePercent:   "100",
					IsDirectFeeTransfer: true,
					PartnerShare:        testPartnerShare(tc.partnerShare),
				}, method)
				if err != nil {
					t.Fatalf("BuildFeesV6: %v", err)
				}
				share, _ := new(big.Int).SetString(tc.partnerShare, 10)
				want := expectedPartnerAndFee(t, 100, []uint{91, 89}, share.Int64())
				if got.Cmp(want) != 0 {
					t.Fatalf("partnerAndFee = %s, want %s", got, want)
				}
			})
		}
	}
}

func TestBuildFeesV6_PartnerShareOmittedKeepsDefaultSplit(t *testing.T) {
	got, err := BuildFeesV6(FeeInput{
		PartnerAddress:      testPartnerAddress,
		PartnerFeePercent:   "100",
		IsDirectFeeTransfer: true,
	}, ContractMethodSwapExactAmountInPro)
	if err != nil {
		t.Fatalf("BuildFeesV6: %v", err)
	}
	// no custom split flag (bit 89) and nothing in bits 16-22
	want := expectedPartnerAndFee(t, 100, []uint{91}, 0)
	if got.Cmp(want) != 0 {
		t.Fatalf("partnerAndFee = %s, want %s", got, want)
	}
}

func TestBuildFeesV6_PartnerShareIgnoredForNonProMethods(t *testing.T) {
	for _, method := range []string{
		ContractMethodSwapExactAmountIn,
		ContractMethodSwapExactAmountOut,
		ContractMethodSwapExactAmountInOnUniswapV2,
	} {
		t.Run(method, func(t *testing.T) {
			fee := FeeInput{
				PartnerAddress:      testPartnerAddress,
				PartnerFeePercent:   "100",
				IsCapSurplus:        true,
				IsDirectFeeTransfer: true,
			}
			want, err := BuildFeesV6(fee, method)
			if err != nil {
				t.Fatalf("BuildFeesV6 without partnerShare: %v", err)
			}
			fee.PartnerShare = testPartnerShare("37")
			got, err := BuildFeesV6(fee, method)
			if err != nil {
				t.Fatalf("BuildFeesV6 with partnerShare: %v", err)
			}
			if got.Cmp(want) != 0 {
				t.Fatalf("partnerShare changed non-Pro partnerAndFee: got %s, want %s", got, want)
			}
		})
	}
}

func TestBuildFeesV6_PartnerShareKeepsOtherFlags(t *testing.T) {
	got, err := BuildFeesV6(FeeInput{
		PartnerAddress:      testPartnerAddress,
		PartnerFeePercent:   "200",
		IsCapSurplus:        true,
		IsSurplusToUser:     true,
		IsDirectFeeTransfer: true,
		IsSkipBlacklist:     true,
		PartnerShare:        testPartnerShare("85"),
	}, ContractMethodSwapExactAmountOutPro)
	if err != nil {
		t.Fatalf("BuildFeesV6: %v", err)
	}
	want := expectedPartnerAndFee(t, 200, []uint{93, 92, 91, 90, 89}, 85)
	if got.Cmp(want) != 0 {
		t.Fatalf("partnerAndFee = %s, want %s", got, want)
	}
}

func TestBuildFeesV6_RejectsInvalidPartnerShare(t *testing.T) {
	for _, value := range []string{"101", "127", "-1", "8.5", "", "abc"} {
		t.Run(value, func(t *testing.T) {
			_, err := BuildFeesV6(FeeInput{
				PartnerAddress:    testPartnerAddress,
				PartnerFeePercent: "100",
				PartnerShare:      testPartnerShare(value),
			}, ContractMethodSwapExactAmountInPro)
			if err == nil || !strings.Contains(err.Error(), "fee.partnerShare") {
				t.Fatalf("expected fee.partnerShare error, got %v", err)
			}
		})
	}
}

func TestParseFeeInput_PartnerShare(t *testing.T) {
	fee, err := ParseFeeInput(BuildInput{
		Fee: json.RawMessage(`{"partnerAddress":"` + string(testPartnerAddress) + `","partnerFeePercent":"100","partnerShare":"85"}`),
	})
	if err != nil {
		t.Fatalf("ParseFeeInput: %v", err)
	}
	if fee.PartnerShare == nil || *fee.PartnerShare != "85" {
		t.Fatalf("partnerShare = %v, want 85", fee.PartnerShare)
	}

	fee, err = ParseFeeInput(BuildInput{
		Fee: json.RawMessage(`{"partnerAddress":"` + string(testPartnerAddress) + `","partnerFeePercent":"100"}`),
	})
	if err != nil {
		t.Fatalf("ParseFeeInput: %v", err)
	}
	if fee.PartnerShare != nil {
		t.Fatalf("partnerShare = %v, want nil when omitted", *fee.PartnerShare)
	}
}
