package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type DeletePurchaseOptionArgs struct {
	PackageName      string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID        string `json:"product_id,omitempty" jsonschema:"required for preview: one-time product ID"`
	PurchaseOptionID string `json:"purchase_option_id,omitempty" jsonschema:"required for preview: draft buy or rent option ID"`
	Cascade          bool   `json:"cascade,omitempty" jsonschema:"also permanently delete all dependent draft offers in the same request"`
	Confirm          string `json:"confirm,omitempty" jsonschema:"single-use token, deletion requires two confirmations"`
}

type deletePurchaseOptionIntent struct {
	ProductID, PurchaseOptionID string
	Cascade                     bool
	Digest                      [sha256.Size]byte
}

func (i deletePurchaseOptionIntent) target(pkg string) ProductOffersArgs {
	return ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: i.PurchaseOptionID}
}

func appendOptionPrices(b *strings.Builder, opt map[string]any) error {
	var pricing struct {
		Regions []struct {
			Code         string        `json:"regionCode"`
			Price        regionalMoney `json:"price"`
			Availability string        `json:"availability"`
		} `json:"regionalPricingAndAvailabilityConfigs"`
		Future *struct {
			USD          regionalMoney `json:"usdPrice"`
			EUR          regionalMoney `json:"eurPrice"`
			Availability string        `json:"availability"`
		} `json:"newRegionsConfig"`
	}
	raw, err := json.Marshal(opt)
	if err != nil {
		return fmt.Errorf("encode purchase option: %w", err)
	}
	if err := json.Unmarshal(raw, &pricing); err != nil {
		return fmt.Errorf("decode purchase option prices: %w", err)
	}
	if len(pricing.Regions) == 0 {
		return fmt.Errorf("missing purchase option pricing — check Play Console")
	}
	seen := map[string]bool{}
	for _, r := range pricing.Regions {
		if !priceRegionPattern.MatchString(r.Code) || seen[r.Code] || !validQuoteMoney(&r.Price, "", false) || r.Availability == "" {
			return fmt.Errorf("missing or ambiguous price or availability for region %q — check Play Console", r.Code)
		}
		seen[r.Code] = true
		fmt.Fprintf(b, "\n%s: %s %s", r.Code, r.Price.String(), r.Availability)
	}
	if f := pricing.Future; f != nil {
		if !validQuoteMoney(&f.USD, "USD", false) || !validQuoteMoney(&f.EUR, "EUR", false) || f.Availability == "" {
			return fmt.Errorf("incomplete future region prices — check Play Console")
		}
		fmt.Fprintf(b, "\nNew regions: %s / %s %s", f.USD.String(), f.EUR.String(), f.Availability)
	}
	return nil
}

func (i deletePurchaseOptionIntent) snapshot(ctx context.Context, c *Client, pkg string) (purchaseOptionSnapshot, string, error) {
	var s purchaseOptionSnapshot
	target, err := i.target(pkg).resolve(c)
	if err != nil {
		return s, "", err
	}
	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return s, "", err
	}
	opt, version, err := selectedPurchaseOption(product.Raw, pkg, i.ProductID, i.PurchaseOptionID)
	if err != nil {
		return s, "", err
	}
	if opt["state"] != "DRAFT" {
		return s, "", fmt.Errorf("only DRAFT purchase options can be deleted, got %v — check rollout play product get", opt["state"])
	}
	// A product must retain at least one other option. Recheck this condition
	// without pinning the prices or settings of the surviving options.
	sibling := false
	for _, o := range product.PurchaseOptions {
		if o.PurchaseOptionID != i.PurchaseOptionID && optionOrOfferID.MatchString(o.PurchaseOptionID) && o.Kind != "" {
			sibling = true
			break
		}
	}
	if !sibling {
		return s, "", fmt.Errorf("cannot delete the last purchase option — keep at least one on the product")
	}
	kind, legacy, err := optionKindAndLegacy(opt)
	if err != nil {
		return s, "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Permanently delete DRAFT %s purchase option %s\nThis deletion is irreversible. The product and sibling options remain unchanged. No pending orders will be cancelled.", kind, target.optionPath())
	if legacy {
		b.WriteString("\nThis removes the legacy-compatible buy option for older billing clients.")
	}
	if err := appendOptionPrices(&b, opt); err != nil {
		return s, "", err
	}
	if err := s.loadInventory(ctx, c, target, opt, version); err != nil {
		return s, "", err
	}
	if len(s.Offers) == 0 {
		b.WriteString("\nNo dependent offers. Play will reject deletion if an offer appears.")
		return s, b.String(), nil
	}
	if !i.Cascade {
		return s, "", fmt.Errorf("found %d dependent offers — inspect product offers and preview with --cascade (cascade=true) only to delete them all", len(s.Offers))
	}
	if err := checkBlockedOperation("delete_product_offer", loadSafetyConfig()); err != nil {
		return s, "", err
	}
	fmt.Fprintf(&b, "\nCascade: permanently delete every dependent offer (%d total). Avoid concurrent edits. Play could also delete offers added after the final check.", len(s.Offers))
	for _, o := range s.Offers {
		if err := appendCascadedOffer(&b, o, opt); err != nil {
			return s, "", fmt.Errorf("offer %s: %w", o.OfferID, err)
		}
	}
	return s, b.String(), nil
}

func appendCascadedOffer(b *strings.Builder, o ProductOffer, opt map[string]any) error {
	if err := validateProductOfferDeletion(o); err != nil {
		return err
	}
	if _, err := checkOfferSchedule(o, "delete", time.Now()); err != nil {
		return err
	}
	regions, err := productOfferPrices(o, opt, "delete")
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "\nDelete %s %s offer %s\n", o.State, o.Kind, o.OfferID)
	appendGroupedOfferTerms(b, o, regions)
	return nil
}

func appendGroupedOfferTerms(b *strings.Builder, o ProductOffer, regions []offerRegionTerms) {
	o.appendSchedule(b)
	// Base prices already appear once above. Group matching overrides so that
	// a worldwide discount does not repeat the same terms for every region.
	groups := map[string][]string{}
	var order []string
	for _, r := range regions {
		key := r.Override + " " + r.Availability
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], r.Code)
	}
	for _, key := range order {
		fmt.Fprintf(b, "\n%s: %s", strings.Join(groups[key], ","), key)
	}
}

func runDeletePurchaseOption(ctx context.Context, c *Client, args DeletePurchaseOptionArgs) (WriteResult, error) {
	const tool = "delete_purchase_option"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	i := deletePurchaseOptionIntent{ProductID: args.ProductID, PurchaseOptionID: args.PurchaseOptionID, Cascade: args.Cascade}
	snap, summary, err := i.snapshot(ctx, c, pkg)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.target(pkg).optionPath(), err))
	}
	i.Digest = snap.Digest
	i.Cascade = args.Cascade && len(snap.Offers) > 0
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchDeletePurchaseOption, Summary: summary, RequiresDouble: true, Payload: i})
}

func (c *Client) applyDeletePurchaseOption(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i deletePurchaseOptionIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged purchase option deletion: %w", err)
	}
	if p.Tool != "delete_purchase_option" || !p.DoubleConfirmed {
		return nil, fmt.Errorf("deletion requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.target(p.PackageName).optionPath()
	snap, _, err := i.snapshot(ctx, c, p.PackageName)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if snap.Digest != i.Digest {
		return nil, fmt.Errorf("purchase option or dependent offers changed for %s — run a fresh preview", path)
	}
	collection := fmt.Sprintf("applications/%s/oneTimeProducts/%s/purchaseOptions", p.PackageName, i.ProductID)
	body := map[string][]map[string]any{"requests": {{
		"packageName": p.PackageName, "productId": i.ProductID, "purchaseOptionId": i.PurchaseOptionID,
		"force": i.Cascade && len(snap.Offers) > 0,
	}}}
	return c.submitOptionBatchDelete(ctx, path, collection, body)
}

func init() {
	var args DeletePurchaseOptionArgs
	cmd := &cobra.Command{
		Use: "delete", Short: "Permanently delete one draft purchase option (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("delete_purchase_option"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runDeletePurchaseOption) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "draft buy or rent option ID")
	cmd.Flags().BoolVar(&args.Cascade, "cascade", false, "also permanently delete every dependent draft offer")
	addConfirmFlag(cmd, &args.Confirm)
	purchaseOptionCmd.AddCommand(cmd)
}
