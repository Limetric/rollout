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
	productRewardJSON    = `{"gameRewardOffer":{"redemptionLimit":"2"},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","free":{}}]}`
	productOfferIdentity = offerParent + `,"offerId":"early"`
	productOfferUS       = `"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","relativeDiscount":0.2}]`
	newProductOfferJSON  = `{"discountedOffer":{"redemptionLimit":"3"},` + productOfferUS + `}`
	productOfferTagsJSON = `{"offerTags":[{"tag":"sale"}]}`
	productPreOrderJSON  = `{"preOrderOffer":{"startTime":"2098-12-01T00:00:00Z","endTime":"2099-01-01T00:00:00Z","releaseTime":"2099-01-02T00:00:00Z","priceChangeBehavior":"PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST"},"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","noOverride":{}}]}`
)

func editOfferProduct() string { return strings.Replace(preOrderProduct, "2022/02", "2026/01", 1) }

func rentOfferProduct() string {
	return strings.Replace(editOfferProduct(), `"buyOption":{}`, `"rentOption":{"rentalPeriod":"P2D","expirationPeriod":"P30D"}`, 1)
}

func productOfferCreateAPI(t *testing.T) *fakePlayAPI {
	t.Helper()
	return productOfferEditFake{}.server(t)
}

type productOfferEditFake struct {
	pkg, product, latestProduct, offer, latestOffer, readback string
	getStatus, status                                         int
	response                                                  string
}

func (f productOfferEditFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.product == "" {
		f.product = editOfferProduct()
	}
	if f.status == 0 {
		f.status = 200
	}
	replace := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	var products, offers atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.RequestURI == replace(offerProductPath) && r.ContentLength == 0:
			product := f.product
			if products.Add(1) > 1 && f.latestProduct != "" {
				product = f.latestProduct
			}
			writeJSON(w, 200, replace(product))
		case r.Method == "POST" && r.RequestURI == replace(productOffersPath+":batchGet"):
			var got, want any
			expected := replace(`{"requests":[{` + productOfferIdentity + `}]}`)
			if json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("batchGet %v, want %s", got, expected)
			}
			offer := f.offer
			if n := offers.Add(1); n > 2 && f.readback != "" {
				offer = f.readback
			} else if n > 1 && f.latestOffer != "" {
				offer = f.latestOffer
			}
			if f.getStatus != 0 {
				writeJSON(w, f.getStatus, offer)
				return
			}
			if offer == "" || offer == "missing" {
				writeJSON(w, 404, `{"error":{"code":404,"status":"NOT_FOUND","errors":[{"reason":"oneTimeProductOfferNotFound"}],"message":"One-time product offer not found"}}`)
				return
			}
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+replace(offer)+`]}`)
		case r.Method == "POST" && r.RequestURI == replace(productOffersPath+":batchUpdate"):
			if products.Load() != 2 || offers.Load() != 2 {
				t.Error("write before both reads")
			}
			if f.response != "" {
				if f.status == 307 {
					w.Header().Set("Location", "/other")
				}
				writeJSON(w, f.status, replace(f.response))
				return
			}
			var batch struct {
				Requests []struct {
					Fields  map[string]json.RawMessage `json:"oneTimeProductOffer"`
					Version json.RawMessage            `json:"regionsVersion"`
					Mask    string                     `json:"updateMask"`
				} `json:"requests"`
			}
			if err := json.NewDecoder(r.Body).Decode(&batch); err != nil || len(batch.Requests) != 1 {
				t.Errorf("invalid batch: %+v %v", batch, err)
				w.WriteHeader(400)
				return
			}
			req := batch.Requests[0]
			result := req.Fields
			if f.offer == "" {
				result["state"] = json.RawMessage(`"DRAFT"`)
				result["regionsVersion"] = req.Version
			} else {
				old := f.offer
				if f.latestOffer != "" {
					old = f.latestOffer
				}
				result = nil
				if err := json.Unmarshal([]byte(replace(old)), &result); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				for _, key := range strings.Split(req.Mask, ",") {
					result[key] = req.Fields[key]
				}
			}
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+string(jsonRow(result))+`]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func productOfferEditArgs(t *testing.T, input string) EditProductOfferArgs {
	t.Helper()
	var changes productOfferChanges
	if err := json.Unmarshal([]byte(input), &changes); err != nil {
		t.Fatal(err)
	}
	return EditProductOfferArgs{ProductID: "premium", PurchaseOptionID: "buy-now", OfferID: "early", Changes: &changes}
}

func stageProductOfferEdit(t *testing.T, c *Client, create bool, args EditProductOfferArgs) WriteResult {
	t.Helper()
	run := runUpdateProductOffer
	if create {
		run = runCreateProductOffer
	}
	res, err := run(t.Context(), c, args)
	if err != nil || res.Applied || res.ConfirmToken == "" {
		t.Fatalf("preview %+v: %v", res, err)
	}
	return res
}

func TestEditProductOffer(t *testing.T) {
	const absolute = `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","absoluteDiscount":{"currencyCode":"USD","units":"1","nanos":1}}]}`
	const de = `,{"regionCode":"DE","availability":"AVAILABLE","noOverride":{}}`
	const full = `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"AVAILABLE","absoluteDiscount":{"currencyCode":"USD","units":"1","nanos":1}}` + de + `]}`
	const schedule = `{"discountedOffer":{"startTime":"2098-11-01T00:00:00Z","endTime":"2098-12-01T00:00:00Z","redemptionLimit":"0"}}`
	const regional = "regionalPricingAndAvailabilityConfigs"
	expired := strings.NewReplacer("DRAFT", "ACTIVE", `"redemptionLimit"`, `"endTime":"2000-01-01T00:00:00Z","redemptionLimit"`).Replace(draftDiscount)
	multi := strings.Replace(draftDiscount, `}]}`, `}`+de+`]}`, 1)
	product := strings.Replace(editOfferProduct(), `}}]}`, `}},{"regionCode":"DE","availability":"AVAILABLE","price":{"currencyCode":"EUR","units":"7"}}]}`, 1)
	offersOnly := strings.Replace(editOfferProduct(), "AVAILABLE", "AVAILABLE_FOR_OFFERS_ONLY", 1)
	pre := strings.NewReplacer("ACTIVE", "DRAFT", "AVAILABLE", "AVAILABLE_IF_RELEASED").Replace(editOfferProduct())
	for _, tc := range []struct {
		name              string
		f                 productOfferEditFake
		input, mask, want string
		terms             []string
	}{
		{"discount", productOfferEditFake{}, newProductOfferJSON, "discountedOffer," + regional, newProductOfferJSON, []string{"DRAFT", "0.2", "USD"}},
		{"create on offers-only market", productOfferEditFake{product: offersOnly}, productRewardJSON, "gameRewardOffer," + regional, productRewardJSON, []string{"AVAILABLE_FOR_OFFERS_ONLY", "free"}},
		{"update on offers-only market", productOfferEditFake{product: offersOnly, offer: draftDiscount}, productOfferTagsJSON, "offerTags", productOfferTagsJSON, []string{"AVAILABLE_FOR_OFFERS_ONLY", "sale"}},
		{"expired discount tags", productOfferEditFake{offer: expired}, productOfferTagsJSON, "offerTags", productOfferTagsJSON, []string{"2000-01-01", "ACTIVE", "sale"}},
		{"expired discount region", productOfferEditFake{offer: expired}, absolute, regional, strings.Replace(full, de, "", 1), []string{"2000-01-01", "ACTIVE", "absoluteDiscount"}},
		{"rent discount", productOfferEditFake{product: rentOfferProduct()}, newProductOfferJSON, "discountedOffer," + regional, newProductOfferJSON, []string{"DRAFT", "rentOption"}},
		{"preserve unrelated tags", productOfferEditFake{offer: draftDiscount, latestOffer: strings.Replace(draftDiscount, "{", `{"offerTags":[{"tag":"other"}],`, 1)}, absolute, regional, strings.Replace(full, de, "", 1), []string{"USD", "0.2"}},
		{"preorder", productOfferEditFake{product: pre}, productPreOrderJSON, "preOrderOffer," + regional, productPreOrderJSON, []string{"2098-12-01", "2099-01-01", "2099-01-02", "TWO_POINT_LOWEST"}},
		{"reward", productOfferEditFake{pkg: "com.other.app"}, productRewardJSON, "gameRewardOffer," + regional, productRewardJSON, []string{"DRAFT", "free"}},
		{"availability only", productOfferEditFake{product: product, offer: multi}, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"NO_LONGER_AVAILABLE"}]}`, regional, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"NO_LONGER_AVAILABLE","relativeDiscount":0.2}` + de + `]}`, []string{"NO_LONGER_AVAILABLE", "0.2", "DE"}},
		{"edit terms", productOfferEditFake{product: product, offer: multi}, absolute, regional, full, []string{"0.2", "absoluteDiscount", "DE", "EUR"}},
		{"remove", productOfferEditFake{product: product, offer: multi}, `{"removeRegions":["DE"]}`, regional, `{` + productOfferUS + `}`, []string{"DE", "US"}},
		{"schedule", productOfferEditFake{offer: draftDiscount}, schedule, "discountedOffer", schedule, []string{"2098-11-01", "2098-12-01", "unlimited"}},
		{"preserve sibling", productOfferEditFake{offer: draftDiscount, latestProduct: strings.Replace(editOfferProduct(), "sibling", "another", 1)}, productOfferTagsJSON, "offerTags", productOfferTagsJSON, []string{"sale"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.f.server(t)
			c := newTestClient(t, api)
			args := productOfferEditArgs(t, tc.input)
			pkg := tc.f.pkg
			if pkg == "" {
				pkg = "com.example.app"
			} else {
				args.PackageName = pkg
			}
			create := tc.f.offer == ""
			version, tool, allow := "2022/02", "update_product_offer", ""
			if create {
				version, tool, allow = "2026/01", "create_product_offer", `,"allowMissing":true`
			}
			preview := stageProductOfferEdit(t, c, create, args)
			for _, term := range append(tc.terms, pkg, "premium", "buy-now", "early", version) {
				if !strings.Contains(preview.Preview, term) {
					t.Errorf("missing %q in %s", term, preview.Preview)
				}
			}
			if len(api.calls()) != 2 {
				t.Fatal(api.calls())
			}
			res, err := runConfirm(t.Context(), c, preview.ConfirmToken)
			calls := api.seen()
			if err != nil || !res.Applied || len(calls) != 5 {
				t.Fatalf("confirm %+v %v %v", res, err, api.calls())
			}
			if calls[0].Method != "GET" || calls[1].Method != "POST" || calls[2].Method != "GET" || calls[3].Method != "POST" {
				t.Fatal(api.calls())
			}
			expected := `{"requests":[{"oneTimeProductOffer":{` + strings.ReplaceAll(productOfferIdentity, "com.example.app", pkg) + `,` + tc.want[1:] + `,"regionsVersion":{"version":"` + version + `"},"updateMask":"` + tc.mask + `"` + allow + `}]}`
			got, ok := decodeRow([]byte(calls[4].Body))
			want, valid := decodeRow([]byte(expected))
			if !ok || !valid || !reflect.DeepEqual(got, want) {
				t.Fatalf("batchUpdate %s, expected %s", calls[4].Body, expected)
			}
			checkPurchaseOptionAudit(t, c, preview.ConfirmToken, tool, true)
			if len(api.calls()) != 5 {
				t.Fatalf("replayed token %v", api.calls())
			}
		})
	}
}

func TestEditProductOfferRejectsUnsafePreview(t *testing.T) {
	pre := strings.NewReplacer("ACTIVE", "DRAFT", "AVAILABLE", "AVAILABLE_IF_RELEASED").Replace(editOfferProduct())
	absolute := func(currency, units string) string {
		return strings.Replace(newProductOfferJSON, `"relativeDiscount":0.2`, `"absoluteDiscount":{"currencyCode":"`+currency+`","units":"`+units+`"}`, 1)
	}
	for _, tc := range []struct {
		name   string
		create bool
		f      productOfferEditFake
		input  string
	}{
		{"already exists", true, productOfferEditFake{offer: draftDiscount}, newProductOfferJSON},
		{"missing", false, productOfferEditFake{}, productOfferTagsJSON},
		{"forbidden", true, productOfferEditFake{getStatus: 403, offer: `{"error":{"code":403,"message":"permission denied"}}`}, newProductOfferJSON},
		{"generic not found", true, productOfferEditFake{getStatus: 404, offer: `{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found."}}`}, newProductOfferJSON},
		{"empty batch", true, productOfferEditFake{getStatus: 200, offer: `{"oneTimeProductOffers":[]}`}, newProductOfferJSON},
		{"wrong offer", false, productOfferEditFake{offer: strings.Replace(draftDiscount, "early", "other", 1)}, productOfferTagsJSON},
		{"ambiguous", false, productOfferEditFake{offer: draftDiscount + "," + draftDiscount}, productOfferTagsJSON},
		{"missing parent", true, productOfferEditFake{product: strings.Replace(editOfferProduct(), "buy-now", "other", 1)}, newProductOfferJSON},
		{"wrong currency", true, productOfferEditFake{}, absolute("EUR", "1")},
		{"too expensive", true, productOfferEditFake{}, absolute("USD", "7")},
		{"market unavailable", true, productOfferEditFake{product: strings.Replace(editOfferProduct(), "AVAILABLE", "NO_LONGER_AVAILABLE", 1)}, newProductOfferJSON},
		{"market missing", true, productOfferEditFake{}, strings.Replace(newProductOfferJSON, "US", "DE", 1)},
		{"kind change", false, productOfferEditFake{offer: draftDiscount}, `{"gameRewardOffer":{"redemptionLimit":"1"}}`},
		{"unchanged", false, productOfferEditFake{offer: draftDiscount}, newProductOfferJSON},
		{"remove all", false, productOfferEditFake{offer: draftDiscount}, `{"removeRegions":["US"]}`},
		{"remove unknown", false, productOfferEditFake{offer: draftDiscount}, `{"removeRegions":["DE"]}`},
		{"released", true, productOfferEditFake{}, productPreOrderJSON},
		{"rent reward", true, productOfferEditFake{product: rentOfferProduct()}, productRewardJSON},
		{"release too late", true, productOfferEditFake{product: pre}, strings.Replace(productPreOrderJSON, "2099-01-02", "2100-01-02", 1)},
		{"short preorder", true, productOfferEditFake{product: pre}, strings.Replace(productPreOrderJSON, "2098-12-01T00", "2098-12-31T12", 1)},
		{"rent preorder", true, productOfferEditFake{product: strings.Replace(pre, "buyOption", "rentOption", 1)}, productPreOrderJSON},
		{"expired discount create", true, productOfferEditFake{}, strings.Replace(newProductOfferJSON, `"redemptionLimit"`, `"endTime":"2000-01-01T00:00:00Z","redemptionLimit"`, 1)},
		{"expired", true, productOfferEditFake{product: pre}, strings.NewReplacer("2098", "2018", "2099", "2019").Replace(productPreOrderJSON)},
		{"cancelled", false, productOfferEditFake{product: pre, offer: strings.Replace(futurePreOrderDraft(), "DRAFT", "CANCELLED", 1)}, productOfferTagsJSON},
		{"disable active preorder", false, productOfferEditFake{product: pre, offer: strings.Replace(futurePreOrderDraft(), "DRAFT", "ACTIVE", 1)}, `{"regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","availability":"NO_LONGER_AVAILABLE"}]}`},
		{"immutable behavior", false, productOfferEditFake{product: pre, offer: futurePreOrderDraft()}, strings.Replace(productPreOrderJSON, "TWO_POINT_LOWEST", "NEW_ORDERS_ONLY", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.f.server(t)
			run := runUpdateProductOffer
			if tc.create {
				run = runCreateProductOffer
			}
			res, err := run(t.Context(), newTestClient(t, api), productOfferEditArgs(t, tc.input))
			if err == nil || res.Applied || res.ConfirmToken != "" || api.sawCall("POST", productOffersPath+":batchUpdate") {
				t.Fatalf("preview %+v %v %v", res, err, api.calls())
			}
		})
	}
}

func TestEditProductOfferConfirmationFailures(t *testing.T) {
	created := strings.Replace(draftDiscount, "2022/02", "2026/01", 1)
	batch := func(offer string) string { return `{"oneTimeProductOffers":[` + offer + `]}` }
	for _, tc := range []struct {
		name   string
		create bool
		f      productOfferEditFake
		writes int
	}{
		{"appeared", true, productOfferEditFake{latestOffer: draftDiscount}, 0},
		{"disappeared", false, productOfferEditFake{latestOffer: "missing"}, 0},
		{"price changed", true, productOfferEditFake{latestProduct: strings.Replace(editOfferProduct(), `"units":"5"`, `"units":"9"`, 1)}, 0},
		{"parent state changed", false, productOfferEditFake{latestProduct: strings.Replace(editOfferProduct(), "ACTIVE", "INACTIVE", 1)}, 0},
		{"offer state changed", false, productOfferEditFake{latestOffer: strings.Replace(draftDiscount, "DRAFT", "ACTIVE", 1)}, 0},
		{"create version changed", true, productOfferEditFake{latestProduct: strings.Replace(editOfferProduct(), "2026/01", "2026/02", 1)}, 0},
		{"update version changed", false, productOfferEditFake{latestOffer: strings.Replace(draftDiscount, "2022/02", "2026/02", 1)}, 0},
		{"matching requested term changed", false, productOfferEditFake{latestOffer: strings.Replace(draftDiscount, "0.2", "0.3", 1)}, 0},
		{"redirect", true, productOfferEditFake{status: 307, response: "{}"}, 1},
		{"failed create", true, productOfferEditFake{status: 503, response: `{"error":{"code":503,"message":"busy"}}`}, 1},
		{"failed update", false, productOfferEditFake{status: 503, response: `{"error":{"code":503,"message":"busy"}}`}, 1},
		{"unexpected activation", true, productOfferEditFake{response: batch(strings.Replace(created, "DRAFT", "ACTIVE", 1))}, 1},
		{"wrong version", true, productOfferEditFake{response: batch(draftDiscount)}, 1},
		{"wrong identity", true, productOfferEditFake{response: batch(strings.Replace(created, "early", "late", 1))}, 1},
		{"unexpected price", true, productOfferEditFake{response: batch(strings.Replace(created, "0.2", "0.3", 1))}, 1},
		{"partial", true, productOfferEditFake{response: batch(`{` + productOfferIdentity + `}`)}, 1},
		{"empty", true, productOfferEditFake{response: batch("")}, 1},
		{"multiple", true, productOfferEditFake{response: batch(created + "," + created)}, 1},
		{"unchanged", false, productOfferEditFake{response: batch(draftDiscount)}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			input, tool := newProductOfferJSON, "create_product_offer"
			if !tc.create {
				tc.f.offer = draftDiscount
				tool = "update_product_offer"
				input = productOfferTagsJSON
				if tc.name == "matching requested term changed" {
					input = `{"offerTags":[{"tag":"sale"}],` + productOfferUS + `}`
				}
			}
			api := tc.f.server(t)
			c := newTestClient(t, api)
			token := stageProductOfferEdit(t, c, tc.create, productOfferEditArgs(t, input)).ConfirmToken
			res, err := runConfirm(t.Context(), c, token)
			writes := 0
			for _, req := range api.seen() {
				if strings.HasSuffix(req.RequestURI, ":batchUpdate") {
					writes++
				}
			}
			if err == nil || res.Applied || writes != tc.writes || !strings.Contains(err.Error(), "early") {
				t.Fatalf("%+v %v %v", res, err, api.calls())
			}
			checkPurchaseOptionAudit(t, c, token, tool, false)
		})
	}
}

func TestEditProductOfferClear(t *testing.T) {
	for _, tc := range []struct{ name, old, input string }{
		{"tags", strings.Replace(draftDiscount, "{", `{"offerTags":[{"tag":"sale"}],`, 1), `{"offerTags":[]}`},
		{"schedule", strings.Replace(draftDiscount, `"redemptionLimit":"3"`, `"redemptionLimit":"3","startTime":"2098-01-01T00:00:00Z","endTime":"2098-02-01T00:00:00Z"`, 1), `{"discountedOffer":{"redemptionLimit":"3"}}`},
	} {
		for _, verify := range []struct {
			name, readback string
			applied        bool
		}{{"verified", draftDiscount, true}, {"partial response", tc.old, false}} {
			t.Run(tc.name+"/"+verify.name, func(t *testing.T) {
				isolateState(t)
				api := productOfferEditFake{offer: tc.old, readback: verify.readback, response: `{"oneTimeProductOffers":[` + draftDiscount + `]}`}.server(t)
				c := newTestClient(t, api)
				token := stageProductOfferEdit(t, c, false, productOfferEditArgs(t, tc.input)).ConfirmToken
				res, err := runUpdateProductOffer(t.Context(), c, EditProductOfferArgs{Confirm: token})
				calls := api.seen()
				if (err == nil) != verify.applied || res.Applied != verify.applied || len(calls) != 6 || !strings.HasSuffix(calls[5].RequestURI, ":batchGet") || !strings.Contains(calls[4].Body, tc.input[1:len(tc.input)-1]) {
					t.Fatalf("%+v %v %v", res, err, api.calls())
				}
			})
		}
	}
}

func TestProductOfferEditGuardsAndLocks(t *testing.T) {
	for _, create := range []bool{false, true} {
		run, tool, input, f := runUpdateProductOffer, "update_product_offer", productOfferTagsJSON, productOfferEditFake{offer: draftDiscount}
		if create {
			run, tool, input, f = runCreateProductOffer, "create_product_offer", newProductOfferJSON, productOfferEditFake{}
		}
		t.Run(tool, func(t *testing.T) {
			isolateState(t)
			api := f.server(t)
			c := newTestClient(t, api)
			args := productOfferEditArgs(t, input)
			for _, set := range []func(*EditProductOfferArgs){
				func(a *EditProductOfferArgs) { a.ProductID = "bad/path" },
				func(a *EditProductOfferArgs) { a.PurchaseOptionID = "" },
				func(a *EditProductOfferArgs) { a.OfferID = "*" },
				func(a *EditProductOfferArgs) { a.PackageName = "bad/path" },
				func(a *EditProductOfferArgs) { a.Changes = nil },
			} {
				a := args
				set(&a)
				if res, err := run(t.Context(), c, a); err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 0 {
					t.Fatalf("invalid input %+v %v %v", res, err, api.calls())
				}
			}
			token := stageProductOfferEdit(t, c, create, args).ConfirmToken
			before := len(api.calls())
			for _, conflict := range []EditProductOfferArgs{{ProductID: "other"}, {PurchaseOptionID: "weekly"}, {OfferID: "other"}, {PackageName: "com.other.app"}} {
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
			lock, err := acquirePriceLock(t.Context(), "product", "com.example.app", "premium")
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

func TestProductOfferEditExpired(t *testing.T) {
	isolateState(t)
	api := productOfferCreateAPI(t)
	c := newTestClient(t, api)
	token := stageProductOfferEdit(t, c, true, productOfferEditArgs(t, newProductOfferJSON)).ConfirmToken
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
