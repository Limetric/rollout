package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type productOfferIntent struct {
	ProductID, PurchaseOptionID, OfferID string
	Digest                               [sha256.Size]byte
}

func (i productOfferIntent) parent(pkg string) ProductOffersArgs {
	return ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: i.PurchaseOptionID, IncludeRaw: true}
}

func (i productOfferIntent) path(pkg string) string {
	return i.parent(pkg).path() + "/" + i.OfferID
}

type productOfferSnapshot struct {
	Offer       ProductOffer
	Release     time.Time
	ParentState string
	Regions     []offerRegionTerms
	Digest      [sha256.Size]byte
}

func (i productOfferIntent) snapshot(ctx context.Context, c *Client, pkg, action string) (productOfferSnapshot, error) {
	var out productOfferSnapshot
	offer, err := runGetProductOffer(ctx, c, GetProductOfferArgs{ProductOffersArgs: i.parent(pkg), OfferID: i.OfferID})
	if err != nil {
		return out, err
	}
	switch action {
	case "delete":
		if err := validateProductOfferDeletion(offer); err != nil {
			return out, err
		}
	case "cancel":
		if offer.Kind != "pre_order" || offer.State != "ACTIVE" {
			return out, fmt.Errorf("only ACTIVE pre-orders can be cancelled, got %s in state %q — check rollout play product offer get", offer.Kind, offer.State)
		}
	default:
		if err := checkProductOfferTransition(offer, action); err != nil {
			return out, err
		}
	}

	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return out, err
	}
	parent, version, err := selectedPurchaseOption(product.Raw, pkg, i.ProductID, i.PurchaseOptionID)
	if err != nil {
		return out, err
	}
	parentState, _ := parent["state"].(string)
	switch parentState {
	case "ACTIVE":
	case "INACTIVE", "INACTIVE_PUBLISHED":
		if action != "deactivate" && action != "delete" {
			return out, fmt.Errorf("purchase option %s must be active — check rollout play product get", i.PurchaseOptionID)
		}
	case "DRAFT":
		if action != "delete" {
			return out, fmt.Errorf("purchase option %s is a draft — check rollout play product get", i.PurchaseOptionID)
		}
	default:
		return out, fmt.Errorf("unknown purchase option state %q — check rollout play product get", parentState)
	}
	regions, err := productOfferPrices(offer, parent, action)
	if err != nil {
		return out, err
	}
	data, _ := decodeRow(offer.Raw)
	encoded, err := json.Marshal([]any{data, parent, version})
	if err != nil {
		return out, err
	}
	release, err := checkOfferSchedule(offer, action, time.Now())
	if err != nil {
		return out, err
	}
	return productOfferSnapshot{Offer: offer, Release: release, ParentState: parentState, Regions: regions, Digest: sha256.Sum256(encoded)}, nil
}

type offerRegionTerms struct {
	Code, ParentAvailability, Availability, Override string
	Price                                            regionalMoney
}

func productOfferPrices(offer ProductOffer, parent map[string]any, action string) ([]offerRegionTerms, error) {
	var rows []offerRegionTerms
	configs, _ := parent["regionalPricingAndAvailabilityConfigs"].([]any)
	prices := make(map[string]map[string]any)
	for _, entry := range configs {
		config, _ := entry.(map[string]any)
		code, _ := config["regionCode"].(string)
		if _, dup := prices[code]; code == "" || dup {
			return nil, fmt.Errorf("invalid or duplicate purchase option region %q — check Play Console", code)
		}
		prices[code] = config
	}
	if len(offer.RegionalConfigs) == 0 {
		return nil, fmt.Errorf("missing offer regions — check Play Console")
	}
	for _, entry := range offer.RegionalConfigs {
		var config struct {
			Code         string         `json:"regionCode"`
			Availability string         `json:"availability"`
			NoOverride   *struct{}      `json:"noOverride"`
			Relative     *json.Number   `json:"relativeDiscount"`
			Absolute     *regionalMoney `json:"absoluteDiscount"`
			Free         *struct{}      `json:"free"`
		}
		if err := json.Unmarshal(entry, &config); err != nil {
			return nil, fmt.Errorf("read offer region: %w", err)
		}
		var price regionalMoney
		raw, err := json.Marshal(prices[config.Code]["price"])
		if err != nil || json.Unmarshal(raw, &price) != nil || !validQuoteMoney(&price, "", false) {
			return nil, fmt.Errorf("missing or ambiguous price for offer region %q — check Play Console", config.Code)
		}
		availability, _ := prices[config.Code]["availability"].(string)
		if action != "cancel" && availability == "" {
			return nil, fmt.Errorf("missing purchase option availability for %s — check Play Console", config.Code)
		}
		overrides := 0
		for _, present := range []bool{config.NoOverride != nil, config.Relative != nil, config.Absolute != nil, config.Free != nil} {
			if present {
				overrides++
			}
		}
		if overrides != 1 || (config.Availability != "AVAILABLE" && config.Availability != "NO_LONGER_AVAILABLE") ||
			!validQuoteMoney(config.Absolute, price.Currency, false) {
			return nil, fmt.Errorf("incomplete or invalid offer terms for %s — check Play Console", config.Code)
		}
		if action == "activate" && offer.Kind == "pre_order" && config.Availability == "AVAILABLE" && prices[config.Code]["availability"] != "AVAILABLE_IF_RELEASED" {
			return nil, fmt.Errorf("region %s must allow pre-orders on the purchase option — check Play Console", config.Code)
		}
		var override string
		switch {
		case config.Relative != nil:
			fraction, err := config.Relative.Float64()
			if err != nil || fraction <= 0 || fraction >= 1 {
				return nil, fmt.Errorf("invalid discount in %s — check Play Console", config.Code)
			}
			override = "relativeDiscount " + config.Relative.String()
		case config.Absolute != nil:
			override = "absoluteDiscount " + config.Absolute.String()
		case config.Free != nil:
			override = "free"
		case config.NoOverride != nil:
			override = "noOverride"
		}
		rows = append(rows, offerRegionTerms{Code: config.Code, ParentAvailability: availability, Availability: config.Availability, Override: override, Price: price})
		delete(prices, config.Code)
	}
	return rows, nil
}

func checkOfferSchedule(offer ProductOffer, action string, now time.Time) (time.Time, error) {
	start, startErr := time.Parse(time.RFC3339Nano, offer.StartTime)
	end, endErr := time.Parse(time.RFC3339Nano, offer.EndTime)
	if offer.Kind != "pre_order" {
		if (offer.StartTime != "" && startErr != nil) || (offer.EndTime != "" && endErr != nil) || (!start.IsZero() && !end.IsZero() && !start.Before(end)) || (action == "activate" && !end.IsZero() && !now.Before(end)) {
			return time.Time{}, fmt.Errorf("invalid or expired offer schedule — check Play Console")
		}
		return time.Time{}, nil
	}
	release, releaseErr := time.Parse(time.RFC3339Nano, offer.ReleaseTime)
	if startErr != nil || endErr != nil || releaseErr != nil || !start.Before(end) || end.After(release) || (action != "delete" && !now.Before(release)) {
		return time.Time{}, fmt.Errorf("invalid schedule or pre-order already released — check release time %q in Play Console", offer.ReleaseTime)
	}
	switch offer.PriceChangeBehavior {
	case "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST", "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_NEW_ORDERS_ONLY":
	default:
		return time.Time{}, fmt.Errorf("unknown pre-order price change behavior %q — check Play Console", offer.PriceChangeBehavior)
	}

	if action == "activate" && !now.Before(start) {
		return time.Time{}, fmt.Errorf("pre-order start must be in the future — check Play Console")
	}
	return release, nil
}

// Play binds all four identifiers to the URL. The optional latency setting
// is omitted. Never follow a redirect or replay a potentially applied action.
func (i productOfferIntent) submit(ctx context.Context, c *Client, pkg, action string) (ProductOffer, error) {
	path := i.path(pkg)
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	raw, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+path+":"+action, http.MethodPost, nil, struct{}{}, fetchOptions{client: &client, accept: "application/json", policy: retryNever, requireOK: true})
	if err != nil {
		return ProductOffer{}, fmt.Errorf("%s %s — verify the outcome and permissions in Play Console before retrying: %w", action, path, err)
	}
	result, err := i.parent(pkg).decodeOffer(raw)
	if err != nil {
		return ProductOffer{}, fmt.Errorf("unverified %s response for %s — check Play Console before retrying: %w", action, path, err)
	}
	return result, nil
}

// Keep the timing and regional terms identical on state and deletion previews.
func (o ProductOffer) appendSchedule(summary *strings.Builder) {
	fmt.Fprintf(summary, "Schedule: start %s, end %s", orNone(o.StartTime), orNone(o.EndTime))
	if o.Kind == "pre_order" {
		fmt.Fprintf(summary, ", release %s, price behavior %s", o.ReleaseTime, o.PriceChangeBehavior)
	}
	if o.Kind == "discounted" || o.Kind == "game_reward" {
		if o.RedemptionLimit == "" || o.RedemptionLimit == "0" {
			summary.WriteString(", redemptions: unlimited")
		} else {
			fmt.Fprintf(summary, ", redemption limit %s", o.RedemptionLimit)
		}
	}
}

func (s productOfferSnapshot) appendTerms(summary *strings.Builder) {
	s.Offer.appendSchedule(summary)
	summary.WriteString("\nRegion: purchase option price and availability → offer terms")
	for _, r := range s.Regions {
		fmt.Fprintf(summary, "\n%s: %s %s → %s %s", r.Code, r.Price.String(), r.ParentAvailability, r.Override, r.Availability)
	}
}

func selectedPurchaseOption(product json.RawMessage, pkg, productID, optionID string) (map[string]any, any, error) {
	// Compare only this purchase option, not sibling options or product listings.
	// Preserve unmodeled terms and exact numbers, ignoring JSON key ordering.
	raw, _ := decodeRow(product)
	fields, _ := raw.(map[string]any)
	return selectProductOption(fields, pkg, productID, optionID)
}

func selectProductOption(fields map[string]any, pkg, productID, optionID string) (map[string]any, any, error) {
	options, _ := fields["purchaseOptions"].([]any)
	var parent map[string]any
	for _, item := range options {
		opt, _ := item.(map[string]any)
		if opt["purchaseOptionId"] == optionID {
			if parent != nil {
				return nil, nil, fmt.Errorf("duplicate purchase option — check Play Console")
			}
			parent = opt
		}
	}
	if fields["packageName"] != pkg || fields["productId"] != productID || parent == nil || (parent["buyOption"] == nil) == (parent["rentOption"] == nil) {
		return nil, nil, fmt.Errorf("expected a matching purchase option — check rollout play product get")
	}
	return parent, fields["regionsVersion"], nil
}
