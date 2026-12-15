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

func deleteProductOfferArgs() DeleteProductOfferArgs {
	return DeleteProductOfferArgs{ProductID: "premium", PurchaseOptionID: "buy-now", OfferID: "early"}
}

// Both batch requests must contain only the exact identity shown to the user.
// No product patch, state change, cancellation or second delete is permitted.
func productOfferDeleteAPI(t *testing.T, pkg, offer, product string, status int, body string) *fakePlayAPI {
	t.Helper()
	if pkg == "" {
		pkg = "com.example.app"
	}
	replacePkg := func(s string) string { return strings.ReplaceAll(s, "com.example.app", pkg) }
	var reads atomic.Int32
	return newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.RequestURI {
		case replacePkg(productOffersPath + ":batchGet"), replacePkg(productOffersPath + ":batchDelete"):
			var got, want any
			expected := replacePkg(`{"requests":[{` + offerParent + `,"offerId":"early"}]}`)
			if r.Method != "POST" || json.Unmarshal([]byte(expected), &want) != nil || json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s = %v, want POST %s", r.Method, r.RequestURI, got, expected)
			}
			if strings.HasSuffix(r.RequestURI, ":batchGet") {
				writeJSON(w, 200, `{"oneTimeProductOffers":[`+replacePkg(offer)+`]}`)
				return
			}
			if status == 307 {
				w.Header().Set("Location", "/other-offer")
			}
			writeJSON(w, status, body)
		case replacePkg(offerProductPath):
			if r.Method != "GET" || r.ContentLength != 0 {
				t.Errorf("unexpected product request %s with length %d", r.Method, r.ContentLength)
			}
			latest := product
			if reads.Add(1) > 1 {
				// A listing and a sibling option changed independently after the preview.
				latest = strings.NewReplacer("Premium", "Updated", `"units":"9"`, `"units":"10"`).Replace(product)
			}
			writeJSON(w, 200, replacePkg(latest))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
			w.WriteHeader(400)
		}
	})
}

func stageProductOfferDeletion(t *testing.T, c *Client, api *fakePlayAPI, pkg string, terms ...string) string {
	t.Helper()
	args := deleteProductOfferArgs()
	args.PackageName = pkg
	first, err := runDeleteProductOffer(t.Context(), c, args)
	seen := api.seen()
	if err != nil || first.Applied || first.ConfirmToken == "" || len(seen) != 2 || !strings.HasSuffix(seen[0].RequestURI, ":batchGet") || seen[1].Method != "GET" {
		t.Fatalf("preview = %+v, err = %v, calls = %v", first, err, api.calls())
	}
	second, err := runDeleteProductOffer(t.Context(), c, DeleteProductOfferArgs{Confirm: first.ConfirmToken})
	if err != nil || second.Applied || second.ConfirmToken == "" || second.ConfirmToken == first.ConfirmToken || len(api.calls()) != 2 {
		t.Fatalf("first confirmation = %+v, err = %v, calls = %v", second, err, api.calls())
	}
	if pkg == "" {
		pkg = "com.example.app"
	}
	path := strings.TrimPrefix(strings.Replace(productOffersPath, "com.example.app", pkg, 1), "/androidpublisher/v3/") + "/early"
	for _, warning := range []string{first.Preview, second.Preview} {
		for _, want := range append(terms, path, "DRAFT", "irreversible", "sibling", "No orders will be cancelled", "hours", "US: USD 5.000000001") {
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

func checkProductOfferDeletion(t *testing.T, api *fakePlayAPI, token string, applied bool) {
	t.Helper()
	seen := api.seen()
	if len(seen) != 5 || !strings.HasSuffix(seen[2].RequestURI, ":batchGet") || seen[3].Method != "GET" || !strings.HasSuffix(seen[4].RequestURI, ":batchDelete") {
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
	if item.Tool != "delete_product_offer" || item.Token != token || item.Applied == nil || *item.Applied != applied || (item.Error == "") != applied {
		t.Errorf("unexpected audit: %s", lines[0])
	}
}

func TestDeleteProductOffer(t *testing.T) {
	for _, tc := range []struct {
		name, pkg, offer, product string
		status                    int
		body                      string
		terms                     []string
	}{
		{"discount", "", draftDiscount, preOrderProduct, 200, "{}", []string{"discount", "0.2"}},
		{"reward", "com.other.app", draftReward, strings.Replace(preOrderProduct, "ACTIVE", "INACTIVE", 1), 204, "", []string{"reward", "free"}},
		{"pre-order", "", futurePreOrderDraft(), strings.Replace(unreleasedProduct(), "ACTIVE", "DRAFT", 1), 200, "{}", []string{"2098-12-01", "2099-01-01", "2099-01-02", "noOverride"}},
		{"expired pre-order", "", strings.ReplaceAll(futurePreOrderDraft(), "209", "200"), preOrderProduct, 200, "{}", []string{"2008-12-01", "2009-01-01", "2009-01-02"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := productOfferDeleteAPI(t, tc.pkg, tc.offer, tc.product, tc.status, tc.body)
			c := newTestClient(t, api)
			token := stageProductOfferDeletion(t, c, api, tc.pkg, tc.terms...)
			res, err := runConfirm(t.Context(), c, token)
			if err != nil || !res.Applied || res.Tool != "delete_product_offer" || res.EditID != "" || res.ConfirmToken != "" {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused final token")
			}
			checkProductOfferDeletion(t, api, token, true)
		})
	}
}

func TestDeleteProductOfferInvalidArgs(t *testing.T) {
	isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) })
	c := newTestClient(t, api)
	for _, tc := range []struct{ product, option, offer string }{
		{"", "buy-now", "early"}, {"premium", "", "early"}, {"premium", "buy-now", ""},
		{"../premium", "buy-now", "early"}, {"premium", "-", "early"}, {"premium", "buy-now", "early:cancel"},
	} {
		res, err := runDeleteProductOffer(t.Context(), c, DeleteProductOfferArgs{ProductID: tc.product, PurchaseOptionID: tc.option, OfferID: tc.offer})
		if err == nil || res.Applied || res.ConfirmToken != "" {
			t.Errorf("accepted %+v", tc)
		}
	}
	if len(api.calls()) != 0 {
		t.Fatalf("invalid requests reached Play: %v", api.calls())
	}
}

func TestDeleteProductOfferRejectsTarget(t *testing.T) {
	discount := func(from, to string) string { return strings.Replace(draftDiscount, from, to, 1) }
	parent := func(from, to string) string { return strings.Replace(preOrderProduct, from, to, 1) }
	for _, tc := range []struct {
		name, offer, product string
		driftOnly            bool
	}{
		{"missing offer", "missing", "", false},
		{"different product", discount("premium", "other"), "", false},
		{"same offer under another option", discount("buy-now", "sibling"), "", false},
		{"different offer", discount("early", "other"), "", false},
		{"active", discount("DRAFT", "ACTIVE"), "", false},
		{"inactive", discount("DRAFT", "INACTIVE"), "", false},
		{"unknown kind", discount("discountedOffer", "unknownOffer"), "", false},
		{"active pre-order", activePreOrder, "", false},
		{"cancelled pre-order", strings.Replace(activePreOrder, "ACTIVE", "CANCELLED", 1), "", false},
		{"wrong parent", "", parent("premium", "other"), false},
		{"unknown parent state", "", parent("ACTIVE", "FUTURE"), false},
		{"invalid release", strings.Replace(futurePreOrderDraft(), "2099-01-02", "2098-01-01", 1), "", false},
		{"unknown option", "", parent("buy-now", "other"), false},
		{"price missing", "", parent("price", "absent"), false},
		{"invalid terms", discount("relativeDiscount", "missing"), "", false},
		{"kind", draftReward, "", true},
		{"schedule", discount(`"redemptionLimit"`, `"endTime":"2099-01-02T00:00:00Z","redemptionLimit"`), "", true},
		{"limit", discount(`"3"`, `"4"`), "", true},
		{"discount", discount("0.2", "0.3"), "", true},
		{"offer version", discount("2022/02", "2026/01"), "", true},
		{"unmodeled setting", discount(`"state"`, `"extra":true,"state"`), "", true},
		{"option state", "", parent("ACTIVE", "INACTIVE"), true},
		{"parent version", "", parent("2022/02", "2026/01"), true},
		{"parent price", "", parent(`"nanos":1`, `"nanos":2`), true},
		{"parent availability", "", parent("AVAILABLE", "NO_LONGER_AVAILABLE"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			// The state fixture serves only the two reads. Any write is a test failure.
			api := offerStateFake{latestOffer: tc.offer, latestProduct: tc.product}.server(t)
			c := newTestClient(t, api)
			token := stageProductOfferDeletion(t, c, api, "")
			res, err := runDeleteProductOffer(t.Context(), c, DeleteProductOfferArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), "preview") {
				t.Fatalf("stale confirmation = %+v, err = %v", res, err)
			}
			if tc.driftOnly {
				return
			}
			res, err = runDeleteProductOffer(t.Context(), c, deleteProductOfferArgs())
			if err == nil || res.Applied || res.ConfirmToken != "" {
				t.Fatalf("invalid preview = %+v, err = %v", res, err)
			}
			if tc.offer == activePreOrder && !strings.Contains(err.Error(), "product offer cancel") {
				t.Errorf("missing cancellation guidance: %v", err)
			}
		})
	}
}

func TestDeleteProductOfferFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"permission denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"no retry", 503, `{"error":{"code":503,"message":"temporarily unavailable"}}`, "temporarily unavailable"},
		{"redirect", 307, "", ""},
		{"pending", 202, "{}", ""},
		{"empty", 200, "", ""},
		{"malformed", 200, `{`, ""},
		{"null", 200, "null", ""},
		{"partial", 200, `{"failedRequests":[0]}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			shrinkBackoff(t)
			api := productOfferDeleteAPI(t, "", draftDiscount, preOrderProduct, tc.status, tc.body)
			c := newTestClient(t, api)
			token := stageProductOfferDeletion(t, c, api, "")
			res, err := runDeleteProductOffer(t.Context(), c, DeleteProductOfferArgs{Confirm: token})
			if err == nil || res.Applied || res.ConfirmToken != "" || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "early") {
				t.Fatalf("confirm = %+v, err = %v", res, err)
			}
			if _, err := runConfirm(t.Context(), c, token); err == nil {
				t.Fatal("reused token after failed submission")
			}
			checkProductOfferDeletion(t, api, token, false)
		})
	}
}

func TestDeleteProductOfferGuardsAndLock(t *testing.T) {
	isolateState(t)
	api := offerStateFake{}.server(t)
	c := newTestClient(t, api)
	token := stageProductOfferDeletion(t, c, api, "")
	t.Setenv("PLAY_BLOCKED_OPS", "delete_product_offer")
	if _, err := runConfirm(t.Context(), c, token); err == nil || !strings.Contains(err.Error(), "blocked_operations") || len(api.calls()) != 2 {
		t.Fatalf("blocked confirmation: %v, calls = %v", err, api.calls())
	}
	res, err := runDeleteProductOffer(t.Context(), c, deleteProductOfferArgs())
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
