package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

type BasePlanArgs struct {
	PackageName    string           `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID      string           `json:"product_id,omitempty" jsonschema:"subscription product ID"`
	BasePlanID     string           `json:"base_plan_id,omitempty" jsonschema:"base plan ID"`
	RegionsVersion string           `json:"regions_version,omitempty" jsonschema:"optional YYYY/MM override for older catalogues"`
	Changes        *basePlanChanges `json:"changes,omitempty" jsonschema:"Play base plan fields, including regional prices only on create"`
	Confirm        string           `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type basePlanIntent struct {
	ProductID, BasePlanID, Version, Override string
	Changes                                  basePlanChanges
	Before                                   map[string]string
}

const autoPlanKey = "autoRenewingBasePlanType"

var planTypeKeys = []string{autoPlanKey, "prepaidBasePlanType", "installmentsBasePlanType"}

func (i basePlanIntent) path(pkg string) string {
	return "applications/" + pkg + "/subscriptions/" + i.ProductID
}
func (i basePlanIntent) target(pkg string) string { return i.path(pkg) + "/basePlans/" + i.BasePlanID }

func planRows(pkg, id string, raw []byte) ([]any, map[string]map[string]any, error) {
	doc, err := catalogueDocument(pkg, id, raw)
	if err != nil {
		return nil, nil, err
	}
	return subscriptionPlanRows(doc)
}

func subscriptionPlanRows(doc map[string]any) ([]any, map[string]map[string]any, error) {
	if plans, ok := doc["basePlans"]; ok && plans == nil {
		return nil, nil, fmt.Errorf("invalid base plans")
	}
	if archived, ok := doc["archived"]; ok && archived != false {
		return nil, nil, fmt.Errorf("expected an unarchived subscription")
	}
	rows, index, err := indexCatalogueRows(doc["basePlans"], "basePlanId")
	if err != nil {
		return nil, nil, err
	}
	// A subscription awaiting its first plan may omit the repeated field.
	// Require its listings so an identity-only response cannot erase siblings.
	if len(rows) == 0 {
		listings, _, err := indexCatalogueRows(doc["listings"], "languageCode")
		if err != nil || len(listings) == 0 {
			return nil, nil, fmt.Errorf("incomplete subscription — check the listings in Play Console")
		}
	}
	for key, row := range index {
		if !subscriptionChildID.MatchString(key) || row["basePlanId"] != key {
			return nil, nil, fmt.Errorf("invalid base plan ID %q", key)
		}
		switch row["state"] {
		case "ACTIVE", "INACTIVE", "DRAFT":
		default:
			return nil, nil, fmt.Errorf("missing or invalid state for %s", key)
		}
		count := 0
		for _, kind := range planTypeKeys {
			if value, ok := row[kind]; ok {
				fields, _ := value.(map[string]any)
				if period, _ := fields["billingPeriodDuration"].(string); period == "" {
					return nil, nil, fmt.Errorf("missing billing period for %s", key)
				}
				count++
			}
		}
		if count != 1 {
			return nil, nil, fmt.Errorf("invalid plan type for %s", key)
		}
	}
	return rows, index, nil
}

func (i *basePlanIntent) checkVersion(ctx context.Context, c *Client, pkg string, create, confirm bool) error {
	var regions []planRegionChange
	if create {
		regions = i.Changes.Regions
	}
	version, err := c.planRegionsVersion(ctx, pkg, i.Override, regions)
	if err != nil {
		return err
	}
	if confirm && version != i.Version {
		return fmt.Errorf("regions version changed — run a fresh preview")
	}
	i.Version = version
	return nil
}

func (i *basePlanIntent) merge(ctx context.Context, c *Client, pkg string, create, confirm bool) (map[string]any, []string, error) {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) || !subscriptionChildID.MatchString(i.BasePlanID) || i.Override != "" && !regionsVersionPattern.MatchString(i.Override) {
		return nil, nil, fmt.Errorf("check package, product and base plan IDs and use YYYY/MM for regions_version")
	}
	if err := i.Changes.validate(create); err != nil {
		return nil, nil, err
	}
	if create {
		r := planRegionsIntent{ProductID: i.ProductID, BasePlanID: i.BasePlanID, Override: i.Override, Changes: planRegionChanges{Regions: i.Changes.Regions, Defaults: i.Changes.Defaults}}
		if err := r.validate(pkg); err != nil {
			return nil, nil, err
		}
	}
	sub, err := c.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return nil, nil, err
	}
	rows, index, err := planRows(pkg, i.ProductID, sub.Raw)
	if err != nil {
		return nil, nil, err
	}
	plan := index[i.BasePlanID]
	data, _ := decodeRow(jsonRow(i.Changes))
	fields := data.(map[string]any)
	delete(fields, "clearTransitionTarget")
	d := catalogueDiff{before: map[string]string{}}
	if create {
		if plan != nil {
			return nil, nil, fmt.Errorf("base plan already exists — use update")
		}
		plan = fields
		plan["basePlanId"] = i.BasePlanID
		rows = append(rows, plan)
		d.lines = append(d.lines, "Create DRAFT base plan without activation: "+string(jsonRow(plan)))
	} else {
		if plan == nil {
			return nil, nil, fmt.Errorf("base plan does not exist — use create")
		}
		d.before["state"] = plan["state"].(string)
		for _, key := range planTypeKeys {
			settings, _ := plan[key].(map[string]any)
			if settings == nil {
				if fields[key] != nil {
					return nil, nil, fmt.Errorf("cannot change base plan type — create a new plan")
				}
				continue
			}
			d.before[key] = string(jsonRow([]any{settings["billingPeriodDuration"], settings["committedPaymentsCount"], settings["renewalType"]}))
			input, _ := fields[key].(map[string]any)
			if input["gracePeriodDuration"] != nil || input["accountHoldDuration"] != nil {
				d.before["recovery"] = string(jsonRow([]any{settings["gracePeriodDuration"], settings["accountHoldDuration"]}))
			}
		}
		if i.Changes.ClearTransition {
			if plan["transitionTargetConfig"] == nil {
				return nil, nil, fmt.Errorf("no transition target to remove")
			}
			d.change("transitionTargetConfig", plan["transitionTargetConfig"], nil)
			delete(plan, "transitionTargetConfig")
		}
		if err := d.mergeFields(plan, fields, ""); err != nil {
			return nil, nil, err
		}
		if len(d.lines) == 0 {
			return nil, nil, fmt.Errorf("base plan already matches — nothing to change")
		}
		d.lines = append([]string{fmt.Sprintf("Update %s base plan without changing its state.", plan["state"])}, d.lines...)
	}
	if err := i.Changes.validateMerged(plan); err != nil {
		return nil, nil, err
	}
	if err := i.references(ctx, c, pkg, plan, index, &d, create); err != nil {
		return nil, nil, err
	}
	if confirm && !maps.Equal(d.before, i.Before) {
		return nil, nil, fmt.Errorf("base plan or referenced terms changed — run a fresh preview")
	}
	if err := i.checkVersion(ctx, c, pkg, create, confirm); err != nil {
		return nil, nil, err
	}
	for _, key := range planTypeKeys {
		settings, _ := plan[key].(map[string]any)
		if settings["accountHoldDuration"] == "" && d.before[key+".accountHoldDuration"] != "" {
			delete(settings, "accountHoldDuration")
			d.lines = append(d.lines, "Use Play’s recommended account hold of 60 days minus the grace period.")
		}
		if settings["legacyCompatibleSubscriptionOfferId"] == "" && d.before[key+".legacyCompatibleSubscriptionOfferId"] != "" {
			d.lines = append(d.lines, "Remove the legacy offer selection.")
		}
	}
	if i.Changes.Tags != nil {
		d.lines = append(d.lines, "Linked offers inherit the plan tags in the billing library.")
	}
	if i.Changes.Transition != nil || i.Changes.ClearTransition {
		d.lines = append(d.lines, "Transition changes apply to new purchases. Existing subscribers retain their original transition terms.")
	}
	i.Before = d.before
	return map[string]any{"packageName": pkg, "productId": i.ProductID, "basePlans": rows}, d.lines, nil
}

func (i basePlanIntent) references(ctx context.Context, c *Client, pkg string, plan map[string]any, index map[string]map[string]any, d *catalogueDiff, create bool) error {
	auto, _ := plan[autoPlanKey].(map[string]any)
	if auto["legacyCompatible"] == true {
		for id, other := range index {
			settings, _ := other[autoPlanKey].(map[string]any)
			if id != i.BasePlanID && settings["legacyCompatible"] == true {
				return fmt.Errorf("plan %s already supports legacy billing — disable it first", id)
			}
		}
	}
	if ch := i.Changes.Auto; ch != nil && (ch.LegacyCompatibleSubscriptionOfferID != nil || ch.LegacyCompatible != nil) {
		id, _ := auto["legacyCompatibleSubscriptionOfferId"].(string)
		if id != "" {
			if create || auto["legacyCompatible"] != true || !subscriptionChildID.MatchString(id) {
				return fmt.Errorf("select an existing offer on a legacy-compatible plan")
			}
			offer, err := c.getSubscriptionOffer(ctx, pkg, i.ProductID, i.BasePlanID, id)
			if err != nil {
				return fmt.Errorf("check legacy offer %s: %w", id, err)
			}
			fields, err := catalogueDocument(pkg, i.ProductID, offer.Raw)
			if err != nil || fields["basePlanId"] != i.BasePlanID || fields["offerId"] != id || offer.State == "" {
				return fmt.Errorf("missing or mismatched legacy offer %s", id)
			}
			d.before["legacyOffer"] = string(jsonRow(fields))
			d.lines = append(d.lines, fmt.Sprintf("Legacy billing clients will see offer %s when available (currently %s).", id, offer.State))
		}
	}
	t := i.Changes.Transition
	if t == nil {
		return nil
	}
	if t.ProductID == i.ProductID && t.BasePlanID == i.BasePlanID {
		return fmt.Errorf("a plan cannot transition to itself")
	}
	outgoing := 1
	for id, row := range index {
		if id != i.BasePlanID && row["transitionTargetConfig"] != nil {
			outgoing++
		}
	}
	if outgoing > 5 {
		return fmt.Errorf("a subscription can have at most five outgoing transitions")
	}
	if t.ProductID != i.ProductID {
		sub, err := c.getSubscription(ctx, pkg, t.ProductID)
		if err != nil {
			return fmt.Errorf("read transition target %s: %w", t.ProductID, err)
		}
		_, index, err = planRows(pkg, t.ProductID, sub.Raw)
		if err != nil {
			return err
		}
	}
	target := index[t.BasePlanID]
	settings, _ := target[autoPlanKey].(map[string]any)
	if settings == nil || auto == nil || settings["billingPeriodDuration"] != auto["billingPeriodDuration"] {
		return fmt.Errorf("select an auto-renewing transition target with the same billing period")
	}
	if plan["state"] == "ACTIVE" && target["state"] != "ACTIVE" {
		return fmt.Errorf("select an active transition target for an active plan")
	}
	_, src, err := indexCatalogueRows(plan["regionalConfigs"], "regionCode")
	if err != nil {
		return err
	}
	_, dst, err := indexCatalogueRows(target["regionalConfigs"], "regionCode")
	if err != nil {
		return err
	}
	for code, r := range src {
		if r["newSubscriberAvailability"] == true && (dst[code]["newSubscriberAvailability"] != true || dst[code]["price"] == nil) {
			return fmt.Errorf("transition target must cover region %s", r["regionCode"])
		}
	}
	d.before["transitionPlan"] = string(jsonRow(target))
	d.before["sourceRegions"] = string(jsonRow(plan["regionalConfigs"]))
	d.lines = append(d.lines, fmt.Sprintf("When eligibility expires, new subscribers renew on %s/%s (%s). Target terms: %s", t.ProductID, t.BasePlanID, target["state"], jsonRow(target["regionalConfigs"])))
	return nil
}
func runCreateBasePlan(ctx context.Context, c *Client, a BasePlanArgs) (WriteResult, error) {
	return runBasePlan(ctx, c, a, "create_base_plan")
}
func runUpdateBasePlan(ctx context.Context, c *Client, a BasePlanArgs) (WriteResult, error) {
	return runBasePlan(ctx, c, a, "update_base_plan")
}
func runBasePlan(ctx context.Context, c *Client, a BasePlanArgs, tool string) (WriteResult, error) {
	if a.Confirm != "" {
		if a.ProductID != "" || a.PackageName != "" || a.BasePlanID != "" || a.RegionsVersion != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged basePlanIntent
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil || (a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) || (a.BasePlanID != "" && a.BasePlanID != staged.BasePlanID) || (a.RegionsVersion != "" && a.RegionsVersion != staged.Version) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	if a.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := basePlanIntent{ProductID: a.ProductID, BasePlanID: a.BasePlanID, Override: a.RegionsVersion, Changes: *a.Changes}
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	_, lines, err := i.merge(ctx, c, pkg, tool == "create_base_plan", false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.target(pkg), err))
	}
	summary := fmt.Sprintf("%s (regions version %s)\n%s\nPause external edits until submission.", i.target(pkg), i.Version, strings.Join(lines, "\n"))
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, Dispatch: dispatchBasePlan, PackageName: pkg, Payload: i, Summary: summary})
}

func (c *Client) applyBasePlan(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i basePlanIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode base plan: %w", err)
	}
	pkg := p.PackageName
	// Opposite transitions must take the same locks in the same order.
	products := []string{i.ProductID}
	if target := i.Changes.Transition; target != nil && target.ProductID != i.ProductID {
		products = append(products, target.ProductID)
		slices.Sort(products)
	}
	for _, id := range products {
		lock, err := acquirePriceLock(ctx, "subscription", pkg, id)
		if err != nil {
			return nil, err
		}
		defer lock.Close()
	}
	create := p.Tool == "create_base_plan"
	body, _, err := i.merge(ctx, c, p.PackageName, create, true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", i.target(pkg), err)
	}
	path := i.path(pkg)
	raw, err := c.patchRegionalCollection(ctx, path, "basePlans", i.Version, body)
	if err != nil {
		return nil, fmt.Errorf("submit %s — check the outcome and permissions in Play Console before retrying: %w", i.target(pkg), err)
	}
	if create {
		rows := body["basePlans"].([]any)
		rows[len(rows)-1].(map[string]any)["state"] = "DRAFT"
	}
	ok, readback := i.verify(pkg, body, raw, create)
	if ok && readback && !create {
		sub, err := c.getSubscription(ctx, pkg, i.ProductID)
		if err != nil {
			return nil, fmt.Errorf("read back %s — check Play Console before retrying: %w", i.target(pkg), err)
		}
		ok, _ = i.verify(pkg, body, sub.Raw, create)
	}
	if !ok {
		return nil, fmt.Errorf("cannot verify base plans for %s — check Play Console before retrying", i.target(pkg))
	}
	return &applyOutcome{Detail: p.Summary + " Submitted directly to Play. Changes can take a few hours to propagate."}, nil
}

func init() { basePlanCmd.AddCommand(newBasePlanCmd(true), newBasePlanCmd(false)) }
func newBasePlanCmd(create bool) *cobra.Command {
	name, short, handler := "update", "Update settings on one subscription base plan", runUpdateBasePlan
	if create {
		name, short, handler = "create", "Add a draft subscription base plan with initial prices", runCreateBasePlan
	}
	var a BasePlanArgs
	var file string
	cmd := &cobra.Command{
		Use: name, Short: short,
		Args: cobra.NoArgs, Annotations: mcpTool(name + "_base_plan"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file plan.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Changes); err != nil {
					return fmt.Errorf("read base plan changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, handler)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "subscription ID")
	cmd.Flags().StringVar(&a.BasePlanID, "base-plan", "", "base plan ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with base plan settings")
	cmd.Flags().StringVar(&a.RegionsVersion, "regions-version", "", "YYYY/MM override for older catalogues")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}

// A masked PATCH replaces the whole collection. Compare every plan by ID,
// including sibling settings and fields unknown to this version of Rollout.
func (i basePlanIntent) verify(pkg string, body map[string]any, raw []byte, create bool) (bool, bool) {
	_, got, err := planRows(pkg, i.ProductID, raw)
	rows := body["basePlans"].([]any)
	if err != nil || len(rows) != len(got) {
		return false, false
	}
	readback := i.Changes.ClearTransition
	if a := i.Changes.Auto; a != nil && a.AccountHoldDuration != nil && *a.AccountHoldDuration == "" {
		readback = true
	}
	if a := i.Changes.Installments; a != nil && a.AccountHoldDuration != nil && *a.AccountHoldDuration == "" {
		readback = true
	}
	for _, v := range rows {
		want := v.(map[string]any)
		id := want["basePlanId"].(string)
		actual := got[id]
		if actual == nil {
			return false, false
		}
		if id == i.BasePlanID {
			if i.Changes.Tags != nil && actual["offerTags"] == nil {
				readback = true
			}
			for _, kind := range planTypeKeys {
				settings, _ := want[kind].(map[string]any)
				returned, _ := actual[kind].(map[string]any)
				for _, key := range []string{"accountHoldDuration", "legacyCompatibleSubscriptionOfferId", "legacyCompatible"} {
					if settings[key] != nil && returned[key] == nil {
						readback = true
					}
				}
				if create && !acceptDefaultGrace(kind, settings, returned) {
					return false, false
				}
			}
		}
		if !normalizePlanResponse(want) || !normalizePlanResponse(actual) || !reflect.DeepEqual(want, actual) {
			return false, false
		}
	}
	return true, readback
}

func normalizePlanResponse(plan map[string]any) bool {
	for _, kind := range planTypeKeys {
		fields, _ := plan[kind].(map[string]any)
		for k, v := range map[string]any{"legacyCompatible": false, "legacyCompatibleSubscriptionOfferId": "", "accountHoldDuration": "", "resubscribeState": "RESUBSCRIBE_STATE_ACTIVE", "timeExtension": "TIME_EXTENSION_ACTIVE", "prorationMode": "SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE"} {
			if fields[k] == v {
				delete(fields, k)
			}
		}
	}
	if tags, ok := plan["offerTags"].([]any); ok {
		if _, _, err := indexCatalogueRows(tags, "tag"); err != nil {
			return false
		}
		sortOfferTags(tags)
		if len(tags) == 0 {
			delete(plan, "offerTags")
		}
	}
	if rows, ok := plan["regionalConfigs"].([]any); ok {
		_, index, err := indexCatalogueRows(rows, "regionCode")
		if err != nil {
			return false
		}
		for _, row := range index {
			if row["newSubscriberAvailability"] == false {
				delete(row, "newSubscriberAvailability")
			}
			normalizePrice(row["price"])
		}
		plan["regionalConfigs"] = index
	}
	defaults, _ := plan["otherRegionsConfig"].(map[string]any)
	if defaults["newSubscriberAvailability"] == false {
		delete(defaults, "newSubscriberAvailability")
	}
	normalizePrice(defaults["usdPrice"])
	normalizePrice(defaults["eurPrice"])
	return true
}

func (c *Client) planRegionsVersion(ctx context.Context, pkg, version string, regions []planRegionChange) (string, error) {
	if len(regions) > 0 {
		q, err := runConvertRegionPrices(ctx, c, ConvertRegionPricesArgs{PackageName: pkg, Price: "USD:1"})
		if err != nil {
			return "", err
		}
		if version == "" {
			version = q.RegionsVersion
		}
		currencies := map[string]string{}
		for _, r := range q.Regions {
			if r.Price != nil {
				currencies[r.Region] = r.Price.Currency
			}
		}
		for _, r := range regions {
			if currencies[r.Code] == "" || r.Price.Currency != currencies[r.Code] {
				return "", fmt.Errorf("check the market and local currency for %s with play_convert_region_prices", r.Code)
			}
		}
	} else if version == "" {
		var err error
		version, err = c.currentRegionsVersion(ctx, pkg)
		if err != nil {
			return "", err
		}
	}
	return version, nil
}

func acceptDefaultGrace(kind string, settings, returned map[string]any) bool {
	// Play can populate a billing-period-specific grace period on creation.
	if settings != nil && settings["gracePeriodDuration"] == nil && returned["gracePeriodDuration"] != nil && kind != "prepaidBasePlanType" {
		var renewal planRenewalChanges
		if json.Unmarshal(jsonRow(returned), &renewal) != nil || renewal.GracePeriodDuration == nil || renewal.validateRecovery(true) != nil {
			return false
		}
		settings["gracePeriodDuration"] = returned["gracePeriodDuration"]
	}
	return true
}
