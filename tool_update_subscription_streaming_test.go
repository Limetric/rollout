package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestUpdateSubscriptionStreamingTaxReset(t *testing.T) {
	const changes = `{"taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"US":{"streamingTaxType":"STREAMING_TAX_TYPE_UNSPECIFIED"}}}}`
	const active = `"streamingTaxType":"STREAMING_TAX_TYPE_TELCO_AUDIO_RENTAL",`
	const reset = `"streamingTaxType":"STREAMING_TAX_TYPE_UNSPECIFIED",`
	const prefix = `{"packageName":"com.example.app","productId":"premium","taxAndComplianceSettings":{"taxRateInfoByRegionCode":{"US":{`
	const rest = `"eligibleForStreamingServiceTaxRate":true,"extra":42},"DE":{"taxTier":"TAX_TIER_NEWS_1"}}}}`
	for _, tc := range []struct {
		name, initial, result string
		noop, success         bool
	}{
		{"omitted default", active, "", false, true},
		{"explicit default", active, reset, false, true},
		{"unchanged response", active, active, false, false},
		{"already omitted", "", "", true, false},
		{"already explicit", reset, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.RequestURI == pricedSubscriptionPath:
					writeJSON(w, 200, prefix+tc.initial+rest)
				case r.Method == "PATCH" && !tc.noop:
					writeJSON(w, 200, prefix+tc.result+rest)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
					w.WriteHeader(400)
				}
			})
			c := newTestClient(t, api)
			args := subscriptionUpdateArgs(t, changes)
			args.RegionsVersion = "2026/01"
			if tc.noop {
				res, err := runUpdateSubscription(t.Context(), c, args)
				if err == nil || !strings.Contains(err.Error(), "already matches") || res.ConfirmToken != "" || res.Applied || len(api.calls()) != 1 {
					t.Fatalf("no-op preview = %+v, err = %v, calls = %v", res, err, api.calls())
				}
				return
			}
			token := stageSubscriptionUpdate(t, c, args, "US.streamingTaxType", "STREAMING_TAX_TYPE_TELCO_AUDIO_RENTAL", "STREAMING_TAX_TYPE_UNSPECIFIED", "no telecommunications tax collected")
			if len(api.calls()) != 1 {
				t.Fatal(api.calls())
			}
			res, err := runConfirm(t.Context(), c, token)
			if (err == nil) != tc.success || res.Applied != tc.success || len(api.calls()) != 3 {
				t.Fatalf("confirm = %+v, err = %v, calls = %v", res, err, api.calls())
			}
			checkSubscriptionPatch(t, api.seen()[2], pricedSubscriptionPath, args.RegionsVersion, "taxAndComplianceSettings", prefix+reset+rest)
		})
	}
	t.Run("US only", func(t *testing.T) {
		args := subscriptionUpdateArgs(t, strings.Replace(changes, `"US"`, `"DE"`, 1))
		if err := args.Changes.validate(); err == nil {
			t.Fatal("accepted non-US streaming tax reset")
		}
	})
}
