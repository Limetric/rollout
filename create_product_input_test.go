package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const initialProductListing = `{"languageCode":"en-US","title":"Gold","description":"Premium content"}`
const initialProductBuy = `{"purchaseOptionId":"buy","buyOption":{"multiQuantityEnabled":false,"legacyCompatible":true},"offerTags":[],"taxAndComplianceSettings":{"withdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE"},` + initialPurchaseRegion + `}`
const initialProductRent = `{"purchaseOptionId":"rent","rentOption":{"rentalPeriod":"P30D","expirationPeriod":"P1W"},` + initialPurchaseRegion + `}`
const fullProductCreation = `{"listings":[` + initialProductListing + `],"offerTags":[{"tag":"vip"}],"restrictedPaymentCountries":{"regionCodes":["DE"]},"taxAndComplianceSettings":{"regionalTaxConfigs":[{"regionCode":"US","eligibleForStreamingServiceTaxRate":false}]},"purchaseOptions":[` + initialProductBuy + `,` + initialProductRent + `]}`

func TestCreateProductInputRoundTrip(t *testing.T) {
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_product", "test", func(_ context.Context, _ struct{}, p createProductInput) (stubResult, error) {
			return stubResult{Track: string(jsonRow(p))}, p.validate()
		})
		return nil
	})
	var input any
	if err := json.Unmarshal([]byte(fullProductCreation), &input); err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_validate_product", Arguments: input})
	if err != nil || res.IsError {
		t.Fatalf("MCP validation failed: %v, %v", res, err)
	}
	var out stubResult
	if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	var got any
	if err := json.Unmarshal([]byte(out.Track), &got); err != nil || !reflect.DeepEqual(got, input) {
		t.Fatalf("MCP changed supplied product: %s, %v", out.Track, err)
	}
}

func TestCreateProductInputStrictJSON(t *testing.T) {
	for _, s := range []string{
		`null`, `{"packageName":"com.example.app"}`, `{"productId":"gold"}`, `{"removeListings":[]}`, `{"regionsVersion":{}}`,
		`{"purchaseOptions":[],"purchaseOptions":[]}`, `{"PurchaseOptions":[]}`, `{"purchaseOptions":null}`, `{"purchaseOptions":[null]}`,
		`{"listings":[{"Title":"Gold"}]}`, `{"listings":[{"title":"A","title":"B"}]}`, `{"offerTags":[null]}`,
		`{"purchaseOptions":[{"purchaseOptionId":null}]}`, `{"purchaseOptions":[{"state":"DRAFT"}]}`, `{"purchaseOptions":[{"offers":[]}]}`,
		`{"purchaseOptions":[{"purchaseOptionID":"x"}]}`, `{"purchaseOptions":[{"purchaseOptionId":"x","purchaseOptionId":"y"}]}`,
		`{"purchaseOptions":[{"buyOption":{"legacyCompatible":true,"legacyCompatible":false}}]}`,
		`{"purchaseOptions":[{"buyOption":{"LegacyCompatible":true}}]}`,
		`{"purchaseOptions":[{"buyOption":null}]}`, `{"purchaseOptions":[{"taxAndComplianceSettings":{"isTokenizedDigitalAsset":true}}]}`,
	} {
		var p createProductInput
		if err := json.Unmarshal([]byte(s), &p); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestCreateProductInputValidation(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{initialProductListing, ""}, {initialProductListing, initialProductListing + "," + strings.Replace(initialProductListing, "en-US", "en-us", 1)},
		{`"title":"Gold",`, ""}, {`,"description":"Premium content"`, ""}, {`"Gold"`, `"  "`},
		{`"vip"`, `"INVALID"`}, {`"DE"`, `"ZZ"`}, {`"US"`, `"us"`},
		{initialProductBuy + "," + initialProductRent, ""}, {`"rent"`, `"buy"`}, {`"rent"`, `"-rent"`}, {`"purchaseOptionId":"rent",`, ""},
		{initialProductRent, strings.Replace(initialProductBuy, `"buy"`, `"second"`, 1)},
		{`"rentOption"`, `"buyOption":{},"rentOption"`}, {`"P1W"`, `"P1M"`},
		{`"units":"5"`, `"units":"0"`}, {`"AVAILABLE"`, `"NO_LONGER_AVAILABLE"`},
		{initialPurchaseRegion, `"regionalPricingAndAvailabilityConfigs":[]`},
		{initialPurchaseRegion, `"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"1"}},{"regionCode":"US","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"2"}}]`},
	} {
		s := strings.Replace(fullProductCreation, tc.from, tc.to, 1)
		var p createProductInput
		if err := json.Unmarshal([]byte(s), &p); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
		if err := p.validate(); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestCreateProductInputOptionLimit(t *testing.T) {
	var p createProductInput
	if err := json.Unmarshal([]byte(fullProductCreation), &p); err != nil {
		t.Fatal(err)
	}
	for len(p.Options) < 100 {
		opt := p.Options[1]
		opt.ID = fmt.Sprintf("rent-%d", len(p.Options))
		p.Options = append(p.Options, opt)
	}
	if err := p.validate(); err != nil {
		t.Fatal(err)
	}
	opt := p.Options[1]
	opt.ID = "one-too-many"
	p.Options = append(p.Options, opt)
	if err := p.validate(); err == nil {
		t.Fatal("accepted 101 options")
	}
}
