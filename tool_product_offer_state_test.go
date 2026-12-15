package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	draftDiscount = `{` + offerParent + `,"offerId":"early","state":"DRAFT",
 "regionsVersion":{"version":"2022/02"},"discountedOffer":{"redemptionLimit":"3"},
 "regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","relativeDiscount":0.2}]}`
	draftReward = `{` + offerParent + `,"offerId":"early","state":"DRAFT",
 "regionsVersion":{"version":"2022/02"},"gameRewardOffer":{"redemptionLimit":"2"},
 "regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","free":{}}]}`
)

func unreleasedProduct() string {
	return strings.Replace(preOrderProduct, "AVAILABLE", "AVAILABLE_IF_RELEASED", 1)
}

func futurePreOrderDraft() string {
	return strings.NewReplacer("ACTIVE", "DRAFT", "2020-01-01", "2098-12-01").Replace(activePreOrder)
}

func offerStateArgs(state string) SetProductOfferStateArgs {
	return SetProductOfferStateArgs{ProductID: "premium", PurchaseOptionID: "buy-now", OfferID: "early", State: state}
}

type offerStateFake struct {
	pkg, offer, product        string
	latestOffer, latestProduct string
	action                     string
	status                     int
	response                   string
}

func (f offerStateFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.offer == "" {
		f.offer = draftDiscount
	}
	if f.product == "" {
		f.product = preOrderProduct
	}
	if f.status == 0 {
		f.status = 200
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	var offers, products atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.RequestURI == replacePkg(productOffersPath+":batchGet"):
			var got, want any
			expected := replacePkg(`{"requests":[{` + offerParent + `,"offerId":"early"}]}`)
			if json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("batchGet = %v, want %s", got, expected)
			}
			offer := f.offer
			if offers.Add(1) > 1 && f.latestOffer != "" {
				offer = f.latestOffer
			}
			if offer == "missing" {
				writeJSON(w, 200, `{"oneTimeProductOffers":[]}`)
				return
			}
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+replacePkg(offer)+`]}`)
		case r.Method == "GET" && r.RequestURI == replacePkg(offerProductPath):
			if r.ContentLength != 0 {
				t.Errorf("GET body length = %d", r.ContentLength)
			}
			product := f.product
			if products.Add(1) > 1 && f.latestProduct != "" {
				product = f.latestProduct
			}
			writeJSON(w, 200, replacePkg(product))
		case f.action != "" && r.Method == "POST" && r.RequestURI == replacePkg(productOffersPath+"/early:"+f.action):
			if f.status == 307 {
				w.Header().Set("Location", "/other-offer")
			}
			writeJSON(w, f.status, replacePkg(f.response))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func previewOfferState(t *testing.T, c *Client, api *fakePlayAPI, args SetProductOfferStateArgs) WriteResult {
	t.Helper()
	preview, err := runSetProductOfferState(t.Context(), c, args)
	seen := api.seen()
	if err != nil || preview.Applied || preview.ConfirmToken == "" || len(seen) != 2 || !strings.HasSuffix(seen[0].RequestURI, ":batchGet") || seen[1].Method != "GET" {
		t.Fatalf("preview = %+v, err = %v, calls = %v", preview, err, api.calls())
	}
	return preview
}

func checkOfferStateSubmission(t *testing.T, api *fakePlayAPI, token string, applied bool) {
	t.Helper()
	seen := api.seen()
	if len(seen) != 5 || !strings.HasSuffix(seen[2].RequestURI, ":batchGet") || seen[3].Method != "GET" || strings.TrimSpace(seen[4].Body) != "{}" {
		t.Fatalf("requests = %+v", seen)
	}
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
	if item.Tool != "set_product_offer_state" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestSetProductOfferState(t *testing.T) {
	scheduled := strings.Replace(draftDiscount, `"redemptionLimit"`, `"startTime":"2098-10-01T00:00:00Z","endTime":"2098-11-01T00:00:00Z","redemptionLimit"`, 1)
	for _, tc := range []struct {
		name, draft, from, to, action, pkg string
		terms                              []string
	}{
		{"draft discount", draftDiscount, "DRAFT", "ACTIVE", "activate", "", []string{"discount", "0.2", "redemption limit 3"}},
		{"zero discount limit", strings.Replace(draftDiscount, `"redemptionLimit":"3"`, `"redemptionLimit":"0"`, 1), "DRAFT", "ACTIVE", "activate", "", []string{"redemptions: unlimited"}},
		{"omitted discount limit", strings.Replace(draftDiscount, `"redemptionLimit":"3"`, "", 1), "DRAFT", "ACTIVE", "activate", "", []string{"redemptions: unlimited"}},
		{"reactivate discount", scheduled, "INACTIVE", "ACTIVE", "activate", "com.other.app", []string{"discount", "2098-10-01", "2098-11-01"}},
		{"deactivate discount", draftDiscount, "ACTIVE", "INACTIVE", "deactivate", "", []string{"discount", "0.2"}},
		{"draft reward", draftReward, "DRAFT", "ACTIVE", "activate", "", []string{"reward", "free", "redemption limit 2"}},
		{"zero reward limit", strings.Replace(draftReward, `"redemptionLimit":"2"`, `"redemptionLimit":"0"`, 1), "DRAFT", "ACTIVE", "activate", "", []string{"redemptions: unlimited"}},
		{"omitted reward limit", strings.Replace(draftReward, `"redemptionLimit":"2"`, "", 1), "DRAFT", "ACTIVE", "activate", "", []string{"redemptions: unlimited"}},
		{"reactivate reward", draftReward, "INACTIVE", "ACTIVE", "activate", "", []string{"reward", "free"}},
		{"deactivate reward", draftReward, "ACTIVE", "INACTIVE", "deactivate", "", []string{"reward", "free"}},
		{"draft pre-order", futurePreOrderDraft(), "DRAFT", "ACTIVE", "activate", "", []string{"2098-12-01", "2099-01-01", "2099-01-02", "noOverride"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			product := preOrderProduct
			if strings.Contains(tc.draft, "preOrderOffer") {
				product = unreleasedProduct()
			}
			// Changes to another option or the listing must not block this transition.
			latest := strings.NewReplacer("Premium", "Updated", `"units":"9"`, `"units":"10"`).Replace(product)
			api := offerStateFake{
				pkg: tc.pkg, product: product, latestProduct: latest,
				offer:  strings.Replace(tc.draft, "DRAFT", tc.from, 1),
				action: tc.action, response: strings.Replace(tc.draft, "DRAFT", tc.to, 1),
			}.server(t)
			c := newTestClient(t, api)
			args := offerStateArgs(strings.ToLower(tc.to))
			args.PackageName = tc.pkg
			preview := previewOfferState(t, c, api, args)
			pkg := tc.pkg
			if pkg == "" {
				pkg = "com.example.app"
			}
			if tc.action == "activate" && !strings.Contains(preview.Preview, "availability depends") {
				t.Errorf("missing activation caveat: %s", preview.Preview)
			}
			if strings.Contains(tc.draft, "preOrderOffer") && strings.Contains(preview.Preview, "redemption") {
				t.Fatal("pre-order preview should not show a redemption limit")
			}
			for _, want := range append(tc.terms, pkg, "premium", "buy-now", "early", tc.from+" → "+tc.to, "Parent purchase option: ACTIVE", "US", "USD 5.000000001", "hours") {
				if !strings.Contains(strings.ToLower(preview.Preview), strings.ToLower(want)) {
					t.Errorf("missing %q in preview: %s", want, preview.Preview)
				}
			}
			res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			if err != nil || !res.Applied || res.Tool != "set_product_offer_state" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil {
				t.Fatal("reused token")
			}
			checkOfferStateSubmission(t, api, preview.ConfirmToken, true)
		})
	}
}

func TestSetProductOfferStateRejectsTargets(t *testing.T) {
	discount := func(from, to string) string { return strings.Replace(draftDiscount, from, to, 1) }
	parent := func(from, to string) string { return strings.Replace(preOrderProduct, from, to, 1) }
	for _, tc := range []struct{ name, offer, product, state string }{
		{"missing offer", "missing", "", "active"},
		{"unknown kind", discount("discountedOffer", "newOffer"), "", "active"},
		{"wrong parent", discount("buy-now", "other"), "", "active"},
		{"missing option", "", parent("buy-now", "other"), "active"},
		{"inactive parent", "", parent("ACTIVE", "INACTIVE"), "active"},
		{"price missing", "", parent("price", "absent"), "active"},
		{"missing regions", discount("regionalPricingAndAvailabilityConfigs", "missing"), "", "active"},
		{"expired discount", discount(`"redemptionLimit"`, `"endTime":"2000-01-01T00:00:00Z","redemptionLimit"`), "", "active"},
		{"invalid discount schedule", discount(`"redemptionLimit"`, `"startTime":"2099-01-01T00:00:00Z","endTime":"2098-01-01T00:00:00Z","redemptionLimit"`), "", "active"},
		{"ambiguous pricing", discount(`"relativeDiscount"`, `"free":{},"relativeDiscount"`), "", "active"},
		{"draft deactivation", draftDiscount, "", "inactive"},
		{"already active", discount("DRAFT", "ACTIVE"), "", "active"},
		{"already inactive", discount("DRAFT", "INACTIVE"), "", "inactive"},
		{"cancelled pre-order", strings.Replace(activePreOrder, "ACTIVE", "CANCELLED", 1), "", "active"},
		{"deactivate pre-order", activePreOrder, "", "inactive"},
		{"reactivate pre-order", strings.Replace(futurePreOrderDraft(), "DRAFT", "INACTIVE", 1), unreleasedProduct(), "active"},
		{"past release", strings.ReplaceAll(futurePreOrderDraft(), "209", "200"), unreleasedProduct(), "active"},
		{"pre-order already started", strings.Replace(activePreOrder, "ACTIVE", "DRAFT", 1), unreleasedProduct(), "active"},
		{"already released region", futurePreOrderDraft(), preOrderProduct, "active"},
		{"unknown state", discount("DRAFT", "UNKNOWN"), "", "active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := offerStateFake{offer: tc.offer, product: tc.product}.server(t)
			res, err := runSetProductOfferState(t.Context(), newTestClient(t, api), offerStateArgs(tc.state))
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("invalid preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestSetProductOfferStateInvalidArgs(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, option, offer, state string }{
		{"", "buy-now", "early", "active"}, {"premium", "", "early", "active"}, {"premium", "buy-now", "", "active"},
		{"premium", "buy-now", "early", ""}, {"premium", "buy-now", "early", "cancelled"},
		{"../premium", "buy-now", "early", "active"}, {"premium", "-", "early", "inactive"}, {"premium", "buy-now", "early:cancel", "active"},
	} {
		res, err := runSetProductOfferState(t.Context(), c, SetProductOfferStateArgs{ProductID: tc.product, PurchaseOptionID: tc.option, OfferID: tc.offer, State: tc.state})
		if err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", tc)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func TestSetProductOfferStateStale(t *testing.T) {
	discount := func(from, to string) string { return strings.Replace(draftDiscount, from, to, 1) }
	parent := func(from, to string) string { return strings.Replace(preOrderProduct, from, to, 1) }
	for _, tc := range []struct{ name, offer, product string }{
		{"offer disappeared", "missing", ""},
		{"parent changed", discount("buy-now", "different"), ""},
		{"state", discount("DRAFT", "INACTIVE"), ""},
		{"no-op", discount("DRAFT", "ACTIVE"), ""},
		{"limit", discount(`"3"`, `"4"`), ""},
		{"discount", discount("0.2", "0.3"), ""},
		{"offer version", discount("2022/02", "2026/01"), ""},
		{"schedule", discount(`"redemptionLimit"`, `"endTime":"2099-01-02T00:00:00Z","redemptionLimit"`), ""},
		{"other product", "", parent("premium", "basic")},
		{"option missing", "", parent("buy-now", "other")},
		{"parent inactive", "", parent("ACTIVE", "INACTIVE")},
		{"parent version", "", parent("2022/02", "2026/01")},
		{"parent price", "", parent(`"nanos":1`, `"nanos":2`)},
		{"parent availability", "", parent("AVAILABLE", "NO_LONGER_AVAILABLE")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := offerStateFake{latestOffer: tc.offer, latestProduct: tc.product}.server(t)
			c := newTestClient(t, api)
			preview := previewOfferState(t, c, api, offerStateArgs("active"))
			res, err := runSetProductOfferState(t.Context(), c, SetProductOfferStateArgs{Confirm: preview.ConfirmToken})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
		})
	}
}

func TestSetProductOfferStateSubmissionFailure(t *testing.T) {
	active := strings.Replace(draftDiscount, "DRAFT", "ACTIVE", 1)
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"permission denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, active, ""},
		{"empty", 204, "", ""},
		{"malformed", 200, `{`, ""},
		{"missing", 200, `{}`, ""},
		{"missing regional terms", 200, strings.Replace(active, "regionalPricingAndAvailabilityConfigs", "missing", 1), ""},
		{"unchanged", 200, draftDiscount, ""},
		{"wrong offer", 200, strings.Replace(active, "early", "other", 1), ""},
		{"wrong option", 200, strings.Replace(active, "buy-now", "other", 1), ""},
		{"wrong kind", 200, activePreOrder, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := offerStateFake{action: "activate", status: tc.status, response: tc.body}.server(t)
			c := newTestClient(t, api)
			preview := previewOfferState(t, c, api, offerStateArgs("active"))
			res, err := runSetProductOfferState(t.Context(), c, SetProductOfferStateArgs{Confirm: preview.ConfirmToken})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "early") {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil {
				t.Fatal("reused token after failed submission")
			}
			checkOfferStateSubmission(t, api, preview.ConfirmToken, false)
		})
	}
}

func TestSetProductOfferStateGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := offerStateFake{}.server(t)
	c := newTestClient(t, api)
	args := offerStateArgs("active")
	preview := previewOfferState(t, c, api, args)
	t.Setenv("PLAY_BLOCKED_OPS", "set_product_offer_state")
	if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runSetProductOfferState(t.Context(), c, args)
	if err == nil || !strings.Contains(err.Error(), "blocked_operations") || res.ConfirmToken != "" || res.Applied {
		t.Fatalf("blocked preview = %+v, err = %v", res, err)
	}
	t.Setenv("PLAY_BLOCKED_OPS", "")
	lock, err := acquirePriceLock(t.Context(), "product", "com.example.app", "premium")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	before := len(api.calls())
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := runConfirm(ctx, c, preview.ConfirmToken); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
		t.Fatalf("expected lock wait before reread, got %v, calls = %v", err, api.calls())
	}
}

func TestSetProductOfferStateUnverifiedPreOrder(t *testing.T) {
	isolateState(t)
	draft := futurePreOrderDraft()
	response := strings.NewReplacer("DRAFT", "ACTIVE", "2099-01-02", "2099-01-05").Replace(draft)
	api := offerStateFake{offer: draft, product: unreleasedProduct(), action: "activate", response: response}.server(t)
	c := newTestClient(t, api)
	preview := previewOfferState(t, c, api, offerStateArgs("active"))
	res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
	if err == nil || res.Applied || !strings.Contains(err.Error(), "release") {
		t.Fatalf("expected release mismatch, got %+v, %v", res, err)
	}
	checkOfferStateSubmission(t, api, preview.ConfirmToken, false)
}
