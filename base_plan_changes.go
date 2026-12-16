package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
)

type basePlanChanges struct {
	Auto            *planAutoChanges        `json:"autoRenewingBasePlanType,omitempty"`
	Prepaid         *planPrepaidChanges     `json:"prepaidBasePlanType,omitempty"`
	Installments    *planInstallmentChanges `json:"installmentsBasePlanType,omitempty"`
	Tags            *[]oneTimeOfferTag      `json:"offerTags,omitempty" jsonschema:"up to 20 unique tags or [] to clear"`
	Transition      *planTransitionTarget   `json:"transitionTargetConfig,omitempty" jsonschema:"target auto-renewing plan with matching billing period"`
	ClearTransition bool                    `json:"clearTransitionTarget,omitempty" jsonschema:"true to remove the transition target on update"`
	Regions         []planRegionChange      `json:"regionalConfigs,omitempty" jsonschema:"required on creation; supply availability and local price"`
	Defaults        *planDefaultChange      `json:"otherRegionsConfig,omitempty" jsonschema:"creation only; supply availability and both USD and EUR prices"`
}

type planTransitionTarget struct {
	ProductID  string `json:"productId"`
	BasePlanID string `json:"basePlanId"`
}

type planRenewalChanges struct {
	BillingPeriodDuration *string `json:"billingPeriodDuration,omitempty" jsonschema:"required on creation and immutable; installments use P1M"`
	GracePeriodDuration   *string `json:"gracePeriodDuration,omitempty" jsonschema:"P0D through the shorter of the billing period and P30D"`
	AccountHoldDuration   *string `json:"accountHoldDuration,omitempty" jsonschema:"P0D to P60D; total with grace must be 30 to 60 days; empty string resets to recommended"`
	ProrationMode         *string `json:"prorationMode,omitempty"`
	ResubscribeState      *string `json:"resubscribeState,omitempty"`
}
type planAutoChanges struct {
	planRenewalChanges
	LegacyCompatible                    *bool   `json:"legacyCompatible,omitempty"`
	LegacyCompatibleSubscriptionOfferID *string `json:"legacyCompatibleSubscriptionOfferId,omitempty" jsonschema:"offer ID or empty string to clear"`
}
type planPrepaidChanges struct {
	BillingPeriodDuration *string `json:"billingPeriodDuration,omitempty" jsonschema:"required on creation and immutable"`
	TimeExtension         *string `json:"timeExtension,omitempty" jsonschema:"TIME_EXTENSION_ACTIVE or TIME_EXTENSION_INACTIVE"`
}
type planInstallmentChanges struct {
	planRenewalChanges
	CommittedPaymentsCount *int    `json:"committedPaymentsCount,omitempty" jsonschema:"3 to 24 monthly payments; creation only"`
	RenewalType            *string `json:"renewalType,omitempty" jsonschema:"RENEWAL_TYPE_RENEWS_WITH_COMMITMENT or RENEWAL_TYPE_RENEWS_WITHOUT_COMMITMENT; creation only"`
}

func (c *basePlanChanges) UnmarshalJSON(data []byte) error {
	type plain basePlanChanges
	var decoded plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return fmt.Errorf("decode base plan changes: %w", err)
	}
	if err := checkBasePlanJSON(json.NewDecoder(bytes.NewReader(data)), ""); err != nil {
		return err
	}
	*c = basePlanChanges(decoded)
	return nil
}

// The typed decoder enforces placement but accepts alternate casing,
// duplicates and nulls. Regional and tag collections use their own checks.
func checkBasePlanJSON(d *json.Decoder, field string) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch tok {
	case nil:
		return fmt.Errorf("null is not supported for %q — omit unchanged fields", field)
	case "":
		if field != "accountHoldDuration" && field != "legacyCompatibleSubscriptionOfferId" {
			return fmt.Errorf("empty %s — omit unchanged fields", field)
		}
	case false:
		if field == "clearTransitionTarget" {
			return fmt.Errorf("use clearTransitionTarget:true to remove the target or omit it")
		}
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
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
			case "regionalConfigs", "otherRegionsConfig":
				err = checkRegionJSON(d)
			case "offerTags":
				err = checkCatalogJSON(d, key)
			case "autoRenewingBasePlanType", "prepaidBasePlanType", "installmentsBasePlanType", "transitionTargetConfig", "productId", "basePlanId", "clearTransitionTarget",
				"billingPeriodDuration", "accountHoldDuration", "gracePeriodDuration", "legacyCompatible", "legacyCompatibleSubscriptionOfferId", "resubscribeState", "prorationMode", "timeExtension", "committedPaymentsCount", "renewalType":
				err = checkBasePlanJSON(d, key)
			default:
				return fmt.Errorf("unexpected field %q — use exact Play field names", key)
			}
			if err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func (c basePlanChanges) validate(create bool) error {
	kinds := 0
	for _, provided := range []bool{c.Auto != nil, c.Prepaid != nil, c.Installments != nil} {
		if provided {
			kinds++
		}
	}
	if kinds > 1 || create && kinds != 1 {
		return fmt.Errorf("select exactly one auto-renewing, prepaid or installments type")
	}
	if create {
		if len(c.Regions) == 0 {
			return fmt.Errorf("supply initial regionalConfigs")
		}
		for _, r := range c.Regions {
			if r.Available == nil || r.Price == nil {
				return fmt.Errorf("%s: supply newSubscriberAvailability and price for each initial region", r.Code)
			}
			if *r.Available && c.Installments != nil {
				switch r.Code {
				case "BR", "FR", "IT", "ES":
				default:
					return fmt.Errorf("installments are available only in BR, FR, IT and ES, not %s", r.Code)
				}
			}
			if *r.Available && c.Transition != nil && !planTransitionRegion(r.Code) {
				return fmt.Errorf("transition plans are unavailable in %s", r.Code)
			}
		}
		if d := c.Defaults; d != nil && (d.Available == nil || d.USD == nil || d.EUR == nil) {
			return fmt.Errorf("otherRegionsConfig requires newSubscriberAvailability, usdPrice and eurPrice")
		}
	} else {
		if c.Regions != nil || c.Defaults != nil {
			return fmt.Errorf("use base-plan set-regions to change existing regional settings")
		}
		if kinds == 0 && c.Tags == nil && c.Transition == nil && !c.ClearTransition {
			return fmt.Errorf("provide base plan settings, tags or a transition change")
		}
	}
	if c.ClearTransition && (create || c.Transition != nil) {
		return fmt.Errorf("clearTransitionTarget is only for updates without transitionTargetConfig")
	}
	if (c.Transition != nil || c.ClearTransition) && (c.Prepaid != nil || c.Installments != nil) {
		return fmt.Errorf("only auto-renewing plans support transition targets")
	}
	if t := c.Transition; t != nil && (!subscriptionProductID.MatchString(t.ProductID) || !subscriptionChildID.MatchString(t.BasePlanID)) {
		return fmt.Errorf("supply valid productId and basePlanId in transitionTargetConfig")
	}
	if c.Tags != nil {
		if err := (oneTimeProductChanges{Tags: c.Tags}).validate(); err != nil {
			return err
		}
	}
	if p := c.Prepaid; p != nil {
		if *p == (planPrepaidChanges{}) {
			return fmt.Errorf("provide prepaid plan settings")
		}
		if p.TimeExtension != nil && *p.TimeExtension != "TIME_EXTENSION_ACTIVE" && *p.TimeExtension != "TIME_EXTENSION_INACTIVE" {
			return fmt.Errorf("use TIME_EXTENSION_ACTIVE or TIME_EXTENSION_INACTIVE")
		}
		return validatePlanPeriod(p.BillingPeriodDuration, create, true, false)
	}
	if a := c.Auto; a != nil {
		if *a == (planAutoChanges{}) {
			return fmt.Errorf("provide auto-renewing plan settings")
		}
		if a.LegacyCompatible != nil && *a.LegacyCompatible && c.Transition != nil {
			return fmt.Errorf("a transition source cannot be legacyCompatible")
		}
		if id := a.LegacyCompatibleSubscriptionOfferID; id != nil && *id != "" {
			if !subscriptionChildID.MatchString(*id) || create || a.LegacyCompatible != nil && !*a.LegacyCompatible {
				return fmt.Errorf("use an existing offer ID on a legacyCompatible base plan")
			}
		}
		return a.planRenewalChanges.validate(create, false)
	}
	if i := c.Installments; i != nil {
		if *i == (planInstallmentChanges{}) {
			return fmt.Errorf("provide installments plan settings")
		}
		if create {
			if i.CommittedPaymentsCount == nil || *i.CommittedPaymentsCount < 3 || *i.CommittedPaymentsCount > 24 {
				return fmt.Errorf("committedPaymentsCount must be 3 through 24")
			}
			if i.RenewalType == nil || *i.RenewalType != "RENEWAL_TYPE_RENEWS_WITH_COMMITMENT" && *i.RenewalType != "RENEWAL_TYPE_RENEWS_WITHOUT_COMMITMENT" {
				return fmt.Errorf("use RENEWAL_TYPE_RENEWS_WITH_COMMITMENT or RENEWAL_TYPE_RENEWS_WITHOUT_COMMITMENT")
			}
		} else if i.CommittedPaymentsCount != nil || i.RenewalType != nil {
			return fmt.Errorf("committedPaymentsCount and renewalType are immutable — create another plan")
		}
		return i.planRenewalChanges.validate(create, true)
	}
	return nil
}

// Supported periods, installment markets and transition rules:
// https://support.google.com/googleplay/android-developer/answer/140504
func planTransitionRegion(code string) bool {
	switch code {
	case "HR", "IN", "IL", "KR", "RO":
		return false
	}
	return true
}

func validatePlanPeriod(period *string, create, prepaid, installments bool) error {
	if !create {
		if period != nil {
			return fmt.Errorf("billingPeriodDuration is immutable — create another plan")
		}
		return nil
	}
	if period == nil {
		return fmt.Errorf("supply billingPeriodDuration")
	}
	if installments && *period != "P1M" {
		return fmt.Errorf("installments require monthly billingPeriodDuration P1M")
	}
	switch *period {
	case "P1D", "P3D":
		if prepaid {
			return nil
		}
	case "P1W", "P4W", "P1M", "P2M", "P3M", "P4M", "P6M", "P8M", "P1Y":
		return nil
	}
	return fmt.Errorf("unsupported billingPeriodDuration %q — use P1W, P4W, P1M, P2M, P3M, P4M, P6M, P8M, P1Y or prepaid P1D/P3D", *period)
}

func (r planRenewalChanges) validate(create, installments bool) error {
	if err := validatePlanPeriod(r.BillingPeriodDuration, create, false, installments); err != nil {
		return err
	}
	if p := r.ProrationMode; p != nil && *p != "SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE" && *p != "SUBSCRIPTION_PRORATION_MODE_CHARGE_FULL_PRICE_IMMEDIATELY" {
		return fmt.Errorf("use SUBSCRIPTION_PRORATION_MODE_CHARGE_ON_NEXT_BILLING_DATE or SUBSCRIPTION_PRORATION_MODE_CHARGE_FULL_PRICE_IMMEDIATELY")
	}
	if s := r.ResubscribeState; s != nil && *s != "RESUBSCRIBE_STATE_ACTIVE" && *s != "RESUBSCRIBE_STATE_INACTIVE" {
		return fmt.Errorf("use RESUBSCRIBE_STATE_ACTIVE or RESUBSCRIBE_STATE_INACTIVE")
	}
	return r.validateRecovery(create)
}

func planDays(value string, max int) (int, error) {
	if len(value) >= 3 && value[0] == 'P' && value[len(value)-1] == 'D' {
		n, err := strconv.Atoi(value[1 : len(value)-1])
		if err == nil && n >= 0 && n <= max && strconv.Itoa(n) == value[1:len(value)-1] {
			return n, nil
		}
	}
	return 0, fmt.Errorf("use P0D through P%dD", max)
}

func (r planRenewalChanges) validateRecovery(complete bool) error {
	maxGrace := 30
	if r.BillingPeriodDuration != nil {
		switch *r.BillingPeriodDuration {
		case "P1W":
			maxGrace = 7
		case "P4W":
			maxGrace = 28
		}
	}
	grace := 0
	if r.GracePeriodDuration != nil {
		n, err := planDays(*r.GracePeriodDuration, maxGrace)
		if err != nil {
			return fmt.Errorf("gracePeriodDuration: %w", err)
		}
		grace = n
	}
	if r.AccountHoldDuration == nil || *r.AccountHoldDuration == "" {
		return nil
	}
	hold, err := planDays(*r.AccountHoldDuration, 60)
	if err != nil {
		return fmt.Errorf("accountHoldDuration: %w", err)
	}
	if r.GracePeriodDuration == nil {
		if complete && (hold < 30 || hold+maxGrace > 60) {
			return fmt.Errorf("specify gracePeriodDuration to verify the combined grace and account hold duration")
		}
		return nil
	}
	if grace+hold < 30 || grace+hold > 60 {
		return fmt.Errorf("gracePeriodDuration and accountHoldDuration must total 30 to 60 days")
	}
	return nil
}

// Recheck coupled settings after applying the supplied fields to Play's
// current plan. A tags-only patch need not interpret unrelated plan terms.
func (c basePlanChanges) validateMerged(plan map[string]any) error {
	auto, ok := plan["autoRenewingBasePlanType"].(map[string]any)
	if (c.Transition != nil || c.ClearTransition) && !ok {
		return fmt.Errorf("only auto-renewing plans support transition targets")
	}
	if c.Transition != nil {
		rows, _ := plan["regionalConfigs"].([]any)
		for _, row := range rows {
			region, _ := row.(map[string]any)
			code, _ := region["regionCode"].(string)
			if region["newSubscriberAvailability"] == true && !planTransitionRegion(code) {
				return fmt.Errorf("transition plans are unavailable in %s", code)
			}
		}
	}
	if c.Auto != nil || c.Transition != nil {
		if auto["legacyCompatible"] == true && plan["transitionTargetConfig"] != nil {
			return fmt.Errorf("a transition source cannot be legacyCompatible")
		}
		if id, _ := auto["legacyCompatibleSubscriptionOfferId"].(string); id != "" && auto["legacyCompatible"] != true {
			return fmt.Errorf("clear legacyCompatibleSubscriptionOfferId when disabling legacy compatibility")
		}
	}
	var renewal *planRenewalChanges
	settings := auto
	if c.Auto != nil {
		renewal = &c.Auto.planRenewalChanges
	}
	if c.Installments != nil {
		renewal = &c.Installments.planRenewalChanges
		settings, _ = plan["installmentsBasePlanType"].(map[string]any)
	}
	if renewal == nil || renewal.GracePeriodDuration == nil && renewal.AccountHoldDuration == nil {
		return nil
	}
	var merged planRenewalChanges
	if err := json.Unmarshal(jsonRow(settings), &merged); err != nil || merged.BillingPeriodDuration == nil {
		return fmt.Errorf("cannot verify billing period and recovery settings — check Play Console")
	}
	return merged.validateRecovery(true)
}
