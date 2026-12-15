package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const emptyDeleteProduct = `{"packageName":"com.example.app","productId":"premium","listings":[{"languageCode":"en-US","title":"Premium"}],"purchaseOptions":[]}`

type productDeleteFake struct {
	pkg, product, latestProduct                string
	productStatus                              int
	buyPages, siblingPages, latestSiblingPages []string
	deleteStatus                               int
	deleteBody                                 string
}

func (f productDeleteFake) server(t *testing.T) *fakePlayAPI {
	t.Helper()
	if f.pkg == "" {
		f.pkg = "com.example.app"
	}
	if f.product == "" {
		f.product = preOrderProduct
	}
	if f.productStatus == 0 {
		f.productStatus = 200
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", f.pkg) }
	path := replacePkg(offerProductPath)
	var reads atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength != 0 {
			t.Errorf("%s %s has a body", r.Method, r.RequestURI)
		}
		switch {
		case r.Method == "DELETE" && r.RequestURI == path && f.deleteStatus != 0:
			if f.deleteStatus == 307 {
				w.Header().Set("Location", "/other-product")
			}
			writeJSON(w, f.deleteStatus, f.deleteBody)
		case r.Method == "GET" && r.RequestURI == path:
			product := f.product
			if reads.Add(1) > 1 && f.latestProduct != "" {
				product = f.latestProduct
			}
			writeJSON(w, f.productStatus, replacePkg(product))
		case r.Method == "GET" && reads.Load() > 0:
			for id, pages := range map[string][]string{"buy-now": f.buyPages, "sibling": f.siblingPages} {
				uri := path + "/purchaseOptions/" + id + "/offers"
				if r.URL.Path != uri {
					continue
				}
				if id == "sibling" && reads.Load() > 1 && f.latestSiblingPages != nil {
					pages = f.latestSiblingPages
				}
				if len(pages) == 0 {
					pages = []string{""}
				}
				for i, offer := range pages {
					want := uri
					if i > 0 {
						want += fmt.Sprintf("?pageToken=p%%2B%d", i)
					}
					if r.RequestURI != want {
						continue
					}
					switch offer {
					case "denied":
						writeJSON(w, 403, `{"error":{"code":403,"message":"permission denied"}}`)
					case "partial":
						writeJSON(w, 206, `{"oneTimeProductOffers":[]}`)
					default:
						next := ""
						if i+1 < len(pages) {
							next = fmt.Sprintf(`,"nextPageToken":"p+%d"`, i+1)
						}
						writeJSON(w, 200, `{"oneTimeProductOffers":[`+replacePkg(offer)+`]`+next+`}`)
					}
					return
				}
			}
			t.Errorf("unexpected inventory read %s", r.RequestURI)
			w.WriteHeader(400)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageProductDeletion(t *testing.T, c *Client, api *fakePlayAPI, pkg string, reads int, terms ...string) string {
	t.Helper()
	first, err := runDeleteProduct(t.Context(), c, DeleteProductArgs{PackageName: pkg, ProductID: "premium"})
	seen := api.seen()
	if err != nil || first.Applied || first.ConfirmToken == "" || len(seen) != reads {
		t.Fatalf("preview = %+v, err = %v, calls = %v", first, err, api.calls())
	}
	for _, req := range seen {
		if req.Method != "GET" || req.Body != "" {
			t.Fatalf("invalid preview call: %+v", req)
		}
	}
	second, err := runDeleteProduct(t.Context(), c, DeleteProductArgs{Confirm: first.ConfirmToken})
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == first.ConfirmToken || len(api.calls()) != reads {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	if pkg == "" {
		pkg = "com.example.app"
	}
	path := strings.TrimPrefix(strings.Replace(offerProductPath, "com.example.app", pkg, 1), "/androidpublisher/v3/")
	for _, warning := range []string{first.Preview, second.Preview} {
		for _, want := range append(terms, path, "irreversible", "hours", "en-US", `"title":"Premium"`, "cannot be reused", "cancel pre-orders") {
			if !strings.Contains(strings.ToLower(warning), strings.ToLower(want)) {
				t.Fatalf("warning missing %q: %s", want, warning)
			}
		}
	}
	if _, err := runConfirm(t.Context(), c, first.ConfirmToken); err == nil {
		t.Fatal("reused first token")
	}
	return second.ConfirmToken
}

func checkProductDeletion(t *testing.T, api *fakePlayAPI, token string, reads int, applied bool) {
	t.Helper()
	seen := api.seen()
	if len(seen) != 2*reads+1 || seen[2*reads].Method != "DELETE" || seen[2*reads].RequestURI != seen[0].RequestURI || seen[2*reads].Body != "" {
		t.Fatalf("requests = %v", api.calls())
	}
	for i := range reads {
		if seen[i+reads].Method != "GET" || seen[i+reads].RequestURI != seen[i].RequestURI {
			t.Fatalf("changed reads: %+v", seen)
		}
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
	if item.Tool != "delete_product" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestDeleteProduct(t *testing.T) {
	mixed := strings.NewReplacer(`"productId":"premium"`, `"productId":"premium","offerTags":[{"tag":"pro-tag"}],"restrictedPaymentCountries":{"regionCodes":["DE"]}`, `"title":"Premium"`, `"title":"Premium","description":"Access forever"`, `"buyOption":{}`, `"buyOption":{"multiQuantityEnabled":true}`).Replace(optionWithState("INACTIVE_PUBLISHED"))
	mixed = strings.Replace(mixed, `"state":"ACTIVE","buyOption":{"multiQuantityEnabled":true}`, `"state":"DRAFT","rentOption":{"rentalPeriod":"P2D"}`, 1)
	for _, tc := range []struct {
		name  string
		fake  productDeleteFake
		reads int
		terms []string
	}{
		{"empty", productDeleteFake{product: emptyDeleteProduct, deleteStatus: 204}, 1, nil},
		{"both options", productDeleteFake{pkg: "com.other.app", buyPages: []string{"", ""}, deleteStatus: 200, deleteBody: "{}"}, 4, []string{"buy-now", "sibling", "ACTIVE", "US: USD 5.000000001", "US: USD 9", "AVAILABLE"}},
		{"settings and rental", productDeleteFake{product: mixed, deleteStatus: 200, deleteBody: "{}"}, 3, []string{"pro-tag", "DE", "Access forever", "multiQuantityEnabled", "INACTIVE_PUBLISHED", "DRAFT", "P2D", "sibling"}},
		{"inactive", productDeleteFake{product: optionWithState("INACTIVE"), deleteStatus: 204}, 3, []string{"INACTIVE"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			c := newTestClient(t, api)
			token := stageProductDeletion(t, c, api, tc.fake.pkg, tc.reads, tc.terms...)
			if tc.reads > 1 {
				for _, id := range []string{"buy-now", "sibling"} {
					found := false
					for _, req := range api.seen() {
						if strings.HasSuffix(req.RequestURI, "/purchaseOptions/"+id+"/offers") {
							found = true
						}
					}
					if !found {
						t.Fatalf("skipped %s: %v", id, api.calls())
					}
				}
			}
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "delete_product" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused final token")
			}
			checkProductDeletion(t, api, token, tc.reads, true)
		})
	}
}

func TestDeleteProductOffersBlock(t *testing.T) {
	isolateState(t)
	reward := strings.Replace(draftReward, "early", "bonus", 1)
	preorder := strings.NewReplacer("buy-now", "sibling", "early", "launch").Replace(activePreOrder)
	api := productDeleteFake{buyPages: []string{draftDiscount, reward}, siblingPages: []string{preorder}}.server(t)
	res, err := runDeleteProduct(t.Context(), newTestClient(t, api), DeleteProductArgs{ProductID: "premium"})
	if err == nil || res.Applied || res.ConfirmToken != "" || len(api.calls()) != 4 {
		t.Fatalf("preview = %+v, err = %v, calls = %v", res, err, api.calls())
	}
	for _, want := range []string{"buy-now/early", "DRAFT", "0.2", "buy-now/bonus", "free", "sibling/launch", "ACTIVE", "2099-01-02", "US", "separately", "No cascade"} {
		if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(want)) {
			t.Errorf("missing %q: %v", want, err)
		}
	}
}

func TestDeleteProductInvalidID(t *testing.T) {
	isolateState(t)
	api := productDeleteFake{}.server(t)
	c := newTestClient(t, api)
	for _, id := range []string{"", "../premium", "premium:delete", "UPPER", "_leading"} {
		if res, err := runDeleteProduct(t.Context(), c, DeleteProductArgs{ProductID: id}); err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %q", id)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func TestDeleteProductRejectsIncompleteInventory(t *testing.T) {
	change := func(from, to string) productDeleteFake {
		return productDeleteFake{product: strings.Replace(preOrderProduct, from, to, 1)}
	}
	for _, tc := range []struct {
		name string
		fake productDeleteFake
	}{
		{"not found", productDeleteFake{productStatus: 404, product: `{"error":{"code":404,"message":"not found"}}`}},
		{"denied", productDeleteFake{productStatus: 403, product: `{"error":{"code":403,"message":"permission denied"}}`}},
		{"partial parent", productDeleteFake{productStatus: 206}},
		{"missing package", change(`"packageName":"com.example.app",`, "")},
		{"missing id", change(`"productId":"premium",`, "")},
		{"wrong id", change("premium", "other")},
		{"missing listings", change("listings", "omitted")},
		{"missing title", change("title", "omitted")},
		{"missing locale", change("languageCode", "omitted")},
		{"missing options", change("purchaseOptions", "omitted")},
		{"null options", productDeleteFake{product: strings.Replace(emptyDeleteProduct, "[]", "null", 1)}},
		{"duplicate option", change("sibling", "buy-now")},
		{"invalid id", change("sibling", "../invalid")},
		{"unknown state", change("ACTIVE", "UNKNOWN")},
		{"unknown kind", change("buyOption", "unknownOption")},
		{"ambiguous kind", change(`"buyOption":{}`, `"buyOption":{},"rentOption":{}`)},
		{"incomplete prices", change("regionalPricingAndAvailabilityConfigs", "omitted")},
		{"invalid price", change(`"units":"9"`, `"units":"invalid"`)},
		{"denied later page", productDeleteFake{siblingPages: []string{"", "denied"}}},
		{"partial page", productDeleteFake{buyPages: []string{"partial"}}},
		{"capped pages", productDeleteFake{siblingPages: make([]string, maxPages+1)}},
		{"offer from wrong option", productDeleteFake{siblingPages: []string{draftDiscount}}},
		{"draft only", productDeleteFake{buyPages: []string{draftDiscount}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := tc.fake.server(t)
			res, err := runDeleteProduct(t.Context(), newTestClient(t, api), DeleteProductArgs{ProductID: "premium"})
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("preview = %+v, err = %v", res, err)
			}
		})
	}
}

func TestDeleteProductStale(t *testing.T) {
	change := func(from, to string) string { return strings.Replace(preOrderProduct, from, to, 1) }
	for _, tc := range []struct {
		name, latest string
		pages        []string
	}{
		{"listing", change("Premium", "Updated"), nil},
		{"settings", change(`"productId":"premium"`, `"productId":"premium","offerTags":[{"tag":"new"}]`), nil},
		{"option removed", emptyDeleteProduct, nil},
		{"option state", optionWithState("INACTIVE"), nil},
		{"option terms", change(`"buyOption":{}`, `"buyOption":{"legacyCompatible":true}`), nil},
		{"sibling price", change(`"units":"9"`, `"units":"10"`), nil},
		{"region version", change("2022/02", "2026/01"), nil},
		{"availability", change("AVAILABLE", "NO_LONGER_AVAILABLE"), nil},
		{"new offer on second page", "", []string{"", strings.Replace(draftDiscount, "buy-now", "sibling", 1)}},
		{"failed page", "", []string{"", "denied"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := productDeleteFake{latestProduct: tc.latest, latestSiblingPages: tc.pages}.server(t)
			c := newTestClient(t, api)
			token := stageProductDeletion(t, c, api, "", 3)
			res, err := runConfirm(t.Context(), c, token)
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused stale token")
			}
		})
	}
}

func TestDeleteProductFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"ineligible", 400, `{"error":{"code":400,"message":"ongoing campaign"}}`, "ongoing campaign"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, "{}", ""},
		{"empty", 200, "", ""},
		{"null", 200, "null", ""},
		{"malformed", 200, "{", ""},
		{"unexpected", 200, `{"errors":[{}]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := productDeleteFake{deleteStatus: tc.status, deleteBody: tc.body}.server(t)
			c := newTestClient(t, api)
			token := stageProductDeletion(t, c, api, "", 3)
			res, err := runDeleteProduct(t.Context(), c, DeleteProductArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "premium") || !strings.Contains(err.Error(), "Play Console") {
				t.Fatalf("confirmation = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused token after failed submission")
			}
			checkProductDeletion(t, api, token, 3, false)
		})
	}
}

func TestDeleteProductGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := productDeleteFake{}.server(t)
	c := newTestClient(t, api)
	token := stageProductDeletion(t, c, api, "", 3)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_product")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 3 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runDeleteProduct(t.Context(), c, DeleteProductArgs{ProductID: "premium"})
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

func TestDeleteProductRespectsOptionGuard(t *testing.T) {
	isolateState(t)
	api := productDeleteFake{}.server(t)
	c := newTestClient(t, api)
	token := stageProductDeletion(t, c, api, "", 3)
	t.Setenv("PLAY_BLOCKED_OPS", "delete_purchase_option")
	if res, err := runConfirm(t.Context(), c, token); err == nil || res.Applied || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked parent confirmation = %+v, err = %v", res, err)
	}
	if res, err := runDeleteProduct(t.Context(), c, DeleteProductArgs{ProductID: "premium"}); err == nil || res.ConfirmToken != "" || !strings.Contains(err.Error(), "blocked_operations") {
		t.Fatalf("blocked parent preview = %+v, err = %v", res, err)
	}
}
