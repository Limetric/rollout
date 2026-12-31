package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type EditProductOfferArgs struct {
	PackageName      string               `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID        string               `json:"product_id,omitempty" jsonschema:"parent one-time product ID"`
	PurchaseOptionID string               `json:"purchase_option_id,omitempty" jsonschema:"parent purchase option ID"`
	OfferID          string               `json:"offer_id,omitempty" jsonschema:"exact product offer ID"`
	Changes          *productOfferChanges `json:"changes,omitempty" jsonschema:"Play offer fields; supplied kind settings replace the complete schedule and limit"`
	Confirm          string               `json:"confirm,omitempty" jsonschema:"single-use preview token"`
}

type editProductOfferIntent struct {
	productOfferIntent
	Changes productOfferChanges
	Version string
}

const productOfferMarkets = "regionalPricingAndAvailabilityConfigs"

var missingProductOfferMessage = regexp.MustCompile(`(?i)^(?:the )?(?:requested )?(?:(?:one[- ]?time )?product )?offer(?: (?:with (?:offer )?id )?['"]?([a-z0-9-]+)['"]?)?? (?:was |is )?(?:not found|does not exist)[.]?$`)

// An empty batch, missing parent or routing error cannot authorize an upsert.
func missingProductOffer(err error, id string) bool {
	var e *apiError
	if !errors.As(err, &e) || e.Status != 404 || e.Code != 404 {
		return false
	}
	switch e.Reason {
	case "oneTimeProductOfferNotFound", "productOfferNotFound", "offerNotFound":
		return true
	case "NOT_FOUND", "notFound":
		m := missingProductOfferMessage.FindStringSubmatch(strings.TrimSpace(e.Message))
		return m != nil && (m[1] == "" || m[1] == id)
	}
	return false
}

type productOfferWrite struct {
	Body     map[string]any    `json:"oneTimeProductOffer"`
	Mask     string            `json:"updateMask"`
	Version  map[string]string `json:"regionsVersion"`
	Create   bool              `json:"allowMissing,omitempty"`
	expected map[string]any
	readback bool
}

func (i editProductOfferIntent) document(pkg string, o ProductOffer) (map[string]any, error) {
	doc, err := catalogueDocument(pkg, i.ProductID, o.Raw)
	if err != nil || doc["purchaseOptionId"] != i.PurchaseOptionID || doc["offerId"] != i.OfferID || !regionsVersionPattern.MatchString(o.RegionsVersion) {
		return nil, fmt.Errorf("missing or mismatched offer identity or regions version")
	}
	switch o.State {
	case "DRAFT", "ACTIVE":
	case "INACTIVE":
		if o.Kind == "pre_order" {
			return nil, fmt.Errorf("invalid pre-order state")
		}
	default:
		return nil, fmt.Errorf("cannot edit offer in state %q", o.State)
	}
	if err := validateFullProductOffer(doc); err != nil {
		return nil, fmt.Errorf("incomplete offer from Play: %w", err)
	}
	return doc, nil
}

func (i *editProductOfferIntent) merge(ctx context.Context, c *Client, pkg string, create, confirm bool) (*productOfferWrite, string, error) {
	parent, err := i.parent(pkg).resolve(c)
	if err != nil {
		return nil, "", err
	}
	if !optionOrOfferID.MatchString(i.OfferID) {
		return nil, "", fmt.Errorf("supply a valid offer ID")
	}
	if err := i.Changes.validate(create); err != nil {
		return nil, "", err
	}
	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return nil, "", err
	}
	opt, v, err := selectedPurchaseOption(product.Raw, pkg, i.ProductID, i.PurchaseOptionID)
	if err != nil {
		return nil, "", err
	}
	versions, _ := v.(map[string]any)
	version, _ := versions["version"].(string)
	if !regionsVersionPattern.MatchString(version) {
		return nil, "", fmt.Errorf("missing parent regions version — inspect the product in Play Console")
	}
	current, err := runGetProductOffer(ctx, c, GetProductOfferArgs{ProductOffersArgs: parent, OfferID: i.OfferID})
	var old map[string]any
	if create {
		if err == nil {
			return nil, "", fmt.Errorf("offer already exists — use update")
		}
		if !missingProductOffer(err, i.OfferID) {
			return nil, "", fmt.Errorf("cannot establish offer absence — check permissions: %w", err)
		}
	} else {
		if err != nil {
			return nil, "", fmt.Errorf("check existing offer and permissions: %w", err)
		}
		old, err = i.document(pkg, current)
		if err != nil {
			return nil, "", err
		}
		version = current.RegionsVersion
	}
	patch, err := i.prepare(pkg, version, old)
	if err != nil {
		return nil, "", err
	}
	proposed, err := parent.decodeOffer(jsonRow(patch.expected))
	if err != nil {
		return nil, "", err
	}
	terms, err := checkProductOfferEdit(current, proposed, opt, time.Now())
	if err != nil {
		return nil, "", err
	}
	reviewed := maps.Clone(old)
	if i.Changes.Tags == nil {
		delete(reviewed, "offerTags")
	}
	// Pin all relevant parent prices, including markets explicitly removed.
	basis := maps.Clone(opt)
	delete(basis, "offerTags")
	_, markets, err := indexCatalogueRows(opt[productOfferMarkets], "regionCode")
	if err != nil {
		return nil, "", err
	}
	used := map[string]any{}
	for _, doc := range []map[string]any{old, patch.expected} {
		rows, _, err := indexCatalogueRows(doc[productOfferMarkets], "regionCode")
		if err != nil {
			return nil, "", err
		}
		for _, v := range rows {
			code := v.(map[string]any)["regionCode"].(string)
			used[code] = markets[strings.ToLower(code)]
		}
	}
	basis[productOfferMarkets] = used
	digest := sha256.Sum256(jsonRow([]any{reviewed, basis, versions}))
	if confirm && (digest != i.Digest || version != i.Version) {
		return nil, "", fmt.Errorf("offer, purchase option or regions version changed — run a fresh preview")
	}
	i.Digest, i.Version = digest, version
	var summary strings.Builder
	fmt.Fprintf(&summary, "%s (regions version %s)\nPurchase option: %s\n", i.path(pkg), version, jsonRow(basis))
	if create {
		summary.WriteString("Create DRAFT without activation. Pause external edits. Play can overwrite an offer created between the final absence check and submission.\n")
	} else {
		fmt.Fprintf(&summary, "Current offer: %s\n", jsonRow(old))
		current.appendSchedule(&summary)
		fmt.Fprintf(&summary, "\nReplace: %s. Pause external edits until submission.\n", patch.Mask)
	}
	fmt.Fprintf(&summary, "Proposed offer: %s\n", jsonRow(patch.expected))
	terms.appendTerms(&summary)
	summary.WriteString("\nAvailability depends on the active purchase option, offer state, schedule, regional availability and eligibility.")
	if proposed.State == "ACTIVE" {
		summary.WriteString(" Changes can affect new purchases immediately.")
	}
	if proposed.Kind == "pre_order" {
		summary.WriteString(" Changing the release date can notify buyers by email. A lower price can apply to existing orders under the lowest-price guarantee.")
	}
	return patch, summary.String(), nil
}

func (i editProductOfferIntent) prepare(pkg, version string, old map[string]any) (*productOfferWrite, error) {
	data, _ := decodeRow(jsonRow(i.Changes))
	changes := data.(map[string]any)
	if changes[productOfferMarkets] != nil || changes["removeRegions"] != nil {
		rows, err := mergeProductOfferMarkets(old, changes)
		if err != nil {
			return nil, err
		}
		changes[productOfferMarkets] = rows
		delete(changes, "removeRegions")
	}
	p := &productOfferWrite{Body: changes, Mask: strings.Join(slices.Sorted(maps.Keys(changes)), ","), Version: map[string]string{"version": version}, Create: old == nil}
	changes["packageName"], changes["productId"], changes["purchaseOptionId"], changes["offerId"] = pkg, i.ProductID, i.PurchaseOptionID, i.OfferID
	next := maps.Clone(old)
	if old == nil {
		next = map[string]any{"state": "DRAFT", "regionsVersion": p.Version}
	}
	maps.Copy(next, changes)
	if err := validateFullProductOffer(next); err != nil {
		return nil, err
	}
	if old != nil && sameProductOffer(old, next) {
		return nil, fmt.Errorf("offer already matches — nothing to change")
	}
	p.expected = next
	if tags, ok := changes["offerTags"].([]any); ok && len(tags) == 0 {
		p.readback = true
	}
	for _, key := range []string{"discountedOffer", "gameRewardOffer"} {
		before, _ := old[key].(map[string]any)
		if after, ok := changes[key].(map[string]any); ok {
			for _, field := range []string{"startTime", "endTime", "redemptionLimit"} {
				if before[field] != nil && after[field] == nil {
					p.readback = true
				}
			}
		}
	}
	return p, nil
}

func mergeProductOfferMarkets(old, changes map[string]any) ([]any, error) {
	rows, index, err := indexCatalogueRows(old[productOfferMarkets], "regionCode")
	if err != nil {
		return nil, err
	}
	remove, _ := changes["removeRegions"].([]any)
	for _, v := range remove {
		code := strings.ToLower(v.(string))
		if index[code] == nil {
			return nil, fmt.Errorf("cannot remove missing market %s", v)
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
	supplied, _ := changes[productOfferMarkets].([]any)
	for _, v := range supplied {
		row := v.(map[string]any)
		code := strings.ToLower(row["regionCode"].(string))
		existing := index[code]
		if existing == nil {
			if row["availability"] != "AVAILABLE" {
				return nil, fmt.Errorf("new region %s must be AVAILABLE", code)
			}
			out = append(out, row)
			continue
		}
		modes := []string{"absoluteDiscount", "relativeDiscount", "noOverride", "free"}
		if slices.ContainsFunc(modes, func(k string) bool { return row[k] != nil }) {
			for _, key := range modes {
				delete(existing, key)
			}
		}
		maps.Copy(existing, row)
	}
	return out, nil
}

func sameProductOffer(a, b map[string]any) bool {
	canonical := func(doc map[string]any) string {
		data, _ := decodeRow(jsonRow(doc))
		row := data.(map[string]any)
		for _, key := range []string{"discountedOffer", "preOrderOffer", "gameRewardOffer"} {
			terms, _ := row[key].(map[string]any)
			if terms["redemptionLimit"] == "0" {
				delete(terms, "redemptionLimit")
			}
			for _, field := range []string{"startTime", "endTime", "releaseTime"} {
				if stamp, ok := terms[field].(string); ok {
					if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
						terms[field] = t.UTC().Format(time.RFC3339Nano)
					}
				}
			}
		}
		if tags, ok := row["offerTags"].([]any); ok {
			sortOfferTags(tags)
			if len(tags) == 0 {
				delete(row, "offerTags")
			}
		}
		_, regions, _ := indexCatalogueRows(row[productOfferMarkets], "regionCode")
		for _, r := range regions {
			normalizePrice(r["absoluteDiscount"])
		}
		row[productOfferMarkets] = regions
		return string(jsonRow(row))
	}
	return canonical(a) == canonical(b)
}

func checkProductOfferEdit(old, next ProductOffer, opt map[string]any, now time.Time) (productOfferSnapshot, error) {
	var result productOfferSnapshot
	kind, _, err := optionKindAndLegacy(opt)
	if err != nil {
		return result, err
	}
	state, _ := opt["state"].(string)
	switch state {
	case "DRAFT", "ACTIVE", "INACTIVE", "INACTIVE_PUBLISHED":
	default:
		return result, fmt.Errorf("unknown purchase option state %q", state)
	}
	if old.OfferID != "" && old.Kind != next.Kind {
		return result, fmt.Errorf("offer kind cannot change")
	}
	if next.Kind != "discounted" && kind != "buy" {
		return result, fmt.Errorf("select a buy option for %s", next.Kind)
	}
	if next.Kind == "pre_order" {
		if old.OfferID == "" && state != "DRAFT" {
			return result, fmt.Errorf("create a pre-order on a draft buy option before first activation")
		}
		if err := checkPreOrderEdit(old, next, now); err != nil {
			return result, err
		}
	} else {
		// Editing an expired discount must not require reopening its sale window.
		action := "edit"
		if old.OfferID == "" {
			action = "activate"
		}
		if _, err := checkOfferSchedule(next, action, now); err != nil {
			return result, err
		}
	}
	regions, err := productOfferPrices(next, opt, "edit")
	if err != nil {
		return result, err
	}
	for n, r := range regions {
		if r.Availability == "AVAILABLE" {
			if next.Kind == "pre_order" {
				if r.ParentAvailability != "AVAILABLE_IF_RELEASED" {
					return result, fmt.Errorf("purchase option must be AVAILABLE_IF_RELEASED in %s", r.Code)
				}
			} else if r.ParentAvailability != "AVAILABLE" && r.ParentAvailability != "AVAILABLE_FOR_OFFERS_ONLY" {
				return result, fmt.Errorf("purchase option must be AVAILABLE or AVAILABLE_FOR_OFFERS_ONLY in %s", r.Code)
			}
		}
		var market productOfferRegion
		if err := json.Unmarshal(next.RegionalConfigs[n], &market); err != nil {
			return result, err
		}
		if market.Free != nil && next.Kind != "game_reward" {
			return result, fmt.Errorf("free pricing is only supported for game rewards")
		}
		if market.Absolute != nil {
			amount, err := market.Absolute.money(r.Price.Currency)
			if err != nil {
				return result, err
			}
			if amount.Units > r.Price.Units || amount.Units == r.Price.Units && amount.Nanos >= r.Price.Nanos {
				return result, fmt.Errorf("%s: absolute discount must leave a positive price", r.Code)
			}
		}
	}
	return productOfferSnapshot{Offer: next, Regions: regions, ParentState: state}, nil
}

func checkPreOrderEdit(old, next ProductOffer, now time.Time) error {
	release, err := checkOfferSchedule(next, "edit", now)
	if err != nil {
		return err
	}
	start, _ := time.Parse(time.RFC3339Nano, next.StartTime)
	end, _ := time.Parse(time.RFC3339Nano, next.EndTime)
	if end.Sub(start) < 24*time.Hour || release.Sub(start) > 365*24*time.Hour {
		return fmt.Errorf("allow at least one day for pre-orders and release within 365 days of the start")
	}
	if old.OfferID == "" {
		_, err := checkOfferSchedule(next, "activate", now)
		return err
	}
	original, err := checkOfferSchedule(old, "edit", now)
	if err != nil {
		return err
	}
	if !now.Before(original.Add(-time.Hour)) {
		return fmt.Errorf("pre-orders cannot change within an hour of release")
	}
	if next.PriceChangeBehavior != old.PriceChangeBehavior || release.Before(original) {
		return fmt.Errorf("keep priceChangeBehavior and do not move releaseTime earlier")
	}
	from, _ := time.Parse(time.RFC3339Nano, old.StartTime)
	until, _ := time.Parse(time.RFC3339Nano, old.EndTime)
	if !start.Equal(from) && (!now.Before(from) || !now.Before(start)) {
		return fmt.Errorf("a pre-order start can only be moved between future dates")
	}
	if old.State == "ACTIVE" {
		if !now.Before(from) && end.Before(until) {
			return fmt.Errorf("cannot shorten a live pre-order")
		}
		enabled := map[string]bool{}
		for n, o := range []ProductOffer{next, old} {
			for _, raw := range o.RegionalConfigs {
				var r productOfferRegion
				if err := json.Unmarshal(raw, &r); err != nil {
					return err
				}
				if r.Availability != "AVAILABLE" {
					continue
				}
				if n == 1 && !enabled[r.Code] {
					return fmt.Errorf("disabling %s can cancel pending pre-orders — manage cancellations separately", r.Code)
				}
				enabled[r.Code] = true
			}
		}
	}
	return nil
}

func (c *Client) applyEditProductOffer(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i editProductOfferIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode offer: %w", err)
	}
	pkg := p.PackageName
	lock, err := acquirePriceLock(ctx, "product", pkg, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.path(pkg)
	reader := offerEditClient(c)
	patch, _, err := i.merge(ctx, reader, pkg, p.Tool == "create_product_offer", true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	parent := i.parent(pkg)
	payload := map[string]any{"requests": []*productOfferWrite{patch}}
	raw, err := reader.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+parent.path()+":batchUpdate", http.MethodPost, nil, payload, fetchOptions{client: reader.http, accept: "application/json", policy: retryNever, requireOK: true})
	if err != nil {
		return nil, fmt.Errorf("submit %s — check the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	var page productOfferPage
	if json.Unmarshal(raw, &page) != nil || len(page.Offers) != 1 || page.next() != "" {
		return nil, fmt.Errorf("ambiguous response for %s — inspect Play Console before retrying", path)
	}
	result, err := parent.decodeOffer(page.Offers[0])
	verify := func(o ProductOffer) error {
		got, err := i.document(pkg, o)
		if err != nil {
			return err
		}
		if !sameProductOffer(patch.expected, got) {
			return fmt.Errorf("unexpected offer state, version or terms")
		}
		return nil
	}
	if err == nil {
		err = verify(result)
	}
	if err == nil && !patch.Create && (patch.readback || result.RedemptionLimit == "" && patchLimitZero(patch.Body)) {
		result, err = runGetProductOffer(ctx, reader, GetProductOfferArgs{ProductOffersArgs: parent, OfferID: i.OfferID})
		if err == nil {
			err = verify(result)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cannot verify %s — inspect Play Console before retrying: %w", path, err)
	}
	return &applyOutcome{Detail: fmt.Sprintf("Submitted %s (%s). Changes can take a few hours to propagate.", path, result.State)}, nil
}

func patchLimitZero(body map[string]any) bool {
	for _, key := range []string{"discountedOffer", "gameRewardOffer"} {
		terms, _ := body[key].(map[string]any)
		if terms["redemptionLimit"] == "0" {
			return true
		}
	}
	return false
}

func offerEditClient(c *Client) *Client {
	reader := *c
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reader.http = &client
	return &reader
}
func runCreateProductOffer(ctx context.Context, c *Client, a EditProductOfferArgs) (WriteResult, error) {
	return runProductOffer(ctx, c, a, "create_product_offer")
}
func runUpdateProductOffer(ctx context.Context, c *Client, a EditProductOfferArgs) (WriteResult, error) {
	return runProductOffer(ctx, c, a, "update_product_offer")
}
func runProductOffer(ctx context.Context, c *Client, a EditProductOfferArgs, tool string) (WriteResult, error) {
	if a.Confirm != "" {
		if a.ProductID != "" || a.PackageName != "" || a.PurchaseOptionID != "" || a.OfferID != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged editProductOfferIntent
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil || (a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) || (a.PurchaseOptionID != "" && a.PurchaseOptionID != staged.PurchaseOptionID) || (a.OfferID != "" && a.OfferID != staged.OfferID) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	if a.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := editProductOfferIntent{productOfferIntent: productOfferIntent{ProductID: a.ProductID, PurchaseOptionID: a.PurchaseOptionID, OfferID: a.OfferID}, Changes: *a.Changes}
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	_, summary, err := i.merge(ctx, offerEditClient(c), pkg, tool == "create_product_offer", false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", i.path(pkg), err))
	}
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, Dispatch: dispatchEditProductOffer, PackageName: pkg, Payload: i, Summary: summary})
}

func init() { productOfferCmd.AddCommand(newProductOfferCmd(true), newProductOfferCmd(false)) }
func newProductOfferCmd(create bool) *cobra.Command {
	name, short, handler := "update", "Update a one-time product offer without changing its state", runUpdateProductOffer
	if create {
		name, short, handler = "create", "Add a draft offer to a purchase option", runCreateProductOffer
	}
	var a EditProductOfferArgs
	var file string
	cmd := &cobra.Command{
		Use: name, Short: short,
		Args: cobra.NoArgs, Annotations: mcpTool(name + "_product_offer"),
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
					return fmt.Errorf("read one-time product offer changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, handler)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "product ID")
	cmd.Flags().StringVar(&a.PurchaseOptionID, "purchase-option", "", "purchase option ID")
	cmd.Flags().StringVar(&a.OfferID, "offer", "", "one-time product offer ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with one-time product offer settings")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
