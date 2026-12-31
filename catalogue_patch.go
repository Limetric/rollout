package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
)

// Record every requested field, even when it already matches. A removal
// depends on the whole listing, whereas edits depend only on supplied fields.
type catalogueDiff struct {
	before map[string]string
	lines  []string
}

func (d *catalogueDiff) change(path string, old, next any) {
	a, b := string(jsonRow(old)), string(jsonRow(next))
	d.before[path] = a
	if a != b {
		if old == nil {
			a = "absent"
		}
		if next == nil {
			b = "removed"
		} else if strings.HasSuffix(path, ".streamingTaxType") && next == noStreamingTax {
			b += " (no telecommunications tax collected)"
		}
		d.lines = append(d.lines, fmt.Sprintf("%s: %s → %s", path, a, b))
	}
}

func indexCatalogueRows(value any, key string) ([]any, map[string]map[string]any, error) {
	rows, ok := value.([]any)
	if value != nil && !ok {
		return nil, nil, fmt.Errorf("invalid collection keyed by %s", key)
	}
	index := map[string]map[string]any{}
	for _, v := range rows {
		row, _ := v.(map[string]any)
		id, _ := row[key].(string)
		id = strings.ToLower(id)
		if id == "" || index[id] != nil {
			return nil, nil, fmt.Errorf("missing or duplicate %s %q", key, id)
		}
		index[id] = row
	}
	return rows, index, nil
}

func (d *catalogueDiff) mergeRows(parent map[string]any, field, key string, changes []any, remove []string) error {
	rows, index, err := indexCatalogueRows(parent[field], key)
	if err != nil {
		return err
	}
	for _, locale := range remove {
		id := strings.ToLower(locale)
		if index[id] == nil {
			return fmt.Errorf("cannot remove missing listing %q", locale)
		}
		d.change("listings["+locale+"]", index[id], nil)
		delete(index, id)
	}
	rows = slices.DeleteFunc(rows, func(v any) bool { return index[strings.ToLower(v.(map[string]any)[key].(string))] == nil })
	for _, v := range changes {
		input := v.(map[string]any)
		id := input[key].(string)
		path := field + "[" + id + "]"
		row := index[strings.ToLower(id)]
		d.before[path] = fmt.Sprint(row != nil)
		newRow := row == nil
		if newRow {
			if key == "languageCode" && input["title"] == nil {
				return fmt.Errorf("supply a title for new listing %s", id)
			}
			row = map[string]any{key: id}
		}
		start := len(d.lines)
		delete(input, key)
		if err := d.mergeFields(row, input, path+"."); err != nil {
			return err
		}
		if newRow && start != len(d.lines) {
			rows = append(rows, row)
		}
	}
	if field == "listings" && len(rows) == 0 {
		return fmt.Errorf("keep at least one listing")
	}
	if len(rows) > 0 {
		parent[field] = rows
	}
	return nil
}

// Input has already passed strict typed validation. Merge into the lossless
// Play document so future fields survive replacement of a masked collection.
func (d *catalogueDiff) mergeFields(dst, src map[string]any, prefix string) error {
	for _, k := range slices.Sorted(maps.Keys(src)) {
		v := src[k]
		if k == "regionalProductAgeRatingInfos" || k == "regionalTaxConfigs" {
			if err := d.mergeRows(dst, k, "regionCode", v.([]any), nil); err != nil {
				return err
			}
			continue
		}
		if fields, ok := v.(map[string]any); ok {
			obj, ok := dst[k].(map[string]any)
			if !ok {
				if dst[k] != nil {
					return fmt.Errorf("unexpected Play value for %s%s", prefix, k)
				}
				obj = map[string]any{}
			}
			start := len(d.lines)
			if err := d.mergeFields(obj, fields, prefix+k+"."); err != nil {
				return err
			}
			if len(d.lines) > start {
				dst[k] = obj
			}
			continue
		}
		old := dst[k]
		if k == "offerTags" {
			tags, index, err := indexCatalogueRows(old, "tag")
			if err != nil {
				return err
			}
			replacements := v.([]any)
			for n, item := range replacements {
				name := item.(map[string]any)["tag"].(string)
				if retained := index[name]; retained != nil {
					replacements[n] = retained
				}
			}
			sortOfferTags(tags)
			sortOfferTags(replacements)
		}
		if k == "regionCodes" {
			sortCountries(old)
			sortCountries(v)
		}
		if old == nil {
			switch k {
			case "isTokenizedDigitalAsset", "eligibleForStreamingServiceTaxRate", "multiQuantityEnabled", "legacyCompatible":
				old = false
			case "withdrawalRightType":
				old = "WITHDRAWAL_RIGHT_DIGITAL_CONTENT"
			case "streamingTaxType":
				old = noStreamingTax
			case "resubscribeState":
				old = "RESUBSCRIBE_STATE_ACTIVE"
			case "prorationMode":
				old = "SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE"
			case "timeExtension":
				old = "TIME_EXTENSION_ACTIVE"
			case "legacyCompatibleSubscriptionOfferId", "accountHoldDuration", "expirationPeriod", "description":
				old = ""
			case "benefits", "regionCodes", "offerTags":
				old = []any{}
			}
		}
		d.change(prefix+k, old, v)
		if !reflect.DeepEqual(old, v) {
			dst[k] = v
		}
	}
	return nil
}

func sortOfferTags(tags []any) {
	slices.SortFunc(tags, func(a, b any) int {
		return strings.Compare(a.(map[string]any)["tag"].(string), b.(map[string]any)["tag"].(string))
	})
}

func sortCountries(v any) {
	if codes, ok := v.([]any); ok {
		slices.SortFunc(codes, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	}
}

func catalogueDocument(pkg, productID string, raw []byte) (map[string]any, error) {
	v, _ := decodeRow(raw)
	doc, _ := v.(map[string]any)
	if !json.Valid(raw) || doc["packageName"] != pkg || doc["productId"] != productID {
		return nil, fmt.Errorf("invalid catalogue response or target mismatch — check Play Console")
	}
	return doc, nil
}

type cataloguePatch struct {
	merged map[string]any // full document after merging, never sent to Play
	body   map[string]any
	mask   []string
	lines  []string
}

func (d *catalogueDiff) patch(doc map[string]any, changes any, remove []string, before map[string]string, confirm bool) (*cataloguePatch, error) {
	var err error
	data, _ := decodeRow(jsonRow(changes))
	fields := data.(map[string]any)
	delete(fields, "removeListings")
	if len(remove) > 0 && fields["listings"] == nil {
		fields["listings"] = []any{}
	}
	patch := &cataloguePatch{merged: doc, body: map[string]any{"packageName": doc["packageName"], "productId": doc["productId"]}}
	for _, field := range slices.Sorted(maps.Keys(fields)) {
		n := len(d.lines)
		if field == "listings" {
			err = d.mergeRows(doc, field, "languageCode", fields[field].([]any), remove)
		} else {
			err = d.mergeFields(doc, map[string]any{field: fields[field]}, "")
		}
		if err != nil {
			return nil, err
		}
		if len(d.lines) > n {
			patch.mask = append(patch.mask, field)
			patch.body[field] = doc[field]
		}
	}
	if confirm && !maps.Equal(d.before, before) {
		return nil, fmt.Errorf("catalogue fields changed — run a fresh preview")
	}
	if len(patch.mask) == 0 {
		return nil, fmt.Errorf("catalogue already matches — nothing to change")
	}
	patch.lines = d.lines
	return patch, nil
}

// Play may reorder keyed collections or omit cleared proto defaults.
func normalizeCatalogueFields(doc map[string]any) error {
	for _, f := range []string{"listings", "regionalProductAgeRatingInfos", "regionalTaxConfigs"} {
		parent, key := doc, "languageCode"
		if f != "listings" {
			parent, _ = doc["taxAndComplianceSettings"].(map[string]any)
			key = "regionCode"
		}
		if parent[f] == nil {
			continue
		}
		_, index, err := indexCatalogueRows(parent[f], key)
		if err != nil {
			return err
		}
		for _, row := range index {
			if f == "regionalTaxConfigs" {
				normalizeTaxRate(row)
			}
			if row["description"] == "" {
				delete(row, "description")
			}
			if a, ok := row["benefits"].([]any); ok && len(a) == 0 {
				delete(row, "benefits")
			}
		}
		parent[f] = index
	}
	if tags, _, err := indexCatalogueRows(doc["offerTags"], "tag"); err != nil {
		return err
	} else if len(tags) == 0 {
		delete(doc, "offerTags")
	} else {
		sortOfferTags(tags)
	}
	if r, ok := doc["restrictedPaymentCountries"].(map[string]any); ok {
		sortCountries(r["regionCodes"])
		if a, ok := r["regionCodes"].([]any); ok && len(a) == 0 {
			delete(r, "regionCodes")
		}
		if len(r) == 0 {
			delete(doc, "restrictedPaymentCountries")
		}
	}
	if tax, ok := doc["taxAndComplianceSettings"].(map[string]any); ok {
		if tax["isTokenizedDigitalAsset"] == false {
			delete(tax, "isTokenizedDigitalAsset")
		}
		rates, _ := tax["taxRateInfoByRegionCode"].(map[string]any)
		for _, value := range rates {
			row, _ := value.(map[string]any)
			normalizeTaxRate(row)
		}
	}
	return nil
}

func normalizeTaxRate(row map[string]any) {
	if row["eligibleForStreamingServiceTaxRate"] == false {
		delete(row, "eligibleForStreamingServiceTaxRate")
	}
	if row["streamingTaxType"] == noStreamingTax {
		delete(row, "streamingTaxType")
	}
}

// A PATCH can echo an arbitrary subset of fields. If a cleared set is
// absent, verify all masked fields together on a fresh GET under the lock.
func (patch *cataloguePatch) needsReadback(got map[string]any) bool {
	for _, field := range patch.mask {
		want, actual := patch.body[field], got[field]
		switch field {
		case "restrictedPaymentCountries":
			w, _ := want.(map[string]any)
			a, _ := actual.(map[string]any)
			want, actual = w["regionCodes"], a["regionCodes"]
		case "offerTags":
		default:
			continue
		}
		if values, ok := want.([]any); ok && len(values) == 0 && actual == nil {
			return true
		}
	}
	return false
}

func (patch *cataloguePatch) readback(ctx context.Context, c *Client, p *PendingMutation, productID string) (map[string]any, error) {
	var raw json.RawMessage
	if p.Tool == "update_one_time_product" {
		product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: p.PackageName, ProductID: productID, IncludeRaw: true})
		if err != nil {
			return nil, err
		}
		raw = product.Raw
	} else {
		sub, err := c.getSubscription(ctx, p.PackageName, productID)
		if err != nil {
			return nil, err
		}
		raw = sub.Raw
	}
	got, err := catalogueDocument(p.PackageName, productID, raw)
	if err != nil {
		return nil, err
	}
	if !patch.completeResponse(got, p.Tool) {
		return nil, fmt.Errorf("incomplete catalogue readback")
	}
	return got, nil
}

// Play can omit cleared sets in a full resource. Require the complete
// listing inventory and, for one-time products, the purchase options and
// version. A version or unrelated field alone cannot prove a clear.
func (patch *cataloguePatch) completeResponse(got map[string]any, tool string) bool {
	for field, value := range patch.merged {
		if value != nil && !slices.Contains(patch.mask, field) && got[field] == nil {
			return false
		}
	}
	product := tool == "update_one_time_product"
	for field, key := range map[string]string{"listings": "languageCode", "purchaseOptions": "purchaseOptionId"} {
		if field == "purchaseOptions" && !product {
			continue
		}
		_, want, err := indexCatalogueRows(patch.merged[field], key)
		if err != nil || len(want) == 0 {
			return false
		}
		_, actual, err := indexCatalogueRows(got[field], key)
		if err != nil || len(actual) != len(want) {
			return false
		}
		for id := range want {
			row := actual[id]
			if row == nil {
				return false
			}
			if field == "listings" {
				title, _ := row["title"].(string)
				description, _ := row["description"].(string)
				if title == "" || (product && description == "") {
					return false
				}
			} else if _, _, err := optionKindAndLegacy(row); err != nil {
				return false
			}
		}
	}
	return !product || got["regionsVersion"] != nil
}

func (patch *cataloguePatch) submit(ctx context.Context, c *Client, p *PendingMutation, path, productID, version string) (*applyOutcome, error) {
	raw, err := c.patchRegionalCollection(ctx, path, strings.Join(patch.mask, ","), version, patch.body)
	if err != nil {
		return nil, fmt.Errorf("update %s — check the outcome and permissions in Play Console before retrying: %w", path, err)
	}
	got, err := catalogueDocument(p.PackageName, productID, raw)
	if err != nil {
		return nil, fmt.Errorf("cannot verify update for %s — check Play Console: %w", path, err)
	}
	if patch.needsReadback(got) {
		got, err = patch.readback(ctx, c, p, productID)
		if err != nil {
			return nil, fmt.Errorf("cannot verify update for %s after submission — check Play Console before retrying: %w", path, err)
		}
	}
	if v, exists := got["regionsVersion"]; exists {
		m, _ := v.(map[string]any)
		if m["version"] != version {
			return nil, fmt.Errorf("cannot verify regions version on %s — check Play Console", path)
		}
	}
	if normalizeCatalogueFields(got) != nil || normalizeCatalogueFields(patch.body) != nil {
		return nil, fmt.Errorf("cannot verify update for %s — check Play Console", path)
	}
	for _, field := range patch.mask {
		if !reflect.DeepEqual(got[field], patch.body[field]) {
			return nil, fmt.Errorf("cannot verify %s on %s — check Play Console before retrying", field, path)
		}
	}
	return &applyOutcome{Detail: p.Summary + " Submitted directly to Play. Changes can take a few hours to propagate."}, nil
}
