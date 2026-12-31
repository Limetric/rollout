package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"

	"github.com/spf13/cobra"
)

type ProductOffersArgs struct {
	PackageName      string `json:"package_name,omitempty" jsonschema:"the Android package name; omit to use the configured default app"`
	ProductID        string `json:"product_id" jsonschema:"the one-time product ID from play_products"`
	PurchaseOptionID string `json:"purchase_option_id" jsonschema:"the buy or rent option ID from play_get_product"`
	IncludeRaw       bool   `json:"include_raw,omitempty" jsonschema:"include the full Play object for each offer, duplicating regional terms"`
}

type productOfferPageArgs struct {
	// Writes must not interpret an unexpected envelope as an empty collection.
	inventory bool
	ProductOffersArgs
	IncludeDetails bool   `json:"include_details,omitempty" jsonschema:"return one detailed offer per page instead of up to 50 summaries; include_raw also enables details"`
	PageToken      string `json:"page_token,omitempty" jsonschema:"next_page_token from the previous page with the same parent and options"`
}

type GetProductOfferArgs struct {
	ProductOffersArgs
	OfferID string `json:"offer_id" jsonschema:"the offer ID from play_product_offers"`
}

type ProductOffersResult struct {
	PackageName      string         `json:"package_name"`
	ProductID        string         `json:"product_id"`
	PurchaseOptionID string         `json:"purchase_option_id"`
	Offers           []ProductOffer `json:"offers"`
	Truncated        bool           `json:"truncated"`
	NextPageToken    string         `json:"next_page_token,omitempty"`
}

type ProductOffer struct {
	PackageName         string            `json:"package_name"`
	ProductID           string            `json:"product_id"`
	PurchaseOptionID    string            `json:"purchase_option_id"`
	OfferID             string            `json:"offer_id"`
	Kind                string            `json:"kind"`
	State               string            `json:"state,omitempty"`
	StartTime           string            `json:"start_time,omitempty"`
	EndTime             string            `json:"end_time,omitempty"`
	ReleaseTime         string            `json:"release_time,omitempty"`
	PriceChangeBehavior string            `json:"price_change_behavior,omitempty"`
	RedemptionLimit     string            `json:"redemption_limit,omitempty"`
	RegionCount         int               `json:"region_count"`
	RegionalConfigs     []json.RawMessage `json:"regional_pricing_and_availability_configs,omitempty"`
	OfferTags           json.RawMessage   `json:"offer_tags,omitempty"`
	RegionsVersion      string            `json:"regions_version,omitempty"`
	Raw                 json.RawMessage   `json:"raw,omitempty"`
}

func (r ProductOffersResult) completeness() string {
	if r.Truncated {
		return "Offer list truncated at the page limit. Do not rely on it to rule out dependent offers."
	}
	return ""
}

func (r ProductOffersResult) mcpText() ([]byte, error) { return json.Marshal(r) }
func (o ProductOffer) mcpText() ([]byte, error)        { return json.Marshal(o) }

func (r ProductOffersResult) tableRows() ([]json.RawMessage, []string) {
	rows := make([]json.RawMessage, 0, len(r.Offers))
	for _, o := range r.Offers {
		rows = append(rows, jsonRow(map[string]any{
			"product_id": o.ProductID, "purchase_option_id": o.PurchaseOptionID, "offer_id": o.OfferID,
			"kind": o.Kind, "state": o.State, "region_count": o.RegionCount,
		}))
	}
	return rows, []string{"product_id", "purchase_option_id", "offer_id", "kind", "state", "region_count"}
}

func (o ProductOffer) tableRows() ([]json.RawMessage, []string) {
	return ProductOffersResult{Offers: []ProductOffer{o}}.tableRows()
}

// Both endpoints also support wildcards. Require an exact parent even on list.
var optionOrOfferID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func (a ProductOffersArgs) resolve(c *Client) (ProductOffersArgs, error) {
	pkg, err := c.resolvePackage(a.PackageName)
	if err != nil {
		return a, err
	}
	if !playPackagePattern.MatchString(pkg) {
		return a, fmt.Errorf("invalid package_name — pass --package com.example.app")
	}
	if !oneTimeProductID.MatchString(a.ProductID) {
		return a, fmt.Errorf("invalid product_id — pass --id from rollout play products")
	}
	if !optionOrOfferID.MatchString(a.PurchaseOptionID) {
		return a, fmt.Errorf("invalid purchase_option_id — pass --purchase-option from rollout play product get")
	}
	a.PackageName = pkg
	return a, nil
}

func (a ProductOffersArgs) path() string {
	return a.optionPath() + "/offers"
}

func (a ProductOffersArgs) optionPath() string {
	return fmt.Sprintf("applications/%s/oneTimeProducts/%s/purchaseOptions/%s", a.PackageName, a.ProductID, a.PurchaseOptionID)
}

type offerTerms struct {
	StartTime           string `json:"startTime"`
	EndTime             string `json:"endTime"`
	ReleaseTime         string `json:"releaseTime"`
	PriceChangeBehavior string `json:"priceChangeBehavior"`
	RedemptionLimit     string `json:"redemptionLimit"`
}

func (a ProductOffersArgs) decodeOffer(raw json.RawMessage) (ProductOffer, error) {
	var p struct {
		PackageName      string            `json:"packageName"`
		ProductID        string            `json:"productId"`
		PurchaseOptionID string            `json:"purchaseOptionId"`
		OfferID          string            `json:"offerId"`
		State            string            `json:"state"`
		Discounted       *offerTerms       `json:"discountedOffer"`
		PreOrder         *offerTerms       `json:"preOrderOffer"`
		GameReward       *offerTerms       `json:"gameRewardOffer"`
		RegionalConfigs  []json.RawMessage `json:"regionalPricingAndAvailabilityConfigs"`
		OfferTags        json.RawMessage   `json:"offerTags"`
		RegionsVersion   struct {
			Version string `json:"version"`
		} `json:"regionsVersion"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return ProductOffer{}, fmt.Errorf("decode product offer: %w", err)
	}
	if p.PackageName != a.PackageName || p.ProductID != a.ProductID || p.PurchaseOptionID != a.PurchaseOptionID || !optionOrOfferID.MatchString(p.OfferID) {
		return ProductOffer{}, fmt.Errorf("missing or mismatched offer identity for %s/%s — check the product and purchase option", a.ProductID, a.PurchaseOptionID)
	}
	out := ProductOffer{
		PackageName: p.PackageName, ProductID: p.ProductID, PurchaseOptionID: p.PurchaseOptionID, OfferID: p.OfferID,
		State: p.State, Kind: "unknown", RegionCount: len(p.RegionalConfigs), RegionalConfigs: p.RegionalConfigs, OfferTags: p.OfferTags, RegionsVersion: p.RegionsVersion.Version,
	}
	for kind, terms := range map[string]*offerTerms{"discounted": p.Discounted, "pre_order": p.PreOrder, "game_reward": p.GameReward} {
		if terms == nil {
			continue
		}
		if out.Kind != "unknown" {
			return ProductOffer{}, fmt.Errorf("ambiguous offer type for %s — check Play Console", p.OfferID)
		}
		out.Kind = kind
		out.StartTime, out.EndTime, out.ReleaseTime = terms.StartTime, terms.EndTime, terms.ReleaseTime
		out.RedemptionLimit, out.PriceChangeBehavior = terms.RedemptionLimit, terms.PriceChangeBehavior
	}
	if a.IncludeRaw || out.Kind == "unknown" {
		out.Raw = raw
	}
	return out, nil
}

type productOfferPage struct {
	Offers []json.RawMessage `json:"oneTimeProductOffers"`
	pagedResponse
}

func runProductOffers(ctx context.Context, c *Client, args ProductOffersArgs) (ProductOffersResult, error) {
	return c.listProductOffers(ctx, productOfferPageArgs{ProductOffersArgs: args}, false)
}

// MCP callers page through compact summaries or request a single detailed
// offer per page. The CLI and dependency checks walk the full collection.
func runProductOfferPage(ctx context.Context, c *Client, args productOfferPageArgs) (ProductOffersResult, error) {
	return c.listProductOffers(ctx, args, true)
}

// A page from the middle or end is also incomplete. Only a walk starting
// at the beginning and reaching the end can rule out dependent offers.
func (c *Client) listProductOffers(ctx context.Context, args productOfferPageArgs, singlePage bool) (ProductOffersResult, error) {
	parent, err := args.resolve(c)
	if err != nil {
		return ProductOffersResult{}, err
	}
	args.ProductOffersArgs = parent
	out, err := c.readOfferPages(ctx, args, singlePage)
	if err != nil {
		return ProductOffersResult{}, err
	}
	// An empty collection alone doesn't establish that the parent exists.
	if !out.Truncated && len(out.Offers) == 0 {
		product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: parent.PackageName, ProductID: parent.ProductID})
		if err != nil {
			return ProductOffersResult{}, fmt.Errorf("verify empty offer list: %w", err)
		}
		for _, option := range product.PurchaseOptions {
			if option.PurchaseOptionID == parent.PurchaseOptionID {
				return out, nil
			}
		}
		return ProductOffersResult{}, fmt.Errorf("unknown purchase option %s on %s — check rollout play product get", parent.PurchaseOptionID, parent.ProductID)
	}
	return out, nil
}

// A write that already verified the parent can use an empty collection
// directly, avoiding a second product read from a different point in time.
func (c *Client) readOfferPages(ctx context.Context, args productOfferPageArgs, singlePage bool) (ProductOffersResult, error) {
	parent := args.ProductOffersArgs
	summary := singlePage && !args.IncludeDetails && !args.IncludeRaw
	out := ProductOffersResult{
		PackageName: parent.PackageName, ProductID: parent.ProductID, PurchaseOptionID: parent.PurchaseOptionID,
		Offers: []ProductOffer{},
	}
	seen := map[string]bool{}
	truncated, err := eachPage(func(token string) (string, bool, error) {
		query := url.Values{}
		if singlePage {
			token = args.PageToken
			if summary {
				query.Set("pageSize", "50")
			} else {
				query.Set("pageSize", "1")
			}
		}
		if token != "" {
			query.Set("pageToken", token)
		}
		data, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+parent.path(), http.MethodGet, query, nil, fetchOptions{
			client: c.http, policy: retryIdempotent, accept: "application/json", requireOK: true,
		})
		if err != nil {
			return "", false, fmt.Errorf("list offers for %s/%s: %w", parent.ProductID, parent.PurchaseOptionID, err)
		}
		if args.inventory {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				return "", false, fmt.Errorf("decode offer inventory: %w", err)
			}
			for key, value := range fields {
				if (key != "oneTimeProductOffers" && key != "nextPageToken") || string(value) == "null" {
					return "", false, fmt.Errorf("unexpected offer inventory field %q — verify all offers in Play Console", key)
				}
			}
		}
		var page *productOfferPage
		if err := json.Unmarshal(data, &page); err != nil {
			return "", false, fmt.Errorf("decode offer page: %w", err)
		}
		if page == nil {
			return "", false, fmt.Errorf("missing offer page — retry the offer list")
		}
		for _, raw := range page.Offers {
			offer, err := parent.decodeOffer(raw)
			if err != nil {
				return "", false, err
			}
			if seen[offer.OfferID] {
				return "", false, fmt.Errorf("duplicate offer %s — retry the offer list", offer.OfferID)
			}
			seen[offer.OfferID] = true
			if summary {
				offer = ProductOffer{
					PackageName: offer.PackageName, ProductID: offer.ProductID, PurchaseOptionID: offer.PurchaseOptionID,
					OfferID: offer.OfferID, Kind: offer.Kind, State: offer.State, RegionCount: offer.RegionCount,
				}
			}
			out.Offers = append(out.Offers, offer)
		}
		if singlePage {
			out.NextPageToken = page.next()
			return "", false, nil
		}
		return page.next(), true, nil
	})
	if err != nil {
		return ProductOffersResult{}, toolError("product_offers", err)
	}
	out.Truncated = truncated || args.PageToken != "" || out.NextPageToken != ""
	return out, nil
}

func (parent ProductOffersArgs) singleOfferRequest(offerID string) map[string][]map[string]string {
	return map[string][]map[string]string{"requests": {{
		"packageName": parent.PackageName, "productId": parent.ProductID,
		"purchaseOptionId": parent.PurchaseOptionID, "offerId": offerID,
	}}}
}

func runGetProductOffer(ctx context.Context, c *Client, args GetProductOfferArgs) (ProductOffer, error) {
	parent, err := args.ProductOffersArgs.resolve(c)
	if err != nil {
		return ProductOffer{}, err
	}
	if !optionOrOfferID.MatchString(args.OfferID) {
		return ProductOffer{}, fmt.Errorf("invalid offer_id — pass --offer from rollout play product offers")
	}
	body := parent.singleOfferRequest(args.OfferID)
	// A partial response cannot establish the complete terms for a write preview.
	raw, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+parent.path()+":batchGet", http.MethodPost, nil, body, fetchOptions{client: c.http, policy: retryNever, accept: "application/json", requireOK: true})
	if err != nil {
		return ProductOffer{}, toolError("get_product_offer", err)
	}
	var page productOfferPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return ProductOffer{}, fmt.Errorf("decode batchGet offer response: %w", err)
	}
	if len(page.Offers) != 1 || page.next() != "" {
		return ProductOffer{}, fmt.Errorf("expected exactly one offer for %s, got %d — check rollout play product offers", args.OfferID, len(page.Offers))
	}
	offer, err := parent.decodeOffer(page.Offers[0])
	if err != nil {
		return ProductOffer{}, err
	}
	if offer.OfferID != args.OfferID {
		return ProductOffer{}, fmt.Errorf("expected offer %s, received %s — check rollout play product offers", args.OfferID, offer.OfferID)
	}
	return offer, nil
}

func productOfferFlags(cmd *cobra.Command, args *ProductOffersArgs, format *string) {
	args.IncludeRaw = true
	addPackageFlag(cmd, &args.PackageName)
	addFormatFlag(cmd, format)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "buy or rent purchase option ID")
}

var productOfferCmd = &cobra.Command{Use: "offer", Short: "Inspect or manage a one-time product offer"}

func init() {
	var list ProductOffersArgs
	var get GetProductOfferArgs
	var listFormat, getFormat string
	offers := &cobra.Command{
		Use: "offers", Short: "List offers for a purchase option", Args: cobra.NoArgs, Annotations: mcpTool("product_offers"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPlayRead(cmd, list, listFormat, runProductOffers)
		},
	}
	read := &cobra.Command{
		Use: "get", Short: "Inspect one offer by ID", Args: cobra.NoArgs, Annotations: mcpTool("get_product_offer"),
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPlayRead(cmd, get, getFormat, runGetProductOffer)
		},
	}
	productOfferFlags(offers, &list, &listFormat)
	productOfferFlags(read, &get.ProductOffersArgs, &getFormat)
	read.Flags().StringVar(&get.OfferID, "offer", "", "offer ID")
	productOfferCmd.AddCommand(read)
	productCmd.AddCommand(offers, productOfferCmd)
}
