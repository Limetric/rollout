package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

type productOfferChanges struct {
	Discounted *productOfferDiscount `json:"discountedOffer,omitempty" jsonschema:"replace the full discount schedule and redemption limit"`
	PreOrder   *productOfferPreOrder `json:"preOrderOffer,omitempty" jsonschema:"replace the full pre-order schedule with the same price change behavior"`
	Reward     *productOfferReward   `json:"gameRewardOffer,omitempty" jsonschema:"replace game reward terms"`
	Tags       *[]oneTimeOfferTag    `json:"offerTags,omitempty" jsonschema:"replace all tags or [] to clear"`
	Regions    []productOfferRegion  `json:"regionalPricingAndAvailabilityConfigs,omitempty" jsonschema:"merge by regionCode; new markets require availability and one price mode"`
	Remove     []string              `json:"removeRegions,omitempty" jsonschema:"explicit region codes to remove on update"`
}

type productOfferDiscount struct {
	Start string `json:"startTime,omitempty" jsonschema:"RFC 3339 timestamp"`
	End   string `json:"endTime,omitempty" jsonschema:"RFC 3339 timestamp"`
	Limit string `json:"redemptionLimit,omitempty" jsonschema:"string from 1 to 50 or zero or omitted for unlimited"`
}
type productOfferPreOrder struct {
	Start    string `json:"startTime"`
	End      string `json:"endTime"`
	Release  string `json:"releaseTime"`
	Behavior string `json:"priceChangeBehavior"`
}
type productOfferReward struct {
	Limit string `json:"redemptionLimit,omitempty" jsonschema:"string from 1 to 50 or zero or omitted for unlimited"`
}
type productOfferRegion struct {
	Code         string            `json:"regionCode"`
	Availability string            `json:"availability,omitempty" jsonschema:"AVAILABLE or NO_LONGER_AVAILABLE"`
	Free         *struct{}         `json:"free,omitempty"`
	NoOverride   *struct{}         `json:"noOverride,omitempty"`
	Absolute     *regionMoneyInput `json:"absoluteDiscount,omitempty"`
	Relative     *float64          `json:"relativeDiscount,omitempty" jsonschema:"discount fraction strictly between zero and one"`
}

func (c *productOfferChanges) UnmarshalJSON(data []byte) error {
	type plain productOfferChanges
	var v plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		return fmt.Errorf("decode product offer: %w", err)
	}
	if err := checkProductOfferJSON(json.NewDecoder(bytes.NewReader(data))); err != nil {
		return err
	}
	*c = productOfferChanges(v)
	return nil
}

// Typed decoding already checks placement but accepts alternate casing,
// repeated keys and nulls. Reject those before staging the typed values.
func checkProductOfferJSON(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	switch token {
	case nil, "":
		return fmt.Errorf("omit empty strings and nulls in offer settings")
	case json.Delim('['), json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			if token == json.Delim('{') {
				k, err := d.Token()
				if err != nil {
					return err
				}
				key := k.(string)
				if seen[key] {
					return fmt.Errorf("duplicate field %q — specify it once", key)
				}
				seen[key] = true
				switch key {
				case "discountedOffer", "preOrderOffer", "gameRewardOffer", "offerTags", "tag", "regionalPricingAndAvailabilityConfigs", "removeRegions",
					"startTime", "endTime", "releaseTime", "priceChangeBehavior", "redemptionLimit", "regionCode", "availability", "free", "noOverride", "absoluteDiscount", "relativeDiscount", "currencyCode", "units", "nanos":
				default:
					return fmt.Errorf("unexpected field %q — use exact Play field names", key)
				}
			}
			if err := checkProductOfferJSON(d); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func (c productOfferChanges) validate(create bool) error {
	return c.validateTerms(create, create)
}

// The complete merged offer must have terms for every market. Only a
// previously offered market can be marked NO_LONGER_AVAILABLE.
func (c productOfferChanges) validateTerms(complete, create bool) error {
	hasKind := c.Discounted != nil || c.PreOrder != nil || c.Reward != nil
	if (complete || hasKind) && !exactlyOneOfferChoice(c.Discounted != nil, c.PreOrder != nil, c.Reward != nil) {
		return fmt.Errorf("select one discountedOffer, preOrderOffer or gameRewardOffer")
	}
	if !hasKind && c.Tags == nil && c.Regions == nil && c.Remove == nil {
		return fmt.Errorf("provide product offer settings")
	}
	var start, end, release, limit string
	if v := c.Discounted; v != nil {
		start, end, limit = v.Start, v.End, v.Limit
	}
	if v := c.Reward; v != nil {
		limit = v.Limit
	}
	if v := c.PreOrder; v != nil {
		start, end, release = v.Start, v.End, v.Release
		if start == "" || end == "" || release == "" {
			return fmt.Errorf("pre-orders require startTime, endTime and releaseTime")
		}
		switch v.Behavior {
		case "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_TWO_POINT_LOWEST", "PRE_ORDER_PRICE_CHANGE_BEHAVIOR_NEW_ORDERS_ONLY":
		default:
			return fmt.Errorf("supply a valid pre-order priceChangeBehavior")
		}
	}
	if limit != "" {
		n, err := strconv.Atoi(limit)
		if err != nil || n < 0 || n > 50 || strconv.Itoa(n) != limit {
			return fmt.Errorf("use a redemptionLimit string from 1 to 50 or 0 for unlimited")
		}
	}
	var previous time.Time
	for n, stamp := range []string{start, end, release} {
		if stamp == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || !offerTimePattern.MatchString(stamp) || t.UTC().Year() < 1 || t.UTC().Year() > 9999 {
			return fmt.Errorf("use RFC 3339 timestamps for the offer schedule")
		}
		if n == 1 && start != "" && !previous.Before(t) {
			return fmt.Errorf("endTime must be after startTime")
		}
		if n == 2 && t.Before(previous) {
			return fmt.Errorf("releaseTime must be at or after endTime")
		}
		previous = t
	}
	if c.Tags != nil {
		if err := (oneTimeProductChanges{Tags: c.Tags}).validate(); err != nil {
			return err
		}
	}
	if c.Remove != nil && (complete || len(c.Remove) == 0) {
		return fmt.Errorf("removeRegions requires explicit region codes on update")
	}
	if (complete || c.Regions != nil) && len(c.Regions) == 0 {
		return fmt.Errorf("provide at least one regionalPricingAndAvailabilityConfigs entry")
	}
	seen := map[string]bool{}
	for _, code := range c.Remove {
		if !catalogISOCountry(code) || seen[code] {
			return fmt.Errorf("invalid or duplicate removal %q", code)
		}
		seen[code] = true
	}
	for _, r := range c.Regions {
		if !catalogISOCountry(r.Code) || seen[r.Code] {
			return fmt.Errorf("invalid, duplicate or removed region %q", r.Code)
		}
		seen[r.Code] = true
		switch r.Availability {
		case "AVAILABLE":
		case "NO_LONGER_AVAILABLE":
			if create {
				return fmt.Errorf("%s: new regions must be AVAILABLE", r.Code)
			}
		case "":
			if complete {
				return fmt.Errorf("%s: supply availability", r.Code)
			}
		default:
			return fmt.Errorf("%s: use AVAILABLE or NO_LONGER_AVAILABLE", r.Code)
		}
		hasMode := r.Absolute != nil || r.Relative != nil || r.NoOverride != nil || r.Free != nil
		if complete || r.Availability == "" || hasMode {
			if !exactlyOneOfferChoice(r.Absolute != nil, r.Relative != nil, r.NoOverride != nil, r.Free != nil) {
				return fmt.Errorf("%s: select exactly one regional pricing mode", r.Code)
			}
			if c.Reward != nil && r.Free == nil {
				return fmt.Errorf("%s: use free for a game reward", r.Code)
			}
		}
		if _, err := r.Absolute.money(""); err != nil {
			return fmt.Errorf("%s: %w", r.Code, err)
		}
		if r.Relative != nil && !(*r.Relative > 0 && *r.Relative < 1) {
			return fmt.Errorf("%s: relativeDiscount must be strictly between zero and one", r.Code)
		}
	}
	return nil
}

func validateFullProductOffer(doc map[string]any) error {
	type fields productOfferChanges
	var v fields
	if err := json.Unmarshal(jsonRow(doc), &v); err != nil {
		return fmt.Errorf("invalid offer settings: %w", err)
	}
	return productOfferChanges(v).validateTerms(true, false)
}
