package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type SubscriptionOfferArgs struct {
	PackageName    string                    `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID      string                    `json:"product_id,omitempty" jsonschema:"parent subscription ID"`
	BasePlanID     string                    `json:"base_plan_id,omitempty" jsonschema:"auto-renewing base plan ID"`
	OfferID        string                    `json:"offer_id,omitempty" jsonschema:"exact offer ID"`
	RegionsVersion string                    `json:"regions_version,omitempty" jsonschema:"optional YYYY/MM version override"`
	Changes        *subscriptionOfferChanges `json:"changes,omitempty" jsonschema:"Play offer fields; supplied phases replace the full ordered list"`
	Confirm        string                    `json:"confirm,omitempty" jsonschema:"single-use preview token"`
}

type subscriptionOfferIntent struct {
	ProductID, BasePlanID, OfferID, Override, Version string
	Changes                                           subscriptionOfferChanges
	Before                                            [sha256.Size]byte
}

func (i subscriptionOfferIntent) target(pkg string) string {
	return fmt.Sprintf("applications/%s/subscriptions/%s/basePlans/%s/offers/%s", pkg, i.ProductID, i.BasePlanID, i.OfferID)
}

var missingOfferMessage = regexp.MustCompile(`(?i)^(?:the )?(?:requested )?(?:subscription )?offer(?: (?:with (?:offer )?id )?['"]?([a-z0-9-]+)['"]?)?? (?:was |is )?(?:not found|does not exist)[.]?$`)

func missingSubscriptionOffer(err error, id string) bool {
	var e *apiError
	if !errors.As(err, &e) || e.Status != 404 || e.Code != 404 {
		return false
	}
	switch e.Reason {
	case "subscriptionOfferNotFound", "offerNotFound":
		return true
	case "NOT_FOUND", "notFound":
		m := missingOfferMessage.FindStringSubmatch(strings.TrimSpace(e.Message))
		return m != nil && (m[1] == "" || m[1] == id)
	}
	return false
}

type subscriptionOfferWrite struct {
	body, expected map[string]any
	mask           []string
	readback       bool
}

func (i subscriptionOfferIntent) document(pkg string, raw []byte) (map[string]any, error) {
	doc, err := catalogueDocument(pkg, i.ProductID, raw)
	if err != nil || doc["basePlanId"] != i.BasePlanID || doc["offerId"] != i.OfferID {
		return nil, fmt.Errorf("invalid or mismatched subscription offer identity")
	}
	switch doc["state"] {
	case "ACTIVE", "INACTIVE", "DRAFT":
	default:
		return nil, fmt.Errorf("missing or unsupported subscription offer state")
	}
	for key, value := range doc {
		if value == nil {
			return nil, fmt.Errorf("unexpected null %s in offer", key)
		}
	}
	// Play represents developer-determined eligibility as either {} or
	// omission. Normalize reads before validation, drift checks and verification.
	if targeting, ok := doc["targeting"].(map[string]any); ok && len(targeting) == 0 {
		delete(doc, "targeting")
	}
	if err := validateFullOffer(doc); err != nil {
		return nil, fmt.Errorf("incomplete offer from Play: %w", err)
	}
	return doc, nil
}

func (i *subscriptionOfferIntent) merge(ctx context.Context, c *Client, pkg string, create, confirm bool) (*subscriptionOfferWrite, []string, error) {
	if !playPackagePattern.MatchString(pkg) || !subscriptionProductID.MatchString(i.ProductID) || !subscriptionChildID.MatchString(i.BasePlanID) || !subscriptionChildID.MatchString(i.OfferID) || i.Override != "" && !regionsVersionPattern.MatchString(i.Override) {
		return nil, nil, fmt.Errorf("check package, subscription, base plan and offer IDs and use YYYY/MM for regions_version")
	}
	if err := i.Changes.validate(create); err != nil {
		return nil, nil, err
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reader := *c
	reader.http = &client
	sub, err := reader.getSubscription(ctx, pkg, i.ProductID)
	if err != nil {
		return nil, nil, fmt.Errorf("check subscription and permissions: %w", err)
	}
	_, plans, err := planRows(pkg, i.ProductID, sub.Raw)
	if err != nil {
		return nil, nil, err
	}
	plan := plans[i.BasePlanID]
	if plan[autoPlanKey] == nil {
		return nil, nil, fmt.Errorf("select an existing auto-renewing base plan")
	}
	offer, err := reader.getSubscriptionOffer(ctx, pkg, i.ProductID, i.BasePlanID, i.OfferID)
	var old map[string]any
	if create {
		if err == nil {
			return nil, nil, fmt.Errorf("offer already exists — use update")
		}
		if !missingSubscriptionOffer(err, i.OfferID) {
			return nil, nil, fmt.Errorf("cannot establish offer absence — check permissions: %w", err)
		}
	} else {
		if err != nil {
			return nil, nil, fmt.Errorf("check the existing offer and permissions: %w", err)
		}
		old, err = i.document(pkg, offer.Raw)
		if err != nil {
			return nil, nil, err
		}
	}
	patch, err := i.prepare(pkg, old)
	if err != nil {
		return nil, nil, err
	}
	basis, err := offerPlanTerms(plan, old, patch.expected)
	if err != nil {
		return nil, nil, err
	}
	version := i.Override
	if version == "" {
		version, err = reader.currentRegionsVersion(ctx, pkg)
		if err != nil {
			return nil, nil, err
		}
	}
	// Unmasked tags can change without altering eligibility or prices.
	reviewed := maps.Clone(old)
	if !slices.Contains(patch.mask, "offerTags") {
		delete(reviewed, "offerTags")
	}
	digest := sha256.Sum256(jsonRow([]any{reviewed, basis}))
	if confirm && (digest != i.Before || version != i.Version) {
		return nil, nil, fmt.Errorf("offer, parent terms or regions version changed — run a fresh preview")
	}
	i.Before, i.Version = digest, version
	lines := []string{"Base plan terms: " + string(jsonRow(basis))}
	if create {
		lines = append(lines, "Create DRAFT without activation.")
	} else {
		lines = append(lines, "Current offer: "+string(jsonRow(old)), "Replace: "+strings.Join(patch.mask, ", "))
	}
	lines = append(lines, "Proposed offer: "+string(jsonRow(patch.expected)), "Availability depends on the base plan, schedule and targeting. Play prorates discounts over the phase duration.")
	if patch.expected["state"] == "ACTIVE" && plan["state"] == "ACTIVE" {
		lines = append(lines, "Changes to this active offer can affect new purchases immediately.")
	}
	return patch, lines, nil
}

func (i subscriptionOfferIntent) prepare(pkg string, old map[string]any) (*subscriptionOfferWrite, error) {
	p := &subscriptionOfferWrite{body: map[string]any{"packageName": pkg, "productId": i.ProductID, "basePlanId": i.BasePlanID, "offerId": i.OfferID}}
	next := maps.Clone(old)
	if old == nil {
		next = maps.Clone(p.body)
		next["state"] = "DRAFT"
	}
	data, _ := decodeRow(jsonRow(i.Changes))
	changes := data.(map[string]any)
	for flag, key := range map[string]string{"clearStartTime": "startTime", "clearEndTime": "endTime", "clearTargeting": "targeting"} {
		if changes[flag] == true {
			if old[key] == nil {
				return nil, fmt.Errorf("no %s to clear", key)
			}
			delete(next, key)
			p.mask = append(p.mask, key)
			p.readback = true
		}
		delete(changes, flag)
	}
	if changes["regionalConfigs"] != nil || changes["removeRegions"] != nil {
		rows, err := mergeOfferRegions(old, changes)
		if err != nil {
			return nil, err
		}
		changes["regionalConfigs"] = rows
		delete(changes, "removeRegions")
	}
	for key, value := range changes {
		if key == "offerTags" && len(value.([]any)) == 0 {
			p.readback = true
		}
		next[key] = value
		p.body[key] = value
		p.mask = append(p.mask, key)
	}
	slices.Sort(p.mask)
	if err := validateFullOffer(next); err != nil {
		return nil, err
	}
	if old != nil && sameOffer(old, next) {
		return nil, fmt.Errorf("offer already matches — nothing to change")
	}
	p.expected = next
	return p, nil
}

func mergeOfferRegions(old, changes map[string]any) ([]any, error) {
	rows, index, err := indexCatalogueRows(old["regionalConfigs"], "regionCode")
	if err != nil {
		return nil, err
	}
	remove, _ := changes["removeRegions"].([]any)
	for _, v := range remove {
		code := strings.ToLower(v.(string))
		if index[code] == nil {
			return nil, fmt.Errorf("cannot remove missing region %s", v)
		}
		delete(index, code)
	}
	out := make([]any, 0, len(rows))
	for _, v := range rows {
		row := v.(map[string]any)
		code := strings.ToLower(row["regionCode"].(string))
		if index[code] != nil {
			index[code] = maps.Clone(row)
			out = append(out, index[code])
		}
	}
	supplied, _ := changes["regionalConfigs"].([]any)
	for _, v := range supplied {
		row := v.(map[string]any)
		code := strings.ToLower(row["regionCode"].(string))
		if existing := index[code]; existing != nil {
			maps.Copy(existing, row)
		} else {
			out = append(out, row)
		}
	}
	return out, nil
}

// Compare keyed collections independently of response order. Phase order is significant.
func sameOffer(a, b map[string]any) bool {
	canonical := func(doc map[string]any) string {
		data, _ := decodeRow(jsonRow(doc))
		row := data.(map[string]any)
		for _, key := range []string{"startTime", "endTime"} {
			if s, ok := row[key].(string); ok {
				if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
					row[key] = t.UTC().Format(time.RFC3339Nano)
				}
			}
		}
		if tags, ok := row["offerTags"].([]any); ok {
			sortOfferTags(tags)
			if len(tags) == 0 {
				delete(row, "offerTags")
			}
		}
		targeting, _ := row["targeting"].(map[string]any)
		for _, pair := range [][2]string{{"upgradeRule", "oncePerUser"}, {"retentionRule", "allowMultipleClaims"}} {
			rule, _ := targeting[pair[0]].(map[string]any)
			if rule[pair[1]] == false {
				delete(rule, pair[1])
			}
		}
		phases, _ := row["phases"].([]any)
		for _, v := range append(phases, row) {
			phase := v.(map[string]any)
			_, regions, _ := indexCatalogueRows(phase["regionalConfigs"], "regionCode")
			for _, r := range regions {
				if r["newSubscriberAvailability"] == false {
					delete(r, "newSubscriberAvailability")
				}
				normalizePrice(r["price"])
				normalizePrice(r["absoluteDiscount"])
			}
			phase["regionalConfigs"] = regions
			other, _ := phase["otherRegionsConfig"].(map[string]any)
			if other["otherRegionsNewSubscriberAvailability"] == false {
				delete(other, "otherRegionsNewSubscriberAvailability")
			}
			for _, key := range []string{"absoluteDiscounts", "otherRegionsPrices"} {
				prices, _ := other[key].(map[string]any)
				normalizePrice(prices["usdPrice"])
				normalizePrice(prices["eurPrice"])
			}
		}
		return string(jsonRow(row))
	}
	return canonical(a) == canonical(b)
}

func (c *Client) applySubscriptionOffer(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i subscriptionOfferIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode offer: %w", err)
	}
	pkg := p.PackageName
	lock, err := acquirePriceLock(ctx, "subscription", pkg, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	create := p.Tool == "create_subscription_offer"
	path := i.target(pkg)
	patch, _, err := i.merge(ctx, c, pkg, create, true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	query := url.Values{"regionsVersion.version": {i.Version}}
	var raw []byte
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if create {
		query.Set("offerId", i.OfferID)
		collection := strings.TrimSuffix(path, "/"+i.OfferID)
		raw, err = c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+collection, http.MethodPost, query, patch.body, fetchOptions{client: &client, accept: "application/json", policy: retryNever, requireOK: true})
	} else {
		query.Set("updateMask", strings.Join(patch.mask, ","))
		raw, err = c.patchCatalogue(ctx, path, query, patch.body)
	}
	if err != nil {
		return nil, fmt.Errorf("submit %s — check the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	verify := func(raw []byte) error {
		got, err := i.document(pkg, raw)
		if err != nil {
			return err
		}
		// Play omits default false values. A partial PATCH can look identical
		// to a successful disable, so confirm those omissions on a fresh GET.
		if !create && !patch.readback {
			_, regions, _ := indexCatalogueRows(got["regionalConfigs"], "regionCode")
			for _, r := range i.Changes.Regions {
				if !*r.Available && regions[strings.ToLower(r.Code)]["newSubscriberAvailability"] == nil {
					patch.readback = true
				}
			}
			future, _ := got["otherRegionsConfig"].(map[string]any)
			if f := i.Changes.Future; f != nil && !*f.Available && future["otherRegionsNewSubscriberAvailability"] == nil {
				patch.readback = true
			}
		}
		if !sameOffer(patch.expected, got) {
			return fmt.Errorf("unexpected offer state or terms")
		}
		return nil
	}
	err = verify(raw)
	if err == nil && !create && patch.readback {
		reader := *c
		reader.http = &client
		var offer SubscriptionOffer
		offer, err = reader.getSubscriptionOffer(ctx, pkg, i.ProductID, i.BasePlanID, i.OfferID)
		if err == nil {
			err = verify(offer.Raw)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cannot verify %s — inspect Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: fmt.Sprintf("Submitted %s (%s). Changes can take a few hours to propagate.", path, patch.expected["state"])}, nil
}
func runCreateSubscriptionOffer(ctx context.Context, c *Client, a SubscriptionOfferArgs) (WriteResult, error) {
	return runSubscriptionOffer(ctx, c, a, "create_subscription_offer")
}
func runUpdateSubscriptionOffer(ctx context.Context, c *Client, a SubscriptionOfferArgs) (WriteResult, error) {
	return runSubscriptionOffer(ctx, c, a, "update_subscription_offer")
}
func runSubscriptionOffer(ctx context.Context, c *Client, a SubscriptionOfferArgs, tool string) (WriteResult, error) {
	if a.Confirm != "" {
		if a.ProductID != "" || a.PackageName != "" || a.BasePlanID != "" || a.OfferID != "" || a.RegionsVersion != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged subscriptionOfferIntent
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil || (a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) || (a.BasePlanID != "" && a.BasePlanID != staged.BasePlanID) || (a.OfferID != "" && a.OfferID != staged.OfferID) || (a.RegionsVersion != "" && a.RegionsVersion != staged.Version) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	if a.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := subscriptionOfferIntent{ProductID: a.ProductID, BasePlanID: a.BasePlanID, OfferID: a.OfferID, Override: a.RegionsVersion, Changes: *a.Changes}
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	_, lines, err := i.merge(ctx, c, pkg, tool == "create_subscription_offer", false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.target(pkg), err))
	}
	summary := fmt.Sprintf("%s (regions version %s)\n%s\nPause external edits until submission.", i.target(pkg), i.Version, strings.Join(lines, "\n"))
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, Dispatch: dispatchSubscriptionOffer, PackageName: pkg, Payload: i, Summary: summary})
}

func init() { offerCmd.AddCommand(newSubscriptionOfferCmd(true), newSubscriptionOfferCmd(false)) }
func newSubscriptionOfferCmd(create bool) *cobra.Command {
	name, short, handler := "update", "Update a subscription offer without changing its state", runUpdateSubscriptionOffer
	if create {
		name, short, handler = "create", "Add a draft offer to an auto-renewing base plan", runCreateSubscriptionOffer
	}
	var a SubscriptionOfferArgs
	var file string
	cmd := &cobra.Command{
		Use: name, Short: short,
		Args: cobra.NoArgs, Annotations: mcpTool(name + "_subscription_offer"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file offer.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Changes); err != nil {
					return fmt.Errorf("read subscription offer changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, handler)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "subscription ID")
	cmd.Flags().StringVar(&a.BasePlanID, "base-plan", "", "base plan ID")
	cmd.Flags().StringVar(&a.OfferID, "offer", "", "subscription offer ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with subscription offer settings")
	cmd.Flags().StringVar(&a.RegionsVersion, "regions-version", "", "YYYY/MM override for older catalogues")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
