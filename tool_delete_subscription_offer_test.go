package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	draftSubscriptionOffer = `{
 "packageName":"com.example.app","productId":"premium","basePlanId":"monthly","offerId":"intro","state":"DRAFT",
 "phases":[{"duration":"P1M","recurrenceCount":2,"regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"49","nanos":1}}]}],
 "regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true}],
 "offerTags":[{"tag":"welcome"}],"regionsVersion":{"version":"2026/01"},"futureSetting":9007199254740992}`
	deleteOfferPath = pricedSubscriptionPath + "/basePlans/monthly/offers/intro"
)

func deleteOfferArgs() DeleteSubscriptionOfferArgs {
	return DeleteSubscriptionOfferArgs{ProductID: "premium", BasePlanID: "monthly", OfferID: "intro"}
}

func checkOfferDeleteRequests(t *testing.T, api *fakePlayAPI, path string, methods ...string) {
	t.Helper()
	seen := api.seen()
	if len(seen) != len(methods) {
		t.Fatalf("expected %v, got %v", methods, api.calls())
	}
	for i, req := range seen {
		if req.Method != methods[i] || req.RequestURI != path || req.Body != "" {
			t.Fatalf("request %d = %+v, want %s %s without body", i, req, methods[i], path)
		}
	}
}

// Stop after the first confirmation so callers can change the resource or
// guard rails before the final confirmation.
func stageOfferDelete(t *testing.T, c *Client, args DeleteSubscriptionOfferArgs) string {
	t.Helper()
	preview, err := runDeleteSubscriptionOffer(t.Context(), c, args)
	if err != nil || preview.Applied || preview.ConfirmToken == "" {
		t.Fatalf("preview = %+v, err = %v", preview, err)
	}
	second, err := runDeleteSubscriptionOffer(t.Context(), c, DeleteSubscriptionOfferArgs{Confirm: preview.ConfirmToken})
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == preview.ConfirmToken {
		t.Fatalf("first confirmation = %+v, err = %v", second, err)
	}
	if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil {
		t.Fatal("reused first token")
	}
	return second.ConfirmToken
}

func checkOfferDeleteAudit(t *testing.T, token string, applied bool) {
	t.Helper()
	lines, err := readAuditLog()
	if err != nil || len(lines) != 1 {
		t.Fatalf("audit = %v, err = %v", lines, err)
	}
	var item struct {
		Tool, Token, Error string
		Applied            *bool
	}
	if err := json.Unmarshal([]byte(lines[0]), &item); err != nil {
		t.Fatal(err)
	}
	if item.Tool != "delete_subscription_offer" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestDeleteSubscriptionOffer(t *testing.T) {
	for _, tc := range []struct {
		name, pkg string
		status    int
		body      string
	}{
		{"configured package", "", 200, "{}"},
		{"override", "com.other.app", 204, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			pkg := tc.pkg
			if pkg == "" {
				pkg = "com.example.app"
			}
			path := strings.Replace(deleteOfferPath, "com.example.app", pkg, 1)
			draft := strings.Replace(draftSubscriptionOffer, "com.example.app", pkg, 1)
			var reads atomic.Int32
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					// Equivalent object keys may arrive in a different order.
					body := draft
					if reads.Add(1) > 1 {
						body = strings.Replace(draft, `"productId":"premium","basePlanId":"monthly"`, `"basePlanId":"monthly", "productId":"premium"`, 1)
					}
					writeJSON(w, 200, body)
					return
				}
				writeJSON(w, tc.status, tc.body)
			})
			c := newTestClient(t, api)
			args := deleteOfferArgs()
			args.PackageName = tc.pkg
			preview, err := runDeleteSubscriptionOffer(t.Context(), c, args)
			if err != nil || preview.Applied || preview.ConfirmToken == "" {
				t.Fatalf("preview = %+v, err = %v", preview, err)
			}
			checkOfferDeleteRequests(t, api, path, "GET")
			for _, want := range []string{strings.TrimPrefix(path, "/androidpublisher/v3/"), "DRAFT", "P1M", "recurrenceCount", "INR", "49", "newSubscriberAvailability", "welcome", "2026/01", "futureSetting", "hours", "irreversible", "sibling"} {
				if !strings.Contains(preview.Preview, want) {
					t.Errorf("preview missing %q: %s", want, preview.Preview)
				}
			}
			second, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == preview.ConfirmToken {
				t.Fatalf("first confirmation = %+v, err = %v", second, err)
			}
			checkOfferDeleteRequests(t, api, path, "GET")
			applied, err := runConfirm(t.Context(), c, second.ConfirmToken)
			if err != nil || !applied.Applied || applied.Tool != "delete_subscription_offer" || applied.EditID != "" {
				t.Fatalf("final confirmation = %+v, err = %v", applied, err)
			}
			if _, err := runConfirm(t.Context(), c, second.ConfirmToken); err == nil {
				t.Fatal("reused final token")
			}
			checkOfferDeleteRequests(t, api, path, "GET", "GET", "DELETE")
			checkOfferDeleteAudit(t, second.ConfirmToken, true)
		})
	}
}

func TestDeleteSubscriptionOfferInvalidIDs(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 400, `{}`) })
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, plan, offer string }{
		{"", "monthly", "intro"}, {"premium", "", "intro"}, {"premium", "monthly", ""},
		{strings.Repeat("a", 41), "monthly", "intro"}, {"premium", strings.Repeat("a", 64), "intro"}, {"premium", "monthly", strings.Repeat("a", 64)},
		{"premium", "-", "intro"}, {"premium", "monthly", "-"}, {"premium", "monthly", "foo_bar"},
		{"../premium", "monthly", "intro"}, {"premium", "monthly/other", "intro"}, {"premium", "monthly", "intro?cascade=true"},
	} {
		result, err := runDeleteSubscriptionOffer(t.Context(), c, DeleteSubscriptionOfferArgs{ProductID: tc.product, BasePlanID: tc.plan, OfferID: tc.offer})
		if err == nil || result.ConfirmToken != "" || result.Applied {
			t.Errorf("%+v: got %+v, err = %v", tc, result, err)
		}
	}
	if len(api.seen()) != 0 {
		t.Errorf("invalid requests reached Play: %v", api.calls())
	}
}

func TestDeleteSubscriptionOfferRejectsTarget(t *testing.T) {
	for _, tc := range []struct {
		name, from, to string
		onlyDrift      bool
	}{
		{"missing phases", "phases", "otherPhases", false},
		{"missing duration", "duration", "otherDuration", false},
		{"missing price", "price", "otherPrice", false},
		{"missing phase region", `"regionCode":"IN"`, `"regionCode":"US"`, false},
		{"missing target", "", "", false},
		{"active", "DRAFT", "ACTIVE", false},
		{"inactive", "DRAFT", "INACTIVE", false},
		{"unknown state", "DRAFT", "FUTURE", false},
		{"missing package", "packageName", "missing", false},
		{"missing product", "productId", "missing", false},
		{"missing plan", "basePlanId", "missing", false},
		{"missing offer", "offerId", "missing", false},
		{"wrong package", "com.example.app", "com.other.app", false},
		{"wrong subscription", "premium", "basic", false},
		{"same ID on other plan", "monthly", "annual", false},
		{"different offer", "intro", "promo", false},
		{"timing", "P1M", "P2M", true},
		{"price", `"nanos":1`, `"nanos":2`, true},
		{"availability", "true", "false", true},
		{"version", "2026/01", "2026/02", true},
		{"future field", "9007199254740992", "9007199254740993", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			var reads atomic.Int32
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if reads.Add(1) == 1 {
					writeJSON(w, 200, draftSubscriptionOffer)
					return
				}
				if tc.from == "" {
					writeJSON(w, 404, `{"error":{"code":404,"message":"unknown offer"}}`)
					return
				}
				writeJSON(w, 200, strings.Replace(draftSubscriptionOffer, tc.from, tc.to, 1))
			})
			c := newTestClient(t, api)
			token := stageOfferDelete(t, c, deleteOfferArgs())
			res, err := runDeleteSubscriptionOffer(t.Context(), c, DeleteSubscriptionOfferArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("accepted stale target: %+v, err = %v", res, err)
			}
			checkOfferDeleteRequests(t, api, deleteOfferPath, "GET", "GET")
			if !strings.Contains(err.Error(), "preview") {
				t.Errorf("missing remediation: %v", err)
			}
			if tc.onlyDrift {
				return
			}
			res, err = runDeleteSubscriptionOffer(t.Context(), c, deleteOfferArgs())
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("staged invalid target: %+v, err = %v", res, err)
			}
			checkOfferDeleteRequests(t, api, deleteOfferPath, "GET", "GET", "GET")
		})
	}
}

func TestDeleteSubscriptionOfferFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"permission denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"empty response", 200, "", ""},
		{"pending", 202, "{}", ""},
		{"redirect", 307, "", ""},
		{"null", 200, "null", ""},
		{"unexpected object", 200, `{"error":"unsuccessful"}`, ""},
		{"malformed", 200, `{`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					writeJSON(w, 200, draftSubscriptionOffer)
					return
				}
				if tc.status == 307 {
					w.Header().Set("Location", "/other-offer")
				}
				writeJSON(w, tc.status, tc.body)
			})
			c := newTestClient(t, api)
			token := stageOfferDelete(t, c, deleteOfferArgs())
			res, err := runDeleteSubscriptionOffer(t.Context(), c, DeleteSubscriptionOfferArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "intro") {
				t.Fatalf("failure = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused token after failed submission")
			}
			checkOfferDeleteRequests(t, api, deleteOfferPath, "GET", "GET", "DELETE")
			checkOfferDeleteAudit(t, token, false)
		})
	}
}

func TestDeleteSubscriptionOfferGuards(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, draftSubscriptionOffer) })
	c := newTestClient(t, api)
	token := stageOfferDelete(t, c, deleteOfferArgs())
	t.Setenv("PLAY_BLOCKED_OPS", "delete_subscription_offer")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked final confirmation: %v", err)
	}
	checkOfferDeleteRequests(t, api, deleteOfferPath, "GET")
	res, err := runDeleteSubscriptionOffer(t.Context(), c, deleteOfferArgs())
	if err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.ConfirmToken != "" || res.Applied {
		t.Fatalf("blocked preview = %+v, err = %v", res, err)
	}
	for _, r := range api.seen() {
		if r.Method != "GET" {
			t.Fatalf("blocked write: %+v", r)
		}
	}
}

func TestDeleteSubscriptionOfferExpired(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, draftSubscriptionOffer) })
	c := newTestClient(t, api)
	token := stageOfferDelete(t, c, deleteOfferArgs())
	mutation, err := peekMutation(token)
	if err != nil {
		t.Fatal(err)
	}
	mutation.CreatedAt = time.Now().Add(-confirmTTL - time.Minute)
	data, err := json.Marshal(mutation)
	if err != nil {
		t.Fatal(err)
	}
	path, err := pendingPath(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired confirmation: %v", err)
	}
	checkOfferDeleteRequests(t, api, deleteOfferPath, "GET")
}

func TestDeleteSubscriptionOfferWaitsForPriceLock(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, draftSubscriptionOffer) })
	c := newTestClient(t, api)
	token := stageOfferDelete(t, c, deleteOfferArgs())
	lock, err := acquirePriceLock(t.Context(), "subscription", "com.example.app", "premium")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := runConfirm(ctx, c, token); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected lock wait, got %v", err)
	}
	checkOfferDeleteRequests(t, api, deleteOfferPath, "GET")
}

func TestSubscriptionStateWritesShareDeletionLock(t *testing.T) {
	isolateState(t)
	api := subscriptionAPI().handler(t)
	c := newTestClient(t, api)
	plan, err := runSetBasePlanState(t.Context(), c, SetBasePlanStateArgs{ProductID: "premium", BasePlanID: "yearly", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	offer, err := runSetOfferState(t.Context(), c, SetOfferStateArgs{ProductID: "premium", BasePlanID: "monthly", OfferID: "intro", State: "inactive"})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := acquirePriceLock(t.Context(), "subscription", "com.example.app", "premium")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	before := len(api.calls())
	for _, token := range []string{plan.ConfirmToken, offer.ConfirmToken} {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err := runConfirm(ctx, c, token)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
			t.Fatalf("expected lock wait before write, got %v and calls %v", err, api.calls())
		}
	}
}

func TestDeleteSubscriptionOfferDiscountInputs(t *testing.T) {
	const fixed = `"price":{"currencyCode":"INR","units":"49","nanos":1}`
	const relative = `"relativeDiscount":0.5`
	const absolute = `"absoluteDiscount":{"currencyCode":"INR","units":"10"}`
	const other = `"otherRegionsConfig":{"usdPrice":{"currencyCode":"USD","units":"8"},"eurPrice":{"currencyCode":"EUR","units":"7"}},`
	for _, tc := range []struct {
		name, discount, otherDiscount, from, to string
		allow                                   bool
	}{
		{"percentage", relative, "", `"149"`, `"199"`, false},
		{"fixed amount", absolute, "", `"149"`, `"199"`, false},
		{"period", relative, "", "P1M", "P3M", false},
		{"missing price", relative, "", `"price":{"currencyCode":"INR"`, `"missing":{"currencyCode":"INR"`, false},
		{"wrong parent", absolute, "", "premium", "other", false},
		{"new locations percentage", fixed, relative, `"8"`, `"9"`, false},
		{"new locations fixed amount", fixed, `"absoluteDiscounts":{"usdPrice":{"currencyCode":"USD","units":"1"},"eurPrice":{"currencyCode":"EUR","units":"1"}}`, `"7"`, `"6"`, false},
		{"other region", relative, "", "990000000", "500000000", true},
		{"sibling plan", absolute, "", `"999"`, `"888"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			draft := strings.Replace(draftSubscriptionOffer, fixed, tc.discount, 1)
			parent := pricedSubscription
			want := discountBasis{
				BillingPeriod: "P1M",
				Prices:        map[string]regionalMoney{"IN": {Currency: "INR", Units: 149}},
			}
			if tc.otherDiscount != "" {
				draft = strings.Replace(draft, `"duration":`, `"otherRegionsConfig":{`+tc.otherDiscount+`},"duration":`, 1)
				parent = strings.Replace(parent, `"autoRenewingBasePlanType":`, other+`"autoRenewingBasePlanType":`, 1)
				want.Prices = nil
				want.Other = &discountOtherPrices{
					USD: regionalMoney{Currency: "USD", Units: 8},
					EUR: regionalMoney{Currency: "EUR", Units: 7},
				}
			}
			var reads atomic.Int32
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.RequestURI == deleteOfferPath:
					writeJSON(w, 200, draft)
				case r.Method == "GET" && r.RequestURI == pricedSubscriptionPath:
					if reads.Add(1) == 1 {
						writeJSON(w, 200, parent)
					} else {
						writeJSON(w, 200, strings.Replace(parent, tc.from, tc.to, 1))
					}
				case r.Method == "DELETE" && r.RequestURI == deleteOfferPath:
					writeJSON(w, 200, "{}")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
					w.WriteHeader(400)
				}
			})
			c := newTestClient(t, api)
			preview, err := runDeleteSubscriptionOffer(t.Context(), c, deleteOfferArgs())
			if err != nil {
				t.Fatal(err)
			}
			// The confirmation token can contain the same digits as a price.
			_, terms, found := strings.Cut(preview.Preview, "Offer terms: ")
			if !found {
				t.Fatal("missing offer terms in discount preview")
			}
			var got struct {
				Basis discountBasis `json:"basePlanDiscountBasis"`
			}
			if err := json.NewDecoder(strings.NewReader(terms)).Decode(&got); err != nil {
				t.Fatalf("decode offer terms: %v", err)
			}
			if !reflect.DeepEqual(got.Basis, want) {
				t.Fatalf("discount basis = %+v, want %+v", got.Basis, want)
			}
			second, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			if err != nil || len(api.calls()) != 2 {
				t.Fatalf("first confirmation: %v, %v", err, api.calls())
			}
			result, err := runConfirm(t.Context(), c, second.ConfirmToken)
			if reads.Load() != 2 || result.Applied != tc.allow || api.sawCall("DELETE", deleteOfferPath) != tc.allow || (err == nil) != tc.allow {
				t.Fatalf("got %+v, %v, %v", result, err, api.calls())
			}
		})
	}
}
