package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

const pricedSubscription = `{
	"packageName":"com.example.app","productId":"premium",
	"listings":[{"languageCode":"en-US","title":"Premium"}],
	"basePlans":[
		{"basePlanId":"monthly","state":"ACTIVE",
		 "autoRenewingBasePlanType":{"billingPeriodDuration":"P1M","gracePeriodDuration":"P3D"},
		 "offerTags":[{"tag":"featured"}],
		 "regionalConfigs":[
			{"regionCode":"IN","newSubscriberAvailability":true,"price":{"currencyCode":"INR","units":"149"}},
			{"regionCode":"US","newSubscriberAvailability":false,"price":{"currencyCode":"USD","units":"3","nanos":990000000}},
			{"regionCode":"DE","price":{"currencyCode":"EUR","units":"5"}}]},
		{"basePlanId":"yearly","state":"INACTIVE",
		 "prepaidBasePlanType":{"billingPeriodDuration":"P1Y"},
		 "regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"999"}}]}
	]}`

const pricedSubscriptionPath = "/androidpublisher/v3/applications/com.example.app/subscriptions/premium"

func TestSetBasePlanPricesPreservesLatestPlans(t *testing.T) {
	isolateState(t)
	fake := subscriptionAPI()
	fake.subscriptions["premium"] = pricedSubscription
	api := fake.handler(t)
	client := newTestClient(t, api)
	ctx := context.Background()

	preview, err := runSetBasePlanPrices(ctx, client, SetBasePlanPricesArgs{
		ProductID: "premium", BasePlanID: "monthly", Prices: []string{"IN:INR:199.50"},
	})
	if err != nil {
		t.Fatal(err)
	}
	const path = pricedSubscriptionPath
	const quote = "POST /androidpublisher/v3/applications/com.example.app/pricing:convertRegionPrices"
	if preview.Applied || preview.ConfirmToken == "" || !reflect.DeepEqual(api.calls(), []string{"GET " + path, quote}) {
		t.Fatalf("want read-only preview with token, got %+v, calls %v", preview, api.calls())
	}
	for _, want := range []string{"monthly", "premium", "IN: INR 149 → INR 199.5", "few hours", "legacy", "2026/01"} {
		if !strings.Contains(strings.ToLower(preview.Preview), strings.ToLower(want)) {
			t.Errorf("preview missing %q:\n%s", want, preview.Preview)
		}
	}

	// A colleague closed India to new subscribers after the preview.
	latest := strings.Replace(pricedSubscription, `"newSubscriberAvailability":true`, `"newSubscriberAvailability":false`, 1)
	fake.subscriptions["premium"] = latest
	applied, err := runSetBasePlanPrices(ctx, client, SetBasePlanPricesArgs{Confirm: preview.ConfirmToken})
	if err != nil || !applied.Applied {
		t.Fatalf("confirm = %+v, err = %v", applied, err)
	}
	if !reflect.DeepEqual(api.calls(), []string{"GET " + path, quote, "GET " + path, "PATCH " + path}) {
		t.Fatalf("want a fresh read and a single patch, got %v", api.calls())
	}
	query, err := url.ParseQuery(fake.queries[path])
	if err != nil || query.Get("updateMask") != "basePlans" || query.Get("regionsVersion.version") != "2026/01" {
		t.Errorf("patch query = %v, err = %v", query, err)
	}

	// Compare every field in both plans, including settings absent from the read tool's summary.
	expected := strings.Replace(latest, `"units":"149"`, `"units":"199","nanos":500000000`, 1)
	assertPlanPricePatch(t, fake.patches[path], expected)
}

func assertPlanPricePatch(t *testing.T, body, expected string) {
	t.Helper()
	var want, got map[string]any
	if err := json.Unmarshal([]byte(expected), &want); err != nil {
		t.Fatal(err)
	}
	delete(want, "listings")
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("patch = %v, want %v", got, want)
	}
}

func TestSetBasePlanPricesMultipleRegions(t *testing.T) {
	isolateState(t)
	fake := subscriptionAPI()
	fake.subscriptions["premium"] = pricedSubscription
	client := newTestClient(t, fake.handler(t))
	ctx := context.Background()
	args := SetBasePlanPricesArgs{
		ProductID: "premium", BasePlanID: "monthly", Prices: []string{"IN:INR:199", "US:USD:4.01", "DE:EUR:5.00"},
	}
	preview, err := runSetBasePlanPrices(ctx, client, args)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"IN: INR 149 → INR 199", "US: USD 3.99 → USD 4.01"} {
		if !strings.Contains(preview.Preview, want) {
			t.Errorf("preview missing %q:\n%s", want, preview.Preview)
		}
	}
	if strings.Contains(preview.Preview, "EUR") {
		t.Errorf("unchanged price in preview: %s", preview.Preview)
	}

	// A one-cent change to just the US price must also stop the India write.
	fake.subscriptions["premium"] = strings.Replace(pricedSubscription, "990000000", "980000000", 1)
	_, err = applyConfirmed(ctx, client, "set_base_plan_prices", preview.ConfirmToken)
	if err == nil || !strings.Contains(err.Error(), "preview") || len(fake.patches)+len(fake.posts) != 0 {
		t.Fatalf("want stale preview rejection without writes, got err = %v, patches = %v, posts = %v", err, fake.patches, fake.posts)
	}

	preview, err = runSetBasePlanPrices(ctx, client, args)
	if err != nil || !strings.Contains(preview.Preview, "3.98") {
		t.Fatalf("want fresh US price, got %+v, err = %v", preview, err)
	}
	applied, err := applyConfirmed(ctx, client, "set_base_plan_prices", preview.ConfirmToken)
	if err != nil || !applied.Applied || len(fake.patches) != 1 {
		t.Fatalf("confirm = %+v, err = %v, patches = %v", applied, err, fake.patches)
	}
	expected := strings.NewReplacer(
		`"units":"149"`, `"units":"199","nanos":0`,
		`"units":"3","nanos":990000000`, `"units":"4","nanos":10000000`,
	).Replace(pricedSubscription)
	assertPlanPricePatch(t, fake.patches[pricedSubscriptionPath], expected)
}

func TestSetBasePlanPricesRejectsInvalidOrUnchangedRequests(t *testing.T) {
	isolateState(t)
	fake := subscriptionAPI()
	fake.subscriptions["premium"] = pricedSubscription
	client := newTestClient(t, fake.handler(t))
	for _, tc := range []struct {
		name, plan string
		prices     []string
	}{
		{"unknown plan", "weekly", []string{"IN:INR:199"}},
		{"no prices", "monthly", nil},
		{"unknown region", "monthly", []string{"IN:INR:199", "CA:CAD:2"}},
		{"wrong currency", "monthly", []string{"IN:USD:199"}},
		{"duplicate", "monthly", []string{"IN:INR:199", "IN:INR:299"}},
		{"missing amount", "monthly", []string{"IN:INR"}},
		{"zero", "monthly", []string{"IN:INR:0.00"}},
		{"negative", "monthly", []string{"IN:INR:-1"}},
		{"fraction too precise", "monthly", []string{"IN:INR:1.1234567891"}},
		{"overflow", "monthly", []string{"IN:INR:9223372036854775808"}},
		{"unchanged", "monthly", []string{"IN:INR:149.00", "US:USD:3.990"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := runSetBasePlanPrices(context.Background(), client, SetBasePlanPricesArgs{
				ProductID: "premium", BasePlanID: tc.plan, Prices: tc.prices,
			})
			if err == nil || result.ConfirmToken != "" {
				t.Fatalf("want rejection without token, got %+v, err = %v", result, err)
			}
			if tc.name == "unchanged" && !strings.Contains(err.Error(), "already match") {
				t.Errorf("expected no-op, got %v", err)
			}
		})
	}
	if len(fake.patches)+len(fake.posts) != 0 {
		t.Errorf("unexpected writes: %v %v", fake.patches, fake.posts)
	}
}

func TestPrepaidPriceOverride(t *testing.T) {
	isolateState(t)
	fake := subscriptionAPI()
	fake.subscriptions["premium"] = pricedSubscription
	api := fake.handler(t)
	client := newTestClient(t, api)
	args := SetBasePlanPricesArgs{ProductID: "premium", BasePlanID: "yearly", Prices: []string{"IN:INR:799"}, RegionsVersion: "2022/13"}
	ctx := context.Background()
	if _, err := runSetBasePlanPrices(ctx, client, args); err == nil {
		t.Fatal("accepted invalid regions version")
	}
	args.RegionsVersion = "2022/02"
	preview, err := runSetBasePlanPrices(ctx, client, args)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(preview.Preview, "prepaid top-ups by existing subscribers") || !strings.Contains(preview.Preview, "2022/02") || len(api.calls()) != 1 {
		t.Fatalf("preview = %s, calls = %v", preview.Preview, api.calls())
	}
	if _, err := runSetBasePlanPrices(ctx, client, SetBasePlanPricesArgs{Confirm: preview.ConfirmToken}); err != nil {
		t.Fatal(err)
	}
	if len(fake.patches) != 1 {
		t.Fatal("missing patch")
	}
	for path := range fake.patches {
		q, err := url.ParseQuery(fake.queries[path])
		if err != nil || q.Get("regionsVersion.version") != "2022/02" {
			t.Fatalf("query = %v, err = %v", q, err)
		}
	}
}

func TestPlanPriceConfirmationWaitsBeforeRead(t *testing.T) {
	isolateState(t)
	fake := subscriptionAPI()
	fake.subscriptions["premium"] = pricedSubscription
	api := fake.handler(t)
	client := newTestClient(t, api)
	preview, err := runSetBasePlanPrices(context.Background(), client, SetBasePlanPricesArgs{ProductID: "premium", BasePlanID: "monthly", Prices: []string{"IN:INR:199"}, RegionsVersion: "2022/02"})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := playResourceLock("subscription", "com.example.app", "premium")
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err = runSetBasePlanPrices(ctx, client, SetBasePlanPricesArgs{Confirm: preview.ConfirmToken})
	if !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != 1 {
		t.Fatalf("expected lock wait before second GET, got %v, calls %v", err, api.calls())
	}
}
