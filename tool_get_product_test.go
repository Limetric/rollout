package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestGetProduct(t *testing.T) {
	body := strings.NewReplacer(`"packageName":"com.example.app"`, `"packageName":"com.other.app","offerTags":[{"tag":"pro"}],"restrictedPaymentCountries":{"regionCodes":["US"]},"extra":true`, `"units":"3","nanos":990000000`, `"units":"9007199254740993","nanos":1`).Replace(pricedProduct)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, body) })
	res, err := runGetProduct(t.Context(), newTestClient(t, api), GetProductArgs{IncludeRaw: true, PackageName: "com.other.app", ProductID: "premium"})
	if err != nil {
		t.Fatal(err)
	}
	seen := api.seen()
	if len(seen) != 1 ||
		seen[0].Method != "GET" ||
		seen[0].RequestURI != "/androidpublisher/v3/applications/com.other.app/oneTimeProducts/premium" ||
		seen[0].Body != "" {
		t.Fatalf("requests = %+v", seen)
	}
	if res.PackageName != "com.other.app" ||
		res.ProductID != "premium" ||
		len(res.Listings) != 1 ||
		res.Listings[0].LanguageCode != "en-US" ||
		res.RegionsVersion != "2022/02" ||
		!strings.Contains(string(res.OfferTags), "pro") ||
		!strings.Contains(string(res.RestrictedPaymentCountries), "US") ||
		len(res.TaxAndComplianceSettings) == 0 ||
		len(res.PurchaseOptions) != 2 ||
		string(res.Raw) != body {
		t.Fatalf("product = %+v", res)
	}
	buy, rent := res.PurchaseOptions[0], res.PurchaseOptions[1]
	if buy.Kind != "buy" ||
		buy.State != "ACTIVE" ||
		buy.BuyOption == nil ||
		!strings.Contains(string(*buy.BuyOption), "multiQuantityEnabled") ||
		len(buy.RegionalConfigs) != 3 ||
		!strings.Contains(string(buy.RegionalConfigs[1]), `"units":"9007199254740993","nanos":1`) ||
		!strings.Contains(string(buy.RegionalConfigs[2]), "NO_LONGER_AVAILABLE") ||
		!strings.Contains(string(buy.NewRegionsConfig), "usdPrice") ||
		len(buy.TaxAndComplianceSettings) == 0 ||
		len(buy.OfferTags) == 0 ||
		rent.Kind != "rent" ||
		rent.RentOption == nil ||
		!strings.Contains(string(*rent.RentOption), "P2D") {
		t.Fatalf("options = %+v", res.PurchaseOptions)
	}
	for _, format := range []string{"json", "csv", "table"} {
		var b strings.Builder
		if err := printResult(&b, format, res); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(b.String(), "permanent") ||
			!strings.Contains(b.String(), "weekend") ||
			(format == "json" && !json.Valid([]byte(b.String()))) ||
			(format == "csv" && !strings.Contains(b.String(), "premium,weekend,rent,ACTIVE,2")) {
			t.Errorf("%s output = %s", format, b.String())
		}
	}
}

func TestGetProductSparseAndErrors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		status        int
		body, wantErr string
	}{
		{"sparse", 200, `{"productId":"coins_1.x"}`, ""},
		{"missing", 404, `{"error":{"code":404,"message":"unknown product"}}`, "unknown product"},
		{"denied", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"wrong product", 200, `{"productId":"other"}`, "requested"},
		{"wrong app", 200, `{"productId":"coins_1.x","packageName":"com.other.app"}`, "requested"},
		{"invalid options", 200, `{"productId":"coins_1.x","purchaseOptions":1}`, "decode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, tc.status, tc.body) })
			res, err := runGetProduct(t.Context(), newTestClient(t, api), GetProductArgs{ProductID: "coins_1.x"})
			if seen := api.seen(); len(seen) != 1 ||
				seen[0].RequestURI != "/androidpublisher/v3/applications/com.example.app/oneTimeProducts/coins_1.x" ||
				seen[0].Method != "GET" ||
				seen[0].Body != "" {
				t.Fatalf("requests = %+v", seen)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rows, fields := res.tableRows()
			if len(rows) != 1 || !strings.Contains(formatCSV(rows, fields), "coins_1.x,,,,") {
				t.Fatalf("rows = %s", rows)
			}
		})
	}
}

func TestGetProductRejectsInvalidIDs(t *testing.T) {
	api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 400, `{}`) })
	client := newTestClient(t, api)
	for _, id := range []string{"", "..", "_foo", "UPPER", "foo/bar", "foo?bar", "foo%2Fbar", "foo:action"} {
		if _, err := runGetProduct(t.Context(), client, GetProductArgs{ProductID: id}); err == nil ||
			!strings.Contains(err.Error(), "product_id") {
			t.Errorf("id %q: %v", id, err)
		}
	}
	if len(api.seen()) != 0 {
		t.Errorf("invalid ids reached Play: %v", api.calls())
	}
}
