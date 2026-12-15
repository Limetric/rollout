package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"

	"github.com/spf13/cobra"
)

type DeleteSubscriptionOfferArgs struct {
	PackageName string `json:"package_name,omitempty" jsonschema:"the Android package name; omit to use the configured default app"`
	ProductID   string `json:"product_id,omitempty" jsonschema:"required for preview: subscription product ID"`
	BasePlanID  string `json:"base_plan_id,omitempty" jsonschema:"required for preview: parent base plan ID"`
	OfferID     string `json:"offer_id,omitempty" jsonschema:"required for preview: draft offer ID"`
	Confirm     string `json:"confirm,omitempty" jsonschema:"confirm the preview, then supply the new token to delete"`
}

type deleteSubscriptionOfferIntent struct {
	ProductID, BasePlanID, OfferID string
	Digest                         [sha256.Size]byte
}

var subscriptionProductID = regexp.MustCompile(`^[a-z0-9][a-z0-9_.]{0,39}$`)
var subscriptionChildID = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func (i deleteSubscriptionOfferIntent) validate(pkg string) error {
	switch {
	case !playPackagePattern.MatchString(pkg):
		return fmt.Errorf("invalid package_name — pass --package com.example.app")
	case !subscriptionProductID.MatchString(i.ProductID):
		return fmt.Errorf("invalid product_id — pass --id from rollout play subscriptions")
	case !subscriptionChildID.MatchString(i.BasePlanID):
		return fmt.Errorf("invalid base_plan_id — pass --base-plan from rollout play subscription get")
	case !subscriptionChildID.MatchString(i.OfferID):
		return fmt.Errorf("invalid offer_id — pass --offer from rollout play subscription get")
	}
	return nil
}

func (i deleteSubscriptionOfferIntent) path(pkg string) string {
	return fmt.Sprintf("applications/%s/subscriptions/%s/basePlans/%s/offers/%s", pkg, i.ProductID, i.BasePlanID, i.OfferID)
}

// Compare the entire resource, including fields this version doesn't model.
// Object key ordering is immaterial. Phase order and exact numbers matter.
func (i deleteSubscriptionOfferIntent) snapshot(ctx context.Context, c *Client, pkg string) ([]byte, error) {
	if err := i.validate(pkg); err != nil {
		return nil, err
	}
	offer, err := c.getSubscriptionOffer(ctx, pkg, i.ProductID, i.BasePlanID, i.OfferID)
	if err != nil {
		return nil, fmt.Errorf("read %s — check the offer and permissions in Play Console: %w", i.path(pkg), err)
	}
	value, ok := decodeRow(offer.Raw)
	fields, isObject := value.(map[string]any)
	if !ok || !isObject || fields["packageName"] != pkg || fields["productId"] != i.ProductID || fields["basePlanId"] != i.BasePlanID || fields["offerId"] != i.OfferID {
		return nil, fmt.Errorf("missing or mismatched offer identity for %s — check rollout play subscription get", i.path(pkg))
	}
	if fields["state"] != "DRAFT" {
		return nil, fmt.Errorf("only DRAFT offers can be deleted — %s has state %q", i.path(pkg), offer.State)
	}
	var discounts discountRegions
	if !discounts.collect(fields) {
		return nil, fmt.Errorf("incomplete phases or regional terms for %s — verify the offer in Play Console", i.path(pkg))
	}
	if len(discounts.regions) == 0 && !discounts.other {
		return json.Marshal(fields)
	}
	basis, err := discounts.prices(ctx, c, pkg, i.ProductID, i.BasePlanID)
	if err != nil {
		return nil, fmt.Errorf("verify base-plan prices for %s — check the subscription in Play Console: %w", i.path(pkg), err)
	}
	return json.Marshal(map[string]any{"offer": fields, "basePlanDiscountBasis": basis})
}

type discountRegions struct {
	regions map[string]bool
	other   bool
}

type discountBasis struct {
	BillingPeriod string                   `json:"billingPeriodDuration"`
	Prices        map[string]regionalMoney `json:"regionalPrices,omitempty"`
	Other         *discountOtherPrices     `json:"otherRegionsConfig,omitempty"`
}

type discountOtherPrices struct {
	USD regionalMoney `json:"usdPrice"`
	EUR regionalMoney `json:"eurPrice"`
}

// Play prorates both kinds of discount against the parent plan. Capture only
// the prices used by a phase, so unrelated price edits don't invalidate it.
func (d discountRegions) prices(ctx context.Context, c *Client, pkg, product, id string) (discountBasis, error) {
	var sub struct {
		PackageName string `json:"packageName"`
		ProductID   string `json:"productId"`
		Plans       []struct {
			apiBasePlan
			Regions []struct {
				Code  string        `json:"regionCode"`
				Price regionalMoney `json:"price"`
			} `json:"regionalConfigs"`
			Other *discountOtherPrices `json:"otherRegionsConfig"`
		} `json:"basePlans"`
	}
	var basis discountBasis
	if err := c.do(ctx, http.MethodGet, "applications/"+pkg+"/subscriptions/"+product, nil, nil, &sub); err != nil {
		return basis, err
	}
	if sub.PackageName != pkg || sub.ProductID != product {
		return basis, fmt.Errorf("mismatched subscription identity")
	}
	for _, plan := range sub.Plans {
		if plan.BasePlanID != id {
			continue
		}
		if basis.BillingPeriod != "" {
			return basis, fmt.Errorf("duplicate base plan %s", id)
		}
		basis.BillingPeriod = normalizeBasePlan(plan.apiBasePlan).BillingPeriod
		if basis.BillingPeriod == "" {
			return basis, fmt.Errorf("missing billing period for %s", id)
		}
		basis.Prices = make(map[string]regionalMoney)
		for _, region := range plan.Regions {
			if !d.regions[region.Code] {
				continue
			}
			if _, exists := basis.Prices[region.Code]; exists || !validQuoteMoney(&region.Price, "", false) {
				return basis, fmt.Errorf("invalid or duplicate price for %s", region.Code)
			}
			basis.Prices[region.Code] = region.Price
		}
		for code := range d.regions {
			if _, ok := basis.Prices[code]; !ok {
				return basis, fmt.Errorf("missing base price for %s", code)
			}
		}
		if d.other {
			if plan.Other == nil || !validQuoteMoney(&plan.Other.USD, "USD", false) || !validQuoteMoney(&plan.Other.EUR, "EUR", false) {
				return basis, fmt.Errorf("missing or invalid USD/EUR prices for new regions")
			}
			basis.Other = plan.Other
		}
	}
	if basis.BillingPeriod == "" {
		return basis, fmt.Errorf("missing base plan %s", id)
	}
	return basis, nil
}

// Each offer phase must describe the price in every configured region.
// Refuse a partial read even if the same fields are missing on both GETs.
func (d *discountRegions) collect(fields map[string]any) bool {
	d.regions = make(map[string]bool)
	regions, _ := fields["regionalConfigs"].([]any)
	phases, _ := fields["phases"].([]any)
	if len(regions) == 0 || len(phases) < 1 || len(phases) > 2 {
		return false
	}
	required := make(map[string]bool)
	for _, entry := range regions {
		region, _ := entry.(map[string]any)
		code, _ := region["regionCode"].(string)
		if code == "" || required[code] {
			return false
		}
		required[code] = true
	}
	for _, entry := range phases {
		phase, _ := entry.(map[string]any)
		duration, _ := phase["duration"].(string)
		count, _ := phase["recurrenceCount"].(json.Number)
		repeats, err := count.Int64()
		other, _ := phase["otherRegionsConfig"].(map[string]any)
		if other["relativeDiscount"] != nil || other["absoluteDiscounts"] != nil {
			d.other = true
		}
		configs, _ := phase["regionalConfigs"].([]any)
		if duration == "" || err != nil || repeats < 1 || len(configs) != len(required) {
			return false
		}
		seen := make(map[string]bool)
		for _, item := range configs {
			config, _ := item.(map[string]any)
			code, _ := config["regionCode"].(string)
			if !required[code] || seen[code] || (config["price"] == nil && config["free"] == nil && config["relativeDiscount"] == nil && config["absoluteDiscount"] == nil) {
				return false
			}
			if config["relativeDiscount"] != nil || config["absoluteDiscount"] != nil {
				d.regions[code] = true
			}
			seen[code] = true
		}
	}
	return true
}

func runDeleteSubscriptionOffer(ctx context.Context, c *Client, args DeleteSubscriptionOfferArgs) (WriteResult, error) {
	const tool = "delete_subscription_offer"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	intent := deleteSubscriptionOfferIntent{ProductID: args.ProductID, BasePlanID: args.BasePlanID, OfferID: args.OfferID}
	snapshot, err := intent.snapshot(ctx, c, pkg)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	intent.Digest = sha256.Sum256(snapshot)
	summary := fmt.Sprintf("Permanently delete DRAFT subscription offer %s\nThis deletion is irreversible. The subscription, base plan and sibling offers remain unchanged.\nOffer terms: %s", intent.path(pkg), snapshot)
	return previewPlayWrite(stagePlayWriteRequest{
		Tool: tool, PackageName: pkg, Dispatch: dispatchDeleteSubscriptionOffer,
		RequiresDouble: true, Summary: summary, Payload: intent,
	})
}

func (c *Client) applyDeleteSubscriptionOffer(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var intent deleteSubscriptionOfferIntent
	if err := json.Unmarshal(p.Payload, &intent); err != nil {
		return nil, fmt.Errorf("decode staged subscription offer deletion: %w", err)
	}
	if !p.DoubleConfirmed || p.Tool != "delete_subscription_offer" {
		return nil, fmt.Errorf("deletion requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "subscription", p.PackageName, intent.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	snapshot, err := intent.snapshot(ctx, c, p.PackageName)
	if err != nil {
		return nil, fmt.Errorf("cannot recheck draft — run a fresh preview: %w", err)
	}
	path := intent.path(p.PackageName)
	if sha256.Sum256(snapshot) != intent.Digest {
		return nil, fmt.Errorf("offer %s changed — run a fresh preview", path)
	}
	return c.deleteSubscriptionResource(ctx, path)
}

func (c *Client) deleteSubscriptionResource(ctx context.Context, path string) (*applyOutcome, error) {
	// A redirect could replay the deletion or turn it into an unrelated GET.
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	_, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+path, http.MethodDelete, nil, nil, fetchOptions{
		client: &client, accept: "application/json", policy: retryNever, expectEmptyDelete: true,
	})
	if err != nil {
		return nil, fmt.Errorf("delete %s — check the target, dependent offers and permissions in Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: "Submitted deletion of " + path + " directly to Play. Changes can take a few hours to propagate."}, nil
}

func init() {
	var args DeleteSubscriptionOfferArgs
	cmd := &cobra.Command{
		Use: "delete", Short: "Permanently delete a draft subscription offer (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("delete_subscription_offer"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runDeleteSubscriptionOffer) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "subscription product ID")
	cmd.Flags().StringVar(&args.BasePlanID, "base-plan", "", "parent base plan ID")
	cmd.Flags().StringVar(&args.OfferID, "offer", "", "draft offer ID")
	addConfirmFlag(cmd, &args.Confirm)
	offerCmd.AddCommand(cmd)
}
