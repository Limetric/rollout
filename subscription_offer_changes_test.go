package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const sampleOfferChange = `{"regionalConfigs":[{"regionCode":"US","newSubscriberAvailability":false}],"phases":[{"duration":"P7D","recurrenceCount":1,"regionalConfigs":[{"regionCode":"US","free":{}}]}]}`

func TestSubscriptionOfferChangesMCP(t *testing.T) {
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_offer", "test", func(_ context.Context, _ struct{}, c subscriptionOfferChanges) (stubResult, error) {
			return stubResult{Track: string(jsonRow(c))}, c.validate(false)
		})
		return nil
	})
	for _, input := range []string{
		sampleOfferChange,
		`{"targeting":{"acquisitionRule":{"scope":{"anySubscriptionInApp":{}}}}}`,
		`{"targeting":{"upgradeRule":{"scope":{"specificSubscriptionInApp":"basic"},"billingPeriodDuration":"P1M","oncePerUser":false}}}`,
		`{"targeting":{"retentionRule":{"scope":{"thisSubscription":{}},"allowMultipleClaims":true,"minDuration":"P3M","minOfferCooldownDuration":"P1Y"}}}`,
		`{"targeting":{"retentionPerUserRule":{}}}`,
		`{"offerTags":[],"clearStartTime":true,"clearEndTime":true,"clearTargeting":true,"removeRegions":["US"]}`,
		`{"phases":[{"duration":"P1M","recurrenceCount":52,"regionalConfigs":[{"regionCode":"FR","price":{"currencyCode":"EUR","nanos":1}},{"regionCode":"DE","relativeDiscount":0.25},{"regionCode":"US","absoluteDiscount":{"currencyCode":"USD","units":"1"}}],"otherRegionsConfig":{"absoluteDiscounts":{"usdPrice":{"currencyCode":"USD","units":"1"},"eurPrice":{"currencyCode":"EUR","units":"2"}}}}]}`,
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

func TestSubscriptionOfferChangesInvalid(t *testing.T) {
	for _, s := range []string{
		`{"phases":[{"duration":"P1M","recurrenceCount":1,"regionalConfigs":[{"regionCode":"US","relativeDiscount":0.2}],"otherRegionsConfig":{"otherRegionsPrices":{"usdPrice":{"currencyCode":"USD","units":"1"}}}}]}`,
		`{}`, `{"state":"DRAFT"}`, `{"productId":"premium"}`, `{"offerId":"intro"}`, `{"startTime":null}`, `{"clearTargeting":false}`, `{"clearStartTime":true,"startTime":"2028-04-04T00:00:00Z"}`,
		`{"endTime":"2028-01-01"}`, `{"startTime":"2030-01-01T00:00:00Z","endTime":"2030-01-01T01:00:00+01:00"}`,
		`{"regionalConfigs":[]}`, `{"regionalConfigs":[{"regionCode":"US"}]}`, `{"regionalConfigs":[{"regionCode":"US","newSubscriberAvailability":true}],"removeRegions":["US"]}`,
		`{"removeRegions":["DE","DE"]}`, `{"offerTags":[{"tag":"sale"},{"tag":"sale"}]}`, `{"otherRegionsConfig":{}}`,
		`{"targeting":{}}`, `{"targeting":{"acquisitionRule":{"scope":{"specificSubscriptionInApp":"other"}}}}`, `{"targeting":{"upgradeRule":{"scope":{"thisSubscription":{},"anySubscriptionInApp":{}}}}}`,
		`{"targeting":{"retentionRule":{"minOfferCooldownDuration":"P1M"}}}`, `{"targeting":{"retentionRule":{},"retentionPerUserRule":{}}}`,
		`{"targeting":{"retentionPerUserRule":{}},"clearTargeting":true}`, `{"phases":[]}`,
	} {
		var c subscriptionOfferChanges
		if err := json.Unmarshal([]byte(s), &c); err == nil && c.validate(false) == nil {
			t.Errorf("accepted %s", s)
		}
	}
	for _, pair := range [][2]string{
		{"P7D", "P1D"}, {"P7D", "P4Y"}, {"P7D", "3 days"}, {"P7D", "P0D"},
		{`"recurrenceCount":1`, `"recurrenceCount":0`}, {`"recurrenceCount":1`, `"recurrenceCount":2`},
		{`"free":{}`, `"Free":{}`}, {`"free":{}`, `"free":{},"free":{}`}, {`"free":{}`, `"free":{"price":1}`},
		{`"free":{}`, `"free":{},"relativeDiscount":0.4`}, {`"free":{}`, `"relativeDiscount":1`}, {`"free":{}`, `"relativeDiscount":0`},
		{`"free":{}`, `"price":{"currencyCode":"USD","units":"0"}`}, {`"free":{}`, `"price":{"currencyCode":"USD","units":3}`},
		{`"free":{}`, `"absoluteDiscount":{"currencyCode":"USD","nanos":1000000000}`},
		{`"regionCode":"US","free"`, `"regionCode":"FR","free"`},
		{`"phases":`, `"otherRegionsConfig":{"otherRegionsNewSubscriberAvailability":true},"phases":`},
	} {
		s := strings.Replace(sampleOfferChange, pair[0], pair[1], 1)
		if !json.Valid([]byte(s)) {
			t.Fatalf("invalid fixture %s", s)
		}
		var c subscriptionOfferChanges
		if err := json.Unmarshal([]byte(s), &c); err == nil && c.validate(true) == nil {
			t.Errorf("accepted %s", s)
		}
	}
}

func TestValidateFullOffer(t *testing.T) {
	value, _ := decodeRow([]byte(strings.Replace(sampleOfferChange, `,"newSubscriberAvailability":false`, "", 1)))
	doc := value.(map[string]any)
	doc["state"] = "DRAFT"
	if err := validateFullOffer(doc); err != nil {
		t.Fatal(err)
	}
	doc["regionalConfigs"] = []any{map[string]any{"regionCode": "DE"}}
	if err := validateFullOffer(doc); err == nil {
		t.Fatal("region mismatch accepted")
	}
}
