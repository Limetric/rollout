package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

type DeleteProductOfferArgs struct {
	PackageName      string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID        string `json:"product_id,omitempty" jsonschema:"required for preview: one-time product ID"`
	PurchaseOptionID string `json:"purchase_option_id,omitempty" jsonschema:"required for preview: parent purchase option ID"`
	OfferID          string `json:"offer_id,omitempty" jsonschema:"required for preview: draft offer ID"`
	Confirm          string `json:"confirm,omitempty" jsonschema:"confirm the preview, then supply the new token to permanently delete the draft"`
}

func validateProductOfferDeletion(offer ProductOffer) error {
	if offer.Kind == "pre_order" && offer.State == "ACTIVE" {
		return fmt.Errorf("cannot delete an active pre-order — review rollout play product offer cancel (play_cancel_product_offer) to cancel all associated pending orders")
	}
	if offer.State != "DRAFT" {
		return fmt.Errorf("only DRAFT offers can be deleted, got %q — check rollout play product offer get", offer.State)
	}
	switch offer.Kind {
	case "pre_order", "discounted", "game_reward":
		return nil
	default:
		return fmt.Errorf("unsupported draft offer kind %q — check Play Console", offer.Kind)
	}
}

func runDeleteProductOffer(ctx context.Context, c *Client, args DeleteProductOfferArgs) (WriteResult, error) {
	const tool = "delete_product_offer"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	intent := productOfferIntent{ProductID: args.ProductID, PurchaseOptionID: args.PurchaseOptionID, OfferID: args.OfferID}
	snap, err := intent.snapshot(ctx, c, pkg, "delete")
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", intent.path(pkg), err))
	}
	intent.Digest = snap.Digest
	var summary strings.Builder
	fmt.Fprintf(&summary, "Permanently delete DRAFT %s offer %s\nThis deletion is irreversible. The product, %s purchase option and sibling offers remain unchanged. No orders will be cancelled.\n", snap.Offer.Kind, intent.path(pkg), snap.ParentState)
	snap.appendTerms(&summary)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchDeleteProductOffer, Summary: summary.String(), RequiresDouble: true, Payload: intent})
}

func (c *Client) applyDeleteProductOffer(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent productOfferIntent
	if err := json.Unmarshal(p.Payload, &intent); err != nil {
		return nil, fmt.Errorf("decode staged product offer deletion: %w", err)
	}
	if p.Tool != "delete_product_offer" || !p.DoubleConfirmed {
		return nil, fmt.Errorf("deletion requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := intent.path(p.PackageName)
	snap, err := intent.snapshot(ctx, c, p.PackageName, "delete")
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if snap.Digest != intent.Digest {
		return nil, fmt.Errorf("offer or purchase option changed for %s — run a fresh preview", path)
	}
	// The batch endpoint accepts wildcards and multiple targets. Use the same
	// exact parent and single request as the final batchGet.
	parent := intent.parent(p.PackageName)
	return c.submitOptionBatchDelete(ctx, path, parent.path(), parent.singleOfferRequest(intent.OfferID))
}

// Both batchDelete operations return an empty acknowledgement. Never
// replay the request, including through a redirect.
func (c *Client) submitOptionBatchDelete(ctx context.Context, path, collection string, body any) (*applyOutcome, error) {
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	_, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+collection+":batchDelete", http.MethodPost, nil, body, fetchOptions{
		client: &client, accept: "application/json", policy: retryNever, expectEmptyDelete: true,
	})
	if err != nil {
		return nil, fmt.Errorf("delete %s — verify the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: "Submitted deletion of " + path + " directly to Play. Changes can take a few hours to propagate."}, nil
}

func init() {
	var args DeleteProductOfferArgs
	cmd := &cobra.Command{
		Use: "delete", Short: "Permanently delete a draft one-time product offer (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("delete_product_offer"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runDeleteProductOffer) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "parent purchase option ID")
	cmd.Flags().StringVar(&args.OfferID, "offer", "", "draft offer ID")
	addConfirmFlag(cmd, &args.Confirm)
	productOfferCmd.AddCommand(cmd)
}
