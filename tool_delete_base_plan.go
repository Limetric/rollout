package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

type DeleteBasePlanArgs struct {
	PackageName string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID   string `json:"product_id,omitempty" jsonschema:"required for preview: subscription product ID"`
	BasePlanID  string `json:"base_plan_id,omitempty" jsonschema:"required for preview: draft base plan ID"`
	Confirm     string `json:"confirm,omitempty" jsonschema:"single-use token, permanent deletion requires two confirmations"`
}

type deleteBasePlanIntent struct {
	ProductID, BasePlanID string
	Digest                [sha256.Size]byte
}

func (i deleteBasePlanIntent) path(pkg string) string {
	return fmt.Sprintf("applications/%s/subscriptions/%s/basePlans/%s", pkg, i.ProductID, i.BasePlanID)
}

func validateDeletionPlan(plan map[string]any, detail BasePlan) error {
	types := 0
	for _, key := range []string{"autoRenewingBasePlanType", "prepaidBasePlanType", "installmentsBasePlanType"} {
		if plan[key] != nil {
			types++
		}
	}

	if types != 1 || detail.BillingPeriod == "" {
		return fmt.Errorf("missing or ambiguous plan type or billing period — check Play Console")
	}
	return nil
}

func appendBasePlanPrices(b *strings.Builder, plan map[string]any, coverageOnly bool) error {
	var pricing struct {
		Regions []struct {
			Code      string         `json:"regionCode"`
			Available bool           `json:"newSubscriberAvailability"`
			Price     *regionalMoney `json:"price"`
		} `json:"regionalConfigs"`
		Other *struct {
			USD       regionalMoney `json:"usdPrice"`
			EUR       regionalMoney `json:"eurPrice"`
			Available bool          `json:"newSubscriberAvailability"`
		} `json:"otherRegionsConfig"`
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("encode plan: %w", err)
	}
	if err := json.Unmarshal(raw, &pricing); err != nil {
		return fmt.Errorf("decode base plan prices: %w", err)
	}
	if len(pricing.Regions) == 0 {
		return fmt.Errorf("missing regional configs — check the base plan in Play Console")
	}
	var available, unavailable []string
	seen := map[string]bool{}
	for _, r := range pricing.Regions {
		if !priceRegionPattern.MatchString(r.Code) || seen[r.Code] || !validQuoteMoney(r.Price, "", false) || (r.Available && r.Price == nil) {
			return fmt.Errorf("invalid or duplicate regional price for %q — check Play Console", r.Code)
		}
		seen[r.Code] = true
		if coverageOnly {
			if r.Available {
				available = append(available, r.Code)
			} else {
				unavailable = append(unavailable, r.Code)
			}
			continue
		}
		price := "no price set"
		if r.Price != nil {
			price = r.Price.String()
		}
		fmt.Fprintf(b, "\n%s: %s, new subscribers: %t", r.Code, price, r.Available)
	}
	if coverageOnly {
		fmt.Fprintf(b, "\nAvailable: %s. Unavailable: %s.", orNone(strings.Join(available, ",")), orNone(strings.Join(unavailable, ",")))
	}
	if f := pricing.Other; f != nil {
		if !validQuoteMoney(&f.USD, "USD", false) || !validQuoteMoney(&f.EUR, "EUR", false) {
			return fmt.Errorf("incomplete new region pricing — check Play Console")
		}
		fmt.Fprintf(b, "\nNew regions: %s / %s, new subscribers: %t", f.USD.String(), f.EUR.String(), f.Available)
	}
	return nil
}

// Keep blocker identities visible even on hosts that truncate large errors.
// The subscription read provides complete phase details for larger inventories.
func subscriptionOfferBlockers(pkg, productID string, plans map[string]bool, offers []SubscriptionOffer) error {
	var ids, terms strings.Builder
	const maxDetails = 9000
	size := 0
	seen := map[string]bool{}
	for _, o := range offers {
		key := o.BasePlanID + "/" + o.OfferID
		var details struct {
			Phases []struct {
				Duration        string
				RecurrenceCount int
			}
			PackageName string `json:"packageName"`
		}
		if json.Unmarshal(o.Raw, &details) != nil || details.PackageName != pkg ||
			o.ProductID != productID || !plans[o.BasePlanID] ||
			!subscriptionChildID.MatchString(o.OfferID) || o.State == "" ||
			seen[key] {
			return fmt.Errorf("missing, duplicate or mismatched offer identity — check rollout play subscription get")
		}
		seen[key] = true
		fmt.Fprintf(&ids, "\n%s (%s)", key, o.State)
		for _, phase := range details.Phases {
			fmt.Fprintf(&ids, " %dx%s", phase.RecurrenceCount, phase.Duration)
		}
		fmt.Fprintf(&ids, " [%d/%d]", o.AvailableRegions, o.RegionCount)
		size += len(o.Raw) + 1
		if size <= maxDetails {
			fmt.Fprintf(&terms, "\n%s", o.Raw)
		}
	}
	if ids.Len()+size > maxDetails {
		terms.Reset()
	}
	return fmt.Errorf("dependent offers block deletion [available/total regions]. Review terms with rollout play subscription get (play_subscription) and remove eligible drafts separately with rollout play subscription offer delete. No cascade or force is supported.%s%s", ids.String(), terms.String())
}

func (i deleteBasePlanIntent) snapshot(ctx context.Context, c *Client, pkg string) ([]byte, string, error) {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) || !subscriptionChildID.MatchString(i.BasePlanID) {
		return nil, "", fmt.Errorf("invalid package_name, product_id or base_plan_id — pass --id and --base-plan from rollout play subscriptions")
	}
	sub, err := c.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return nil, "", fmt.Errorf("read subscription — check permissions in Play Console: %w", err)
	}
	if sub.PackageName != pkg || sub.ProductID != i.ProductID || sub.Archived {
		return nil, "", fmt.Errorf("expected a matching unarchived subscription — check Play Console")
	}
	raw, _ := decodeRow(sub.Raw)
	fields, _ := raw.(map[string]any)
	plans, _ := fields["basePlans"].([]any)
	var plan map[string]any
	for _, entry := range plans {
		candidate, _ := entry.(map[string]any)
		if candidate["basePlanId"] == i.BasePlanID {
			if plan != nil {
				return nil, "", fmt.Errorf("duplicate base plan — check Play Console")
			}
			plan = candidate
		}
	}
	if plan == nil || plan["state"] != "DRAFT" {
		return nil, "", fmt.Errorf("only existing DRAFT base plans can be deleted, got %v — check rollout play subscription get", plan["state"])
	}
	detail, err := findBasePlan(sub, i.BasePlanID)
	if err != nil {
		return nil, "", err
	}
	if err := validateDeletionPlan(plan, detail); err != nil {
		return nil, "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Permanently delete DRAFT %s base plan %s\nThis deletion is irreversible. The subscription and sibling plans remain unchanged.\nTerms: %s", detail.Kind, i.path(pkg), deletionSettings(plan, "basePlanId", "state", "regionalConfigs", "otherRegionsConfig"))
	if err := appendBasePlanPrices(&b, plan, false); err != nil {
		return nil, "", err
	}
	offers, err := c.listBasePlanOffers(ctx, pkg, i.ProductID, i.BasePlanID)
	if err != nil {
		return nil, "", fmt.Errorf("verify dependent offers: %w", err)
	}
	if len(offers) > 0 {
		return nil, "", subscriptionOfferBlockers(pkg, i.ProductID, map[string]bool{i.BasePlanID: true}, offers)
	}
	b.WriteString("\nNo dependent offers. Pause external edits until deletion completes.")
	// The DELETE targets only this plan. Keep unmodeled settings and exact
	// prices, while allowing unrelated listing and sibling edits.
	data, err := json.Marshal([]any{plan, fields["regionsVersion"]})
	if err != nil {
		return nil, "", fmt.Errorf("encode base plan snapshot: %w", err)
	}
	return data, b.String(), nil
}

func runDeleteBasePlan(ctx context.Context, c *Client, args DeleteBasePlanArgs) (WriteResult, error) {
	const tool = "delete_base_plan"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	i := deleteBasePlanIntent{ProductID: args.ProductID, BasePlanID: args.BasePlanID}
	data, summary, err := i.snapshot(ctx, c, pkg)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	i.Digest = sha256.Sum256(data)
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchDeleteBasePlan, Summary: summary, RequiresDouble: true, Payload: i})
}

func (c *Client) applyDeleteBasePlan(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i deleteBasePlanIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode staged base plan deletion: %w", err)
	}
	if p.Tool != "delete_base_plan" || !p.DoubleConfirmed {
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
		return nil, fmt.Errorf("base plan changed for %s — run a fresh preview", path)
	}
	return c.deleteSubscriptionResource(ctx, path)
}

func init() {
	var args DeleteBasePlanArgs
	cmd := &cobra.Command{
		Use: "delete", Short: "Permanently delete one draft base plan (two confirmations)",
		Args: cobra.NoArgs, Annotations: mcpTool("delete_base_plan"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runDeleteBasePlan) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "subscription product ID")
	cmd.Flags().StringVar(&args.BasePlanID, "base-plan", "", "draft base plan ID")
	addConfirmFlag(cmd, &args.Confirm)
	basePlanCmd.AddCommand(cmd)
}
