package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	newSubscriptionOfferJSON = `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true}],"phases":[{"duration":"P7D","recurrenceCount":1,"regionalConfigs":[{"regionCode":"IN","free":{}}]}]}`
	offerEditIdentity        = `"packageName":"com.example.app","productId":"premium","basePlanId":"monthly","offerId":"intro",`
	offerEditMissing         = `{"error":{"code":404,"status":"NOT_FOUND","errors":[{"reason":"subscriptionOfferNotFound"}],"message":"Subscription offer not found"}}`
	offerEditTags            = `{"offerTags":[{"tag":"special"}]}`
	offerEditPricing         = `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true},{"regionCode":"US","newSubscriberAvailability":true}],
 "otherRegionsConfig":{"otherRegionsNewSubscriberAvailability":true},
 "offerTags":[{"tag":"promo"}],"targeting":{"acquisitionRule":{"scope":{"thisSubscription":{}}}},
 "startTime":"2030-01-01T00:00:00Z","endTime":"2030-03-01T00:00:00Z",
 "phases":[
 {"duration":"P7D","recurrenceCount":1,"regionalConfigs":[{"regionCode":"IN","free":{}},{"regionCode":"US","free":{}}],"otherRegionsConfig":{"free":{}}},
 {"duration":"P1M","recurrenceCount":2,"regionalConfigs":[{"regionCode":"IN","relativeDiscount":0.5},{"regionCode":"US","absoluteDiscount":{"currencyCode":"USD","units":"1","nanos":1}}],"otherRegionsConfig":{"otherRegionsPrices":{"usdPrice":{"currencyCode":"USD","units":"2"},"eurPrice":{"currencyCode":"EUR","units":"1"}}}}]}`
)

func offerEditParent() string {
	return strings.Replace(subscriptionWithDefaults(), `"newSubscriberAvailability":false`, `"newSubscriberAvailability":true`, 1)
}

func offerEditArgs(t *testing.T, input string) SubscriptionOfferArgs {
	t.Helper()
	var changes subscriptionOfferChanges
	if err := json.Unmarshal([]byte(input), &changes); err != nil {
		t.Fatal(err)
	}
	return SubscriptionOfferArgs{ProductID: "premium", BasePlanID: "monthly", OfferID: "intro", Changes: &changes}
}

type offerEditFake struct {
	readback                                                   string
	pkg, parent, latestParent, offer, latestOffer, latestQuote string
	getStatus, writeStatus                                     int
	writeBody                                                  string
}

func offerCreateAPI(t *testing.T) *fakePlayAPI {
	t.Helper()
	return offerEditFake{}.server(t)
}

func (f offerEditFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.parent == "" {
		f.parent = offerEditParent()
	}
	replace := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	path := replace(deleteOfferPath)
	var reads, parents, quotes atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == replace(pricedSubscriptionPath) && r.ContentLength == 0:
			body := f.parent
			if parents.Add(1) > 1 && f.latestParent != "" {
				body = f.latestParent
			}
			writeJSON(w, 200, replace(body))
		case r.Method == "GET" && r.RequestURI == path && r.ContentLength == 0:
			body := f.offer
			if n := reads.Add(1); n > 2 && f.readback != "" {
				body = f.readback
			} else if n > 1 && f.latestOffer != "" {
				body = f.latestOffer
			}
			status := f.getStatus
			if status == 0 {
				status = 200
			}
			if body == "" || body == offerEditMissing {
				status, body = 404, offerEditMissing
			}
			writeJSON(w, status, replace(body))
		case r.Method == "POST" && r.RequestURI == replace(migrationQuotePath):
			body, err := io.ReadAll(r.Body)
			if err != nil || strings.TrimSpace(string(body)) != `{"price":{"currencyCode":"USD","units":"1","nanos":0}}` {
				t.Errorf("quote request %s: %v", body, err)
			}
			quote := sampleQuote
			if quotes.Add(1) > 1 && f.latestQuote != "" {
				quote = f.latestQuote
			}
			writeJSON(w, 200, quote)
		case r.Method == "POST" && r.URL.Path == strings.TrimSuffix(path, "/intro"), r.Method == "PATCH" && r.URL.Path == path:
			if reads.Load() != 2 || parents.Load() != 2 {
				t.Error("write before both reads")
			}
			if f.writeBody != "" {
				status := f.writeStatus
				if status == 0 {
					status = 200
				}
				if status == 307 {
					w.Header().Set("Location", "/other")
				}
				writeJSON(w, status, f.writeBody)
				return
			}
			var fields map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&fields); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if r.Method == "POST" {
				fields["state"] = json.RawMessage(`"DRAFT"`)
			} else {
				body := f.offer
				if f.latestOffer != "" {
					body = f.latestOffer
				}
				var old map[string]json.RawMessage
				if err := json.Unmarshal([]byte(replace(body)), &old); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				for _, key := range strings.Split(r.URL.Query().Get("updateMask"), ",") {
					delete(old, key)
					if v, ok := fields[key]; ok {
						old[key] = v
					}
				}
				fields = old
			}
			writeJSON(w, 200, string(jsonRow(fields)))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageOfferEdit(t *testing.T, c *Client, create bool, args SubscriptionOfferArgs) WriteResult {
	t.Helper()
	run := runUpdateSubscriptionOffer
	if create {
		run = runCreateSubscriptionOffer
	}
	res, err := run(t.Context(), c, args)
	if err != nil || res.Applied || res.ConfirmToken == "" {
		t.Fatalf("preview %+v: %v", res, err)
	}
	return res
}

func TestSubscriptionOfferEdits(t *testing.T) {
	multi := `{` + offerEditIdentity + `"state":"ACTIVE",` + offerEditPricing[1:]
	fixed := `{"phases":[{"duration":"P1M","recurrenceCount":1,"regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"17","nanos":1}}]}]}`
	for _, tc := range []struct {
		name, offer, latest, input, mask, want string
		terms                                  []string
	}{
		{"developer determined", strings.Replace(draftSubscriptionOffer, "{", `{"targeting":{},`, 1), draftSubscriptionOffer, offerEditTags, "offerTags", offerEditTags, []string{"special"}},
		{"free", "", "", newSubscriptionOfferJSON, "", newSubscriptionOfferJSON, []string{"P7D", "free", "IN"}},
		{"two phases", "", "", offerEditPricing, "", offerEditPricing, []string{"2030-01", "2030-03", "acquisitionRule", "promo", "free", "absoluteDiscount", "relativeDiscount", "otherRegionsPrices", "USD", "EUR"}},
		{"fixed replacement", draftSubscriptionOffer, "", fixed, "phases", fixed, []string{"DRAFT", "49", "17", "INR"}},
		{"preserve market", multi, "", `{"regionalConfigs":[{"regionCode":"US","newSubscriberAvailability":false}],"offerTags":[{"tag":"sale"}]}`, "offerTags,regionalConfigs", `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true},{"regionCode":"US","newSubscriberAvailability":false}],"offerTags":[{"tag":"sale"}]}`, []string{"ACTIVE", "IN", "US", "sale", "promo"}},
		{"preserve unrelated changes", draftSubscriptionOffer, strings.Replace(draftSubscriptionOffer, "welcome", "changed", 1), fixed, "phases", fixed, []string{"welcome", "17"}},
		{"remove region", multi, "", `{"removeRegions":["US"],"phases":[{"duration":"P7D","recurrenceCount":1,"regionalConfigs":[{"regionCode":"IN","free":{}}],"otherRegionsConfig":{"free":{}}}]}`, "phases,regionalConfigs", `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true}],"phases":[{"duration":"P7D","recurrenceCount":1,"regionalConfigs":[{"regionCode":"IN","free":{}}],"otherRegionsConfig":{"free":{}}}]}`, []string{"US", "P7D"}},
		{"inactive", strings.Replace(draftSubscriptionOffer, "DRAFT", "INACTIVE", 1), "", offerEditTags, "offerTags", offerEditTags, []string{"INACTIVE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			create := tc.offer == ""
			f := offerEditFake{offer: tc.offer, latestOffer: tc.latest}
			args := offerEditArgs(t, tc.input)
			pkg, version := "com.example.app", "2026/01"
			if tc.name == "two phases" {
				pkg, version = "com.other.app", "2025/03"
				args.PackageName, args.RegionsVersion, f.pkg = pkg, version, pkg
			}
			replace := func(s string) string { return strings.ReplaceAll(s, "com.example.app", pkg) }
			api := f.server(t)
			c := newTestClient(t, api)
			preview := stageOfferEdit(t, c, create, args)
			for _, term := range append(tc.terms, pkg, "premium", "monthly", "intro", version) {
				if !strings.Contains(preview.Preview, term) {
					t.Errorf("missing %s in %s", term, preview.Preview)
				}
			}
			before := []string{"GET " + replace(pricedSubscriptionPath), "GET " + replace(deleteOfferPath)}
			if args.RegionsVersion == "" {
				before = append(before, "POST "+replace(migrationQuotePath))
			}
			if !reflect.DeepEqual(api.calls(), before) {
				t.Fatalf("preview calls %v", api.calls())
			}
			*args.Changes = subscriptionOfferChanges{}
			res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			method, tool, path := "PATCH", "update_subscription_offer", replace(deleteOfferPath)
			query := url.Values{"regionsVersion.version": {version}}
			if create {
				method, tool, path = "POST", "create_subscription_offer", strings.TrimSuffix(path, "/intro")
				query.Set("offerId", "intro")
			} else {
				query.Set("updateMask", tc.mask)
			}
			if err != nil || !res.Applied || res.EditID != "" || res.Tool != tool || res.ConfirmToken != "" {
				t.Fatalf("%+v %v %v", res, err, api.calls())
			}
			n := len(before)
			if calls := api.calls(); len(calls) != 2*n+1 || !reflect.DeepEqual(calls[n:2*n], before) {
				t.Fatalf("confirmation calls %v", calls)
			}
			req := api.seen()[2*n]
			got, ok := decodeRow([]byte(req.Body))
			expected, _ := decodeRow([]byte(`{` + replace(offerEditIdentity) + tc.want[1:]))
			if req.Method != method || req.RequestURI != path+"?"+query.Encode() || !ok || !reflect.DeepEqual(got, expected) {
				t.Fatalf("unexpected %s %s %s, expected %s %s?%s %v", req.Method, req.RequestURI, req.Body, method, path, query.Encode(), expected)
			}
			checkPurchaseOptionAudit(t, c, preview.ConfirmToken, tool, true)
		})
	}
}

func TestSubscriptionOfferEditRejectsUnsafePreview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create bool
		f      offerEditFake
		input  string
	}{
		{"exists", true, offerEditFake{offer: draftSubscriptionOffer}, newSubscriptionOfferJSON},
		{"missing", false, offerEditFake{}, offerEditTags},
		{"forbidden", true, offerEditFake{offer: `{"error":{"code":403,"message":"permission denied"}}`, getStatus: 403}, newSubscriptionOfferJSON},
		{"ambiguous absence", true, offerEditFake{offer: `{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found."}}`, getStatus: 404}, newSubscriptionOfferJSON},
		{"no parent", true, offerEditFake{parent: strings.Replace(pricedSubscription, "monthly", "weekly", 1)}, newSubscriptionOfferJSON},
		{"wrong subscription", true, offerEditFake{parent: strings.Replace(pricedSubscription, "premium", "gold", 1)}, newSubscriptionOfferJSON},
		{"prepaid", true, offerEditFake{parent: strings.Replace(pricedSubscription, "autoRenewingBasePlanType", "prepaidBasePlanType", 1)}, newSubscriptionOfferJSON},
		{"disabled market", true, offerEditFake{parent: pricedSubscription}, strings.Replace(newSubscriptionOfferJSON, "IN", "US", -1)},
		{"wrong currency", true, offerEditFake{}, strings.Replace(offerEditPricing, `"currencyCode":"USD"`, `"currencyCode":"EUR"`, 1)},
		{"discount too large", true, offerEditFake{}, strings.Replace(offerEditPricing, `"units":"1"`, `"units":"15"`, 1)},
		{"disabled future markets", true, offerEditFake{parent: strings.Replace(offerEditParent(), `"newSubscriberAvailability":true`, `"newSubscriberAvailability":false`, 1)}, offerEditPricing},
		{"mismatched billing period", true, offerEditFake{}, strings.Replace(offerEditPricing, "P1M", "P3M", 1)},
		{"unknown state", false, offerEditFake{offer: strings.Replace(draftSubscriptionOffer, "DRAFT", "UNKNOWN", 1)}, offerEditTags},
		{"wrong offer", false, offerEditFake{offer: strings.Replace(draftSubscriptionOffer, "intro", "other", 1)}, offerEditTags},
		{"wrong plan", false, offerEditFake{offer: strings.Replace(draftSubscriptionOffer, "monthly", "weekly", 1)}, offerEditTags},
		{"unchanged", false, offerEditFake{offer: draftSubscriptionOffer}, `{"offerTags":[{"tag":"welcome"}]}`},
		{"remove last region", false, offerEditFake{offer: draftSubscriptionOffer}, `{"removeRegions":["IN"]}`},
		{"unpriced added region", false, offerEditFake{offer: draftSubscriptionOffer}, `{"regionalConfigs":[{"regionCode":"US","newSubscriberAvailability":true}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.f.server(t)
			run := runUpdateSubscriptionOffer
			if tc.create {
				run = runCreateSubscriptionOffer
			}
			res, err := run(t.Context(), newTestClient(t, api), offerEditArgs(t, tc.input))
			if err == nil || res.Applied || res.ConfirmToken != "" || api.sawCall("PATCH", deleteOfferPath) || api.sawCall("POST", strings.TrimSuffix(deleteOfferPath, "/intro")) {
				t.Fatalf("preview %+v: %v %v", res, err, api.calls())
			}
		})
	}
}

func TestSubscriptionOfferEditConfirmationFailures(t *testing.T) {
	created := `{` + offerEditIdentity + `"state":"DRAFT",` + newSubscriptionOfferJSON[1:]
	for _, tc := range []struct {
		name   string
		create bool
		f      offerEditFake
		writes int
	}{
		{"appeared", true, offerEditFake{latestOffer: draftSubscriptionOffer}, 0},
		{"disappeared", false, offerEditFake{latestOffer: offerEditMissing}, 0},
		{"state drift", false, offerEditFake{latestOffer: strings.Replace(draftSubscriptionOffer, "DRAFT", "ACTIVE", 1)}, 0},
		{"tag drift", false, offerEditFake{latestOffer: strings.Replace(draftSubscriptionOffer, "welcome", "other", 1)}, 0},
		{"version drift", false, offerEditFake{latestQuote: strings.Replace(sampleQuote, "2026/01", "2026/02", 1)}, 0},
		{"parent state drift", true, offerEditFake{latestParent: strings.Replace(offerEditParent(), "ACTIVE", "INACTIVE", 1)}, 0},
		{"discount basis drift", true, offerEditFake{latestParent: strings.Replace(offerEditParent(), "149", "179", 1)}, 0},
		{"create unavailable", true, offerEditFake{writeStatus: 503, writeBody: `{"error":{"code":503,"message":"busy"}}`}, 1},
		{"patch unavailable", false, offerEditFake{writeStatus: 503, writeBody: `{"error":{"code":503,"message":"busy"}}`}, 1},
		{"redirect", true, offerEditFake{writeStatus: 307, writeBody: "{}"}, 1},
		{"unexpected activation", true, offerEditFake{writeBody: strings.Replace(created, "DRAFT", "ACTIVE", 1)}, 1},
		{"wrong identity", true, offerEditFake{writeBody: strings.Replace(created, "intro", "other", 1)}, 1},
		{"wrong terms", true, offerEditFake{writeBody: strings.Replace(created, "P7D", "P14D", 1)}, 1},
		{"partial creation", true, offerEditFake{writeBody: `{` + offerEditIdentity + `"state":"DRAFT"}`}, 1},
		{"unchanged patch response", false, offerEditFake{writeBody: draftSubscriptionOffer}, 1},
		{"partial patch", false, offerEditFake{writeBody: "{}"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			input, tool := offerEditTags, "update_subscription_offer"
			if tc.create {
				input, tool = newSubscriptionOfferJSON, "create_subscription_offer"
				if tc.name == "discount basis drift" {
					input = offerEditPricing
				}
			} else {
				tc.f.offer = draftSubscriptionOffer
			}
			api := tc.f.server(t)
			c := newTestClient(t, api)
			token := stageOfferEdit(t, c, tc.create, offerEditArgs(t, input)).ConfirmToken
			res, err := runConfirm(t.Context(), c, token)
			writes := 0
			for _, req := range api.seen() {
				if req.Method == "PATCH" || req.Method == "POST" && req.Path != migrationQuotePath {
					writes++
				}
			}
			if err == nil || res.Applied || writes != tc.writes || !strings.Contains(err.Error(), "intro") {
				t.Fatalf("confirm %+v: %v %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, tool, false)
		})
	}
}

func TestSubscriptionOfferEditGuardsAndLocks(t *testing.T) {
	for _, create := range []bool{false, true} {
		run, tool, input, f := runUpdateSubscriptionOffer, "update_subscription_offer", offerEditTags, offerEditFake{offer: draftSubscriptionOffer}
		if create {
			run, tool, input, f = runCreateSubscriptionOffer, "create_subscription_offer", newSubscriptionOfferJSON, offerEditFake{}
		}
		t.Run(tool, func(t *testing.T) {
			isolateState(t)
			api := f.server(t)
			c := newTestClient(t, api)
			args := offerEditArgs(t, input)
			for _, set := range []func(*SubscriptionOfferArgs){
				func(a *SubscriptionOfferArgs) { a.ProductID = "bad/path" },
				func(a *SubscriptionOfferArgs) { a.BasePlanID = "" },
				func(a *SubscriptionOfferArgs) { a.OfferID = "*" },
				func(a *SubscriptionOfferArgs) { a.PackageName = "bad/path" },
				func(a *SubscriptionOfferArgs) { a.RegionsVersion = "2026/13" },
				func(a *SubscriptionOfferArgs) { a.Changes = nil },
			} {
				a := args
				set(&a)
				if res, err := run(t.Context(), c, a); err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 0 {
					t.Fatalf("invalid input %+v %v %v", res, err, api.calls())
				}
			}
			token := stageOfferEdit(t, c, create, args).ConfirmToken
			before := len(api.calls())
			for _, conflict := range []SubscriptionOfferArgs{{ProductID: "other"}, {BasePlanID: "weekly"}, {OfferID: "other"}, {PackageName: "com.other.app"}, {RegionsVersion: "2024/01"}} {
				conflict.Confirm = token
				if res, err := run(t.Context(), c, conflict); err == nil || res.Applied || len(api.calls()) != before {
					t.Fatalf("conflicting target %+v: %v", res, err)
				}
			}
			t.Setenv("PLAY_BLOCKED_OPS", tool)
			if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != before {
				t.Fatalf("blocked confirmation: %v %v", err, api.calls())
			}
			if res, err := run(t.Context(), c, args); err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("blocked preview %+v: %v", res, err)
			}
			t.Setenv("PLAY_BLOCKED_OPS", "")
			lock, err := acquirePriceLock(t.Context(), "subscription", "com.example.app", "premium")
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			before = len(api.calls())
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if _, err := runConfirm(ctx, c, token); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
				t.Fatalf("expected lock wait before reread: %v %v", err, api.calls())
			}
		})
	}
}

func TestSubscriptionOfferEditExpired(t *testing.T) {
	isolateState(t)
	api := offerCreateAPI(t)
	c := newTestClient(t, api)
	token := stageOfferEdit(t, c, true, offerEditArgs(t, newSubscriptionOfferJSON)).ConfirmToken
	p, err := peekMutation(token)
	if err != nil {
		t.Fatal(err)
	}
	p.CreatedAt = time.Now().Add(-confirmTTL - time.Minute)
	path, err := pendingPath(token)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, jsonRow(p), 0600); err != nil {
		t.Fatal(err)
	}
	before := len(api.calls())
	if res, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "expired") || res.Applied || len(api.calls()) != before {
		t.Fatalf("expired %+v %v %v", res, err, api.calls())
	}
}

func TestSubscriptionOfferEditClears(t *testing.T) {
	old := `{` + offerEditIdentity + `"state":"DRAFT","startTime":"2030-01-01T00:00:00Z","endTime":"2030-03-01T00:00:00Z","targeting":{"acquisitionRule":{"scope":{"thisSubscription":{}}}},"offerTags":[{"tag":"sale"}],` + newSubscriptionOfferJSON[1:]
	cleared := `{` + offerEditIdentity + `"state":"DRAFT",` + newSubscriptionOfferJSON[1:]
	for _, tc := range []struct {
		name, readback string
		applied        bool
	}{
		{"verified", cleared, true},
		{"empty targeting", strings.Replace(cleared, "{", `{"targeting":{},`, 1), true},
		{"omitted but unchanged", old, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := offerEditFake{offer: old, writeBody: cleared, readback: tc.readback}.server(t)
			c := newTestClient(t, api)
			args := offerEditArgs(t, `{"clearStartTime":true,"clearEndTime":true,"clearTargeting":true,"offerTags":[]}`)
			args.RegionsVersion = "2026/01"
			token := stageOfferEdit(t, c, false, args).ConfirmToken
			res, err := runUpdateSubscriptionOffer(t.Context(), c, SubscriptionOfferArgs{Confirm: token})
			if (err == nil) != tc.applied || res.Applied != tc.applied || len(api.calls()) != 6 {
				t.Fatalf("%+v %v %v", res, err, api.calls())
			}
			req := api.seen()[4]
			got, ok := decodeRow([]byte(req.Body))
			expected, _ := decodeRow([]byte(`{` + offerEditIdentity + `"offerTags":[]}`))
			if !ok || !reflect.DeepEqual(got, expected) || req.Method != "PATCH" || req.RequestURI != deleteOfferPath+"?regionsVersion.version=2026%2F01&updateMask=endTime%2CofferTags%2CstartTime%2Ctargeting" || api.calls()[5] != "GET "+deleteOfferPath {
				t.Fatalf("request %+v, calls %v", req, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, "update_subscription_offer", tc.applied)
		})
	}
}

// An unchanged entry in a mixed request is still an explicit instruction.
// Reapplying it after another editor intervenes would undo their change.
func TestSubscriptionOfferEditPreviouslyMatchingRegion(t *testing.T) {
	isolateState(t)
	api := offerEditFake{offer: draftSubscriptionOffer, latestOffer: strings.Replace(draftSubscriptionOffer, "true", "false", 1)}.server(t)
	c := newTestClient(t, api)
	args := offerEditArgs(t, `{"offerTags":[{"tag":"sale"}],"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":true}]}`)
	token := stageOfferEdit(t, c, false, args).ConfirmToken
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || api.sawCall("PATCH", deleteOfferPath) {
		t.Fatalf("expected drift rejection: %+v %v %v", res, err, api.calls())
	}
}

func TestSubscriptionOfferOmittedAvailability(t *testing.T) {
	isolateState(t)
	omitted := strings.Replace(draftSubscriptionOffer, `,"newSubscriberAvailability":true`, "", 1)
	api := offerEditFake{offer: draftSubscriptionOffer, writeBody: omitted, readback: draftSubscriptionOffer}.server(t)
	c := newTestClient(t, api)
	args := offerEditArgs(t, `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":false}]}`)
	token := stageOfferEdit(t, c, false, args).ConfirmToken
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || len(api.calls()) != 8 {
		t.Fatalf("unverified availability: %+v %v %v", res, err, api.calls())
	}
}

func TestSubscriptionOfferRepair(t *testing.T) {
	for _, tc := range []struct{ name, parent, offer, change string }{
		{"lower base price", strings.Replace(offerEditParent(), "149", "29", 1), draftSubscriptionOffer, `{"phases":[{"duration":"P1M","recurrenceCount":1,"regionalConfigs":[{"regionCode":"IN","price":{"currencyCode":"INR","units":"19"}}]}]}`},
		{"disable future markets", strings.Replace(offerEditParent(), `"otherRegionsConfig":{"newSubscriberAvailability":true`, `"otherRegionsConfig":{"newSubscriberAvailability":false`, 1), `{` + offerEditIdentity + `"state":"ACTIVE",` + offerEditPricing[1:], `{"otherRegionsConfig":{"otherRegionsNewSubscriberAvailability":false}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := offerEditFake{parent: tc.parent, offer: tc.offer}.server(t)
			c := newTestClient(t, api)
			token := stageOfferEdit(t, c, false, offerEditArgs(t, tc.change)).ConfirmToken
			if res, err := runConfirm(t.Context(), c, token); err != nil || !res.Applied {
				t.Fatalf("repair: %+v %v", res, err)
			}
		})
	}
}

func TestSubscriptionOfferDisabledFreeMarket(t *testing.T) {
	parent := strings.Replace(pricedSubscription, `"newSubscriberAvailability":true,"price":{"currencyCode":"INR","units":"149"}`, `"newSubscriberAvailability":false`, 1)
	old := `{` + offerEditIdentity + `"state":"DRAFT",` + newSubscriptionOfferJSON[1:]
	disabled := strings.Replace(old, "true", "false", 1)
	const disable = `{"regionalConfigs":[{"regionCode":"IN","newSubscriberAvailability":false}]}`
	for _, tc := range []struct{ name, offer, change, latest string }{
		{"disable", old, disable, ""},
		{"edit tags", disabled, offerEditTags, ""},
		{"parent drift", disabled, offerEditTags, pricedSubscription},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := offerEditFake{parent: parent, offer: tc.offer, latestParent: tc.latest}.server(t)
			c := newTestClient(t, api)
			token := stageOfferEdit(t, c, false, offerEditArgs(t, tc.change)).ConfirmToken
			res, err := runConfirm(t.Context(), c, token)
			if success := tc.latest == ""; (err == nil) != success || res.Applied != success || api.sawCall("PATCH", deleteOfferPath) != success {
				t.Fatalf("%+v %v %v", res, err, api.calls())
			}
		})
	}
	for _, mode := range []string{`"relativeDiscount":0.5`, `"price":{"currencyCode":"INR","units":"5"}`, `"absoluteDiscount":{"currencyCode":"INR","units":"1"}`} {
		t.Run(mode, func(t *testing.T) {
			isolateState(t)
			api := offerEditFake{parent: parent, offer: disabled}.server(t)
			input := strings.Replace(newSubscriptionOfferJSON, "true", "false", 1)
			input = strings.Replace(input, `"free":{}`, mode, 1)
			if res, err := runUpdateSubscriptionOffer(t.Context(), newTestClient(t, api), offerEditArgs(t, input)); err == nil || res.ConfirmToken != "" {
				t.Fatalf("missing price accepted: %+v %v", res, err)
			}
		})
	}
}
