package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	activePreOrder = `{` + offerParent + `,"offerId":"early","state":"ACTIVE",
 "regionsVersion":{"version":"2022/02"},
 "preOrderOffer":{"startTime":"2020-01-01T00:00:00Z","endTime":"2099-01-01T00:00:00Z",
 "releaseTime":"2099-01-02T00:00:00Z","priceChangeBehavior":"PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST"},
 "regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","noOverride":{}}]}`
	preOrderProduct = `{"packageName":"com.example.app","productId":"premium","regionsVersion":{"version":"2022/02"},
 "listings":[{"languageCode":"en-US","title":"Premium"}],"purchaseOptions":[
 {"purchaseOptionId":"buy-now","state":"ACTIVE","buyOption":{},
 "regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"5","nanos":1}}]},
 {"purchaseOptionId":"sibling","state":"ACTIVE","buyOption":{},
 "regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","price":{"currencyCode":"USD","units":"9"}}]}]}`
)

func cancelOfferArgs() CancelProductOfferArgs {
	return CancelProductOfferArgs{ProductID: "premium", PurchaseOptionID: "buy-now", OfferID: "early"}
}

// The two snapshots may differ between preview and confirmation. No other
// write endpoint, including a retry or a redirect, should ever be reached.
type cancelOfferFake struct {
	pkg                        string
	latestOffer, latestProduct string
	status                     int
	response                   string
}

func (f cancelOfferFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	if f.status == 0 {
		f.status = 200
		f.response = strings.Replace(activePreOrder, "ACTIVE", "CANCELLED", 1)
	}
	var offerReads, productReads, writes atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.RequestURI == replacePkg(productOffersPath+":batchGet"):
			var got, want any
			expected := replacePkg(`{"requests":[{` + offerParent + `,"offerId":"early"}]}`)
			if json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("batchGet = %v, want %s", got, expected)
			}
			offer := activePreOrder
			if offerReads.Add(1) > 1 && f.latestOffer != "" {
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
			product := preOrderProduct
			if productReads.Add(1) > 1 && f.latestProduct != "" {
				product = f.latestProduct
			}
			if product == "missing" {
				writeJSON(w, 404, `{"error":{"code":404,"message":"unknown product"}}`)
				return
			}
			writeJSON(w, 200, replacePkg(product))
		case r.Method == "POST" && r.RequestURI == replacePkg(productOffersPath+"/early:cancel"):
			if writes.Add(1) != 1 {
				t.Error("retried cancellation")
			}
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

func stageOfferCancellation(t *testing.T, c *Client, api *fakePlayAPI, pkg string) string {
	t.Helper()
	args := cancelOfferArgs()
	args.PackageName = pkg
	preview, err := runCancelProductOffer(t.Context(), c, args)
	if err != nil || preview.Applied || preview.ConfirmToken == "" || len(api.calls()) != 2 {
		t.Fatalf("preview = %+v, err = %v, calls = %v", preview, err, api.calls())
	}
	second, err := runConfirm(t.Context(), c, preview.ConfirmToken)
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == preview.ConfirmToken || len(api.calls()) != 2 {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	if pkg == "" {
		pkg = "com.example.app"
	}
	for _, warning := range []string{preview.Preview, second.Preview} {
		for _, want := range []string{pkg, "premium", "buy-now", "early", "ACTIVE", "2099-01-02T00:00:00Z", "Play cancels all associated pending orders", "hours"} {
			if !strings.Contains(strings.ToLower(warning), strings.ToLower(want)) {
				t.Fatalf("missing %q in warning: %s", want, warning)
			}
		}
		if regexp.MustCompile(`(?i)\b[0-9]+ pending orders`).MatchString(warning) {
			t.Fatalf("invented order count: %s", warning)
		}
	}
	if _, err := runConfirm(t.Context(), c, preview.ConfirmToken); err == nil {
		t.Fatal("reused first token")
	}
	return second.ConfirmToken
}

func checkOfferCancellation(t *testing.T, api *fakePlayAPI, token string, applied bool) {
	t.Helper()
	seen := api.seen()
	if len(seen) != 5 || seen[0].Method != "POST" || seen[1].Method != "GET" ||
		seen[2].Method != "POST" || seen[3].Method != "GET" ||
		!strings.HasSuffix(seen[4].RequestURI, "/early:cancel") || strings.TrimSpace(seen[4].Body) != "{}" {
		t.Fatalf("calls = %+v", seen)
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
	if item.Tool != "cancel_product_offer" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestCancelProductOffer(t *testing.T) {
	for _, pkg := range []string{"", "com.other.app"} {
		t.Run("package="+pkg, func(t *testing.T) {
			isolateState(t)
			latest := strings.NewReplacer("Premium", "Updated", `"units":"9"`, `"units":"10"`).Replace(preOrderProduct)
			api := cancelOfferFake{pkg: pkg, latestProduct: latest}.server(t)
			c := newTestClient(t, api)
			token := stageOfferCancellation(t, c, api, pkg)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "cancel_product_offer" || res.EditID != "" || !strings.Contains(res.Detail, "CANCELLED") {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused final token")
			}
			checkOfferCancellation(t, api, token, true)
		})
	}
}

func TestCancelProductOfferInvalidIDs(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, option, offer string }{
		{"", "buy-now", "early"}, {"premium", "", "early"}, {"premium", "buy-now", ""},
		{"../premium", "buy-now", "early"}, {"premium", "-", "early"}, {"premium", "buy-now", "early:cancel"},
	} {
		res, err := runCancelProductOffer(t.Context(), c, CancelProductOfferArgs{ProductID: tc.product, PurchaseOptionID: tc.option, OfferID: tc.offer})
		if err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", tc)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func TestCancelProductOfferRejectsTarget(t *testing.T) {
	offer := func(from, to string) string { return strings.Replace(activePreOrder, from, to, 1) }
	parent := func(from, to string) string { return strings.Replace(preOrderProduct, from, to, 1) }
	for _, tc := range []struct {
		name, offer, product string
		driftOnly            bool
	}{
		{"missing price override", offer("noOverride", "unknown"), "", false},
		{"ambiguous price override", offer(`"noOverride":{}`, `"noOverride":{},"free":{}`), "", false},
		{"missing parent price", "", parent("price", "absent"), false},
		{"missing offer", "missing", "", false},
		{"wrong offer", offer("early", "other"), "", false},
		{"discount", offer("preOrderOffer", "discountedOffer"), "", false},
		{"game reward", offer("preOrderOffer", "gameRewardOffer"), "", false},
		{"cancelled", offer("ACTIVE", "CANCELLED"), "", false},
		{"draft", offer("ACTIVE", "DRAFT"), "", false},
		{"inactive", offer("ACTIVE", "INACTIVE"), "", false},
		{"unknown state", offer("ACTIVE", "UNKNOWN"), "", false},
		{"missing start", offer("startTime", "missing"), "", false},
		{"window ends after release", offer("2099-01-01", "2099-01-03"), "", false},
		{"unknown price behavior", offer("TWO_POINT_LOWEST", "UNKNOWN"), "", false},
		{"changed price behavior", offer("TWO_POINT_LOWEST", "NEW_ORDERS_ONLY"), "", true},
		{"missing offer pricing regions", offer("regionalPricingAndAvailabilityConfigs", "missing"), "", false},
		{"missing release", offer("releaseTime", "missing"), "", false},
		{"invalid release", offer("2099-01-02", "invalid"), "", false},
		{"released", strings.ReplaceAll(activePreOrder, "2099", "2021"), "", false},
		{"schedule", offer("2099-01-02", "2099-01-03"), "", true},
		{"start", offer("2020-01-01", "2021-01-01"), "", true},
		{"end", offer("2099-01-01", "2098-12-31"), "", true},
		{"offer version", offer("2022/02", "2026/01"), "", true},
		{"offer pricing", offer(`"noOverride":{}`, `"relativeDiscount":0.2`), "", true},
		{"missing product", "", "missing", false},
		{"wrong product", "", parent("premium", "basic"), false},
		{"duplicate parent option", "", parent("sibling", "buy-now"), false},
		{"missing parent price", "", parent(`"price"`, `"missing"`), false},
		{"unmatched region", "", parent(`"US"`, `"GB"`), false},
		{"missing option", "", parent("buy-now", "other"), false},
		{"inactive option", "", parent("ACTIVE", "INACTIVE"), false},
		{"option kind", "", parent("buyOption", "rentOption"), true},
		{"option price", "", parent(`"nanos":1`, `"nanos":2`), true},
		{"parent version", "", parent("2022/02", "2026/01"), true},
		{"availability", "", parent("AVAILABLE", "NO_LONGER_AVAILABLE"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := cancelOfferFake{latestOffer: tc.offer, latestProduct: tc.product}.server(t)
			c := newTestClient(t, api)
			token := stageOfferCancellation(t, c, api, "")
			res, err := runCancelProductOffer(t.Context(), c, CancelProductOfferArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if !tc.driftOnly {
				res, err = runCancelProductOffer(t.Context(), c, cancelOfferArgs())
				if err == nil || res.Applied || res.ConfirmToken != "" {
					t.Fatalf("invalid preview = %+v, err = %v", res, err)
				}
			}
			for _, req := range api.seen() {
				if req.Method != "GET" && !strings.HasSuffix(req.RequestURI, ":batchGet") {
					t.Fatalf("unexpected mutation: %+v", req)
				}
			}
		})
	}
}

func TestCancelProductOfferFailure(t *testing.T) {
	cancelled := strings.Replace(activePreOrder, "ACTIVE", "CANCELLED", 1)
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"permission denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, cancelled, ""},
		{"empty", 204, "", ""},
		{"malformed", 200, `{`, ""},
		{"missing", 200, `{}`, ""},
		{"still active", 200, activePreOrder, ""},
		{"wrong offer", 200, strings.Replace(cancelled, "early", "other", 1), ""},
		{"wrong option", 200, strings.Replace(cancelled, "buy-now", "other", 1), ""},
		{"different release", 200, strings.Replace(cancelled, "2099-01-02", "2099-01-04", 1), ""},
		{"wrong kind", 200, strings.Replace(cancelled, "preOrderOffer", "discountedOffer", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := cancelOfferFake{status: tc.status, response: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageOfferCancellation(t, c, api, "")
			res, err := runCancelProductOffer(t.Context(), c, CancelProductOfferArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "early") {
				t.Fatalf("cancel = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused token after failed cancellation")
			}
			checkOfferCancellation(t, api, token, false)
		})
	}
}

func TestCancelProductOfferGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := cancelOfferFake{}.server(t)
	c := newTestClient(t, api)
	token := stageOfferCancellation(t, c, api, "")
	t.Setenv("PLAY_BLOCKED_OPS", "cancel_product_offer")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked final confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runCancelProductOffer(t.Context(), c, cancelOfferArgs())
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
	if _, err := runConfirm(ctx, c, token); !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
		t.Fatalf("expected lock wait before reread, got %v, calls = %v", err, api.calls())
	}
}
