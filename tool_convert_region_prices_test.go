package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

const sampleQuote = `{
 "regionVersion":{"version":"2026/01"},
 "convertedRegionPrices":{
 "US":{"regionCode":"US","price":{"currencyCode":"USD","units":"4","nanos":990000001},"taxAmount":{"currencyCode":"USD"}},
 "IN":{"price":{"currencyCode":"INR","units":"400"},"taxAmount":{"currencyCode":"INR","nanos":1}},
 "DE":{"price":{"currencyCode":"EUR","units":"9007199254740993"}}
 },
 "convertedOtherRegionsPrice":{"usdPrice":{"currencyCode":"USD","units":"5"},"eurPrice":{"currencyCode":"EUR","units":"4"}}
}`

func TestConvertRegionPrices(t *testing.T) {
	state := isolateState(t)
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, sampleQuote) })
	out, err := runConvertRegionPrices(t.Context(), newTestClient(t, api), ConvertRegionPricesArgs{PackageName: "com.other.app", Price: "USD:0.000000001"})
	if err != nil {
		t.Fatal(err)
	}
	seen := api.seen()
	if len(seen) != 1 || seen[0].Method != "POST" ||
		seen[0].RequestURI != "/androidpublisher/v3/applications/com.other.app/pricing:convertRegionPrices" ||
		strings.TrimSpace(seen[0].Body) != `{"price":{"currencyCode":"USD","units":"0","nanos":1}}` {
		t.Fatalf("requests = %+v", seen)
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("unexpected state directory: %v", err)
	}
	if out.PackageName != "com.other.app" || out.Source != (regionalMoney{"USD", 0, 1}) || out.RegionsVersion != "2026/01" ||
		len(out.Regions) != 3 || out.Regions[0].Region != "DE" || out.Regions[1].Region != "IN" || out.Regions[2].Region != "US" {
		t.Fatalf("quote = %+v", out)
	}
	for _, format := range []string{"json", "csv", "table"} {
		var b strings.Builder
		if err := printResult(&b, format, out); err != nil {
			t.Fatal(err)
		}
		s := b.String()
		if !strings.Contains(s, "source_tax_basis") || !strings.Contains(s, "product_tax_category") ||
			!strings.Contains(s, "default") || !strings.Contains(s, "exclusive") {
			t.Errorf("missing quote assumptions in %s: %s", format, s)
		}
		if format == "json" {
			if !json.Valid([]byte(s)) || strings.Contains(s, "confirm_token") || !strings.Contains(s, `"units": "9007199254740993"`) || !strings.Contains(s, `"tax_amount": null`) {
				t.Fatalf("JSON: %s", s)
			}
			continue
		}
		for _, want := range []string{"USD 0.000000001", "2026/01", "EUR 9007199254740993", "unavailable", "INR 0.000000001", "USD 4.990000001", "USD 0", "inclusive", "Other (USD)", "USD 5", "Other (EUR)", "EUR 4", "exclusive"} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %q in %s", want, s)
			}
		}
		if format == "csv" && !strings.Contains(s, "USD 0.000000001,exclusive,default,2026/01,US,USD 4.990000001,USD 0,inclusive") {
			t.Errorf("CSV: %s", s)
		}
	}
}

func TestConvertRegionPricesMissingData(t *testing.T) {
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, 200, `{"regionVersion":{"version":"2026/01"},"convertedRegionPrices":{"DE":{},"IN":{"price":{"currencyCode":"INR","units":"1"}}}}`)
	})
	out, err := runConvertRegionPrices(t.Context(), newTestClient(t, api), ConvertRegionPricesArgs{Price: "USD:4.99"})
	if err != nil {
		t.Fatal(err)
	}
	if calls := api.calls(); len(calls) != 1 || calls[0] != "POST /androidpublisher/v3/applications/com.example.app/pricing:convertRegionPrices" {
		t.Fatal(calls)
	}
	rows, fields := out.tableRows()
	csv := formatCSV(rows, fields)
	for _, want := range []string{"DE,unavailable,unavailable", "Other (USD),unavailable", "Other (EUR),unavailable"} {
		if !strings.Contains(csv, want) {
			t.Errorf("missing %q in %s", want, csv)
		}
	}
	data, _ := out.mcpText()
	if !strings.Contains(string(data), `"source_tax_basis":"exclusive"`) || !strings.Contains(string(data), `"product_tax_category":"default"`) {
		t.Fatal(string(data))
	}
	if !strings.Contains(string(data), `"other_regions":{"usd":null,"eur":null}`) {
		t.Fatal(string(data))
	}
}

func TestConvertRegionPricesInvalidInput(t *testing.T) {
	api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 400, `{}`) })
	client := newTestClient(t, api)
	for _, value := range []string{"", "USD", "USD:0", "USD:0.000000000", "USD:-1", "usd:1", "US:1", "USD:1.1234567890", "USD:9223372036854775808", "USD:1e2", "USD:.5", "USD:1.", "USD:1,00", "US:USD:1", " USD:1"} {
		if _, err := runConvertRegionPrices(t.Context(), client, ConvertRegionPricesArgs{Price: value}); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	if _, err := runConvertRegionPrices(t.Context(), client, ConvertRegionPricesArgs{PackageName: "app/foo", Price: "USD:1"}); err == nil {
		t.Error("accepted invalid package")
	}
	if len(api.seen()) != 0 {
		t.Fatal(api.calls())
	}
}

func TestConvertRegionPricesErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body, want string
	}{
		{"unsupported", 400, `{"error":{"code":400,"message":"unsupported currency"}}`, "unsupported currency"},
		{"permissions", 403, `{"error":{"code":403,"message":"permission denied"}}`, "permission denied"},
		{"server", 503, `{"error":{"code":503,"message":"unavailable"}}`, "unavailable"},
		{"version", 200, strings.Replace(sampleQuote, "2026/01", "2026/13", 1), "version"},
		{"empty", 200, `{"regionVersion":{"version":"2026/01"}}`, "no regional prices"},
		{"region", 200, strings.Replace(sampleQuote, `"regionCode":"US"`, `"regionCode":"DE"`, 1), "region"},
		{"nanos", 200, strings.Replace(sampleQuote, "990000001", "1000000000", 1), "price"},
		{"tax", 200, strings.Replace(sampleQuote, `"taxAmount":{"currencyCode":"USD"`, `"taxAmount":{"currencyCode":"EUR"`, 1), "tax"},
		{"default", 200, strings.Replace(sampleQuote, `"eurPrice":{"currencyCode":"EUR"`, `"eurPrice":{"currencyCode":"USD"`, 1), "other-region"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newFakePlayAPI(t, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, tc.status, tc.body) })
			out, err := runConvertRegionPrices(t.Context(), newTestClient(t, api), ConvertRegionPricesArgs{Price: "ZZZ:1"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(out.Regions) != 0 || len(api.calls()) != 1 {
				t.Fatalf("result=%+v error=%v calls=%v", out, err, api.calls())
			}
		})
	}
}
