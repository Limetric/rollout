package main

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const initialPurchaseRegion = `"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"5"}}]`

func TestPurchaseOptionChangesRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		create bool
		input  string
	}{
		{true, `{"buyOption":{},` + initialPurchaseRegion + `,"newRegionsConfig":{"availability":"AVAILABLE","usdPrice":{"currencyCode":"USD","units":"1"},"eurPrice":{"currencyCode":"EUR","nanos":500000000}}}`},
		{true, `{"rentOption":{"rentalPeriod":"P30D","expirationPeriod":"P1W"},` + initialPurchaseRegion + `}`},
		{false, `{"buyOption":{"multiQuantityEnabled":false,"legacyCompatible":false},"offerTags":[],"taxAndComplianceSettings":{"withdrawalRightType":"WITHDRAWAL_RIGHT_DIGITAL_CONTENT"}}`},
		{false, `{"rentOption":{"expirationPeriod":""}}`},
		{false, `{"rentOption":{"rentalPeriod":"P2D"}}`},
		{false, `{"offerTags":[{"tag":"week-1"}],"taxAndComplianceSettings":{"withdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE"}}`},
	} {
		var c purchaseOptionChanges
		if err := json.Unmarshal([]byte(tc.input), &c); err != nil {
			t.Fatal(err)
		}
		if err := c.validate(tc.create); err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		var a, b any
		if json.Unmarshal(got, &a) != nil || json.Unmarshal([]byte(tc.input), &b) != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("got %s, want %s", got, tc.input)
		}
	}
}

func TestPurchaseOptionChangesRejectInvalidInput(t *testing.T) {
	for _, input := range []string{
		`null`, `{"purchaseOptionId":"id"}`, `{"state":"ACTIVE"}`, `{"productId":"p"}`, `{"buyOption":null}`,
		`{"buyOption":{"legacyCompatible":false,"legacyCompatible":true}}`, `{"buyOption":{"LegacyCompatible":true}}`,
		`{"buyOption":{"rentalPeriod":"P2D"}}`, `{"rentOption":{"expirationPeriod":null}}`,
		`{"offerTags":[null]}`, `{"offerTags":[],"offerTags":[]}`, `{"offerTags":[{"tag":"test","extra":false}]}`,
		`{"buyOption":{},` + strings.Replace(initialPurchaseRegion, "units", "Units", 1) + `}`,
		`{"buyOption":{},` + strings.Replace(initialPurchaseRegion, `"units":"5"`, `"units":"","nanos":1`, 1) + `}`,
	} {
		var c purchaseOptionChanges
		if json.Unmarshal([]byte(input), &c) == nil {
			t.Errorf("decoded %s", input)
		}
	}
	for _, input := range []string{
		`{}`, `{"buyOption":{}}`, `{"rentOption":{}}`, `{"buyOption":{"legacyCompatible":true},"rentOption":{"rentalPeriod":"PT48H"}}`,
		`{"offerTags":[{"tag":"bad!"}]}`, `{"offerTags":[{"tag":"a"},{"tag":"a"}]}`,
		`{"taxAndComplianceSettings":{}}`, `{"taxAndComplianceSettings":{"withdrawalRightType":"WITHDRAWAL_RIGHT_TYPE_UNSPECIFIED"}}`,
		`{"rentOption":{"rentalPeriod":"P4D"}}`, `{"rentOption":{"expirationPeriod":"PT1H"}}`,
		`{"buyOption":{"legacyCompatible":true},` + initialPurchaseRegion + `}`,
		`{"offerTags":[],"newRegionsConfig":{"availability":"AVAILABLE"}}`,
	} {
		rejectPurchaseOptionChange(t, input, false)
	}
	for _, input := range []string{
		`{"buyOption":{}}`, `{` + initialPurchaseRegion + `}`, `{"rentOption":{"expirationPeriod":"PT24H"},` + initialPurchaseRegion + `}`,
		`{"rentOption":{"rentalPeriod":"PT48H","expirationPeriod":""},` + initialPurchaseRegion + `}`,
		`{"buyOption":{},` + initialPurchaseRegion + `,"newRegionsConfig":{"availability":"AVAILABLE"}}`,
		`{"rentOption":{"rentalPeriod":"PT48H"},` + strings.Replace(initialPurchaseRegion, "AVAILABLE", "AVAILABLE_IF_RELEASED", 1) + `}`,
		`{"buyOption":{},` + strings.Replace(initialPurchaseRegion, "AVAILABLE", "NO_LONGER_AVAILABLE", 1) + `}`,
		`{"buyOption":{},` + strings.Replace(initialPurchaseRegion, `"availability":"AVAILABLE",`, "", 1) + `}`,
		`{"buyOption":{},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE"}]}`,
		`{"buyOption":{},` + strings.Replace(initialPurchaseRegion, `"units":"5"`, `"units":"0"`, 1) + `}`,
	} {
		rejectPurchaseOptionChange(t, input, true)
	}
}

func rejectPurchaseOptionChange(t *testing.T, input string, create bool) {
	t.Helper()
	var c purchaseOptionChanges
	if err := json.Unmarshal([]byte(input), &c); err != nil {
		t.Fatal(err)
	}
	if c.validate(create) == nil {
		t.Errorf("accepted %s (create=%t)", input, create)
	}
}

func TestPurchaseOptionChangesRentalPairs(t *testing.T) {
	for rental, allowed := range map[string][]string{
		"PT48H": {"PT24H"}, "P2D": {"PT24H"}, "PT72H": {"PT24H", "PT48H"}, "P3D": {"PT24H", "PT48H"},
		"P30D": {"PT24H", "PT48H", "P1W"}, "P60D": {"P1M"},
	} {
		for _, expiration := range []string{"", "PT24H", "PT48H", "P1W", "P1M"} {
			valid := expiration == "" || slices.Contains(allowed, expiration)
			rent := map[string]any{"rentalPeriod": rental}
			if expiration != "" {
				rent["expirationPeriod"] = expiration
			}
			for _, change := range []purchaseRentChanges{{RentalPeriod: &rental}, {ExpirationPeriod: &expiration}, {RentalPeriod: &rental, ExpirationPeriod: &expiration}} {
				c := purchaseOptionChanges{Rent: &change}
				if err := c.validate(false); (err == nil) != (valid || change.RentalPeriod == nil || change.ExpirationPeriod == nil) {
					t.Errorf("input %s/%s: %v", rental, expiration, err)
				}
				if err := c.validateMerged(map[string]any{"rentOption": rent}); (err == nil) != valid {
					t.Errorf("merged %s/%s: %v", rental, expiration, err)
				}
			}
		}
	}
}
