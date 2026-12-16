package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

type subscriptionOfferChanges struct {
	Targeting      *offerTargeting    `json:"targeting,omitempty" jsonschema:"replace the targeting rule"`
	ClearTargeting bool               `json:"clearTargeting,omitempty" jsonschema:"true to switch to developer-determined eligibility"`
	Start          string             `json:"startTime,omitempty" jsonschema:"RFC 3339 start timestamp"`
	End            string             `json:"endTime,omitempty" jsonschema:"RFC 3339 end timestamp"`
	ClearStart     bool               `json:"clearStartTime,omitempty"`
	ClearEnd       bool               `json:"clearEndTime,omitempty"`
	Tags           *[]oneTimeOfferTag `json:"offerTags,omitempty" jsonschema:"replace all tags or [] to clear"`
	Regions        []offerMarket      `json:"regionalConfigs,omitempty" jsonschema:"merge availability by regionCode"`
	Remove         []string           `json:"removeRegions,omitempty" jsonschema:"explicit region codes to remove"`
	Future         *offerFutureMarket `json:"otherRegionsConfig,omitempty"`
	Phases         []offerPhaseInput  `json:"phases,omitempty" jsonschema:"replace all phases in order with complete regional pricing"`
}

type offerMarket struct {
	Code      string `json:"regionCode"`
	Available *bool  `json:"newSubscriberAvailability"`
}
type offerFutureMarket struct {
	Available *bool `json:"otherRegionsNewSubscriberAvailability"`
}

type offerPhaseInput struct {
	Duration string             `json:"duration"`
	Count    int32              `json:"recurrenceCount"`
	Regions  []offerPhaseMarket `json:"regionalConfigs"`
	Future   *offerPhaseFuture  `json:"otherRegionsConfig,omitempty"`
}

type offerPhaseMarket struct {
	Code     string            `json:"regionCode"`
	Free     *struct{}         `json:"free,omitempty"`
	Price    *regionMoneyInput `json:"price,omitempty"`
	Absolute *regionMoneyInput `json:"absoluteDiscount,omitempty"`
	Relative *float64          `json:"relativeDiscount,omitempty"`
}

type offerPhaseFuture struct {
	Free     *struct{}          `json:"free,omitempty"`
	Prices   *offerFuturePrices `json:"otherRegionsPrices,omitempty"`
	Absolute *offerFuturePrices `json:"absoluteDiscounts,omitempty"`
	Relative *float64           `json:"relativeDiscount,omitempty"`
}

type offerFuturePrices struct {
	USD *regionMoneyInput `json:"usdPrice"`
	EUR *regionMoneyInput `json:"eurPrice"`
}

type offerTargeting struct {
	Acquisition *struct {
		Scope offerTargetScope `json:"scope"`
	} `json:"acquisitionRule,omitempty"`
	Upgrade *struct {
		Scope  offerTargetScope `json:"scope"`
		Period *string          `json:"billingPeriodDuration,omitempty"`
		Once   *bool            `json:"oncePerUser,omitempty"`
	} `json:"upgradeRule,omitempty"`
	Retention *struct {
		Scope    *offerTargetScope `json:"scope,omitempty"`
		Minimum  string            `json:"minDuration,omitempty"`
		Multiple *bool             `json:"allowMultipleClaims,omitempty"`
		Cooldown string            `json:"minOfferCooldownDuration,omitempty"`
	} `json:"retentionRule,omitempty"`
	PerUser *struct{} `json:"retentionPerUserRule,omitempty"`
}
type offerTargetScope struct {
	This     *struct{} `json:"thisSubscription,omitempty"`
	Any      *struct{} `json:"anySubscriptionInApp,omitempty"`
	Specific string    `json:"specificSubscriptionInApp,omitempty"`
}

func (c *subscriptionOfferChanges) UnmarshalJSON(data []byte) error {
	type plain subscriptionOfferChanges
	var v plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&v); err != nil {
		return fmt.Errorf("decode offer: %w", err)
	}
	if err := checkSubscriptionOfferJSON(json.NewDecoder(bytes.NewReader(data)), ""); err != nil {
		return err
	}
	*c = subscriptionOfferChanges(v)
	return nil
}

// The typed decoder checks field placement but tolerates case variants,
// duplicate keys and nulls, which could silently change a price or a clear.
func checkSubscriptionOfferJSON(d *json.Decoder, field string) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch tok {
	case nil, "":
		return fmt.Errorf("omit %q instead of null or an empty string", field)
	case false:
		if field == "clearTargeting" || field == "clearStartTime" || field == "clearEndTime" {
			return fmt.Errorf("use %s:true or omit it", field)
		}
	case json.Delim('['), json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key := field
			if tok == json.Delim('{') {
				k, err := d.Token()
				if err != nil {
					return err
				}
				key = k.(string)
				if seen[key] {
					return fmt.Errorf("duplicate field %q", key)
				}
				seen[key] = true
				switch key {
				case "targeting", "clearTargeting", "startTime", "endTime", "clearStartTime", "clearEndTime", "offerTags", "tag", "regionalConfigs", "removeRegions", "otherRegionsConfig", "phases",
					"regionCode", "newSubscriberAvailability", "otherRegionsNewSubscriberAvailability", "duration", "recurrenceCount", "free", "price", "absoluteDiscount", "relativeDiscount", "otherRegionsPrices", "absoluteDiscounts", "usdPrice", "eurPrice", "currencyCode", "units", "nanos",
					"acquisitionRule", "upgradeRule", "retentionRule", "retentionPerUserRule", "scope", "billingPeriodDuration", "oncePerUser", "minDuration", "allowMultipleClaims", "minOfferCooldownDuration", "thisSubscription", "anySubscriptionInApp", "specificSubscriptionInApp":
				default:
					return fmt.Errorf("unexpected field %q — use exact Play field names", key)
				}
			}
			if err := checkSubscriptionOfferJSON(d, key); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func exactlyOneOfferChoice(choices ...bool) bool {
	n := 0
	for _, ok := range choices {
		if ok {
			n++
		}
	}
	return n == 1
}

var offerPeriodPattern = regexp.MustCompile(`^P([1-9][0-9]{0,8})([DWMY])$`)

func (t offerTargeting) validate() error {
	if !exactlyOneOfferChoice(t.Acquisition != nil, t.Upgrade != nil, t.Retention != nil, t.PerUser != nil) {
		return fmt.Errorf("select one targeting rule or use clearTargeting")
	}
	if r := t.Acquisition; r != nil {
		s := r.Scope
		if s.Specific != "" || !exactlyOneOfferChoice(s.This != nil, s.Any != nil) {
			return fmt.Errorf("acquisitionRule requires thisSubscription or anySubscriptionInApp")
		}
	}
	if r := t.Upgrade; r != nil {
		s := r.Scope
		if s.Any != nil || !exactlyOneOfferChoice(s.This != nil, s.Specific != "") || s.Specific != "" && !subscriptionProductID.MatchString(s.Specific) {
			return fmt.Errorf("upgradeRule requires thisSubscription or a valid specificSubscriptionInApp ID")
		}
		if r.Period != nil {
			return validatePlanPeriod(r.Period, true, false, false)
		}
	}
	if r := t.Retention; r != nil {
		if s := r.Scope; s != nil && (s.This == nil || s.Any != nil || s.Specific != "") {
			return fmt.Errorf("retentionRule only supports thisSubscription")
		}
		if r.Minimum != "" && !offerPeriodPattern.MatchString(r.Minimum) {
			return fmt.Errorf("use a positive ISO 8601 minDuration")
		}
		if r.Cooldown != "" && (r.Multiple == nil || !*r.Multiple || !offerPeriodPattern.MatchString(r.Cooldown)) {
			return fmt.Errorf("minOfferCooldownDuration requires a positive ISO 8601 period and allowMultipleClaims:true")
		}
	}
	return nil
}

var offerTimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?(Z|[+-]([01][0-9]|2[0-3]):[0-5][0-9])$`)

func (c subscriptionOfferChanges) validate(create bool) error {
	if c.Targeting == nil && !c.ClearTargeting && c.Start == "" && c.End == "" && !c.ClearStart && !c.ClearEnd && c.Tags == nil && c.Regions == nil && c.Remove == nil && c.Future == nil && c.Phases == nil {
		return fmt.Errorf("supply offer settings")
	}
	if c.ClearTargeting && (create || c.Targeting != nil) || c.ClearStart && (create || c.Start != "") || c.ClearEnd && (create || c.End != "") {
		return fmt.Errorf("clear only an existing field without supplying a replacement")
	}
	if c.Targeting != nil {
		if err := c.Targeting.validate(); err != nil {
			return err
		}
	}
	var start time.Time
	for n, stamp := range []string{c.Start, c.End} {
		if stamp == "" {
			continue
		}
		v, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || !offerTimePattern.MatchString(stamp) || v.UTC().Year() < 1 || v.UTC().Year() > 9999 {
			return fmt.Errorf("use RFC 3339 timestamps for startTime and endTime")
		}
		if n == 1 && c.Start != "" && !v.After(start) {
			return fmt.Errorf("endTime must be after startTime")
		}
		start = v
	}
	if c.Tags != nil {
		if err := (oneTimeProductChanges{Tags: c.Tags}).validate(); err != nil {
			return err
		}
	}
	if (create || c.Regions != nil) && len(c.Regions) == 0 {
		return fmt.Errorf("supply at least one regionalConfigs entry")
	}
	if c.Remove != nil && (create || len(c.Remove) == 0) {
		return fmt.Errorf("removeRegions requires explicit regions on update")
	}
	regions := map[string]bool{}
	for _, r := range c.Regions {
		if !priceRegionPattern.MatchString(r.Code) || regions[r.Code] || r.Available == nil {
			return fmt.Errorf("supply unique uppercase regions with newSubscriberAvailability for %q", r.Code)
		}
		regions[r.Code] = true
	}
	for _, code := range c.Remove {
		if !priceRegionPattern.MatchString(code) || regions[code] {
			return fmt.Errorf("invalid, duplicate or conflicting removal %q", code)
		}
		regions[code] = true
	}
	if c.Future != nil && c.Future.Available == nil {
		return fmt.Errorf("supply otherRegionsNewSubscriberAvailability")
	}
	if (create || c.Phases != nil) && len(c.Phases) == 0 || len(c.Phases) > 2 {
		return fmt.Errorf("supply one or two ordered phases")
	}
	for n, p := range c.Phases {
		if err := p.validate(n, regions, c.Future, create); err != nil {
			return fmt.Errorf("phase %d: %w", n+1, err)
		}
	}
	return nil
}

func (p offerPhaseInput) validate(index int, regions map[string]bool, future *offerFutureMarket, full bool) error {
	period := offerPeriodPattern.FindStringSubmatch(p.Duration)
	if period == nil || p.Count < 1 || p.Count > 52 {
		return fmt.Errorf("use a positive ISO 8601 duration and recurrenceCount from 1 to 52")
	}
	if len(p.Regions) == 0 || full && len(p.Regions) != len(regions) {
		return fmt.Errorf("supply exactly one price for each offer region")
	}
	seen := map[string]bool{}
	free := false
	for _, r := range p.Regions {
		if !priceRegionPattern.MatchString(r.Code) || seen[r.Code] || full && !regions[r.Code] {
			return fmt.Errorf("invalid, duplicate or unmatched phase region %q", r.Code)
		}
		seen[r.Code] = true
		if err := checkPhaseMode(r.Free != nil, r.Price != nil, r.Absolute != nil, r.Relative); err != nil {
			return fmt.Errorf("%s: %w", r.Code, err)
		}
		for _, m := range []*regionMoneyInput{r.Price, r.Absolute} {
			if _, err := m.money(""); err != nil {
				return fmt.Errorf("%s: %w", r.Code, err)
			}
		}
		free = free || r.Free != nil
	}
	if full && future != nil && *future.Available && p.Future == nil {
		return fmt.Errorf("provide otherRegionsConfig pricing for enabled future markets")
	}
	if f := p.Future; f != nil {
		if err := checkPhaseMode(f.Free != nil, f.Prices != nil, f.Absolute != nil, f.Relative); err != nil {
			return fmt.Errorf("otherRegionsConfig: %w", err)
		}
		for _, pair := range []*offerFuturePrices{f.Prices, f.Absolute} {
			if pair == nil {
				continue
			}
			if pair.USD == nil || pair.EUR == nil {
				return fmt.Errorf("future markets require both usdPrice and eurPrice")
			}
			if _, err := pair.USD.money("USD"); err != nil {
				return err
			}
			if _, err := pair.EUR.money("EUR"); err != nil {
				return err
			}
		}
		free = free || f.Free != nil
	}
	if free {
		n, _ := strconv.Atoi(period[1])
		if index != 0 || p.Count != 1 || period[2] == "D" && n < 3 || n > map[string]int{"D": 1095, "W": 156, "M": 36, "Y": 3}[period[2]] {
			return fmt.Errorf("use a single free trial first, lasting 3 days to 3 years")
		}
	}
	return nil
}

func checkPhaseMode(free, fixed, absolute bool, relative *float64) error {
	if !exactlyOneOfferChoice(free, fixed, absolute, relative != nil) {
		return fmt.Errorf("select one free, fixed price, absolute or relative discount mode")
	}
	if relative != nil && !(*relative > 0 && *relative < 1) {
		return fmt.Errorf("relativeDiscount must be strictly between 0 and 1")
	}
	return nil
}

// Validate the merged resource without treating server-only fields as user
// input. Play omits false availability, while a caller must specify it.
func validateFullOffer(doc map[string]any) error {
	type plain subscriptionOfferChanges
	var v plain
	if err := json.Unmarshal(jsonRow(doc), &v); err != nil {
		return fmt.Errorf("invalid offer settings: %w", err)
	}
	for n := range v.Regions {
		if v.Regions[n].Available == nil {
			v.Regions[n].Available = new(bool)
		}
	}
	if v.Future != nil && v.Future.Available == nil {
		v.Future.Available = new(bool)
	}
	return subscriptionOfferChanges(v).validate(true)
}
