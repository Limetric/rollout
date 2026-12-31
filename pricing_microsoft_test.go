package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const testAddOnID = "9NBLGGH4TNMP"

// testPriceTable has a tier without a price ID, and one that is not sold in CN.
const testPriceTable = `{"domainDataVersion": 1, "isAdvancedPricingModel": true,
  "markets": [{"marketCode": "US", "currencyCode": "USD"}, {"marketCode": "DE", "currencyCode": "EUR"}, {"marketCode": "CN", "currencyCode": "CNY"}],
  "tiers": [
    {"tierId": 0, "priceId": "Free", "retailPrices": {"US": 0.0, "DE": 0.0, "CN": 0.0}},
    {"tierId": 2, "priceId": "Tier2", "retailPrices": {"US": 1.99, "DE": 2.49, "CN": 12}},
    {"tierId": 5, "priceId": "Tier5", "retailPrices": {"US": 4.99, "DE": 5.49}},
    {"tierId": 6, "priceId": null, "retailPrices": {"US": 5.99}}
  ]}`

// withPriceTable serves a price table next to the app.
func withPriceTable(f *submissionFake, status int, body string) {
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "GET /submissions/"+f.tableOf()+"/priceTiers" {
			return false
		}
		writeJSON(w, status, body)
		return true
	}
}

// tableOf is the submission whose price table can be read.
func (f *submissionFake) tableOf() string {
	if f.published == nil && f.draft != nil {
		return f.draft.text("id")
	}
	return "100"
}

// describePrices renders prices as "US own priced Tier5 4.99 USD".
func describePrices(prices []MicrosoftMarketPrice) string {
	var out []string
	for _, p := range prices {
		from, amount := "own", ""
		if p.Inherited {
			from = "base"
		}
		if p.Amount != nil {
			amount = fmt.Sprintf(" %g %s", *p.Amount, p.Currency)
		}
		out = append(out, fmt.Sprintf("%s %s %s %s%s", p.Market, from, p.Status, p.PriceID, amount))
	}
	return strings.Join(out, "; ")
}

func TestMicrosoftAppPricing(t *testing.T) {
	cases := map[string]struct {
		pricing string
		args    MicrosoftPricingArgs
		base    string
		want    string
		note    string
	}{
		"markets that differ, and the US": {
			pricing: `{"priceId": "Tier2", "marketSpecificPricings": {"DE": "Tier5", "CN": "NotAvailable"}}`,
			base:    "priced Tier2",
			want:    "CN own not_available NotAvailable; DE own priced Tier5 5.49 EUR; US base priced Tier2 1.99 USD",
			note:    "free-form prices",
		},
		"chosen markets": {
			pricing: `{"priceId": "Tier2", "marketSpecificPricings": {"US": "Tier5", "CN": "NotAvailable"}}`,
			args:    MicrosoftPricingArgs{Markets: []string{"us", " DE ", "US"}},
			base:    "priced Tier2",
			want:    "DE base priced Tier2 2.49 EUR; US own priced Tier5 4.99 USD",
		},
		"all markets": {
			pricing: `{"priceId": "Free", "marketSpecificPricings": {"DE": "Base"}}`,
			args:    MicrosoftPricingArgs{AllMarkets: true},
			base:    "priced Free",
			want:    "CN base priced Free 0 CNY; DE base priced Free 0 EUR; US base priced Free 0 USD",
		},
		"not sold by default": {
			pricing: `{"priceId": "NotAvailable", "marketSpecificPricings": {"DE": "Tier5"}}`,
			base:    "not_available NotAvailable",
			want:    "DE own priced Tier5 5.49 EUR; US base not_available NotAvailable",
		},
		"a tier without an amount in the market": {
			pricing: `{"priceId": "Tier5"}`,
			args:    MicrosoftPricingArgs{Markets: []string{"CN"}},
			base:    "priced Tier5",
			want:    "CN base priced Tier5",
		},
		"a tier rollout has never heard of": {
			pricing: `{"priceId": "Tier2", "marketSpecificPricings": {"DE": "Band7"}}`,
			base:    "priced Tier2",
			want:    "DE own unknown Band7; US base priced Tier2 1.99 USD",
		},
		"Partner Center's current pricing": {
			pricing: `{"priceId": "Base", "marketSpecificPricings": {"CN": "NotAvailable"}}`,
			base:    "unknown Base",
			want:    "CN own not_available NotAvailable; US base unknown Base",
			note:    "the API cannot read",
		},
		"no price at all": {
			pricing: `{}`,
			base:    "unknown ",
			want:    "US base unknown ",
			note:    "without a price",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newSubmissionFake(t)
			withPriceTable(f, http.StatusOK, testPriceTable)
			f.published["pricing"] = map[string]any(decodeSubmission(t, tc.pricing))
			tc.args.AppID = testAppID
			res, err := runMicrosoftPricing(t.Context(), f.client, tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if got := res.BaseStatus + " " + res.BasePriceID; got != tc.base {
				t.Errorf("base = %q, want %q", got, tc.base)
			}
			if got := describePrices(res.Markets); got != tc.want {
				t.Errorf("markets = %q, want %q", got, tc.want)
			}
			if !strings.Contains(res.completeness(), tc.note) {
				t.Errorf("notes = %q, want %q", res.completeness(), tc.note)
			}
			if strings.Contains(res.completeness(), "could not check") {
				t.Errorf("the price table has these markets, but the notes say %q", res.completeness())
			}
			if len(f.calls) != 0 {
				t.Errorf("reading wrote: %v", f.calls)
			}
		})
	}
}

func TestMicrosoftPricingWithoutATable(t *testing.T) {
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusNotFound, `{"code":"NotFound","message":"no table"}`)
	res, err := runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID})
	if err != nil || describePrices(res.Markets) != "CN own not_available NotAvailable; US own priced Tier5" || !strings.Contains(res.completeness(), "no table") {
		t.Errorf("result = %+v, %v", res, err)
	}
	if strings.Contains(res.completeness(), "could not check") {
		t.Errorf("nobody asked for a market: %q", res.completeness())
	}
	res, err = runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID, Markets: []string{"UK", "CN", "US"}})
	if got := describePrices(res.Markets); got != "CN own not_available NotAvailable; UK base unverified Tier2; US own priced Tier5" {
		t.Errorf("markets = %q", got)
	}
	if err != nil || !strings.Contains(res.completeness(), "which show the base price: UK\n") {
		t.Errorf("a market that may not exist: %q, %v", res.completeness(), err)
	}
	// Which markets there are comes from the table.
	if _, err := runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID, AllMarkets: true}); err == nil {
		t.Error("all markets were listed without a table")
	}
	f.published["pricing"] = map[string]any{"priceId": "NotAvailable"}
	res, err = runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID, Markets: []string{"UK"}})
	if err != nil || describePrices(res.Markets) != "UK base not_available NotAvailable" || strings.Contains(res.completeness(), "could not check") {
		t.Errorf("not sold by default: %+v, %v", res, err)
	}
	withPriceTable(f, http.StatusOK, `{}`)
	if _, err := runMicrosoftPriceTiers(t.Context(), f.client, MicrosoftPriceTiersArgs{AppID: testAppID, Markets: []string{"US"}}); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("an empty table: %v", err)
	}
}

func TestMicrosoftPricingDraftsAndUnpublishedApps(t *testing.T) {
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusOK, testPriceTable)
	f.draft = f.copyOf(f.published)
	f.draft["id"], f.draft["pricing"] = "200", map[string]any{"priceId": "Free"}
	res, err := runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID})
	if err != nil || res.BasePriceID != "Tier2" || res.Pending == nil || !strings.Contains(res.completeness(), "submission 200") {
		t.Errorf("with a draft: %+v, %v", res, err)
	}
	// The fake has no price table for the draft of a published app.
	tiers, err := runMicrosoftPriceTiers(t.Context(), f.client, MicrosoftPriceTiersArgs{AppID: testAppID, Markets: []string{"US"}})
	if err != nil || len(tiers.Tiers) != 3 {
		t.Errorf("tiers with a draft: %+v, %v", tiers, err)
	}
	// A first submission has a price table before anything is published.
	f.published = nil
	tiers, err = runMicrosoftPriceTiers(t.Context(), f.client, MicrosoftPriceTiersArgs{AppID: testAppID, Markets: []string{"US"}})
	if err != nil || tiers.Message != "" || len(tiers.Tiers) != 3 {
		t.Errorf("tiers for a first submission: %+v, %v", tiers, err)
	}
	f.draft = nil
	res, err = runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID})
	if err != nil || res.Message == "" || res.BaseStatus != "" || len(res.Markets) != 0 {
		t.Errorf("unpublished: %+v, %v", res, err)
	}
	tiers, err = runMicrosoftPriceTiers(t.Context(), f.client, MicrosoftPriceTiersArgs{AppID: testAppID, Markets: []string{"US"}})
	if err != nil || tiers.Message == "" || len(tiers.Tiers) != 0 {
		t.Errorf("tiers of an unpublished app: %+v, %v", tiers, err)
	}
}

func TestMicrosoftPriceTiers(t *testing.T) {
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusOK, testPriceTable)
	res, err := runMicrosoftPriceTiers(t.Context(), f.client, MicrosoftPriceTiersArgs{AppID: testAppID, Markets: []string{"US", "CN"}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printResult(&out, "csv", res); err != nil {
		t.Fatal(err)
	}
	want := "price_id,market,amount,currency\nFree,CN,0,CNY\nFree,US,0,USD\nTier2,CN,12,CNY\nTier2,US,1.99,USD\nTier5,US,4.99,USD\n"
	if out.String() != want {
		t.Errorf("csv = %s", out.String())
	}
}

func TestMicrosoftPricingArguments(t *testing.T) {
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusOK, testPriceTable)
	for name, tc := range map[string]struct {
		args MicrosoftPricingArgs
		want string
	}{
		"no ID":                     {MicrosoftPricingArgs{}, "an ID is required"},
		"both IDs":                  {MicrosoftPricingArgs{AppID: testAppID, AddOnID: testAddOnID}, "not both"},
		"an ID that is a path":      {MicrosoftPricingArgs{AddOnID: "../applications"}, "not the Store ID"},
		"a currency for a market":   {MicrosoftPricingArgs{AppID: testAppID, Markets: []string{"USD"}}, "two-letter"},
		"a market that is not one":  {MicrosoftPricingArgs{AppID: testAppID, Markets: []string{"XX"}}, "no market XX"},
		"some and all markets":      {MicrosoftPricingArgs{AppID: testAppID, Markets: []string{"US"}, AllMarkets: true}, "some markets"},
		"all markets of an add-on":  {MicrosoftPricingArgs{AddOnID: testAddOnID, AllMarkets: true}, "no list of markets"},
		"the ID of an MSI/EXE app":  {MicrosoftPricingArgs{AppID: "12345678-1234-1234-1234-123456789012"}, "MSI or EXE"},
		"an app of another account": {MicrosoftPricingArgs{AppID: "9NOTMINE"}, "Partner Center"},
	} {
		if name == "an app of another account" {
			f.store.api = func(w http.ResponseWriter, _ *http.Request) {
				writeJSON(w, http.StatusForbidden, `{"message":"no access"}`)
			}
			tc.want = "403"
		} else {
			f.store.api = f.serve
		}
		if _, err := runMicrosoftPricing(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
	f.store.api = f.serve
	for _, markets := range [][]string{nil, {"XX"}} {
		if _, err := runMicrosoftPriceTiers(t.Context(), f.client, MicrosoftPriceTiersArgs{AppID: testAppID, Markets: markets}); err == nil {
			t.Errorf("tiers for markets %v: no error", markets)
		}
	}
	for _, input := range []string{`{"addon_id": ""}`, `{"app_id": "9NBLGGH4R315", "addon_id": null}`, `{"addon_id": " "}`} {
		var args MicrosoftPricingArgs
		if err := json.Unmarshal([]byte(input), &args); err == nil {
			t.Errorf("%s was accepted", input)
		}
	}
}

func TestMicrosoftAddOnPricing(t *testing.T) {
	setMicrosoftEnv(t)
	store := newFakeStore(t)
	addOn := `{"id":"` + testAddOnID + `","productId":"pro_monthly","productType":"Durable","applications":{"value":[{"id":"` + testAppID + `"}],"totalCount":1},
		"lastPublishedInAppProductSubmission":{"id":"300"},"pendingInAppProductSubmission":{"id":"301"}}`
	store.api = func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("reading sent %s %s", r.Method, r.URL.Path)
		}
		switch strings.TrimPrefix(r.URL.Path, "/"+microsoftAPIPath+"/inappproducts/"+testAddOnID) {
		case "":
			writeJSON(w, http.StatusOK, addOn)
		case "/submissions/301/status":
			writeJSON(w, http.StatusOK, `{"status":"PendingCommit"}`)
		case "/submissions/300":
			writeJSON(w, http.StatusOK, `{"id":"300","lifetime":"OneMonth","pricing":{"priceId":"Tier1052","marketSpecificPricings":{"IN":"Tier1012"}}}`)
		default:
			writeJSON(w, http.StatusNotFound, `{}`)
		}
	}
	c := store.client(t, mustLoadMicrosoft(t))
	res, err := runMicrosoftPricing(t.Context(), c, MicrosoftPricingArgs{AddOnID: testAddOnID})
	if err != nil {
		t.Fatal(err)
	}
	if res.AppID != testAppID || res.AddOnID != testAddOnID || res.Name != "pro_monthly" || res.Pending == nil || res.Pending.Stage != "draft" {
		t.Errorf("add-on = %+v", res)
	}
	if got := describePrices(res.Markets); got != "IN own priced Tier1012; US base priced Tier1052" {
		t.Errorf("markets = %q", got)
	}
	if !strings.Contains(res.completeness(), "no price table for add-ons") {
		t.Errorf("notes = %q", res.completeness())
	}

	res, err = runMicrosoftPricing(t.Context(), c, MicrosoftPricingArgs{AddOnID: testAddOnID, Markets: []string{"UK", "US", "IN"}})
	if err != nil || describePrices(res.Markets) != "IN own priced Tier1012; UK base unverified Tier1052; US base priced Tier1052" {
		t.Errorf("chosen markets = %+v, %v", res.Markets, err)
	}

	addOn = `{"id":"` + testAddOnID + `","productId":"coins","productType":"Consumable"}`
	res, err = runMicrosoftPricing(t.Context(), c, MicrosoftPricingArgs{AddOnID: testAddOnID})
	if err != nil || !strings.Contains(res.Message, "this add-on has no published version") {
		t.Errorf("unpublished consumable = %+v, %v", res, err)
	}
	if _, err := runMicrosoftPricing(t.Context(), c, MicrosoftPricingArgs{AddOnID: "9NOSUCHADDON"}); err == nil || !strings.Contains(err.Error(), "microsoft addons") {
		t.Errorf("missing add-on: %v", err)
	}
}

func TestMicrosoftAddOns(t *testing.T) {
	setMicrosoftEnv(t)
	store := newFakeStore(t)
	list := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("skip") == "" {
			writeJSON(w, http.StatusOK, `{"@nextLink":"inappproducts/?skip=2&top=2","value":[
				{"id":"A1","productId":"pro","productType":"Durable","applications":{"value":[{"id":"9NBLGGH4R315"}]},"lastPublishedInAppProductSubmission":{"id":"1"}},
				{"id":"A2","productId":"other","productType":"Durable","applications":{"value":[{"id":"9NOTHERAPP"}]}}]}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"value":[{"id":"A3","productId":"coins","productType":"Consumable","applications":{"value":[{"id":"9NBLGGH4R315"}]},"pendingInAppProductSubmission":{"id":"2"}},
			{"id":"A4","productId":"new","productType":"Durable"}]}`)
	}
	store.api = func(w http.ResponseWriter, r *http.Request) {
		switch strings.TrimPrefix(r.URL.Path, "/"+microsoftAPIPath+"/") {
		case "inappproducts":
			list(w, r)
		case "applications/" + testAppID:
			writeJSON(w, http.StatusOK, `{"id":"`+testAppID+`"}`)
		default:
			writeJSON(w, http.StatusNotFound, `{}`)
		}
	}
	c := store.client(t, mustLoadMicrosoft(t))
	show := func(res MicrosoftAddOnsResult) string {
		var out []string
		for _, a := range res.AddOns {
			out = append(out, fmt.Sprintf("%s/%s/%s/%s/%s", a.AddOnID, a.AppID, a.Type, a.PublishedSubmissionID, a.PendingSubmissionID))
		}
		return strings.Join(out, " ")
	}
	all, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{})
	if want := "A1/9NBLGGH4R315/Durable/1/ A2/9NOTHERAPP/Durable// A3/9NBLGGH4R315/Consumable//2 A4//Durable//"; err != nil || show(all) != want || all.Message != "" {
		t.Errorf("all = %s, %q, %v", show(all), all.Message, err)
	}
	one, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{AppID: " " + testAppID})
	if err != nil || show(one) != "A1/9NBLGGH4R315/Durable/1/ A3/9NBLGGH4R315/Consumable//2" {
		t.Errorf("one app = %s, %v", show(one), err)
	}
	if _, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{AppID: "9NOSUCHAPP"}); err == nil {
		t.Error("the add-ons of a missing app were listed")
	}

	list = func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusNotFound, `{}`) }
	for _, args := range []MicrosoftAddOnsArgs{{}, {AppID: testAppID}} {
		res, err := runMicrosoftAddOns(t.Context(), c, args)
		if err != nil || res.AddOns == nil || len(res.AddOns) != 0 || res.Message == "" {
			t.Errorf("none = %+v, %v", res, err)
		}
	}
	list = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusForbidden, `{"code":"Forbidden","message":"no"}`)
	}
	if _, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{}); err == nil || !strings.Contains(err.Error(), "Manager role") {
		t.Errorf("without permission: %v", err)
	}
	// A 404 after the first page is not an account without add-ons.
	list = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("skip") != "" {
			writeJSON(w, http.StatusNotFound, `{}`)
			return
		}
		writeJSON(w, http.StatusOK, `{"@nextLink":"inappproducts?skip=1","value":[{"id":"A"}]}`)
	}
	if _, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{}); err == nil {
		t.Error("a list that broke off was shown as complete")
	}
	page := 0
	list = func(w http.ResponseWriter, _ *http.Request) {
		page++
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"@nextLink":"inappproducts?skip=%d","value":[{"id":"A"}]}`, page))
	}
	res, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{AppID: testAppID})
	if err != nil || len(res.AddOns) != 0 || !strings.Contains(res.completeness(), fmt.Sprint(maxPages)) {
		t.Errorf("a capped list says %q, %v", res.Message, err)
	}
}

// One subscription makes the API refuse the list of the whole account.
func TestMicrosoftAddOnsWithASubscription(t *testing.T) {
	const refusal = `{"code":"NotAllowed","message":"API does not support in-app-product type: Subscription"}`
	setMicrosoftEnv(t)
	store := newFakeStore(t)
	answers := map[string]string{
		"inappproducts":                                           refusal,
		"applications":                                            `{"value":[{"id":"` + testAppID + `"},{"id":"9NSUBSCRIPTION"},{"id":"9NOTHERAPP"},{"id":"9NOADDONS"}]}`,
		"applications/9NOADDONS":                                  `{"id":"9NOADDONS"}`,
		"applications/9NSUBSCRIPTION":                             `{"id":"9NSUBSCRIPTION"}`,
		"applications/9NSUBSCRIPTION/listinappproducts":           refusal,
		"applications/" + testAppID:                               `{"id":"` + testAppID + `"}`,
		"applications/" + testAppID + "/listinappproducts":        `{"@nextLink":"applications/X/listinappproducts/?skip=1","value":[{"inAppProductId":"A1"}]}`,
		"applications/" + testAppID + "/listinappproducts?skip=1": `{"value":[{"inAppProductId":"A2"}]}`,
		"inappproducts/A1":                                        `{"id":"A1","productId":"pro","productType":"Durable","lastPublishedInAppProductSubmission":{"id":"1"}}`,
		"inappproducts/A2":                                        `{"id":"A2","productId":"max","productType":"Durable"}`,
		"applications/9NOTHERAPP/listinappproducts":               `{"value":[{"inAppProductId":"A3"}]}`,
		"inappproducts/A3":                                        `{"id":"A3","productId":"coins","productType":"Consumable"}`,
	}
	store.api = func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/"+microsoftAPIPath+"/")
		if skip := r.URL.Query().Get("skip"); skip != "" {
			path += "?skip=" + skip
		}
		switch body, ok := answers[path]; {
		case !ok:
			writeJSON(w, http.StatusNotFound, `{}`)
		case strings.Contains(body, `"code"`):
			writeJSON(w, http.StatusBadRequest, body)
		default:
			writeJSON(w, http.StatusOK, body)
		}
	}
	c := store.client(t, mustLoadMicrosoft(t))
	const want = "A1,pro,9NBLGGH4R315,Durable,1,\nA2,max,9NBLGGH4R315,Durable,,\n"
	const refused = "app 9NSUBSCRIPTION has an add-on of the type Subscription"
	for args, want := range map[MicrosoftAddOnsArgs]struct{ rows, message string }{
		{AppID: testAppID}:        {want, ""},
		{AppID: "9NSUBSCRIPTION"}: {"", refused},
		{AppID: "9NOADDONS"}:      {"", "this app has no add-ons"},
		{}:                        {want + "A3,coins,9NOTHERAPP,Consumable,,\n", refused},
	} {
		res, err := runMicrosoftAddOns(t.Context(), c, args)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if err := printResult(&out, "csv", res); err != nil {
			t.Fatal(err)
		}
		if _, rows, _ := strings.Cut(out.String(), "\n"); rows != want.rows || !strings.HasPrefix(res.Message, want.message) || (want.message == "") != (res.Message == "") || want.message == refused && strings.Contains(res.Message, "no add-ons") {
			t.Errorf("%+v: rows = %q, message = %q", args, rows, res.Message)
		}
	}
	_, err := runMicrosoftPricing(t.Context(), c, MicrosoftPricingArgs{AddOnID: "9NBLGGH4TNMP"})
	if err == nil || strings.Contains(err.Error(), "type Subscription") {
		t.Errorf("a missing add-on: %v", err)
	}
	answers["inappproducts/"+testAddOnID] = refusal
	if _, err := runMicrosoftPricing(t.Context(), c, MicrosoftPricingArgs{AddOnID: testAddOnID}); err == nil || !strings.Contains(err.Error(), "type Subscription") || !strings.Contains(err.Error(), "use Partner Center") {
		t.Errorf("the price of a subscription: %v", err)
	}
	// A list that never ends is cut off, and says so.
	page := 0
	endless := func(w http.ResponseWriter, r *http.Request, path, item string) bool {
		if !strings.HasSuffix(r.URL.Path, path) {
			return false
		}
		page++
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"@nextLink":"x?skip=%d","value":[%s]}`, page, item))
		return true
	}
	plain := store.api
	for path, tc := range map[string]struct{ item, want string }{
		"/applications":      {`{"id":"9NOTHERAPP"}`, "apps were read"},
		"/listinappproducts": {`{"inAppProductId":"A2"}`, "add-ons of app " + testAppID + " were read"},
	} {
		store.api = func(w http.ResponseWriter, r *http.Request) {
			if !endless(w, r, path, tc.item) {
				plain(w, r)
			}
		}
		if res, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{}); err != nil || !strings.Contains(res.Message, tc.want) {
			t.Errorf("endless %s: message = %q, %v", path, res.Message, err)
		}
	}
	store.api = plain
	// Anything else that goes wrong must not shorten the list.
	for _, path := range []string{"inappproducts/A1", "applications/" + testAppID + "/listinappproducts", "applications/" + testAppID + "/listinappproducts?skip=1"} {
		before := answers[path]
		answers[path] = `{"code":"Forbidden","message":"no"}`
		if res, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{}); err == nil {
			t.Errorf("%s failed, but the list is %+v", path, res)
		}
		answers[path] = before
	}
	// Neither must a 404 after the first page, although a first one means none.
	second := "applications/" + testAppID + "/listinappproducts?skip=1"
	page2 := answers[second]
	delete(answers, second)
	if res, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{}); err == nil {
		t.Errorf("a list that broke off was shown as complete: %+v", res)
	}
	answers[second] = page2
	// A refusal after the first page keeps what that page held.
	answers[second] = refusal
	res, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{AppID: testAppID})
	if err != nil || len(res.AddOns) != 1 || !strings.Contains(res.Message, "type Subscription") {
		t.Errorf("a refusal on the second page: %+v, %v", res, err)
	}
	// So does a refusal of the account's list, also for an app that refuses its own.
	answers[second] = page2
	answers["inappproducts"] = `{"@nextLink":"inappproducts?skip=1","value":[
		{"id":"A0","productType":"Durable","applications":{"value":[{"id":"9NSUBSCRIPTION"}]}},
		{"id":"A1","productType":"Durable","applications":{"value":[{"id":"` + testAppID + `"}]}}]}`
	answers["inappproducts?skip=1"] = refusal
	for appID, want := range map[string]string{"": "A0 A1 A2 A3", "9NSUBSCRIPTION": "A0", testAppID: "A1 A2"} {
		res, err := runMicrosoftAddOns(t.Context(), c, MicrosoftAddOnsArgs{AppID: appID})
		var ids []string
		for _, addOn := range res.AddOns {
			ids = append(ids, addOn.AddOnID)
		}
		if got := strings.Join(ids, " "); err != nil || got != want || strings.Contains(res.Message, refused) != (appID != testAppID) {
			t.Errorf("app %q after a page of the account's list: %s, %q, %v", appID, got, res.Message, err)
		}
	}
}

func TestMicrosoftPricingCommand(t *testing.T) {
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusOK, testPriceTable)
	res, err := runMicrosoftPricing(t.Context(), f.client, MicrosoftPricingArgs{AppID: testAppID, Markets: []string{"DE"}})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printResult(&out, "csv", res); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if !slices.Equal(lines, []string{"market,status,price_id,inherited,amount,currency", "base,priced,Tier2,false,,", "DE,priced,Tier2,true,2.49,EUR"}) {
		t.Errorf("csv = %q", lines)
	}
}
