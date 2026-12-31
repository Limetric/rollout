package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const subscriptionInputListing = `"listings":[{"languageCode":"en-US","title":"Gold","benefits":["Offline"],"description":"Gold features"}]`

func subscriptionPlanInput(id, plan string) string {
	return `{"basePlanId":"` + id + `",` + plan[1:]
}

func TestCreateSubscriptionInputRoundTrip(t *testing.T) {
	isolateState(t)
	cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
		addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_subscription", "test", func(_ context.Context, _ struct{}, p createSubscriptionInput) (stubResult, error) {
			return stubResult{Track: string(jsonRow(p))}, p.validate()
		})
		return nil
	})
	full := `{` + subscriptionInputListing + `,"taxAndComplianceSettings":{"isTokenizedDigitalAsset":false},"restrictedPaymentCountries":{"regionCodes":["DE"]},"basePlans":[` + subscriptionPlanInput("monthly", newAutoPlan) + "," + subscriptionPlanInput("yearly", newPrepaidPlan) + "," + subscriptionPlanInput("installments", newInstallmentsPlan) + `]}`
	for _, raw := range []string{"{" + subscriptionInputListing + "}", full} {
		var input any
		if err := json.Unmarshal([]byte(raw), &input); err != nil {
			t.Fatal(err)
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_validate_subscription", Arguments: input})
		if err != nil || res.IsError {
			t.Fatalf("validation failed: %v, %v", res, err)
		}
		var out stubResult
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal([]byte(out.Track), &got); err != nil || !reflect.DeepEqual(got, input) {
			t.Fatalf("MCP changed subscription: %s, %v", out.Track, err)
		}
	}
}

func TestCreateSubscriptionInputRejectsInvalid(t *testing.T) {
	isolateState(t)
	monthly := subscriptionPlanInput("monthly", newAutoPlan)
	legacy := strings.Replace(monthly, `"billingPeriodDuration"`, `"legacyCompatible":true,"billingPeriodDuration"`, 1)
	with := func(plans string) string { return "{" + subscriptionInputListing + `,"basePlans":[` + plans + `]}` }
	for name, raw := range map[string]string{
		"empty":                `{}`,
		"no title":             `{"listings":[{"languageCode":"en-US","description":"No title"}]}`,
		"duplicate locale":     `{"listings":[{"languageCode":"en-US","title":"Gold"},{"languageCode":"en-us","title":"Premium"}]}`,
		"blank benefit":        strings.Replace(with(""), "Offline", " ", 1),
		"invalid tax":          `{` + subscriptionInputListing + `,"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"FR":{"eligibleForStreamingServiceTaxRate":true}}}}`,
		"duplicate country":    `{` + subscriptionInputListing + `,"restrictedPaymentCountries":{"regionCodes":["DE","DE"]}}`,
		"conflicting id":       `{` + subscriptionInputListing + `,"productId":"other"}`,
		"wrong case":           strings.Replace(with(monthly), "basePlans", "BasePlans", 1),
		"wrong plan case":      with(strings.Replace(monthly, "basePlanId", "basePlanID", 1)),
		"duplicate key":        `{` + subscriptionInputListing + `,"basePlans":[],"basePlans":[]}`,
		"null plans":           `{` + subscriptionInputListing + `,"basePlans":null}`,
		"null plan":            with("null"),
		"invalid id":           with(subscriptionPlanInput("bad_id", newAutoPlan)),
		"duplicate plan":       with(monthly + "," + monthly),
		"multiple legacy":      with(legacy + "," + strings.Replace(legacy, "monthly", "other", 1)),
		"mixed types":          with(`{"prepaidBasePlanType":{"billingPeriodDuration":"P1Y"},` + monthly[1:]),
		"state":                with(`{"state":"DRAFT",` + monthly[1:]),
		"transition":           with(`{"transitionTargetConfig":{"productId":"other","basePlanId":"yearly"},` + monthly[1:]),
		"clear":                with(`{"clearTransitionTarget":false,` + monthly[1:]),
		"offer":                with(strings.Replace(monthly, `"billingPeriodDuration"`, `"legacyCompatibleSubscriptionOfferId":"","billingPeriodDuration"`, 1)),
		"duplicate region":     with(strings.Replace(monthly, `"IN"`, `"US"`, 1)),
		"missing availability": with(strings.Replace(monthly, `"newSubscriberAvailability":true,`, "", 1)),
		"negative":             with(strings.Replace(monthly, `"49"`, `"-1"`, 1)),
		"defaults":             with(strings.Replace(monthly, `"EUR"`, `"USD"`, 1)),
	} {
		t.Run(name, func(t *testing.T) {
			var input createSubscriptionInput
			if err := json.Unmarshal([]byte(raw), &input); err == nil && input.validate() == nil {
				t.Fatalf("accepted %s", raw)
			}
		})
	}
}
