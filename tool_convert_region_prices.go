package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"

	"github.com/spf13/cobra"
)

type ConvertRegionPricesArgs struct {
	PackageName string `json:"package_name,omitempty" jsonschema:"the Android package name; omit to use the configured default app"`
	Price       string `json:"price" jsonschema:"positive tax-exclusive CURRENCY:AMOUNT with up to nine decimal places (e.g. USD:4.99). Uses Play's default product tax category"`
}

type ConvertRegionPricesResult struct {
	PackageName        string        `json:"package_name"`
	Source             regionalMoney `json:"source"`
	SourceTaxBasis     string        `json:"source_tax_basis"`
	ProductTaxCategory string        `json:"product_tax_category"`
	RegionsVersion     string        `json:"regions_version"`
	Regions            []regionQuote `json:"regions"`
	OtherRegions       struct {
		USD *regionalMoney `json:"usd"`
		EUR *regionalMoney `json:"eur"`
	} `json:"other_regions"`
}

type regionQuote struct {
	Region    string         `json:"region"`
	Price     *regionalMoney `json:"price"`
	TaxAmount *regionalMoney `json:"tax_amount"`
}

func (r ConvertRegionPricesResult) mcpText() ([]byte, error) { return json.Marshal(r) }

func (r ConvertRegionPricesResult) tableRows() ([]json.RawMessage, []string) {
	var rows []json.RawMessage
	amount := func(m *regionalMoney) string {
		if m == nil {
			return "unavailable"
		}
		return m.String()
	}
	add := func(region, price, tax, basis string) {
		rows = append(rows, jsonRow(map[string]string{
			"source": r.Source.String(), "source_tax_basis": r.SourceTaxBasis,
			"product_tax_category": r.ProductTaxCategory, "regions_version": r.RegionsVersion,
			"region": region, "price": price, "tax_amount": tax, "tax_basis": basis,
		}))
	}
	for _, q := range r.Regions {
		add(q.Region, amount(q.Price), amount(q.TaxAmount), "inclusive")
	}
	add("Other (USD)", amount(r.OtherRegions.USD), "n/a", "exclusive")
	add("Other (EUR)", amount(r.OtherRegions.EUR), "n/a", "exclusive")
	return rows, []string{"source", "source_tax_basis", "product_tax_category", "regions_version", "region", "price", "tax_amount", "tax_basis"}
}

var quoteCurrencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// A missing field is distinct from a returned zero tax amount.
func validQuoteMoney(m *regionalMoney, currency string, allowZero bool) bool {
	if m == nil {
		return true
	}
	return quoteCurrencyPattern.MatchString(m.Currency) && (currency == "" || currency == m.Currency) &&
		m.Units >= 0 && m.Nanos >= 0 && m.Nanos < 1_000_000_000 && (allowZero || m.Units > 0 || m.Nanos > 0)
}

// A partial quote cannot establish a market's currency or the catalogue version.
func (c *Client) fetchRegionQuote(ctx context.Context, pkg string, source regionalMoney, out any) error {
	body := map[string]regionalMoney{"price": source}
	data, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/applications/"+pkg+"/pricing:convertRegionPrices", http.MethodPost, nil, body, fetchOptions{
		client: c.http, policy: retryNever, accept: "application/json", requireOK: true,
	})
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func runConvertRegionPrices(ctx context.Context, c *Client, args ConvertRegionPricesArgs) (ConvertRegionPricesResult, error) {
	var empty ConvertRegionPricesResult
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return empty, err
	}
	if !playPackagePattern.MatchString(pkg) {
		return empty, fmt.Errorf("invalid package_name — pass --package com.example.app")
	}
	source, err := parsePrice(args.Price)
	if err != nil {
		return empty, err
	}
	var quote struct {
		RegionVersion struct {
			Version string `json:"version"`
		} `json:"regionVersion"`
		Prices map[string]struct {
			RegionCode string         `json:"regionCode"`
			Price      *regionalMoney `json:"price"`
			Tax        *regionalMoney `json:"taxAmount"`
		} `json:"convertedRegionPrices"`
		Other struct {
			USD *regionalMoney `json:"usdPrice"`
			EUR *regionalMoney `json:"eurPrice"`
		} `json:"convertedOtherRegionsPrice"`
	}
	err = c.fetchRegionQuote(ctx, pkg, source, &quote)
	if err != nil {
		return empty, toolError("convert_region_prices", fmt.Errorf("quote %s: %w", source, err))
	}
	if !regionsVersionPattern.MatchString(quote.RegionVersion.Version) {
		return empty, fmt.Errorf("no usable regions version — request a fresh quote")
	}
	out := ConvertRegionPricesResult{
		PackageName: pkg, Source: source, RegionsVersion: quote.RegionVersion.Version,
		SourceTaxBasis: "exclusive", ProductTaxCategory: "default",
	}
	havePrice := false
	for _, code := range slices.Sorted(maps.Keys(quote.Prices)) {
		q := quote.Prices[code]
		if !priceRegionPattern.MatchString(code) || (q.RegionCode != "" && q.RegionCode != code) {
			return empty, fmt.Errorf("inconsistent Play quote region %q — request a fresh quote", code)
		}
		currency := ""
		if q.Price != nil {
			currency = q.Price.Currency
			havePrice = true
		}
		if !validQuoteMoney(q.Price, "", false) || !validQuoteMoney(q.Tax, currency, true) {
			return empty, fmt.Errorf("invalid price or tax for %s — request a fresh quote", code)
		}
		out.Regions = append(out.Regions, regionQuote{code, q.Price, q.Tax})
	}
	if !havePrice {
		return empty, fmt.Errorf("no regional prices — check the currency and request a fresh quote")
	}
	if !validQuoteMoney(quote.Other.USD, "USD", false) || !validQuoteMoney(quote.Other.EUR, "EUR", false) {
		return empty, fmt.Errorf("invalid other-region price — request a fresh quote")
	}
	out.OtherRegions.USD, out.OtherRegions.EUR = quote.Other.USD, quote.Other.EUR
	return out, nil
}

var (
	convertRegionPricesArgs   ConvertRegionPricesArgs
	convertRegionPricesFormat string
	quotePrices               []string
	convertRegionPricesCmd    = &cobra.Command{
		Use:         "convert-region-prices",
		Short:       "Quote regional prices and taxes without changing the catalogue",
		Annotations: mcpTool("convert_region_prices"),
		Args:        cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if len(quotePrices) != 1 {
				return fmt.Errorf("pass exactly one --price CURRENCY:AMOUNT, e.g. USD:4.99")
			}
			args := convertRegionPricesArgs
			args.Price = quotePrices[0]
			return runPlayRead(cmd, args, convertRegionPricesFormat, runConvertRegionPrices)
		},
	}
)

func init() {
	addPackageFlag(convertRegionPricesCmd, &convertRegionPricesArgs.PackageName)
	addFormatFlag(convertRegionPricesCmd, &convertRegionPricesFormat)
	convertRegionPricesCmd.Flags().StringArrayVar(&quotePrices, "price", nil, "tax-exclusive source price, e.g. USD:4.99 (uses Play's default product tax category)")
}
