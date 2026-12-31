package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const productOfferInputPreOrder = `{"preOrderOffer":{"startTime":"2030-01-01T00:00:00Z","endTime":"2030-01-08T00:00:00Z","releaseTime":"2030-01-08T00:00:00Z","priceChangeBehavior":"PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST"},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","noOverride":{}}]}`

func TestProductOfferChangesMCP(t *testing.T) {
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_offer", "test", func(_ context.Context, _ struct{}, c productOfferChanges) (stubResult, error) {
			return stubResult{Track: string(jsonRow(c))}, c.validate(false)
		})
		return nil
	})
	for _, input := range []string{
		productOfferInputPreOrder,
		`{"discountedOffer":{"startTime":"2031-02-02T00:00:00Z","redemptionLimit":"50"},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","absoluteDiscount":{"currencyCode":"USD","units":"1","nanos":1}},{"regionCode":"DE","availability":"AVAILABLE","relativeDiscount":0.2}]}`,
		`{"gameRewardOffer":{"redemptionLimit":"0"},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"FR","availability":"AVAILABLE","free":{}}]}`,
		`{"gameRewardOffer":{}}`,
		`{"offerTags":[],"removeRegions":["FR"],"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"NO_LONGER_AVAILABLE"},{"regionCode":"DE","noOverride":{}}]}`,
	} {
		var want any
		if err := json.Unmarshal([]byte(input), &want); err != nil {
			t.Fatal(err)
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_validate_offer", Arguments: want})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %v", input, res, err)
		}
		var out stubResult
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal([]byte(out.Track), &got); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("expected %s, got %s: %v", input, out.Track, err)
		}
	}
}

func TestProductOfferChangesInvalid(t *testing.T) {
	for _, input := range []string{
		`{}`, `{"state":"DRAFT"}`, `{"regionsVersion":{"version":"2025/03"}}`, `{"offerId":"sale"}`, `{"productId":"gold"}`,
		`{"discountedOffer":null}`, `{"DiscountedOffer":{}}`, `{"discountedOffer":{},"discountedOffer":{}}`, `{"discountedOffer":{},"gameRewardOffer":{}}`,
		`{"gameRewardOffer":{"startTime":"2030-01-01T00:00:00Z"}}`, `{"preOrderOffer":{}}`, `{"discountedOffer":{"startTime":""}}`,
		`{"discountedOffer":{"startTime":"2030-01-01T00:00:00Z","endTime":"2030-01-01T01:00:00+01:00"}}`,
		`{"discountedOffer":{"endTime":"2030-01-01"}}`, `{"gameRewardOffer":{"redemptionLimit":"-1"}}`,
		`{"discountedOffer":{"redemptionLimit":1}}`, `{"discountedOffer":{"redemptionLimit":"51"}}`, `{"gameRewardOffer":{"redemptionLimit":"01"}}`,
		`{"offerTags":[{"tag":"sale"},{"tag":"sale"}]}`, `{"offerTags":null}`, `{"removeRegions":[]}`, `{"removeRegions":["FR","FR"]}`,
		`{"regionalPricingAndAvailabilityConfigs":[]}`, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US"}]}`,
		`{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","noOverride":{}}],"removeRegions":["US"]}`,
		`{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","noOverride":{}},{"regionCode":"US","relativeDiscount":0.2}]}`,
	} {
		var c productOfferChanges
		if err := json.Unmarshal([]byte(input), &c); err == nil && c.validate(false) == nil {
			t.Errorf("accepted %s", input)
		}
	}
	for _, pair := range [][2]string{
		{"T00:00:00Z", "T00:00:00+24:00"}, {"2030-01-01", "2030-01-09"}, {`"releaseTime":"2030-01-08`, `"releaseTime":"2030-01-07`}, {"TWO_POINT_LOWEST", "UNKNOWN"},
		{`"regionCode":"US"`, `"regionCode":"ZZ"`}, {"AVAILABLE", "NO_LONGER_AVAILABLE"}, {`"availability":"AVAILABLE",`, ""}, {`,"noOverride":{}`, ""},
		{`"noOverride":{}`, `"noOverride":{},"relativeDiscount":0.4`}, {`"noOverride":{}`, `"free":{"junk":1}`},
		{`"noOverride":{}`, `"relativeDiscount":0`}, {`"noOverride":{}`, `"relativeDiscount":1`},
		{`"noOverride":{}`, `"absoluteDiscount":{"currencyCode":"USD","units":"0"}`},
		{`"noOverride":{}`, `"absoluteDiscount":{"currencyCode":"USD","units":5}`},
		{`"noOverride":{}`, `"absoluteDiscount":{"currencyCode":"USD","nanos":1000000000}`},
	} {
		input := strings.Replace(productOfferInputPreOrder, pair[0], pair[1], 1)
		if !json.Valid([]byte(input)) {
			t.Fatal(input)
		}
		var c productOfferChanges
		if err := json.Unmarshal([]byte(input), &c); err == nil && c.validate(true) == nil {
			t.Errorf("accepted %s", input)
		}
	}
}

func TestValidateFullProductOffer(t *testing.T) {
	doc := map[string]any{"offerId": "gold", "state": "DRAFT", "gameRewardOffer": map[string]any{}}
	r := map[string]any{"regionCode": "US", "availability": "NO_LONGER_AVAILABLE", "free": map[string]any{}}
	doc["regionalPricingAndAvailabilityConfigs"] = []any{r}
	if err := validateFullProductOffer(doc); err != nil {
		t.Fatal(err)
	}
	delete(r, "free")
	if err := validateFullProductOffer(doc); err == nil {
		t.Fatal("missing pricing mode accepted")
	}
	r["relativeDiscount"] = 0.25
	if err := validateFullProductOffer(doc); err == nil {
		t.Fatal("non-free reward accepted")
	}
}
