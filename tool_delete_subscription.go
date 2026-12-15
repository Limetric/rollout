package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

type DeleteSubscriptionArgs struct {
	PackageName string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID   string `json:"product_id,omitempty" jsonschema:"required for preview: subscription product ID"`
	Confirm     string `json:"confirm,omitempty" jsonschema:"single-use token, permanent deletion requires two confirmations"`
}

type deleteSubscriptionIntent struct {
	ProductID string
	Digest    [sha256.Size]byte
}

func (i deleteSubscriptionIntent) path(pkg string) string {
	return fmt.Sprintf("applications/%s/subscriptions/%s", pkg, i.ProductID)
}

func (i deleteSubscriptionIntent) snapshot(ctx context.Context, c *Client, pkg string) ([]byte, string, error) {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) {
		return nil, "", fmt.Errorf("invalid package_name or product_id — pass --package and --id from rollout play subscriptions")
	}
	sub, err := c.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return nil, "", fmt.Errorf("read subscription — check permissions in Play Console: %w", err)
	}
	if sub.PackageName != pkg || sub.ProductID != i.ProductID || sub.Archived || len(sub.Listings) == 0 {
		return nil, "", fmt.Errorf("expected a matching unarchived subscription with listings — check Play Console")
	}
	locales := map[string]bool{}
	for _, l := range sub.Listings {
		if l.LanguageCode == "" || l.Title == "" || locales[l.LanguageCode] {
			return nil, "", fmt.Errorf("incomplete or duplicate listing — check Play Console")
		}
		locales[l.LanguageCode] = true
	}
	raw, _ := decodeRow(sub.Raw)
	fields, _ := raw.(map[string]any)
	plans, _ := fields["basePlans"].([]any)
	// Play may omit an empty repeated field, but an explicit null is ambiguous.
	if v, present := fields["basePlans"]; (present && v == nil) || len(plans) != len(sub.BasePlans) {
		return nil, "", fmt.Errorf("incomplete base plan inventory — check Play Console")
	}
	if len(plans) > 0 {
		if err := checkBlockedOperation("delete_base_plan", loadSafetyConfig()); err != nil {
			return nil, "", err
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Permanently delete subscription %s and all %d base plans. This is irreversible. The product ID cannot be reused. Play requires that no base plan was ever published.\nListings and settings: %s", i.path(pkg), len(plans), deletionSettings(fields, "packageName", "productId", "basePlans"))
	// Keep the plan inventory readable on MCP hosts even when several
	// plans each have hundreds of regions. The digest still pins every price.
	regions := 0
	for _, plan := range sub.BasePlans {
		regions += plan.RegionCount
	}
	coverageOnly := regions > 200
	if coverageOnly {
		b.WriteString("\nRegional coverage shown below. Review individual prices with rollout play subscription get (play_subscription).")
	}
	ids := map[string]bool{}
	for n, detail := range sub.BasePlans {
		id := detail.BasePlanID
		if !subscriptionChildID.MatchString(id) || ids[id] {
			return nil, "", fmt.Errorf("invalid or duplicate base plan %q — check Play Console", id)
		}
		ids[id] = true
		if detail.State != "DRAFT" {
			return nil, "", fmt.Errorf("base plan %s has state %q — only DRAFT plans qualify and previously published subscriptions cannot be deleted", id, detail.State)
		}
		plan, _ := plans[n].(map[string]any)
		if err := validateDeletionPlan(plan, detail); err != nil {
			return nil, "", fmt.Errorf("base plan %s: %w", id, err)
		}
		fmt.Fprintf(&b, "\nDRAFT %s (%d/%d regions available): %s", id, detail.AvailableRegions, detail.RegionCount, deletionSettings(plan, "basePlanId", "state", "regionalConfigs", "otherRegionsConfig"))
		if err := appendBasePlanPrices(&b, plan, coverageOnly); err != nil {
			return nil, "", fmt.Errorf("base plan %s: %w", id, err)
		}
	}
	// Walk the whole subscription even when Play returned no plans. Attaching
	// offers to known plans first would silently drop an orphan during a race.
	offers, err := c.listBasePlanOffers(ctx, pkg, i.ProductID, wildcardID)
	if err != nil {
		return nil, "", fmt.Errorf("verify dependent offers: %w", err)
	}
	if len(offers) > 0 {
		return nil, "", subscriptionOfferBlockers(pkg, i.ProductID, ids, offers)
	}
	b.WriteString("\nNo dependent offers. Pause external edits until deletion completes.")
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, "", fmt.Errorf("encode subscription snapshot: %w", err)
	}
	return data, b.String(), nil
}

func runDeleteSubscription(ctx context.Context, c *Client, args DeleteSubscriptionArgs) (WriteResult, error) {
	const tool = "delete_subscription"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	i := deleteSubscriptionIntent{ProductID: args.ProductID}
	data, summary, err := i.snapshot(ctx, c, pkg)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	i.Digest = sha256.Sum256(data)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchDeleteSubscription, Summary: summary, RequiresDouble: true, Payload: i})
}

func (c *Client) applyDeleteSubscription(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i deleteSubscriptionIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged subscription deletion: %w", err)
	}
	if p.Tool != "delete_subscription" || !p.DoubleConfirmed {
		return nil, fmt.Errorf("deletion requires two confirmations — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "subscription", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(p.PackageName)
	data, _, err := i.snapshot(ctx, c, p.PackageName)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if sha256.Sum256(data) != i.Digest {
		return nil, fmt.Errorf("subscription changed for %s — run a fresh preview", path)
	}
	out, err := c.deleteSubscriptionResource(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("verify that no base plan was ever published: %w", err)
	}
	return out, nil
}

func init() {
	var args DeleteSubscriptionArgs
	cmd := &cobra.Command{
		Use: "delete", Short: "Permanently delete a subscription and its draft plans (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("delete_subscription"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runDeleteSubscription) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "subscription product ID")
	addConfirmFlag(cmd, &args.Confirm)
	subscriptionCmd.AddCommand(cmd)
}
