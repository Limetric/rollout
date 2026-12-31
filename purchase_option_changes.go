package main

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type purchaseOptionChanges struct {
	Buy      *purchaseBuyChanges  `json:"buyOption,omitempty" jsonschema:"buy settings; an empty object selects buy on creation"`
	Rent     *purchaseRentChanges `json:"rentOption,omitempty"`
	Tags     *[]oneTimeOfferTag   `json:"offerTags,omitempty" jsonschema:"replace all option tags with up to 20 unique tags or [] to clear"`
	Tax      *purchaseTaxChanges  `json:"taxAndComplianceSettings,omitempty"`
	Regions  []optionRegionChange `json:"regionalPricingAndAvailabilityConfigs,omitempty" jsonschema:"creation only; supply a price and availability for each region"`
	Defaults *optionDefaultChange `json:"newRegionsConfig,omitempty" jsonschema:"creation only; supply AVAILABLE and both USD and EUR prices"`
}

type purchaseBuyChanges struct {
	MultiQuantityEnabled *bool `json:"multiQuantityEnabled,omitempty"`
	LegacyCompatible     *bool `json:"legacyCompatible,omitempty"`
}

type purchaseRentChanges struct {
	RentalPeriod     *string `json:"rentalPeriod,omitempty" jsonschema:"required on creation; PT48H, PT72H, P30D or P60D"`
	ExpirationPeriod *string `json:"expirationPeriod,omitempty" jsonschema:"PT24H, PT48H, P1W or P1M depending on rentalPeriod; empty string clears on update"`
}

type purchaseTaxChanges struct {
	WithdrawalRightType string `json:"withdrawalRightType" jsonschema:"WITHDRAWAL_RIGHT_SERVICE or WITHDRAWAL_RIGHT_DIGITAL_CONTENT to reset"`
}

func (c *purchaseOptionChanges) UnmarshalJSON(data []byte) error {
	type plain purchaseOptionChanges
	var decoded plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return fmt.Errorf("decode purchase option changes: %w", err)
	}
	if err := checkPurchaseOptionJSON(json.NewDecoder(bytes.NewReader(data)), ""); err != nil {
		return err
	}
	*c = purchaseOptionChanges(decoded)
	return nil
}

// The typed decoder checks field placement but accepts alternate casing,
// repeated keys and null. Only expirationPeriod supports a string clear.
func checkPurchaseOptionJSON(d *json.Decoder, field string) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch tok {
	case nil:
		return fmt.Errorf("null is not supported for %q — omit unchanged fields", field)
	case "":
		if field != "expirationPeriod" {
			return fmt.Errorf("empty %s — omit unchanged fields", field)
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
					return fmt.Errorf("duplicate field %q — specify it once", key)
				}
				seen[key] = true
				switch key {
				case "buyOption", "legacyCompatible", "multiQuantityEnabled", "rentOption", "rentalPeriod", "expirationPeriod",
					"offerTags", "tag", "taxAndComplianceSettings", "withdrawalRightType", optionRegionsField, "newRegionsConfig",
					"regionCode", "availability", "price", "currencyCode", "units", "nanos", "usdPrice", "eurPrice":
				default:
					return fmt.Errorf("unexpected field %q — use exact Play field names", key)
				}
			}
			if err := checkPurchaseOptionJSON(d, key); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func (c purchaseOptionChanges) validate(create bool) error {
	if c.Buy != nil && c.Rent != nil || create && c.Buy == nil && c.Rent == nil {
		return fmt.Errorf("supply exactly one of buyOption or rentOption")
	}
	if create {
		if len(c.Regions) == 0 {
			return fmt.Errorf("supply initial regionalPricingAndAvailabilityConfigs")
		}
		if err := (optionRegionChanges{Regions: c.Regions, Defaults: c.Defaults}).validate(); err != nil {
			return err
		}
		for _, r := range c.Regions {
			if r.Price == nil || r.Availability == "" || r.Availability == "NO_LONGER_AVAILABLE" {
				return fmt.Errorf("%s: supply an initial price and availability; NO_LONGER_AVAILABLE requires a previously available region", r.Code)
			}
			if c.Rent != nil && r.Availability == "AVAILABLE_IF_RELEASED" {
				return fmt.Errorf("%s: pre-order availability AVAILABLE_IF_RELEASED requires buyOption", r.Code)
			}
		}
		if d := c.Defaults; d != nil && (d.Availability != "AVAILABLE" || d.USD == nil || d.EUR == nil) {
			return fmt.Errorf("newRegionsConfig requires AVAILABLE, usdPrice and eurPrice on creation")
		}
	} else {
		if c.Regions != nil || c.Defaults != nil {
			return fmt.Errorf("use purchase-option set-regions for existing regional settings")
		}
		if c.Buy == nil && c.Rent == nil && c.Tags == nil && c.Tax == nil {
			return fmt.Errorf("supply buy, rent, tag or tax changes")
		}
		if b := c.Buy; b != nil && b.MultiQuantityEnabled == nil && b.LegacyCompatible == nil {
			return fmt.Errorf("buyOption requires multiQuantityEnabled or legacyCompatible on update")
		}
	}
	if c.Tax != nil && c.Tax.WithdrawalRightType != "WITHDRAWAL_RIGHT_DIGITAL_CONTENT" && c.Tax.WithdrawalRightType != "WITHDRAWAL_RIGHT_SERVICE" {
		return fmt.Errorf("use withdrawalRightType WITHDRAWAL_RIGHT_SERVICE or WITHDRAWAL_RIGHT_DIGITAL_CONTENT")
	}
	if c.Tags != nil {
		if err := (oneTimeProductChanges{Tags: c.Tags}).validate(); err != nil {
			return err
		}
	}
	if r := c.Rent; r != nil {
		if r.RentalPeriod == nil && (create || r.ExpirationPeriod == nil) {
			return fmt.Errorf("supply rentalPeriod on creation or at least one rentOption field on update")
		}
		if create && r.ExpirationPeriod != nil && *r.ExpirationPeriod == "" {
			return fmt.Errorf("omit expirationPeriod on creation instead of clearing it")
		}
		return r.validatePeriods()
	}
	return nil
}

// Play Console's allowed rental and expiration pairs:
// https://support.google.com/googleplay/android-developer/answer/16430488
func (r purchaseRentChanges) validatePeriods() error {
	expiration := ""
	if r.ExpirationPeriod != nil {
		expiration = *r.ExpirationPeriod
		switch expiration {
		case "P1D":
			expiration = "PT24H"
		case "P2D":
			expiration = "PT48H"
		case "P7D":
			expiration = "P1W"
		case "", "PT24H", "PT48H", "P1W", "P1M":
		default:
			return fmt.Errorf("invalid expirationPeriod %q — use PT24H, PT48H, P1W or P1M", expiration)
		}
	}
	if r.RentalPeriod == nil {
		return nil
	}
	switch *r.RentalPeriod {
	case "PT48H", "P2D":
		if expiration == "" || expiration == "PT24H" {
			return nil
		}
	case "PT72H", "P3D":
		if expiration == "" || expiration == "PT24H" || expiration == "PT48H" {
			return nil
		}
	case "P30D":
		if expiration != "P1M" {
			return nil
		}
	case "P60D":
		if expiration == "" || expiration == "P1M" {
			return nil
		}
	default:
		return fmt.Errorf("invalid rentalPeriod %q — use PT48H, PT72H, P30D or P60D", *r.RentalPeriod)
	}
	return fmt.Errorf("expirationPeriod %s is incompatible with rentalPeriod %s — change or clear expirationPeriod", expiration, *r.RentalPeriod)
}

func (c purchaseOptionChanges) validateMerged(option map[string]any) error {
	if c.Rent == nil {
		return nil
	}
	rent, _ := option["rentOption"].(map[string]any)
	rental, ok := rent["rentalPeriod"].(string)
	if !ok {
		return fmt.Errorf("merged rentOption requires a rentalPeriod")
	}
	expiration, ok := rent["expirationPeriod"].(string)
	if _, present := rent["expirationPeriod"]; present && !ok {
		return fmt.Errorf("invalid expirationPeriod in merged rentOption")
	}
	return (purchaseRentChanges{RentalPeriod: &rental, ExpirationPeriod: &expiration}).validatePeriods()
}
