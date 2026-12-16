package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"

	"github.com/spf13/cobra"
)

type PurchaseOptionArgs struct {
	PackageName      string                 `json:"package_name,omitempty" jsonschema:"Android package name, defaults to configured app"`
	ProductID        string                 `json:"product_id,omitempty" jsonschema:"existing one-time product ID"`
	PurchaseOptionID string                 `json:"purchase_option_id,omitempty" jsonschema:"purchase option ID"`
	Changes          *purchaseOptionChanges `json:"changes,omitempty" jsonschema:"Play purchase option settings. Include initial regional prices only on create. An empty offerTags array clears tags."`
	Confirm          string                 `json:"confirm,omitempty" jsonschema:"single-use token from preview"`
}

type purchaseOptionIntent struct {
	ProductID, PurchaseOptionID, Version string
	Changes                              purchaseOptionChanges
	Before                               map[string]string
}

func (i purchaseOptionIntent) target(pkg string) ProductOffersArgs {
	return ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: i.PurchaseOptionID}
}

func purchaseOptionRows(doc map[string]any) ([]any, map[string]map[string]any, error) {
	rows, index, err := indexCatalogueRows(doc["purchaseOptions"], "purchaseOptionId")
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, fmt.Errorf("missing purchase options — check the product in Play Console")
	}
	for id, opt := range index {
		if !optionOrOfferID.MatchString(id) || id != opt["purchaseOptionId"] || (opt["buyOption"] == nil) == (opt["rentOption"] == nil) {
			return nil, nil, fmt.Errorf("invalid purchase option %q — check Play Console", id)
		}
		if _, _, err := optionKindAndLegacy(opt); err != nil {
			return nil, nil, err
		}
		switch opt["state"] {
		case "ACTIVE", "INACTIVE", "DRAFT", "INACTIVE_PUBLISHED":
		default:
			return nil, nil, fmt.Errorf("missing or invalid state for %s — check Play Console", id)
		}
	}
	return rows, index, nil
}

func (i *purchaseOptionIntent) merge(ctx context.Context, c *Client, pkg string, create, confirm bool) (map[string]any, []string, error) {
	if err := i.Changes.validate(create); err != nil {
		return nil, nil, err
	}
	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return nil, nil, err
	}
	if !regionsVersionPattern.MatchString(product.RegionsVersion) || (confirm && product.RegionsVersion != i.Version) {
		return nil, nil, fmt.Errorf("missing or changed regions version — run a fresh preview")
	}
	i.Version = product.RegionsVersion
	doc, err := catalogueDocument(pkg, i.ProductID, product.Raw)
	if err != nil {
		return nil, nil, err
	}
	rows, index, err := purchaseOptionRows(doc)
	if err != nil {
		return nil, nil, err
	}
	opt := index[i.PurchaseOptionID]
	data, _ := decodeRow(jsonRow(i.Changes))
	fields := data.(map[string]any)
	d := catalogueDiff{before: map[string]string{}}
	if create {
		if opt != nil {
			return nil, nil, fmt.Errorf("purchase option already exists — use update")
		}
		opt = fields
		opt["purchaseOptionId"] = i.PurchaseOptionID
		regions := optionRegionsIntent{Changes: optionRegionChanges{Regions: i.Changes.Regions, Defaults: i.Changes.Defaults}}
		if err := regions.update(ctx, c, pkg, &optionRegionDocument{option: opt, markets: map[string]map[string]any{}}); err != nil {
			return nil, nil, err
		}
		rows = append(rows, opt)
		d.lines = append(d.lines, "Create DRAFT purchase option without activation: "+string(jsonRow(opt)))
	} else {
		if opt == nil {
			return nil, nil, fmt.Errorf("purchase option does not exist — use create")
		}
		kind, _, _ := optionKindAndLegacy(opt)
		if (i.Changes.Buy != nil && kind != "buy") || (i.Changes.Rent != nil && kind != "rent") {
			return nil, nil, fmt.Errorf("cannot change purchase option type — create a separate option")
		}
		d.before["state"] = opt["state"].(string)
		d.before["kind"] = kind
		if i.Changes.Rent != nil {
			rent := opt["rentOption"].(map[string]any)
			d.before["rentalTerms"] = string(jsonRow([]any{rent["rentalPeriod"], rent["expirationPeriod"]}))
		}
		if err := d.mergeFields(opt, fields, ""); err != nil {
			return nil, nil, err
		}
		if i.Changes.Rent != nil {
			rent := opt["rentOption"].(map[string]any)
			if rent["expirationPeriod"] == "" {
				delete(rent, "expirationPeriod")
				d.lines = append(d.lines, "Remove the consumption time limit. The rental period still applies.")
			}
		}
		if confirm && !maps.Equal(i.Before, d.before) {
			return nil, nil, fmt.Errorf("purchase option settings changed — run a fresh preview")
		}
		if len(d.lines) == 0 {
			return nil, nil, fmt.Errorf("purchase option already matches — nothing to change")
		}
		d.lines = append([]string{fmt.Sprintf("Update %s %s option without changing its state.", opt["state"], kind)}, d.lines...)
	}
	if err := i.Changes.validateMerged(opt); err != nil {
		return nil, nil, err
	}
	if _, legacy, err := optionKindAndLegacy(opt); err != nil {
		return nil, nil, err
	} else if legacy {
		for id, other := range index {
			if _, taken, _ := optionKindAndLegacy(other); id != i.PurchaseOptionID && taken {
				return nil, nil, fmt.Errorf("buy option %s already has legacy compatibility — disable it first", id)
			}
		}
	}
	if buy := i.Changes.Buy; buy != nil && buy.LegacyCompatible != nil {
		if *buy.LegacyCompatible {
			d.lines = append(d.lines, "This buy option will support legacy billing flows when active.")
		} else if !create {
			d.lines = append(d.lines, "This option will be unavailable to legacy billing clients.")
		}
	}
	if i.Changes.Tags != nil {
		d.lines = append(d.lines, "Linked offers inherit the option tags in the billing library.")
	}
	i.Before = d.before
	return map[string]any{"packageName": pkg, "productId": i.ProductID, "purchaseOptions": rows}, d.lines, nil
}

func runCreatePurchaseOption(ctx context.Context, c *Client, a PurchaseOptionArgs) (WriteResult, error) {
	return runPurchaseOption(ctx, c, a, "create_purchase_option")
}
func runUpdatePurchaseOption(ctx context.Context, c *Client, a PurchaseOptionArgs) (WriteResult, error) {
	return runPurchaseOption(ctx, c, a, "update_purchase_option")
}
func runPurchaseOption(ctx context.Context, c *Client, a PurchaseOptionArgs, tool string) (WriteResult, error) {
	if a.Confirm != "" {
		if a.ProductID != "" || a.PackageName != "" || a.PurchaseOptionID != "" {
			p, err := peekMutation(a.Confirm)
			if err != nil {
				return WriteResult{}, err
			}
			var staged purchaseOptionIntent
			if p.Tool != tool || json.Unmarshal(p.Payload, &staged) != nil || (a.PackageName != "" && a.PackageName != p.PackageName) || (a.ProductID != "" && a.ProductID != staged.ProductID) || (a.PurchaseOptionID != "" && a.PurchaseOptionID != staged.PurchaseOptionID) {
				return WriteResult{}, fmt.Errorf("confirmation conflicts with staged target — check the preview")
			}
		}
		return applyConfirmed(ctx, c, tool, a.Confirm)
	}
	if a.Changes == nil {
		return WriteResult{}, fmt.Errorf("provide changes using --from-file or MCP changes")
	}
	i := purchaseOptionIntent{ProductID: a.ProductID, PurchaseOptionID: a.PurchaseOptionID, Changes: *a.Changes}
	target, err := i.target(a.PackageName).resolve(c)
	if err != nil {
		return WriteResult{}, err
	}
	_, lines, err := i.merge(ctx, c, target.PackageName, tool == "create_purchase_option", false)
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", target.optionPath(), err))
	}
	summary := fmt.Sprintf("%s (regions version %s)\n%s\nPause external edits until submission.", target.optionPath(), i.Version, strings.Join(lines, "\n"))
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, Dispatch: dispatchPurchaseOption, PackageName: target.PackageName, Payload: i, Summary: summary})
}

func (c *Client) applyPurchaseOption(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i purchaseOptionIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode purchase option: %w", err)
	}
	target, err := i.target(p.PackageName).resolve(c)
	if err != nil {
		return nil, err
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	create := p.Tool == "create_purchase_option"
	body, _, err := i.merge(ctx, c, p.PackageName, create, true)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", target.optionPath(), err)
	}
	path := "applications/" + p.PackageName + "/onetimeproducts/" + i.ProductID
	raw, err := c.patchRegionalCollection(ctx, path, "purchaseOptions", i.Version, body)
	if err != nil {
		return nil, fmt.Errorf("submit %s — check the outcome and permissions in Play Console before retrying: %w", target.optionPath(), err)
	}
	if create {
		rows := body["purchaseOptions"].([]any)
		rows[len(rows)-1].(map[string]any)["state"] = "DRAFT"
	}
	// Compare decoded values, including fields Play may omit at their defaults.
	// An omitted clear is ambiguous until a separate GET confirms it.
	expected, _ := decodeRow(jsonRow(body["purchaseOptions"]))
	ok, readback := i.verify(p.PackageName, expected.([]any), raw)
	if ok && readback && !create {
		product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: p.PackageName, ProductID: i.ProductID, IncludeRaw: true})
		if err != nil {
			return nil, fmt.Errorf("cannot verify %s after submission — check Play Console before retrying: %w", target.optionPath(), err)
		}
		ok, _ = i.verify(p.PackageName, expected.([]any), product.Raw)
		ok = ok && product.RegionsVersion == i.Version
	}
	if !ok {
		return nil, fmt.Errorf("cannot verify purchase options for %s — check Play Console before retrying", target.optionPath())
	}
	return &applyOutcome{Detail: p.Summary + " Submitted directly to Play. Changes can take a few hours to propagate."}, nil
}

func (i purchaseOptionIntent) verify(pkg string, expected []any, raw []byte) (bool, bool) {
	got, err := catalogueDocument(pkg, i.ProductID, raw)
	if err != nil {
		return false, false
	}
	if v, ok := got["regionsVersion"]; ok {
		version, _ := v.(map[string]any)
		if version["version"] != i.Version {
			return false, false
		}
	}
	_, actual, err := purchaseOptionRows(got)
	if err != nil || len(actual) != len(expected) {
		return false, false
	}
	readback := i.Changes.Rent != nil && i.Changes.Rent.ExpirationPeriod != nil && *i.Changes.Rent.ExpirationPeriod == ""
	for _, item := range expected {
		opt := item.(map[string]any)
		id := opt["purchaseOptionId"].(string)
		row := actual[id]
		if row == nil {
			return false, false
		}
		if id == i.PurchaseOptionID {
			buy, _ := row["buyOption"].(map[string]any)
			tax, _ := row["taxAndComplianceSettings"].(map[string]any)
			ch := i.Changes
			readback = readback || ch.Tags != nil && row["offerTags"] == nil || ch.Tax != nil && tax["withdrawalRightType"] == nil ||
				ch.Buy != nil && (ch.Buy.LegacyCompatible != nil && buy["legacyCompatible"] == nil || ch.Buy.MultiQuantityEnabled != nil && buy["multiQuantityEnabled"] == nil)
		}
		if !normalizeOptionResponse(opt) || !normalizeOptionResponse(row) || !reflect.DeepEqual(opt, row) {
			return false, false
		}
	}
	return true, readback
}

func normalizeOptionResponse(opt map[string]any) bool {
	if buy, ok := opt["buyOption"].(map[string]any); ok {
		for _, key := range []string{"legacyCompatible", "multiQuantityEnabled"} {
			if buy[key] == false {
				delete(buy, key)
			}
		}
	}
	if tax, ok := opt["taxAndComplianceSettings"].(map[string]any); ok {
		if tax["withdrawalRightType"] == "WITHDRAWAL_RIGHT_DIGITAL_CONTENT" {
			delete(tax, "withdrawalRightType")
		}
		if len(tax) == 0 {
			delete(opt, "taxAndComplianceSettings")
		}
	}
	if tags, ok := opt["offerTags"].([]any); ok {
		if _, _, err := indexCatalogueRows(tags, "tag"); err != nil {
			return false
		}
		sortOfferTags(tags)
		if len(tags) == 0 {
			delete(opt, "offerTags")
		}
	}
	normalizePrice := func(v any) {
		price, _ := v.(map[string]any)
		if price["nanos"] == json.Number("0") {
			delete(price, "nanos")
		}
		if price["units"] == "0" {
			delete(price, "units")
		}
	}
	if rows, ok := opt[optionRegionsField].([]any); ok {
		_, index, err := indexCatalogueRows(rows, "regionCode")
		if err != nil {
			return false
		}
		for _, row := range index {
			normalizePrice(row["price"])
		}
		opt[optionRegionsField] = index
	}
	defaults, _ := opt["newRegionsConfig"].(map[string]any)
	normalizePrice(defaults["usdPrice"])
	normalizePrice(defaults["eurPrice"])
	return true
}

func init() { purchaseOptionCmd.AddCommand(newPurchaseOptionCmd(true), newPurchaseOptionCmd(false)) }
func newPurchaseOptionCmd(create bool) *cobra.Command {
	name, short, handler := "update", "Update settings on one buy or rent purchase option", runUpdatePurchaseOption
	if create {
		name, short, handler = "create", "Add a draft buy or rent purchase option with initial prices", runCreatePurchaseOption
	}
	var a PurchaseOptionArgs
	var file string
	cmd := &cobra.Command{
		Use: name, Short: short,
		Args: cobra.NoArgs, Annotations: mcpTool(name + "_purchase_option"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			args := a
			if args.Confirm == "" {
				if file == "" {
					return fmt.Errorf("pass --from-file option.json")
				}
				data, err := os.ReadFile(file)
				if err != nil {
					return fmt.Errorf("read --from-file: %w", err)
				}
				if err := json.Unmarshal(data, &args.Changes); err != nil {
					return fmt.Errorf("read purchase option changes: %w", err)
				}
			}
			return runPlayWrite(cmd, args, handler)
		},
	}
	addPackageFlag(cmd, &a.PackageName)
	cmd.Flags().StringVar(&a.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&a.PurchaseOptionID, "purchase-option", "", "buy or rent option ID")
	cmd.Flags().StringVar(&file, "from-file", "", "JSON object with purchase option settings")
	addConfirmFlag(cmd, &a.Confirm)
	return cmd
}
