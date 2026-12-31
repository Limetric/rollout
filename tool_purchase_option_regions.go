package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"

	"github.com/spf13/cobra"
)

type SetPurchaseOptionRegionsArgs struct {
	PackageName      string               `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID        string               `json:"product_id,omitempty" jsonschema:"one-time product ID for preview"`
	PurchaseOptionID string               `json:"purchase_option_id,omitempty" jsonschema:"buy or rent option ID for preview"`
	Changes          *optionRegionChanges `json:"changes,omitempty" jsonschema:"Play regionalPricingAndAvailabilityConfigs and/or newRegionsConfig, omitted terms are preserved"`
	Confirm          string               `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type optionRegionChanges struct {
	Regions  []optionRegionChange `json:"regionalPricingAndAvailabilityConfigs,omitempty"`
	Defaults *optionDefaultChange `json:"newRegionsConfig,omitempty"`
}
type optionRegionChange struct {
	Code         string            `json:"regionCode"`
	Availability string            `json:"availability,omitempty" jsonschema:"AVAILABLE, NO_LONGER_AVAILABLE, AVAILABLE_IF_RELEASED or AVAILABLE_FOR_OFFERS_ONLY"`
	Price        *regionMoneyInput `json:"price,omitempty"`
}
type optionDefaultChange struct {
	Availability string            `json:"availability,omitempty" jsonschema:"AVAILABLE or NO_LONGER_AVAILABLE"`
	USD          *regionMoneyInput `json:"usdPrice,omitempty"`
	EUR          *regionMoneyInput `json:"eurPrice,omitempty"`
}

func (c *optionRegionChanges) UnmarshalJSON(data []byte) error {
	type plain optionRegionChanges
	return decodeRegionChanges(data, (*plain)(c))
}

type optionRegionsIntent struct {
	ProductID, PurchaseOptionID string
	Changes                     optionRegionChanges
	Version                     string
	Before                      optionRegionSnapshot
}
type optionRegionSnapshot struct {
	Kind, State string
	Terms       map[string]optionMarket
}
type optionMarket struct {
	Availability string         `json:"availability"`
	Price        *regionalMoney `json:"price,omitempty"`
	USD          *regionalMoney `json:"usdPrice,omitempty"`
	EUR          *regionalMoney `json:"eurPrice,omitempty"`
}

func (m optionMarket) String() string {
	if m.Availability == "" {
		return "not configured"
	}
	if m.USD != nil && m.EUR != nil {
		return fmt.Sprintf("%s / %s, %s", m.USD, m.EUR, m.Availability)
	}
	if m.Price == nil {
		return "unpriced, " + m.Availability
	}
	return m.Price.String() + ", " + m.Availability
}

func optionAvailability(value string, future bool) bool {
	switch value {
	case "AVAILABLE", "NO_LONGER_AVAILABLE":
		return true
	case "AVAILABLE_IF_RELEASED", "AVAILABLE_FOR_OFFERS_ONLY":
		return !future
	}
	return false
}

func (ch optionRegionChanges) validate() error {
	if len(ch.Regions) == 0 && (ch.Defaults == nil || ch.Regions != nil) {
		return fmt.Errorf("supply nonempty regionalPricingAndAvailabilityConfigs or newRegionsConfig — omit unchanged collections")
	}
	seen := map[string]bool{}
	prices := false
	for _, r := range ch.Regions {
		if !priceRegionPattern.MatchString(r.Code) || seen[r.Code] {
			return fmt.Errorf("invalid or duplicate regionCode %q — use each two-letter uppercase code once", r.Code)
		}
		seen[r.Code] = true
		if (r.Availability == "" && r.Price == nil) || (r.Availability != "" && !optionAvailability(r.Availability, false)) {
			return fmt.Errorf("%s: supply a local price or valid Play availability", r.Code)
		}
		if _, err := r.Price.money(""); err != nil {
			return fmt.Errorf("%s: %w", r.Code, err)
		}
		prices = prices || r.Price != nil
	}
	if d := ch.Defaults; d != nil {
		if (d.Availability == "" && d.USD == nil && d.EUR == nil) || (d.Availability != "" && !optionAvailability(d.Availability, true)) {
			return fmt.Errorf("newRegionsConfig requires USD/EUR prices or availability AVAILABLE or NO_LONGER_AVAILABLE")
		}
		if _, err := d.USD.money("USD"); err != nil {
			return err
		}
		if _, err := d.EUR.money("EUR"); err != nil {
			return err
		}
		prices = prices || d.USD != nil || d.EUR != nil
	}
	if prices {
		return checkBlockedOperation("set_product_prices", loadSafetyConfig())
	}
	return nil
}

func (i optionRegionsIntent) codes() []string {
	var codes []string
	for _, r := range i.Changes.Regions {
		codes = append(codes, r.Code)
	}
	if i.Changes.Defaults != nil {
		codes = append(codes, futureRegions)
	}
	return codes
}

// Keep unknown fields and exact numbers through the replacement PATCH.
type optionRegionDocument struct {
	options []any
	option  map[string]any
	rows    []any
	markets map[string]map[string]any
}

const optionRegionsField = "regionalPricingAndAvailabilityConfigs"

func (i optionRegionsIntent) document(pkg string, raw []byte) (*optionRegionDocument, optionRegionSnapshot, error) {
	var s optionRegionSnapshot
	if !json.Valid(raw) {
		return nil, s, fmt.Errorf("invalid product response — check Play Console")
	}
	data, _ := decodeRow(raw)
	parent, _ := data.(map[string]any)
	opt, version, err := selectProductOption(parent, pkg, i.ProductID, i.PurchaseOptionID)
	if err != nil {
		return nil, s, err
	}
	if version != nil {
		v, _ := version.(map[string]any)
		if v["version"] != i.Version {
			return nil, s, fmt.Errorf("regions version changed — run a fresh preview")
		}
	}
	s.Kind, _, err = optionKindAndLegacy(opt)
	if err != nil {
		return nil, s, err
	}
	s.State, _ = opt["state"].(string)
	switch s.State {
	case "DRAFT", "ACTIVE", "INACTIVE", "INACTIVE_PUBLISHED":
	default:
		return nil, s, fmt.Errorf("unknown option state — check Play Console")
	}
	options, _ := parent["purchaseOptions"].([]any)
	doc := &optionRegionDocument{options: options, option: opt, markets: map[string]map[string]any{}}
	seen := map[string]bool{}
	for _, item := range options {
		o, _ := item.(map[string]any)
		id, _ := o["purchaseOptionId"].(string)
		if !optionOrOfferID.MatchString(id) || seen[id] {
			return nil, s, fmt.Errorf("invalid or duplicate purchase option ID — check Play Console")
		}
		seen[id] = true
	}
	if rows, ok := opt[optionRegionsField]; ok {
		doc.rows, _ = rows.([]any)
		if doc.rows == nil {
			return nil, s, fmt.Errorf("invalid purchase option markets — check Play Console")
		}
	}
	for _, item := range doc.rows {
		row, _ := item.(map[string]any)
		code, _ := row["regionCode"].(string)
		if !priceRegionPattern.MatchString(code) || doc.markets[code] != nil {
			return nil, s, fmt.Errorf("invalid or duplicate region %q — check Play Console", code)
		}
		doc.markets[code] = row
	}
	if d, ok := opt["newRegionsConfig"]; ok {
		row, ok := d.(map[string]any)
		if !ok {
			return nil, s, fmt.Errorf("invalid newRegionsConfig — check Play Console")
		}
		doc.markets[futureRegions] = row
	}
	s.Terms = map[string]optionMarket{}
	for _, code := range i.codes() {
		row := doc.markets[code]
		if row == nil {
			continue
		}
		var t optionMarket
		if json.Unmarshal(jsonRow(row), &t) != nil || !optionAvailability(t.Availability, code == futureRegions) ||
			!validQuoteMoney(t.Price, "", false) || !validQuoteMoney(t.USD, "USD", false) || !validQuoteMoney(t.EUR, "EUR", false) ||
			(code == futureRegions && (t.USD == nil || t.EUR == nil)) {
			return nil, s, fmt.Errorf("incomplete or invalid terms for %s — check Play Console", code)
		}
		s.Terms[code] = t
	}
	return doc, s, nil
}

func setMarketAvailability(row map[string]any, old, next string) error {
	if next == "" && old == "" {
		return fmt.Errorf("supply availability for new markets")
	}
	if next == "NO_LONGER_AVAILABLE" && old != "AVAILABLE" && old != next {
		return fmt.Errorf("NO_LONGER_AVAILABLE requires a previously AVAILABLE market")
	}
	if next != "" {
		row["availability"] = next
	}
	return nil
}

func (i optionRegionsIntent) update(ctx context.Context, c *Client, pkg string, doc *optionRegionDocument) error {
	// Use Play's quote solely to identify currencies for previously unpriced
	// markets. The product, not this quote, determines the PATCH version.
	var currencies map[string]string
	for _, r := range i.Changes.Regions {
		old := i.Before.Terms[r.Code]
		row := doc.markets[r.Code]
		if row == nil {
			row = map[string]any{"regionCode": r.Code}
			doc.rows = append(doc.rows, row)
		}
		if err := setMarketAvailability(row, old.Availability, r.Availability); err != nil {
			return fmt.Errorf("%s: %w", r.Code, err)
		}
		if r.Price == nil {
			if old.Price == nil && r.Availability != "NO_LONGER_AVAILABLE" {
				return fmt.Errorf("supply the local price for %s", r.Code)
			}
			continue
		}
		var currency string
		if old.Price != nil {
			currency = old.Price.Currency
		} else {
			if currencies == nil {
				quote, err := runConvertRegionPrices(ctx, c, ConvertRegionPricesArgs{PackageName: pkg, Price: "USD:1"})
				if err != nil {
					return err
				}
				currencies = map[string]string{}
				for _, q := range quote.Regions {
					if q.Price != nil {
						currencies[q.Region] = q.Price.Currency
					}
				}
			}
			currency = currencies[r.Code]
			if currency == "" {
				return fmt.Errorf("unknown market %s — check play_convert_region_prices", r.Code)
			}
		}
		price, err := r.Price.money(currency)
		if err != nil {
			return fmt.Errorf("%s: %w", r.Code, err)
		}
		row["price"] = price
	}
	if len(i.Changes.Regions) > 0 {
		doc.option[optionRegionsField] = doc.rows
	}
	if d := i.Changes.Defaults; d != nil {
		row := doc.markets[futureRegions]
		if row == nil {
			row = map[string]any{}
		}
		if err := setMarketAvailability(row, i.Before.Terms[futureRegions].Availability, d.Availability); err != nil {
			return fmt.Errorf("newRegionsConfig: %w", err)
		}
		if d.USD != nil {
			row["usdPrice"], _ = d.USD.money("USD")
		}
		if d.EUR != nil {
			row["eurPrice"], _ = d.EUR.money("EUR")
		}
		if row["usdPrice"] == nil || row["eurPrice"] == nil {
			return fmt.Errorf("newRegionsConfig requires both USD and EUR prices")
		}
		doc.option["newRegionsConfig"] = row
	}
	return nil
}

func (i *optionRegionsIntent) merge(ctx context.Context, c *Client, pkg string, confirm bool) (map[string]any, optionRegionSnapshot, error) {
	var after optionRegionSnapshot
	if err := i.Changes.validate(); err != nil {
		return nil, after, err
	}
	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return nil, after, err
	}
	if !regionsVersionPattern.MatchString(product.RegionsVersion) || (confirm && product.RegionsVersion != i.Version) {
		return nil, after, fmt.Errorf("missing or changed product regions version — run a fresh preview")
	}
	i.Version = product.RegionsVersion
	doc, before, err := i.document(pkg, product.Raw)
	if err != nil {
		return nil, after, err
	}
	if confirm && !reflect.DeepEqual(before, i.Before) {
		return nil, after, fmt.Errorf("purchase option or regional terms changed — run a fresh preview")
	}
	i.Before = before
	if err := i.update(ctx, c, pkg, doc); err != nil {
		return nil, after, err
	}
	patch := map[string]any{"packageName": pkg, "productId": i.ProductID, "purchaseOptions": doc.options}
	_, after, err = i.document(pkg, jsonRow(patch))
	if err != nil {
		return nil, after, err
	}
	if reflect.DeepEqual(before, after) {
		return nil, after, fmt.Errorf("regional terms already match — nothing to change")
	}
	return patch, after, nil
}

func (i optionRegionsIntent) target(pkg string) ProductOffersArgs {
	return ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: i.PurchaseOptionID}
}

func runSetPurchaseOptionRegions(ctx context.Context, c *Client, a SetPurchaseOptionRegionsArgs) (WriteResult, error) {
	const tool = "set_purchase_option_regions"
	if a.Confirm != "" {
		// Check explicit IDs before consuming the token. Omitted IDs always
		// refer to the preview, even if the configured package has changed.
		if a.PackageName != "" || a.ProductID != "" || a.PurchaseOptionID != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			if p.Tool == tool && p.platform() == c.platformName() {
				var staged optionRegionsIntent
				if err := json.Unmarshal(p.Payload, &staged); err != nil {
					return WriteResult{}, fmt.Errorf("decode staged regional terms: %w", err)
				}
				if (a.PackageName != "" && a.PackageName != p.PackageName) ||
					(a.ProductID != "" && a.ProductID != staged.ProductID) ||
					(a.PurchaseOptionID != "" && a.PurchaseOptionID != staged.PurchaseOptionID) {
					return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target %s — check the preview or stage a new change", staged.target(p.PackageName).optionPath())
				}
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	if a.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := optionRegionsIntent{ProductID: a.ProductID, PurchaseOptionID: a.PurchaseOptionID, Changes: *a.Changes}
	target, err := i.target(a.PackageName).resolve(c)
	if err != nil {
		return WriteResult{}, err
	}
	_, after, err := i.merge(ctx, c, target.PackageName, false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", target.optionPath(), err))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Change regional terms for %s (%s %s, regions version %s).", target.optionPath(), after.State, after.Kind, i.Version)
	for _, code := range i.codes() {
		fmt.Fprintf(&b, "\n%s: %s → %s", code, i.Before.Terms[code], after.Terms[code])
	}
	b.WriteString("\nAvailability controls regional purchases. The global purchase option state stays unchanged. Pause external edits until submission.")
	for _, t := range after.Terms {
		if t.Availability == "AVAILABLE_IF_RELEASED" {
			b.WriteString(" AVAILABLE_IF_RELEASED opens access when the pre-order is released.")
			break
		}
	}
	for _, t := range after.Terms {
		if t.Availability == "AVAILABLE_FOR_OFFERS_ONLY" {
			b.WriteString(" AVAILABLE_FOR_OFFERS_ONLY allows linked offers but prevents direct purchases.")
			break
		}
	}
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: target.PackageName, Dispatch: dispatchOptionRegions, Summary: b.String(), Payload: i})
}

func (c *Client) applyOptionRegions(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i optionRegionsIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged regional terms: %w", err)
	}
	target, err := i.target(p.PackageName).resolve(c)
	if err != nil {
		return nil, err
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	patch, want, err := i.merge(ctx, c, p.PackageName, true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", target.optionPath(), err)
	}
	path := "applications/" + p.PackageName + "/onetimeproducts/" + i.ProductID
	result, err := c.patchRegionalCollection(ctx, path, "purchaseOptions", i.Version, patch)
	if err != nil {
		return nil, fmt.Errorf("update %s — check the outcome and permissions in Play Console before retrying: %w", target.optionPath(), err)
	}
	_, got, err := i.document(p.PackageName, result)
	if err != nil || !reflect.DeepEqual(got, want) {
		return nil, fmt.Errorf("could not verify all regional changes for %s — check Play Console before retrying", target.optionPath())
	}
	return &applyOutcome{Detail: p.Summary + " Submitted directly to Play. Changes can take a few hours to propagate."}, nil
}

func init() { purchaseOptionCmd.AddCommand(newOptionRegionsCmd()) }
func newOptionRegionsCmd() *cobra.Command {
	var a SetPurchaseOptionRegionsArgs
	var file string
	cmd := &cobra.Command{
		Use: "set-regions", Short: "Change purchase option availability, regional prices and future market defaults",
		Args: cobra.NoArgs, Annotations: mcpTool("set_purchase_option_regions"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file regions.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Changes); err != nil {
					return fmt.Errorf("read regional changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, runSetPurchaseOptionRegions)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&a.PurchaseOptionID, "purchase-option", "", "buy or rent option ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with regionalPricingAndAvailabilityConfigs or newRegionsConfig")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
