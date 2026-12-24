package builder

import (
	"testing"

	"github.com/VeloraDEX/velora-dex-lib/txbuilder/resolved"
)

func TestPublicFeeInputForwardsPartnerShare(t *testing.T) {
	share := resolved.DecimalString("85")
	raw, err := marshalRaw(publicFeeInput{
		PartnerAddress:    "0x1230000000000000000000000000000000000123",
		PartnerFeePercent: "100",
		PartnerShare:      &share,
	})
	if err != nil {
		t.Fatalf("marshal fee input: %v", err)
	}
	fee, err := resolved.ParseFeeInput(resolved.BuildInput{Fee: raw})
	if err != nil {
		t.Fatalf("parse fee input: %v", err)
	}
	if fee.PartnerShare == nil || *fee.PartnerShare != share {
		t.Fatalf("partnerShare = %v, want %s", fee.PartnerShare, share)
	}
}

func TestPublicFeeInputOmitsPartnerShareWhenUnset(t *testing.T) {
	raw, err := marshalRaw(publicFeeInput{
		PartnerAddress:    "0x1230000000000000000000000000000000000123",
		PartnerFeePercent: "100",
	})
	if err != nil {
		t.Fatalf("marshal fee input: %v", err)
	}
	fee, err := resolved.ParseFeeInput(resolved.BuildInput{Fee: raw})
	if err != nil {
		t.Fatalf("parse fee input: %v", err)
	}
	if fee.PartnerShare != nil {
		t.Fatalf("partnerShare = %s, want nil", *fee.PartnerShare)
	}
}
