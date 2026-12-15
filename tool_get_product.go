package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"github.com/spf13/cobra"
)

type GetProductArgs struct {
	PackageName string `json:"package_name,omitempty" jsonschema:"the Android package name; omit to use the configured default app"`
	IncludeRaw  bool   `json:"include_raw,omitempty" jsonschema:"also include the full Play response, duplicating regional prices"`
	ProductID   string `json:"product_id" jsonschema:"the one-time product ID from play_products"`
}

// Keep the catalogue summary small. Only the single-product read includes
// settings and regional data, in Play's own JSON shape to preserve exact Money.
type GetProductResult struct {
	PackageName                string                     `json:"package_name"`
	ProductID                  string                     `json:"product_id"`
	Listings                   []apiOneTimeProductListing `json:"listings,omitempty"`
	OfferTags                  json.RawMessage            `json:"offer_tags,omitempty"`
	RestrictedPaymentCountries json.RawMessage            `json:"restricted_payment_countries,omitempty"`
	TaxAndComplianceSettings   json.RawMessage            `json:"tax_and_compliance_settings,omitempty"`
	RegionsVersion             string                     `json:"regions_version,omitempty"`
	PurchaseOptions            []PurchaseOptionDetail     `json:"purchase_options"`
	Raw                        json.RawMessage            `json:"raw,omitempty"`
}

type PurchaseOptionDetail struct {
	PurchaseOption
	BuyOption                *json.RawMessage  `json:"buy_option,omitempty"`
	RentOption               *json.RawMessage  `json:"rent_option,omitempty"`
	OfferTags                json.RawMessage   `json:"offer_tags,omitempty"`
	TaxAndComplianceSettings json.RawMessage   `json:"tax_and_compliance_settings,omitempty"`
	RegionalConfigs          []json.RawMessage `json:"regional_pricing_and_availability_configs,omitempty"`
	NewRegionsConfig         json.RawMessage   `json:"new_regions_config,omitempty"`
}

// Multi-region products can exceed host text limits from indentation alone.
func (r GetProductResult) mcpText() ([]byte, error) { return json.Marshal(r) }

func (r GetProductResult) tableRows() ([]json.RawMessage, []string) {
	fields := []string{"product_id", "purchase_option_id", "kind", "state", "region_count"}
	var rows []json.RawMessage
	for _, o := range r.PurchaseOptions {
		rows = append(rows, jsonRow(map[string]any{"product_id": r.ProductID, "purchase_option_id": o.PurchaseOptionID, "kind": o.Kind, "state": o.State, "region_count": o.RegionCount}))
	}
	if len(rows) == 0 {
		rows = append(rows, jsonRow(map[string]string{"product_id": r.ProductID}))
	}
	return rows, fields
}

var oneTimeProductID = regexp.MustCompile(`^[a-z0-9][a-z0-9_.]*$`)

func runGetProduct(ctx context.Context, c *Client, args GetProductArgs) (GetProductResult, error) {
	var out GetProductResult
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return out, err
	}
	id, err := validateResourceID("product_id", args.ProductID, "pass --id (see rollout play products)")
	if err != nil {
		return out, err
	}
	if !oneTimeProductID.MatchString(id) {
		return out, fmt.Errorf("invalid product_id %q — use a one-time product ID from rollout play products", id)
	}
	// This read also feeds destructive previews. A partial response can hide
	// entire purchase options, even if the body contains valid JSON.
	raw, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/applications/"+pkg+"/oneTimeProducts/"+url.PathEscape(id), http.MethodGet, nil, nil, fetchOptions{
		client: c.http, policy: retryIdempotent, accept: "application/json", requireOK: true,
	})
	if err != nil {
		return out, toolError("get_product", fmt.Errorf("read one-time product %s: %w", id, err))
	}
	var p struct {
		apiOneTimeProduct
		PackageName                string          `json:"packageName"`
		OfferTags                  json.RawMessage `json:"offerTags"`
		RestrictedPaymentCountries json.RawMessage `json:"restrictedPaymentCountries"`
		TaxAndComplianceSettings   json.RawMessage `json:"taxAndComplianceSettings"`
		RegionsVersion             struct {
			Version string `json:"version"`
		} `json:"regionsVersion"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return out, fmt.Errorf("decode one-time product %s: %w", id, err)
	}
	if p.ProductID != id || (p.PackageName != "" && p.PackageName != pkg) {
		return out, fmt.Errorf("did not receive the requested one-time product %s for %s — check rollout play products", id, pkg)
	}
	out = GetProductResult{
		PackageName:                pkg,
		ProductID:                  id,
		Listings:                   p.Listings,
		OfferTags:                  p.OfferTags,
		RestrictedPaymentCountries: p.RestrictedPaymentCountries,
		TaxAndComplianceSettings:   p.TaxAndComplianceSettings,
		RegionsVersion:             p.RegionsVersion.Version,
		PurchaseOptions:            make([]PurchaseOptionDetail, len(p.PurchaseOptions)),
	}
	if args.IncludeRaw {
		out.Raw = raw
	}
	for i, opt := range p.PurchaseOptions {
		out.PurchaseOptions[i] = PurchaseOptionDetail{
			PurchaseOption:           normalizePurchaseOption(opt),
			BuyOption:                opt.BuyOption,
			RentOption:               opt.RentOption,
			OfferTags:                opt.OfferTags,
			TaxAndComplianceSettings: opt.TaxAndComplianceSettings,
			RegionalConfigs:          opt.RegionalConfigs,
			NewRegionsConfig:         opt.NewRegionsConfig,
		}
	}
	return out, nil
}

func init() {
	args := GetProductArgs{IncludeRaw: true}
	var format string
	cmd := &cobra.Command{
		Use:         "get",
		Short:       "Inspect a one-time product and its purchase options",
		Annotations: mcpTool("get_product"),
		Args:        cobra.NoArgs,
		RunE:        func(cmd *cobra.Command, _ []string) error { return runPlayRead(cmd, args, format, runGetProduct) },
	}
	addPackageFlag(cmd, &args.PackageName)
	addFormatFlag(cmd, &format)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	productCmd.AddCommand(cmd)
}
