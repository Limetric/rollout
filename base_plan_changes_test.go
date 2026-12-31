package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const initialBasePlanMarket = `"regionalConfigs":[{"regionCode":"FR","newSubscriberAvailability":true,"price":{"currencyCode":"EUR","units":"5"}}]`
const autoPlanInput = `{"autoRenewingBasePlanType":{"billingPeriodDuration":"P1W","gracePeriodDuration":"P7D","accountHoldDuration":"P23D","prorationMode":"SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE","resubscribeState":"RESUBSCRIBE_STATE_ACTIVE","legacyCompatible":false},"transitionTargetConfig":{"productId":"gold","basePlanId":"weekly"},` + initialBasePlanMarket + `}`
const installmentPlanInput = `{"installmentsBasePlanType":{"billingPeriodDuration":"P1M","committedPaymentsCount":3,"renewalType":"RENEWAL_TYPE_RENEWS_WITH_COMMITMENT"},` + initialBasePlanMarket + `}`

func TestBasePlanChangesMCP(t *testing.T) {
	for _, tc := range []struct {
		create bool
		raw    string
	}{
		{true, autoPlanInput}, {true, installmentPlanInput},
		{true, `{"prepaidBasePlanType":{"billingPeriodDuration":"P3D","timeExtension":"TIME_EXTENSION_INACTIVE"},` + initialBasePlanMarket + `}`},
		{false, `{"autoRenewingBasePlanType":{"legacyCompatible":false,"legacyCompatibleSubscriptionOfferId":"","accountHoldDuration":""},"offerTags":[],"clearTransitionTarget":true}`},
		{false, `{"installmentsBasePlanType":{"gracePeriodDuration":"P0D","accountHoldDuration":"P60D"}}`},
		{false, `{"prepaidBasePlanType":{"timeExtension":"TIME_EXTENSION_ACTIVE"}}`},
	} {
		cs := connectTestMCP(t, func(_ context.Context, s *mcp.Server) error {
			addTool(&toolRegistrar{server: s, prefix: "play_"}, struct{}{}, "validate_plan", "test", func(_ context.Context, _ struct{}, c basePlanChanges) (stubResult, error) {
				return stubResult{Track: string(jsonRow(c))}, c.validate(tc.create)
			})
			return nil
		})
		var input any
		if err := json.Unmarshal([]byte(tc.raw), &input); err != nil {
			t.Fatal(err)
		}
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "play_validate_plan", Arguments: input})
		if err != nil || res.IsError {
			t.Fatalf("MCP validation failed for %s: %v, %v", tc.raw, res, err)
		}
		var out stubResult
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &out); err != nil {
			t.Fatal(err)
		}
		var got any
		if err := json.Unmarshal([]byte(out.Track), &got); err != nil || !reflect.DeepEqual(got, input) {
			t.Fatalf("MCP changed supplied plan: %s, %v", out.Track, err)
		}
	}
}

func TestBasePlanChangesStrictJSON(t *testing.T) {
	for _, input := range []string{
		`null`, `{"state":"DRAFT"}`, `{"basePlanId":"monthly"}`, `{"productId":"gold"}`, `{"clearTransitionTarget":false}`,
		`{"offerTags":[],"offerTags":[]}`, `{"offerTags":[null]}`, `{"AutoRenewingBasePlanType":{}}`,
		`{"autoRenewingBasePlanType":{"legacyCompatible":null}}`, `{"autoRenewingBasePlanType":{"LegacyCompatible":true}}`,
		`{"autoRenewingBasePlanType":{"legacyCompatible":true,"legacyCompatible":false}}`,
		`{"installmentsBasePlanType":{"legacyCompatible":true}}`, `{"prepaidBasePlanType":{"gracePeriodDuration":"P2D"}}`,
		`{"regionalConfigs":[{"regionCode":"US","price":{"currencyCode":"USD","Units":"2"}}]}`,
		`{"transitionTargetConfig":{"basePlanID":"plan"}}`, `{"autoRenewingBasePlanType":{"gracePeriodDuration":""}}`,
	} {
		var c basePlanChanges
		if err := json.Unmarshal([]byte(input), &c); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
}

func TestBasePlanChangesValidation(t *testing.T) {
	reject := func(input string, create bool) {
		t.Helper()
		var c basePlanChanges
		if err := json.Unmarshal([]byte(input), &c); err != nil {
			t.Fatalf("decoding %s: %v", input, err)
		}
		if err := c.validate(create); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	for _, raw := range []string{
		`{}`, `{"offerTags":[{"tag":"a"},{"tag":"a"}]}`, `{"autoRenewingBasePlanType":{}}`,
		`{"autoRenewingBasePlanType":{"billingPeriodDuration":"P1M"}}`, `{"prepaidBasePlanType":{"billingPeriodDuration":"P1D"}}`,
		`{"installmentsBasePlanType":{"committedPaymentsCount":3}}`, `{"installmentsBasePlanType":{"renewalType":"RENEWAL_TYPE_RENEWS_WITHOUT_COMMITMENT"}}`,
		`{"prepaidBasePlanType":{"timeExtension":"TIME_EXTENSION_UNSPECIFIED"}}`, `{"autoRenewingBasePlanType":{"resubscribeState":"RESUBSCRIBE_STATE_UNSPECIFIED"}}`,
		`{"installmentsBasePlanType":{"prorationMode":"other"}}`, `{"autoRenewingBasePlanType":{"gracePeriodDuration":"P1W"}}`,
		`{"autoRenewingBasePlanType":{"accountHoldDuration":"P61D"}}`, `{"autoRenewingBasePlanType":{"legacyCompatibleSubscriptionOfferId":"Bad"}}`,
		`{"autoRenewingBasePlanType":{"legacyCompatible":false,"legacyCompatibleSubscriptionOfferId":"offer"}}`,
		`{"transitionTargetConfig":{"productId":"gold"}}`, `{"transitionTargetConfig":{"productId":"gold","basePlanId":"weekly"},"clearTransitionTarget":true}`,
		`{"prepaidBasePlanType":{"timeExtension":"TIME_EXTENSION_ACTIVE"},"clearTransitionTarget":true}`, `{` + initialBasePlanMarket + `}`,
	} {
		reject(raw, false)
	}
	for _, raw := range []string{
		`{` + initialBasePlanMarket + `}`, `{"prepaidBasePlanType":{"billingPeriodDuration":"P3D"}}`,
		`{"prepaidBasePlanType":{"timeExtension":"TIME_EXTENSION_ACTIVE"},` + initialBasePlanMarket + `}`,
		strings.Replace(autoPlanInput, "P1W", "P3D", 1), strings.Replace(autoPlanInput, "P7D", "P8D", 1), strings.Replace(autoPlanInput, "P23D", "P22D", 1),
		strings.Replace(autoPlanInput, "P23D", "P54D", 1), strings.Replace(autoPlanInput, "FR", "IN", 1), strings.Replace(autoPlanInput, "false", "true", 1),
		strings.Replace(autoPlanInput, `"newSubscriberAvailability":true,`, "", 1),
		strings.Replace(autoPlanInput, `"transitionTargetConfig"`, `"prepaidBasePlanType":{"billingPeriodDuration":"P1M"},"transitionTargetConfig"`, 1),
		strings.Replace(installmentPlanInput, "P1M", "P1Y", 1), strings.Replace(installmentPlanInput, ":3", ":2", 1), strings.Replace(installmentPlanInput, ":3", ":25", 1),
		strings.Replace(installmentPlanInput, "FR", "US", 1), strings.Replace(installmentPlanInput, "RENEWAL_TYPE_RENEWS_WITH_COMMITMENT", "RENEWAL_TYPE_UNSPECIFIED", 1),
	} {
		reject(raw, true)
	}
}

func TestBasePlanChangesMergedRecovery(t *testing.T) {
	for _, tc := range []struct {
		patch, period, grace, hold string
		valid                      bool
	}{
		{`"gracePeriodDuration":"P7D"`, "P1W", "P7D", "P53D", true},
		{`"gracePeriodDuration":"P8D"`, "P1W", "P8D", "P30D", false},
		{`"gracePeriodDuration":"P29D"`, "P4W", "P29D", "P30D", false},
		{`"accountHoldDuration":"P24D"`, "P1M", "P5D", "P24D", false},
		{`"accountHoldDuration":"P56D"`, "P1M", "P5D", "P56D", false},
		{`"accountHoldDuration":""`, "P1M", "P0D", "", true},
		{`"accountHoldDuration":"P0D"`, "P1M", "P30D", "P0D", true},
	} {
		var c basePlanChanges
		if err := json.Unmarshal([]byte(`{"autoRenewingBasePlanType":{`+tc.patch+`}}`), &c); err != nil {
			t.Fatal(err)
		}
		if err := c.validate(false); err != nil {
			t.Fatal(err)
		}
		plan := map[string]any{"autoRenewingBasePlanType": map[string]any{"billingPeriodDuration": tc.period, "gracePeriodDuration": tc.grace, "accountHoldDuration": tc.hold}}
		if err := c.validateMerged(plan); (err == nil) != tc.valid {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
