package main

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fullSubscriptionInput = `{
 "listings":[{"languageCode":"en-US","description":"","benefits":[]},{"languageCode":"zh-Hant-TW","title":"會員","benefits":["A","B"]}],
 "removeListings":["fr-FR"],
 "taxAndComplianceSettings":{
   "taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false,"streamingTaxType":"STREAMING_TAX_TYPE_TELCO_VIDEO_SALES"},"DE":{"taxTier":"TAX_TIER_BOOKS_1"}},
   "regionalProductAgeRatingInfos":[{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_THIRTEEN_AND_ABOVE"}],
   "eeaWithdrawalRightType":"WITHDRAWAL_RIGHT_SERVICE",
   "productTaxCategoryCode":"PTC_123","isTokenizedDigitalAsset":false
 },
 "restrictedPaymentCountries":{"regionCodes":[]}
}`

func TestSubscriptionChangesRoundTrip(t *testing.T) {
	for _, input := range []string{
		fullSubscriptionInput,
		`{"listings":[{"languageCode":"es-419","description":"` + strings.Repeat("語", 200) + `","benefits":["a","b","c","d"]}]}`,
		`{"removeListings":["de-DE","fr-FR"]}`,
		`{"restrictedPaymentCountries":{"regionCodes":["JP","NL"]}}`,
		`{"taxAndComplianceSettings":{"isTokenizedDigitalAsset":false}}`,
	} {
		var changes subscriptionChanges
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

func TestSubscriptionChangesStrictJSON(t *testing.T) {
	for _, input := range []string{
		`null`, `{"productId":"premium"}`, `{"packageName":"com.example.app"}`, `{"archived":false}`, `{"basePlans":[]}`,
		`{"removeBenefits":["en-US"]}`, `{"removeListings":null}`, `{"removeListings":["en-US",null]}`,
		`{"Listings":[{"languageCode":"en-US","title":"x"}]}`,
		`{"listings":[],"listings":[]}`,
		`{"listings":[{"languageCode":"de","title":"A","t\u0069tle":"B"}]}`,
		`{"listings":[{"languageCode":"en","Title":"A"}]}`, `{"listings":[{"languageCode":"en","benefits":null}]}`,
		`{"listings":[{"languageCode":"en","benefits":["a",null]}]}`,
		`{"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"US":{"TaxTier":"TAX_TIER_BOOKS_1"}}}}`,
		`{"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"DE":{},"DE":{}}}}`,
		`{"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"US":{"eligibleForStreamingServiceTaxRate":false,"eligibleForStreamingServiceTaxRate":true}}}}`,
		`{"taxAndComplianceSettings":{"isTokenizedDigitalAsset":null}}`,
		`{"taxAndComplianceSettings":{"regionalProductAgeRatingInfos":[{"regionCode":"US","state":"ACTIVE"}]}}`,
		`{"restrictedPaymentCountries":{"regionCodes":null}}`,
	} {
		var c subscriptionChanges
		if err := json.Unmarshal([]byte(input), &c); err == nil {
			t.Errorf("accepted invalid JSON: %s", input)
		}
	}
}

func TestSubscriptionChangesValidation(t *testing.T) {
	tax := func(fields string) string { return `{"taxAndComplianceSettings":{` + fields + `}}` }
	rates := func(fields string) string { return tax(`"taxRateInfoByRegionCode":{` + fields + `}`) }
	const age = `{"regionCode":"US","productAgeRatingTier":"PRODUCT_AGE_RATING_TIER_EVERYONE"}`
	for _, input := range []string{
		`{}`, `{"listings":[],"removeListings":["de"]}`, `{"removeListings":["en-US","en-us"]}`,
		`{"listings":[{"languageCode":"en-US","title":"A"},{"languageCode":"EN-us","description":"B"}]}`,
		`{"listings":[{"languageCode":"fr","title":"B"}],"removeListings":["FR"]}`,
		`{"listings":[{"languageCode":"en"}]}`, `{"listings":[{"title":"B"}]}`,
		`{"listings":[{"languageCode":"en_US","title":"B"}]}`, `{"removeListings":["bad locale"]}`,
		`{"listings":[{"languageCode":"de","title":"  "}]}`,
		`{"listings":[{"languageCode":"de","description":"` + strings.Repeat("語", 201) + `"}]}`,
		`{"listings":[{"languageCode":"de","benefits":["a","b","c","d","e"]}]}`,
		`{"listings":[{"languageCode":"de","benefits":[" "]}]}`,
		`{"restrictedPaymentCountries":{}}`, `{"restrictedPaymentCountries":{"regionCodes":["US","US"]}}`,
		`{"restrictedPaymentCountries":{"regionCodes":["ZZ"]}}`, `{"restrictedPaymentCountries":{"regionCodes":["uk"]}}`,
		`{"restrictedPaymentCountries":{"regionCodes":["UK"]}}`,
		tax(""), tax(`"productTaxCategoryCode":" "`), tax(`"eeaWithdrawalRightType":"WITHDRAWAL_RIGHT_TYPE_UNSPECIFIED"`),
		tax(`"regionalProductAgeRatingInfos":[` + age + "," + age + `]`),
		tax(`"regionalProductAgeRatingInfos":[` + strings.Replace(age, "US", "CA", 1) + `]`),
		tax(`"regionalProductAgeRatingInfos":[` + strings.Replace(age, "EVERYONE", "UNKNOWN", 1) + `]`),
		rates(""), rates(`"DE":{}`), rates(`"EU":{"taxTier":"TAX_TIER_BOOKS_1"}`), rates(`"de":{"taxTier":"TAX_TIER_BOOKS_1"}`),
		rates(`"IN":{"taxTier":"TAX_TIER_UNSPECIFIED"}`), rates(`"US":{"streamingTaxType":"STREAMING_TAX_TYPE_UNKNOWN"}`),
		rates(`"DE":{"eligibleForStreamingServiceTaxRate":false}`), rates(`"GB":{"streamingTaxType":"STREAMING_TAX_TYPE_TELCO_AUDIO_RENTAL"}`),
	} {
		var c subscriptionChanges
		if err := json.Unmarshal([]byte(input), &c); err != nil {
			t.Fatalf("decode %s: %v", input, err)
		}
		if err := c.validate(); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
}

func TestSubscriptionChangesMCPSchema(t *testing.T) {
	// Exercise the generated input schema with dynamic region keys and
	// explicit clears before any API reads or confirmation staging.
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_changes", "test", func(_ context.Context, _ struct{}, args UpdateSubscriptionArgs) (stubResult, error) {
			if args.Changes == nil {
				return stubResult{}, errors.New("missing changes")
			}
			if err := args.Changes.validate(); err != nil {
				return stubResult{}, err
			}
			return stubResult{Track: string(jsonRow(args.Changes))}, nil
		})
		return nil
	})
	var input any
	if err := json.Unmarshal([]byte(fullSubscriptionInput), &input); err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_validate_changes", Arguments: map[string]any{"product_id": "premium", "changes": input}})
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
