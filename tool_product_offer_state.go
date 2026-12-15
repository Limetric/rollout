package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type SetProductOfferStateArgs struct {
	PackageName      string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID        string `json:"product_id,omitempty" jsonschema:"required for preview: one-time product ID"`
	PurchaseOptionID string `json:"purchase_option_id,omitempty" jsonschema:"required for preview: parent purchase option ID"`
	OfferID          string `json:"offer_id,omitempty" jsonschema:"required for preview: one-time product offer ID"`
	State            string `json:"state,omitempty" jsonschema:"required for preview: active or inactive; pre-orders only support activation"`
	Confirm          string `json:"confirm,omitempty" jsonschema:"single-use token from the preview"`
}

type productOfferStateIntent struct {
	productOfferIntent
	State string
}

func checkProductOfferTransition(offer ProductOffer, action string) error {
	switch offer.Kind {
	case "pre_order":
		if action != "activate" {
			return fmt.Errorf("a pre-order cannot be deactivated — review the separate product offer cancel command")
		}
		if offer.State == "DRAFT" {
			return nil
		}
	case "discounted", "game_reward":
		if action == "activate" && (offer.State == "DRAFT" || offer.State == "INACTIVE") || action == "deactivate" && offer.State == "ACTIVE" {
			return nil
		}
	}
	return fmt.Errorf("cannot %s %s offer %s in state %q — check rollout play product offer get", action, offer.Kind, offer.OfferID, offer.State)
}

// Show each regional override alongside its base price without duplicating
// the full resources or including unrelated regions and sibling offers.
func (s productOfferSnapshot) statePreview(path, state string) string {
	var summary strings.Builder
	o := s.Offer
	fmt.Fprintf(&summary, "%s %s offer %s\nOffer state: %s → %s. Parent purchase option: %s (unchanged).\n", verbFor(state), o.Kind, path, o.State, apiStateFor(state), s.ParentState)
	if state == stateActive {
		summary.WriteString("Customer availability depends on the active parent, schedule, regional availability and eligibility.\n")
	} else {
		summary.WriteString("Stop offering this promotion for new purchases. Existing purchases remain unchanged.\n")
	}
	fmt.Fprintf(&summary, "Schedule: start %s, end %s", orNone(o.StartTime), orNone(o.EndTime))
	if o.Kind == "pre_order" {
		fmt.Fprintf(&summary, ", release %s, price behavior %s", o.ReleaseTime, o.PriceChangeBehavior)
	}
	if o.Kind == "discounted" || o.Kind == "game_reward" {
		if o.RedemptionLimit == "" || o.RedemptionLimit == "0" {
			summary.WriteString(", redemptions: unlimited")
		} else {
			fmt.Fprintf(&summary, ", redemption limit %s", o.RedemptionLimit)
		}
	}
	summary.WriteString("\nRegion: purchase option price and availability → offer terms")
	for _, r := range s.Regions {
		fmt.Fprintf(&summary, "\n%s: %s %s → %s %s", r.Code, r.Price.String(), r.ParentAvailability, r.Override, r.Availability)
	}
	return summary.String()
}

func runSetProductOfferState(ctx context.Context, c *Client, args SetProductOfferStateArgs) (WriteResult, error) {
	const tool = "set_product_offer_state"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	state, err := normalizeSubscriptionState(args.State)
	if err != nil {
		return WriteResult{}, err
	}
	intent := productOfferStateIntent{productOfferIntent: productOfferIntent{ProductID: args.ProductID, PurchaseOptionID: args.PurchaseOptionID, OfferID: args.OfferID}, State: state}
	snap, err := intent.snapshot(ctx, c, pkg, verbPathFor(state))
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", intent.path(pkg), err))
	}
	intent.Digest = snap.Digest
	summary := snap.statePreview(intent.path(pkg), state)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchProductOfferState, Summary: summary, Payload: intent})
}

func (c *Client) applyProductOfferState(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent productOfferStateIntent
	if err := json.Unmarshal(p.Payload, &intent); err != nil {
		return nil, fmt.Errorf("decode staged offer state: %w", err)
	}
	if p.Tool != "set_product_offer_state" || (intent.State != stateActive && intent.State != stateInactive) {
		return nil, fmt.Errorf("invalid staged offer action — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := intent.path(p.PackageName)
	action := verbPathFor(intent.State)
	snap, err := intent.snapshot(ctx, c, p.PackageName, action)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if snap.Digest != intent.Digest {
		return nil, fmt.Errorf("offer or purchase option changed for %s — run a fresh preview", path)
	}
	result, err := intent.submit(ctx, c, p.PackageName, action)
	if err != nil {
		return nil, err
	}
	want := apiStateFor(intent.State)
	if result.OfferID != intent.OfferID || result.Kind != snap.Offer.Kind || result.State != want || result.RegionCount != snap.Offer.RegionCount {
		return nil, fmt.Errorf("response did not confirm %s for %s — check Play Console before retrying", want, path)
	}
	if result.Kind == "pre_order" {
		release, err := time.Parse(time.RFC3339Nano, result.ReleaseTime)
		if err != nil || !release.Equal(snap.Release) {
			return nil, fmt.Errorf("unexpected release time for %s — verify the outcome in Play Console", path)
		}
	}
	return &applyOutcome{Detail: fmt.Sprintf("Play returned %s for %s. Changes can take a few hours to propagate.", want, path)}, nil
}

func init() {
	var args SetProductOfferStateArgs
	cmd := &cobra.Command{
		Use: "set-state", Short: "Activate or deactivate one promotion without changing the purchase option",
		Args: cobra.NoArgs, Annotations: mcpTool("set_product_offer_state"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runSetProductOfferState) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "parent purchase option ID")
	cmd.Flags().StringVar(&args.OfferID, "offer", "", "offer ID")
	cmd.Flags().StringVar(&args.State, "state", "", "active or inactive")
	addConfirmFlag(cmd, &args.Confirm)
	productOfferCmd.AddCommand(cmd)
}
