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

const fullOneTimeProductInput = `{
 "listings":[{"languageCode":"en-US","title":"Gold"},{"languageCode":"zh-Hant-TW","description":"會員"}],
 "removeListings":["fr-FR"],
 "offerTags":[{"tag":"pro-1"},{"tag":"a"}],
 "taxAndComplianceSettings":{
   "regionalTaxConfigs":[{"regionCode":"US","eligibleForStreamingServiceTaxRate":false,"streamingTaxType":"STREAMING_TAX_TYPE_UNSPECIFIED"},{"regionCode":"DE","taxTier":"TAX_TIER_BOOKS_1"}],
   "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_THIRTEEN_AND_ABOVE"}],
   "productTaxCategoryCode":"PTC_123","isTokenizedDigitalAsset":false
 },
 "restrictedPaymentCountries":{"regionCodes":[]}
}`

func TestOneTimeProductChangesRoundTrip(t *testing.T) {
	for _, input := range []string{
		fullOneTimeProductInput,
		`{"listings":[{"languageCode":"es-419","title":"` + strings.Repeat("語", 55) + `","description":"` + strings.Repeat("語", 200) + `"}]}`,
		`{"offerTags":[]}`,
		`{"offerTags":[{"tag":"12345678901234567890"}]}`,
		`{"removeListings":["de-DE","fr-FR"]}`,
		`{"restrictedPaymentCountries":{"regionCodes":["JP","NL"]}}`,
		`{"taxAndComplianceSettings":{"isTokenizedDigitalAsset":false}}`,
	} {
		var changes oneTimeProductChanges
		if err := json.Unmarshal([]byte(input), &changes); err != nil {
			t.Fatal(err)
		}
		if err := changes.validate(); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(changes)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if json.Unmarshal(data, &got) != nil || json.Unmarshal([]byte(input), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("staging changed supplied values: got %s, want %s", data, input)
		}
	}
}

func TestOneTimeProductChangesStrictJSON(t *testing.T) {
	for _, input := range []string{
		`null`, `{"packageName":"com.example.app"}`, `{"productId":"premium"}`, `{"purchaseOptions":[]}`, `{"regionsVersion":{}}`,
		`{"removeTags":[]}`, `{"removeListings":[null]}`, `{"offerTags":null}`, `{"offerTags":[null]}`, `{"offerTags":[{"Tag":"pro"}]}`,
		`{"offerTags":[{"tag":"a","t\u0061g":"b"}]}`, `{"offerTags":[],"offerTags":[]}`,
		`{"listings":[{"languageCode":"en","benefits":[]}]}`, `{"listings":[{"languageCode":"en","description":null}]}`,
		`{"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{}}}`,
		`{"taxAndComplianceSettings":{"eeaWithdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE"}}`,
		`{"taxAndComplianceSettings":{"regionalTaxConfigs":[{"regionCode":"US","TaxTier":"TAX_TIER_NEWS_1"}]}}`,
		`{"taxAndComplianceSettings":{"regionalTaxConfigs":[{"regionCode":"US","eligibleForStreamingServiceTaxRate":null}]}}`,
		`{"restrictedPaymentCountries":{"regionCodes":null}}`,
	} {
		var c oneTimeProductChanges
		if err := json.Unmarshal([]byte(input), &c); err == nil {
			t.Errorf("accepted invalid JSON: %s", input)
		}
	}
	for _, input := range []string{`{"offerTags":[]}`, `{"taxAndComplianceSettings":{"regionalTaxConfigs":[]}}`} {
		var c subscriptionChanges
		if err := json.Unmarshal([]byte(input), &c); err == nil {
			t.Errorf("subscription accepted product-only fields: %s", input)
		}
	}
}

func TestOneTimeProductChangesValidation(t *testing.T) {
	rates := func(rows string) string { return `{"taxAndComplianceSettings":{"regionalTaxConfigs":[` + rows + `]}}` }
	const us = `{"regionCode":"US","taxTier":"TAX_TIER_NEWS_1"}`
	tags := make([]string, 21)
	for i := range tags {
		tags[i] = fmt.Sprintf(`{"tag":"t%d"}`, i)
	}
	for _, input := range []string{
		`{}`, `{"listings":[],"offerTags":[]}`, `{"removeListings":["en-US","en-us"]}`,
		`{"listings":[{"languageCode":"fr","title":"A"},{"languageCode":"FR","description":"B"}]}`,
		`{"listings":[{"languageCode":"fr","title":"B"}],"removeListings":["FR"]}`,
		`{"listings":[{"languageCode":"en"}]}`, `{"listings":[{"title":"B"}]}`,
		`{"listings":[{"languageCode":"en_US","title":"B"}]}`, `{"removeListings":["bad locale"]}`,
		`{"listings":[{"languageCode":"de","title":"  "}]}`, `{"listings":[{"languageCode":"de","description":""}]}`,
		`{"listings":[{"languageCode":"de","title":"` + strings.Repeat("語", 56) + `"}]}`,
		`{"listings":[{"languageCode":"de","description":"` + strings.Repeat("語", 201) + `"}]}`,
		`{"offerTags":[` + strings.Join(tags, ",") + `]}`, `{"offerTags":[{"tag":"x"},{"tag":"x"}]}`,
		`{"offerTags":[{}]}`, `{"offerTags":[{"tag":"-pro"}]}`, `{"offerTags":[{"tag":"pro-"}]}`,
		`{"offerTags":[{"tag":"Upper"}]}`, `{"offerTags":[{"tag":"123456789012345678901"}]}`,
		`{"restrictedPaymentCountries":{}}`, `{"restrictedPaymentCountries":{"regionCodes":["US","US"]}}`,
		`{"taxAndComplianceSettings":{}}`, `{"taxAndComplianceSettings":{"productTaxCategoryCode":" "}}`,
		`{"taxAndComplianceSettings":{"regionalProductAgeRatingInfos":[{"regionCode":"GB","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_EVERYONE"}]}}`,
		rates(""), rates(us + "," + us), rates(`{"regionCode":"US"}`), rates(`{"regionCode":"ZZ","taxTier":"TAX_TIER_BOOKS_1"}`),
		rates(`{"regionCode":"DE","taxTier":"INVALID"}`), rates(`{"regionCode":"US","streamingTaxType":"INVALID"}`),
		rates(`{"regionCode":"DE","eligibleForStreamingServiceTaxRate":false}`), rates(`{"regionCode":"GB","streamingTaxType":"STREAMING_TAX_TYPE_UNSPECIFIED"}`),
	} {
		var c oneTimeProductChanges
		if err := json.Unmarshal([]byte(input), &c); err != nil {
			t.Fatalf("decode %s: %v", input, err)
		}
		if err := c.validate(); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
}

func TestOneTimeProductChangesMCPSchema(t *testing.T) {
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_changes", "test", func(_ context.Context, _ struct{}, c oneTimeProductChanges) (stubResult, error) {
			return stubResult{Track: string(jsonRow(c))}, c.validate()
		})
		return nil
	})
	for _, raw := range []string{fullOneTimeProductInput, `{"offerTags":[]}`} {
		var input any
		if err := json.Unmarshal([]byte(raw), &input); err != nil {
			t.Fatal(err)
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_validate_changes", Arguments: input})
		if err != nil || res.IsError {
			t.Fatalf("MCP validation failed: %v, %v", res, err)
		}
		var out stubResult
		var got any
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(out.Track), &got); err != nil || !reflect.DeepEqual(got, input) {
			t.Fatalf("MCP changed supplied values: %s, %v", out.Track, err)
		}
	}
}
