package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

const (
	offerProductPath    = "/androidpublisher/v3/applications/com.example.app/oneTimeProducts/premium"
	productOffersPath   = offerProductPath + "/purchaseOptions/buy-now/offers"
	offerParent         = `"packageName":"com.example.app","productId":"premium","purchaseOptionId":"buy-now"`
	futureOfferJSON     = `{` + offerParent + `,"offerId":"secret","futureOffer":{"value":"special"}}`
	discountedOfferJSON = `{` + offerParent + `,"offerId":"sale","state":"ACTIVE",
 "discountedOffer":{"startTime":"2026-02-01T00:00:00Z","endTime":"2026-02-05T00:00:00Z","redemptionLimit":"3"},
 "offerTags":[{"tag":"vip"}],"regionsVersion":{"version":"2022/02"},
 "regionalPricingAndAvailabilityConfigs":[{"regionCode":"US","absoluteDiscount":{"currencyCode":"USD","units":"1","nanos":1}}],"extra":true}`
)

func TestProductOffersPages(t *testing.T) {
	const preOrder = `{` + offerParent + `,"offerId":"early","state":"CANCELLED","preOrderOffer":{"startTime":"2026-01-01T00:00:00Z","endTime":"2026-01-05T00:00:00Z","releaseTime":"2026-01-06T00:00:00Z"}}`
	const reward = `{` + offerParent + `,"offerId":"bonus","gameRewardOffer":{"redemptionLimit":"2"}}`

	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery == "" {
			writeJSON(w, 200, `{"oneTimeProductOffers":[`+discountedOfferJSON+`,`+preOrder+`],"nextPageToken":"a+b/c="}`)
			return
		}
		writeJSON(w, 200, `{"oneTimeProductOffers":[`+reward+`,`+futureOfferJSON+`]}`)
	})
	got, err := runProductOffers(t.Context(), newTestClient(t, api), ProductOffersArgs{ProductID: "premium", PurchaseOptionID: "buy-now", IncludeRaw: true})
	if err != nil {
		t.Fatal(err)
	}
	seen := api.seen()
	if len(seen) != 2 {
		t.Fatalf("requests = %+v", seen)
	}
	for i, uri := range []string{productOffersPath, productOffersPath + "?pageToken=a%2Bb%2Fc%3D"} {
		if seen[i].Method != "GET" || seen[i].RequestURI != uri || seen[i].Body != "" {
			t.Errorf("request %d = %+v", i, seen[i])
		}
	}
	if got.Truncated || got.completeness() != "" || len(got.Offers) != 4 {
		t.Fatalf("list = %+v", got)
	}
	sale, early, bonus, other := got.Offers[0], got.Offers[1], got.Offers[2], got.Offers[3]
	if sale.PackageName != "com.example.app" ||
		sale.ProductID != "premium" ||
		sale.PurchaseOptionID != "buy-now" ||
		sale.OfferID != "sale" ||
		sale.Kind != "discounted" ||
		sale.State != "ACTIVE" ||
		sale.StartTime != "2026-02-01T00:00:00Z" ||
		sale.EndTime != "2026-02-05T00:00:00Z" ||
		sale.RedemptionLimit != "3" ||
		sale.RegionsVersion != "2022/02" ||
		string(sale.OfferTags) != `[{"tag":"vip"}]` ||
		len(sale.RegionalConfigs) != 1 ||
		!strings.Contains(string(sale.RegionalConfigs[0]), `"units":"1","nanos":1`) ||
		string(sale.Raw) != discountedOfferJSON {
		t.Errorf("sale = %+v", sale)
	}
	if early.Kind != "pre_order" ||
		early.State != "CANCELLED" ||
		early.StartTime != "2026-01-01T00:00:00Z" ||
		early.EndTime != "2026-01-05T00:00:00Z" ||
		early.ReleaseTime != "2026-01-06T00:00:00Z" {
		t.Errorf("pre-order = %+v", early)
	}
	if bonus.Kind != "game_reward" || bonus.RedemptionLimit != "2" || other.Kind != "unknown" || string(other.Raw) != futureOfferJSON {
		t.Errorf("bonus = %+v, future = %+v", bonus, other)
	}
	checkProductOfferFormats(t, got, "sale", "early", "bonus", "secret")
}

func checkProductOfferFormats(t *testing.T, result any, ids ...string) {
	t.Helper()
	for _, format := range []string{"json", "table", "csv"} {
		var b strings.Builder
		if err := printResult(&b, format, result); err != nil {
			t.Fatal(err)
		}
		for _, id := range ids {
			if !strings.Contains(b.String(), id) {
				t.Errorf("%s missing %s: %s", format, id, b.String())
			}
		}
		if format == "csv" && !strings.Contains(b.String(), "premium,buy-now,sale,discounted,ACTIVE,1") {
			t.Errorf("CSV = %s", b.String())
		}
		if format == "json" {
			if !json.Valid([]byte(b.String())) || !strings.Contains(b.String(), `"offer_id"`) || !strings.Contains(b.String(), `"extra"`) {
				t.Errorf("JSON = %s", b.String())
			}
		} else if strings.Contains(b.String(), "absoluteDiscount") || !strings.Contains(b.String(), "discounted") || !strings.Contains(b.String(), "ACTIVE") {
			t.Errorf("%s = %s", format, b.String())
		}
	}
}

func TestGetProductOfferBatch(t *testing.T) {
	body := strings.ReplaceAll(discountedOfferJSON, "com.example.app", "com.other.app")
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, `{"oneTimeProductOffers":[`+body+`]}`) })
	got, err := runGetProductOffer(t.Context(), newTestClient(t, api), GetProductOfferArgs{
		ProductOffersArgs: ProductOffersArgs{PackageName: "com.other.app", ProductID: "premium", PurchaseOptionID: "buy-now", IncludeRaw: true},
		OfferID:           "sale",
	})
	if err != nil {
		t.Fatal(err)
	}
	seen := api.seen()
	if len(seen) != 1 || seen[0].Method != "POST" || seen[0].RequestURI != strings.ReplaceAll(productOffersPath, "com.example.app", "com.other.app")+":batchGet" {
		t.Fatalf("requests = %+v", seen)
	}
	var payload, want any
	if err := json.Unmarshal([]byte(seen[0].Body), &payload); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"requests":[{"packageName":"com.other.app","productId":"premium","purchaseOptionId":"buy-now","offerId":"sale"}]}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(payload, want) {
		t.Fatalf("batchGet body = %s", seen[0].Body)
	}
	if got.OfferID != "sale" || got.PackageName != "com.other.app" || string(got.Raw) != body {
		t.Fatalf("offer = %+v", got)
	}
	checkProductOfferFormats(t, got, "sale")
}

func TestProductOffersCompactJSON(t *testing.T) {

	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, `{"oneTimeProductOffers":[`+discountedOfferJSON+`,`+futureOfferJSON+`]}`)
	})
	got, err := runProductOffers(t.Context(), newTestClient(t, api), ProductOffersArgs{ProductID: "premium", PurchaseOptionID: "buy-now"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Offers) != 2 || len(got.Offers[0].Raw) != 0 || string(got.Offers[1].Raw) != futureOfferJSON {
		t.Fatalf("offers = %+v", got.Offers)
	}
	data, err := got.mcpText()
	if err != nil || !json.Valid(data) || !strings.Contains(string(data), `"redemption_limit":"3"`) || !strings.Contains(string(data), `"futureOffer"`) {
		t.Fatalf("MCP = %s, error = %v", data, err)
	}
}

func TestProductOffersEmptyParent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		valid  bool
	}{
		{"present", 200, `{"productId":"premium","purchaseOptions":[{"purchaseOptionId":"buy-now"}]}`, true},
		{"missing option", 200, `{"productId":"premium","purchaseOptions":[{"purchaseOptionId":"rent"}]}`, false},
		{"unknown product", 404, `{"error":{"code":404,"message":"unknown product"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == productOffersPath {
					writeJSON(w, 200, `{}`)
					return
				}
				writeJSON(w, tc.status, tc.body)
			})
			got, err := runProductOffers(t.Context(), newTestClient(t, api), ProductOffersArgs{ProductID: "premium", PurchaseOptionID: "buy-now"})
			seen := api.seen()
			if len(seen) != 2 || seen[0].RequestURI != productOffersPath || seen[1].RequestURI != offerProductPath || seen[1].Method != "GET" || seen[1].Body != "" {
				t.Fatalf("requests = %+v", seen)
			}
			if (err == nil) != tc.valid || len(got.Offers) != 0 || got.Truncated {
				t.Fatalf("list = %+v, error = %v", got, err)
			}
		})
	}
}

func TestProductOffersIncomplete(t *testing.T) {
	args := ProductOffersArgs{ProductID: "premium", PurchaseOptionID: "buy-now"}
	t.Run("permission denied on second page", func(t *testing.T) {
		api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RawQuery == "" {
				writeJSON(w, 200, `{"oneTimeProductOffers":[`+discountedOfferJSON+`],"nextPageToken":"next"}`)
				return
			}
			writeJSON(w, 403, `{"error":{"code":403,"message":"permission denied"}}`)
		})
		got, err := runProductOffers(t.Context(), newTestClient(t, api), args)
		if err == nil || !strings.Contains(err.Error(), "permission denied") || len(got.Offers) != 0 || len(api.seen()) != 2 {
			t.Fatalf("list = %+v, error = %v, calls = %v", got, err, api.calls())
		}
	})
	t.Run("empty prefix at page cap", func(t *testing.T) {
		api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
			n, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
			writeJSON(w, 200, fmt.Sprintf(`{"nextPageToken":"%d"}`, n+1))
		})
		got, err := runProductOffers(t.Context(), newTestClient(t, api), args)
		if err != nil || !got.Truncated || got.completeness() == "" || len(api.seen()) != maxPages {
			t.Fatalf("list = %+v, error = %v, calls = %v", got, err, api.calls())
		}
		data, err := json.Marshal(got)
		if err != nil || !strings.Contains(string(data), `"truncated":true`) {
			t.Fatalf("JSON = %s, error = %v", data, err)
		}
	})
}

func TestGetProductOfferRejectsInvalidResults(t *testing.T) {
	args := ProductOffersArgs{ProductID: "premium", PurchaseOptionID: "buy-now"}
	for _, tc := range []struct {
		name, offers string
		invalidList  bool
	}{
		{"empty", "", false},
		{"duplicate", discountedOfferJSON + "," + discountedOfferJSON, true},
		{"ambiguous kind", strings.Replace(discountedOfferJSON, `"extra":true`, `"preOrderOffer":{}`, 1), true},
		{"wrong offer", strings.Replace(discountedOfferJSON, `"sale"`, `"other"`, 1), false},
		{"wrong app", strings.Replace(discountedOfferJSON, "com.example.app", "com.other.app", 1), true},
		{"wrong product", strings.Replace(discountedOfferJSON, "premium", "coins", 1), true},
		{"wrong option", strings.Replace(discountedOfferJSON, "buy-now", "rent", 1), true},
		{"missing app", strings.Replace(discountedOfferJSON, `"packageName":"com.example.app",`, "", 1), true},
		{"missing product", strings.Replace(discountedOfferJSON, `"productId":"premium",`, "", 1), true},
		{"missing option", strings.Replace(discountedOfferJSON, `"purchaseOptionId":"buy-now",`, "", 1), true},
		{"missing offer", strings.Replace(discountedOfferJSON, `"offerId":"sale",`, "", 1), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, 200, `{"oneTimeProductOffers":[`+tc.offers+`]}`)
			})
			client := newTestClient(t, api)
			if _, err := runGetProductOffer(t.Context(), client, GetProductOfferArgs{ProductOffersArgs: args, OfferID: "sale"}); err == nil {
				t.Error("batchGet accepted invalid result")
			}
			if tc.invalidList {
				if _, err := runProductOffers(t.Context(), client, args); err == nil {
					t.Error("list accepted invalid result")
				}
			}
		})
	}
}

func TestProductOffersInvalidIDs(t *testing.T) {
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 400, `{}`) })
	client := newTestClient(t, api)
	for _, tc := range []struct{ product, option, offer string }{
		{"", "buy-now", "sale"}, {"premium", "", "sale"}, {"premium", "buy-now", ""},
		{"-", "buy-now", "sale"}, {"premium", "-", "sale"}, {"premium", "buy-now", "-"},
		{"../prod", "buy-now", "sale"}, {"premium", "buy/now", "sale"}, {"premium", "buy-now", "sale?query"},
		{"premium", "buy-now", strings.Repeat("a", 64)},
		{"-", "buy-now", "sale"}, {"premium", "-", "sale"}, {"premium", "buy-now", "-"},
	} {
		args := ProductOffersArgs{ProductID: tc.product, PurchaseOptionID: tc.option}
		if tc.offer == "sale" {
			if _, err := runProductOffers(t.Context(), client, args); err == nil {
				t.Errorf("list accepted %+v", tc)
			}
		}
		if _, err := runGetProductOffer(t.Context(), client, GetProductOfferArgs{ProductOffersArgs: args, OfferID: tc.offer}); err == nil {
			t.Errorf("get accepted %+v", tc)
		}
	}
	if len(api.seen()) != 0 {
		t.Errorf("invalid requests reached Play: %v", api.calls())
	}
}
