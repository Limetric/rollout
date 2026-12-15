package main

import (
	"context"
	"encoding/json"
	"fmt"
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

func runCancelProductOffer(ctx context.Context, c *Client, args CancelProductOfferArgs) (WriteResult, error) {
	const tool = "cancel_product_offer"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	intent := productOfferIntent{ProductID: args.ProductID, PurchaseOptionID: args.PurchaseOptionID, OfferID: args.OfferID}
	snap, err := intent.snapshot(ctx, c, pkg, "cancel")
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", intent.path(pkg), err))
	}
	intent.Digest = snap.Digest
	summary := fmt.Sprintf("Cancel ACTIVE pre-order %s\nPlay cancels all associated pending orders. This cannot be undone.\nRelease time: %s. Pre-order window: %s to %s. Regions: %d. Price behavior: %s.", intent.path(pkg), snap.Offer.ReleaseTime, snap.Offer.StartTime, snap.Offer.EndTime, snap.Offer.RegionCount, snap.Offer.PriceChangeBehavior)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Summary: summary, RequiresDouble: true, Dispatch: dispatchCancelProductOffer, Payload: intent})
}

func (c *Client) applyCancelProductOffer(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent productOfferIntent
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
	snap, err := intent.snapshot(ctx, c, p.PackageName, "cancel")
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if snap.Digest != intent.Digest {
		return nil, fmt.Errorf("pre-order or purchase option changed for %s — run a fresh preview", path)
	}
	result, err := intent.submit(ctx, c, p.PackageName, "cancel")
	if err != nil {
		return nil, err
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
