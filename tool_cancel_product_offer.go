package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/spf13/cobra"
)

type CancelProductOfferArgs struct {
	PackageName      string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID        string `json:"product_id,omitempty" jsonschema:"required for preview: one-time product ID"`
	PurchaseOptionID string `json:"purchase_option_id,omitempty" jsonschema:"required for preview: parent purchase option ID"`
	OfferID          string `json:"offer_id,omitempty" jsonschema:"required for preview: active pre-order offer ID"`
	Confirm          string `json:"confirm,omitempty" jsonschema:"confirm the preview, then supply the new token to cancel all associated pending orders"`
}

type cancelProductOfferIntent struct {
	ProductID, PurchaseOptionID, OfferID string
	Digest                               [sha256.Size]byte
}

func (i cancelProductOfferIntent) parent(pkg string) ProductOffersArgs {
	return ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: i.PurchaseOptionID, IncludeRaw: true}
}

func (i cancelProductOfferIntent) path(pkg string) string {
	return i.parent(pkg).path() + "/" + i.OfferID
}

type preOrderSnapshot struct {
	Offer   ProductOffer
	Release time.Time
	Digest  [sha256.Size]byte
}

func (i cancelProductOfferIntent) snapshot(ctx context.Context, c *Client, pkg string) (preOrderSnapshot, error) {
	var out preOrderSnapshot
	offer, err := runGetProductOffer(ctx, c, GetProductOfferArgs{ProductOffersArgs: i.parent(pkg), OfferID: i.OfferID})
	if err != nil {
		return out, err
	}
	if offer.Kind != "pre_order" || offer.State != "ACTIVE" {
		return out, fmt.Errorf("only ACTIVE pre-orders can be cancelled, got %s in state %q — check rollout play product offer get", offer.Kind, offer.State)
	}
	start, startErr := time.Parse(time.RFC3339Nano, offer.StartTime)
	end, endErr := time.Parse(time.RFC3339Nano, offer.EndTime)
	release, releaseErr := time.Parse(time.RFC3339Nano, offer.ReleaseTime)
	if startErr != nil || endErr != nil || releaseErr != nil || !start.Before(end) || end.After(release) || !time.Now().Before(release) {
		return out, fmt.Errorf("invalid schedule or pre-order already released — check release time %q in Play Console", offer.ReleaseTime)
	}
	switch offer.PriceChangeBehavior {
	case "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST", "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_NEW_ORDERS_ONLY":
	default:
		return out, fmt.Errorf("unknown pre-order price change behavior %q — check Play Console", offer.PriceChangeBehavior)
	}

	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return out, err
	}
	// Compare only this purchase option, not sibling options or product listings.
	// Preserve unmodeled terms and exact numbers, ignoring JSON key ordering.
	raw, _ := decodeRow(product.Raw)
	fields, _ := raw.(map[string]any)
	options, _ := fields["purchaseOptions"].([]any)
	var parent map[string]any
	for _, item := range options {
		opt, _ := item.(map[string]any)
		if opt["purchaseOptionId"] == i.PurchaseOptionID {
			if parent != nil {
				return out, fmt.Errorf("duplicate purchase option — check Play Console")
			}
			parent = opt
		}
	}
	if fields["packageName"] != pkg || parent == nil || parent["state"] != "ACTIVE" || (parent["buyOption"] == nil) == (parent["rentOption"] == nil) {
		return out, fmt.Errorf("expected a matching active purchase option — check rollout play product get")
	}
	if err := checkPreOrderPrices(offer, parent); err != nil {
		return out, err
	}
	data, _ := decodeRow(offer.Raw)
	encoded, err := json.Marshal([]any{data, parent, fields["regionsVersion"]})
	if err != nil {
		return out, err
	}
	if !time.Now().Before(release) {
		return out, fmt.Errorf("pre-order reached its release time — check Play Console")
	}
	return preOrderSnapshot{Offer: offer, Release: release, Digest: sha256.Sum256(encoded)}, nil
}

func checkPreOrderPrices(offer ProductOffer, parent map[string]any) error {
	configs, _ := parent["regionalPricingAndAvailabilityConfigs"].([]any)
	prices := make(map[string]any)
	for _, entry := range configs {
		config, _ := entry.(map[string]any)
		code, _ := config["regionCode"].(string)
		if _, dup := prices[code]; code == "" || dup {
			return fmt.Errorf("invalid or duplicate purchase option region %q — check Play Console", code)
		}
		prices[code] = config["price"]
	}
	if len(offer.RegionalConfigs) == 0 {
		return fmt.Errorf("missing pre-order regions — check Play Console")
	}
	for _, entry := range offer.RegionalConfigs {
		var config struct {
			Code         string         `json:"regionCode"`
			Availability string         `json:"availability"`
			NoOverride   *struct{}      `json:"noOverride"`
			Relative     *float64       `json:"relativeDiscount"`
			Absolute     *regionalMoney `json:"absoluteDiscount"`
			Free         *struct{}      `json:"free"`
		}
		if err := json.Unmarshal(entry, &config); err != nil {
			return fmt.Errorf("read pre-order region: %w", err)
		}
		var price regionalMoney
		raw, err := json.Marshal(prices[config.Code])
		if err != nil || json.Unmarshal(raw, &price) != nil || !validQuoteMoney(&price, "", false) {
			return fmt.Errorf("missing or ambiguous price for pre-order region %q — check Play Console", config.Code)
		}
		overrides := 0
		for _, present := range []bool{config.NoOverride != nil, config.Relative != nil, config.Absolute != nil, config.Free != nil} {
			if present {
				overrides++
			}
		}
		if overrides != 1 || (config.Availability != "AVAILABLE" && config.Availability != "NO_LONGER_AVAILABLE") ||
			(config.Relative != nil && (*config.Relative <= 0 || *config.Relative >= 1)) || !validQuoteMoney(config.Absolute, price.Currency, false) {
			return fmt.Errorf("incomplete or invalid pre-order terms for %s — check Play Console", config.Code)
		}
		delete(prices, config.Code)
	}
	return nil
}

func runCancelProductOffer(ctx context.Context, c *Client, args CancelProductOfferArgs) (WriteResult, error) {
	const tool = "cancel_product_offer"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	intent := cancelProductOfferIntent{ProductID: args.ProductID, PurchaseOptionID: args.PurchaseOptionID, OfferID: args.OfferID}
	snap, err := intent.snapshot(ctx, c, pkg)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", intent.path(pkg), err))
	}
	intent.Digest = snap.Digest
	summary := fmt.Sprintf("Cancel ACTIVE pre-order %s\nPlay cancels all associated pending orders. This cannot be undone.\nRelease time: %s. Pre-order window: %s to %s. Regions: %d. Price behavior: %s.", intent.path(pkg), snap.Offer.ReleaseTime, snap.Offer.StartTime, snap.Offer.EndTime, snap.Offer.RegionCount, snap.Offer.PriceChangeBehavior)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Summary: summary, RequiresDouble: true, Dispatch: dispatchCancelProductOffer, Payload: intent})
}

func (c *Client) applyCancelProductOffer(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent cancelProductOfferIntent
	if err := json.Unmarshal(p.Payload, &intent); err != nil {
		return nil, fmt.Errorf("decode staged pre-order cancellation: %w", err)
	}
	if p.Tool != "cancel_product_offer" || !p.DoubleConfirmed {
		return nil, fmt.Errorf("pre-order cancellation requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := intent.path(p.PackageName)
	snap, err := intent.snapshot(ctx, c, p.PackageName)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if snap.Digest != intent.Digest {
		return nil, fmt.Errorf("pre-order or purchase option changed for %s — run a fresh preview", path)
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	raw, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+path+":cancel", http.MethodPost, nil, struct{}{}, fetchOptions{client: &client, accept: "application/json", policy: retryNever, requireOK: true})
	if err != nil {
		return nil, fmt.Errorf("cancel %s — verify the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	result, err := intent.parent(p.PackageName).decodeOffer(raw)
	if err != nil {
		return nil, fmt.Errorf("unverified cancellation of %s — check Play Console before retrying: %w", path, err)
	}
	releasedAt, parseErr := time.Parse(time.RFC3339Nano, result.ReleaseTime)
	if result.OfferID != intent.OfferID || result.Kind != "pre_order" || result.State != "CANCELLED" || parseErr != nil || !releasedAt.Equal(snap.Release) {
		return nil, fmt.Errorf("response did not confirm CANCELLED for pre-order %s — check Play Console before retrying", path)
	}
	return &applyOutcome{Detail: "Play returned CANCELLED for " + path + ". All associated pending orders were cancelled. Changes can take a few hours to propagate."}, nil
}

func init() {
	var args CancelProductOfferArgs
	cmd := &cobra.Command{
		Use: "cancel", Short: "Cancel a pre-order and all associated pending orders (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("cancel_product_offer"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runCancelProductOffer) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "parent purchase option ID")
	cmd.Flags().StringVar(&args.OfferID, "offer", "", "active pre-order ID")
	addConfirmFlag(cmd, &args.Confirm)
	productOfferCmd.AddCommand(cmd)
}
