package main

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// The published app costs Tier2, has Tier5 in the US, and is not sold in CN.

func pricedFake(t *testing.T) *submissionFake {
	t.Helper()
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusOK, testPriceTable)
	return f
}

func TestMicrosoftPriceChange(t *testing.T) {
	for name, tc := range map[string]struct {
		args  MicrosoftUpdatePricingArgs
		base  string
		own   map[string]string
		shows []string
	}{
		"the base price": {
			args:  MicrosoftUpdatePricingArgs{BasePriceID: " tier5 "},
			base:  "Tier5",
			own:   map[string]string{"US": "Tier5", "CN": "NotAvailable"},
			shows: []string{"base price: Tier2 → Tier5", "changes 1 markets that follow it: DE", "DE 2.49 → 5.49 EUR", "rises in 1 markets and falls in 0", "CN NotAvailable, US Tier5", "scheduled price changes"},
		},
		"one market": {
			args:  MicrosoftUpdatePricingArgs{Markets: map[string]string{"us": "Tier2"}},
			base:  "Tier2",
			own:   map[string]string{"US": "Tier2", "CN": "NotAvailable"},
			shows: []string{"US: Tier5 → Tier2 (4.99 → 1.99 USD)", "rises in 0 markets and falls in 1", "CN NotAvailable"},
		},
		"a market that followed the base price": {
			args:  MicrosoftUpdatePricingArgs{Markets: map[string]string{"DE": "Tier5"}},
			base:  "Tier2",
			own:   map[string]string{"DE": "Tier5", "US": "Tier5", "CN": "NotAvailable"},
			shows: []string{"DE: the base price → Tier5 (2.49 → 5.49 EUR)"},
		},
		"a market follows the base price again": {
			args:  MicrosoftUpdatePricingArgs{FollowBase: []string{"US"}},
			base:  "Tier2",
			own:   map[string]string{"CN": "NotAvailable"},
			shows: []string{"US: Tier5 → the base price (4.99 → 1.99 USD)"},
		},
		"base and market together": {
			args:  MicrosoftUpdatePricingArgs{BasePriceID: "Tier5", Markets: map[string]string{"DE": "Tier2"}, FollowBase: []string{"US"}},
			base:  "Tier5",
			own:   map[string]string{"DE": "Tier2", "CN": "NotAvailable"},
			shows: []string{"base price: Tier2 → Tier5", "DE: the base price → Tier2 (customers pay the same)", "US: Tier5 → the base price (customers pay the same)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := pricedFake(t)
			tc.args.AppID = testAppID
			res := preview(f, runMicrosoftUpdatePricing, tc.args)
			for _, want := range tc.shows {
				if !strings.Contains(res.Preview, want) {
					t.Errorf("preview lacks %q:\n%s", want, res.Preview)
				}
			}
			f.mustConfirm(res.ConfirmToken)
			got := f.draft.prices()
			if got.Base != tc.base || len(got.Markets) != len(tc.own) {
				t.Errorf("saved %+v", got)
			}
			for market, id := range tc.own {
				if got.Markets[market] != id {
					t.Errorf("%s = %q, want %q", market, got.Markets[market], id)
				}
			}
			for _, path := range submissionDifferences(f.published, f.draft) {
				if !strings.HasPrefix(path, "pricing.") {
					t.Errorf("the update changed %s", path)
				}
			}
		})
	}
}

func TestMicrosoftPriceChangeRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		pricing string
		args    MicrosoftUpdatePricingArgs
		want    string
	}{
		"nothing":                      {args: MicrosoftUpdatePricingArgs{}, want: "nothing to change"},
		"an amount":                    {args: MicrosoftUpdatePricingArgs{BasePriceID: "4.99"}, want: "not a price ID"},
		"no price for a market":        {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"DE": ""}}, want: "not a price ID"},
		"Base":                         {args: MicrosoftUpdatePricingArgs{BasePriceID: "Base"}, want: "not a price ID"},
		"NotAvailable":                 {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"DE": "NotAvailable"}}, want: "not a price ID"},
		"a base tier it cannot have":   {args: MicrosoftUpdatePricingArgs{BasePriceID: "Tier6"}, want: "not a price this app can have"},
		"a market tier it cannot have": {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"DE": "Tier6"}}, want: "not a price this app can have"},
		"a market that is not one":     {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"XX": "Tier2"}}, want: "no market XX"},
		"not a market code":            {args: MicrosoftUpdatePricingArgs{FollowBase: []string{"USD"}}, want: "two-letter"},
		"a market twice":               {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"de": "Tier2", "DE": "Tier5"}}, want: "named twice"},
		"priced and following":         {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"DE": "Tier2"}, FollowBase: []string{"de"}}, want: "cannot both"},
		"a market it is not sold in":   {args: MicrosoftUpdatePricingArgs{Markets: map[string]string{"CN": "Tier2"}}, want: "--include-market CN"},
		"following where not sold":     {args: MicrosoftUpdatePricingArgs{FollowBase: []string{"CN"}}, want: "--include-market CN"},
		"a price that is unknown": {
			pricing: `{"priceId": "Tier2", "marketSpecificPricings": {"DE": "Band7"}}`,
			args:    MicrosoftUpdatePricingArgs{FollowBase: []string{"DE"}}, want: "Band7",
		},
		"no amount in a market that follows": {
			pricing: `{"priceId": "Tier2"}`,
			args:    MicrosoftUpdatePricingArgs{BasePriceID: "Tier5"}, want: "Tier5 has no amount in CN",
		},
		"a base price where there was none": {
			pricing: `{"priceId": "NotAvailable", "marketSpecificPricings": {"US": "Tier2"}}`,
			args:    MicrosoftUpdatePricingArgs{BasePriceID: "Tier5"}, want: "start selling it in all others",
		},
		"a market without a base price": {
			pricing: `{"priceId": "NotAvailable", "marketSpecificPricings": {"US": "Tier2"}}`,
			args:    MicrosoftUpdatePricingArgs{Markets: map[string]string{"DE": "Tier5"}}, want: "not sold in DE",
		},
		"following a base price that is none": {
			pricing: `{"priceId": "NotAvailable", "marketSpecificPricings": {"US": "Tier2"}}`,
			args:    MicrosoftUpdatePricingArgs{FollowBase: []string{"US"}}, want: "no base price that US could follow",
		},
		"Partner Center's current pricing": {
			pricing: `{"priceId": "Base"}`,
			args:    MicrosoftUpdatePricingArgs{BasePriceID: "Tier5"}, want: "current pricing",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := pricedFake(t)
			if tc.pricing != "" {
				f.published["pricing"] = map[string]any(decodeSubmission(t, tc.pricing))
			}
			tc.args.AppID = testAppID
			if _, err := runMicrosoftUpdatePricing(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if len(f.calls) != 0 {
				t.Errorf("calls = %v", f.calls)
			}
		})
	}
}

func TestMicrosoftPriceChangeWithoutATable(t *testing.T) {
	f := newSubmissionFake(t)
	withPriceTable(f, http.StatusNotFound, `{}`)
	if _, err := runMicrosoftUpdatePricing(t.Context(), f.client, MicrosoftUpdatePricingArgs{AppID: testAppID, BasePriceID: "Tier5"}); err == nil || !strings.Contains(err.Error(), "price table") {
		t.Errorf("error = %v", err)
	}
}

func TestMicrosoftPriceNoOp(t *testing.T) {
	f := pricedFake(t)
	res, err := runMicrosoftUpdatePricing(t.Context(), f.client, MicrosoftUpdatePricingArgs{AppID: testAppID, BasePriceID: "Tier2", Markets: map[string]string{"US": "Tier5"}, FollowBase: []string{"DE"}})
	if err != nil || res.ConfirmToken != "" || !strings.Contains(res.Detail, "nothing to do") {
		t.Errorf("result = %+v, %v", res, err)
	}
}

func TestMicrosoftPriceChangeGoesStale(t *testing.T) {
	for name, change := range map[string]func(*submissionFake){
		"the published price": func(f *submissionFake) { jsonObject(f.published["pricing"])["priceId"] = "Free" },
		"the price table": func(f *submissionFake) {
			withPriceTable(f, http.StatusOK, strings.Replace(testPriceTable, "5.49", "6.49", 1))
		},
		"the table is gone": func(f *submissionFake) { withPriceTable(f, http.StatusNotFound, `{}`) },
	} {
		t.Run(name, func(t *testing.T) {
			f := pricedFake(t)
			res := preview(f, runMicrosoftUpdatePricing, MicrosoftUpdatePricingArgs{AppID: testAppID, BasePriceID: "Tier5"})
			change(f)
			if _, err := f.confirm(res.ConfirmToken); err == nil || len(f.calls) != 0 {
				t.Errorf("confirm = %v after %v", err, f.calls)
			}
		})
	}
}

func TestMicrosoftFreeTakesTwoConfirmations(t *testing.T) {
	for _, args := range []MicrosoftUpdatePricingArgs{{BasePriceID: "free"}, {Markets: map[string]string{"US": "Free"}}} {
		f := pricedFake(t)
		args.AppID = testAppID
		res := preview(f, runMicrosoftUpdatePricing, args)
		if !strings.Contains(res.Preview, "keep it") {
			t.Errorf("preview = %s", res.Preview)
		}
		f.mustConfirmTwice(res.ConfirmToken)
	}
}

// An update that comes back with another price is never committed.
func TestMicrosoftPriceNotSavedAsSent(t *testing.T) {
	f := pricedFake(t)
	res := preview(f, runMicrosoftUpdatePricing, MicrosoftUpdatePricingArgs{AppID: testAppID, BasePriceID: "Tier5"})
	table := f.intercept
	f.intercept = func(w http.ResponseWriter, r *http.Request, call string) bool {
		if call == "GET /submissions/200" {
			jsonObject(f.draft["pricing"])["priceId"] = "Free"
		}
		return table(w, r, call)
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "pricing.priceId") || f.draft != nil {
		t.Errorf("confirm = %v, draft = %v", err, f.draft)
	}
	if strings.Contains(strings.Join(f.calls, " "), "commit") {
		t.Errorf("calls = %v", f.calls)
	}
}

// A market that the API spells in lower case is replaced, not doubled.
func TestMicrosoftPriceReplacesAMarketInAnyCase(t *testing.T) {
	sub := decodeSubmission(t, `{"pricing": {"priceId": "Tier2", "marketSpecificPricings": {"de": "Tier5"}}}`)
	if err := (&microsoftPriceEdit{Markets: map[string]string{"DE": "Tier2"}}).apply(sub); err != nil {
		t.Fatal(err)
	}
	if own := jsonObject(jsonObject(sub["pricing"])["marketSpecificPricings"]); len(own) != 1 || own["DE"] != "Tier2" {
		t.Errorf("markets = %v", own)
	}
}

func TestMicrosoftMarketPriceFlag(t *testing.T) {
	got, err := parseMarketPrices([]string{"de=Tier5", "US=Free"})
	if err != nil || len(got) != 2 || got["DE"] != "Tier5" || got["US"] != "Free" {
		t.Errorf("parsed %v, %v", got, err)
	}
	for _, pairs := range [][]string{{"DE"}, {"DE=Tier2", "de=Tier5"}} {
		if _, err := parseMarketPrices(pairs); err == nil {
			t.Errorf("%v was accepted", pairs)
		}
	}
	var out bytes.Buffer
	rootCmd.SetOut(&out)
	rootCmd.SetErr(&out)
	rootCmd.SetArgs([]string{"microsoft", "pricing", "set", "--app", testAppID, "--base", ""})
	t.Cleanup(func() {
		rootCmd.SetOut(nil)
		rootCmd.SetErr(nil)
		rootCmd.SetArgs(nil)
		microsoftSetPricingArgs = MicrosoftUpdatePricingArgs{}
	})
	if err := rootCmd.Execute(); err == nil || !strings.Contains(err.Error(), "--base is empty") {
		t.Errorf("an empty base price: %v", err)
	}
}
