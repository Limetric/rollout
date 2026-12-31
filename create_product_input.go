package main

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type createProductInput struct {
	Listings     []oneTimeListingChange    `json:"listings" jsonschema:"at least one listing; each languageCode requires title and description"`
	Tags         *[]oneTimeOfferTag        `json:"offerTags,omitempty" jsonschema:"up to 20 unique product tags"`
	Tax          *oneTimeProductTaxChanges `json:"taxAndComplianceSettings,omitempty"`
	Restrictions *paymentRestrictions      `json:"restrictedPaymentCountries,omitempty"`
	Options      []initialPurchaseOption   `json:"purchaseOptions" jsonschema:"one to 100 initial purchase options with unique IDs"`
}

type initialPurchaseOption struct {
	ID       string               `json:"purchaseOptionId" jsonschema:"lowercase letters, digits and hyphens; start with a letter or digit, up to 63 characters"`
	Buy      *purchaseBuyChanges  `json:"buyOption,omitempty" jsonschema:"select buy with {} or provide settings; omit for rentals"`
	Rent     *purchaseRentChanges `json:"rentOption,omitempty" jsonschema:"select rent with a rentalPeriod; omit for buy options"`
	Tags     *[]oneTimeOfferTag   `json:"offerTags,omitempty" jsonschema:"up to 20 unique option tags"`
	Tax      *purchaseTaxChanges  `json:"taxAndComplianceSettings,omitempty"`
	Regions  []optionRegionChange `json:"regionalPricingAndAvailabilityConfigs" jsonschema:"provide availability and a positive local price for each region"`
	Defaults *optionDefaultChange `json:"newRegionsConfig,omitempty" jsonschema:"provide AVAILABLE and both USD and EUR prices"`
}

func (o initialPurchaseOption) changes() purchaseOptionChanges {
	return purchaseOptionChanges{Buy: o.Buy, Rent: o.Rent, Tags: o.Tags, Tax: o.Tax, Regions: o.Regions, Defaults: o.Defaults}
}

func (p *createProductInput) UnmarshalJSON(data []byte) error {
	type plain createProductInput
	var decoded plain
	if err := decodeProductCreation(data, &decoded, false); err != nil {
		return fmt.Errorf("decode product: %w", err)
	}
	*p = createProductInput(decoded)
	return nil
}

func (o *initialPurchaseOption) UnmarshalJSON(data []byte) error {
	type plain initialPurchaseOption
	var decoded plain
	if err := decodeProductCreation(data, &decoded, true); err != nil {
		return fmt.Errorf("decode initial purchase option: %w", err)
	}
	*o = initialPurchaseOption(decoded)
	return nil
}

// The typed decoder enforces field placement. Reuse the two change validators
// for exact casing, duplicates and nulls inside each creation-only envelope.
func decodeProductCreation(data []byte, out any, option bool) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	d = json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return fmt.Errorf("expected an object")
	}
	seen := map[string]bool{}
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return err
		}
		key := tok.(string)
		if seen[key] {
			return fmt.Errorf("duplicate field %q — specify it once", key)
		}
		seen[key] = true
		if option {
			switch key {
			case "purchaseOptionId", "buyOption", "rentOption", "offerTags", "taxAndComplianceSettings", optionRegionsField, "newRegionsConfig":
				err = checkPurchaseOptionJSON(d, key)
			default:
				return fmt.Errorf("unexpected purchase option field %q — use exact Play field names", key)
			}
		} else {
			switch key {
			case "purchaseOptions":
				// Each element has already passed initialPurchaseOption.UnmarshalJSON.
				var raw json.RawMessage
				err = d.Decode(&raw)
				if string(raw) == "null" {
					return fmt.Errorf("purchaseOptions cannot be null")
				}
			case "listings", "offerTags", "taxAndComplianceSettings", "restrictedPaymentCountries":
				err = checkCatalogJSON(d, key)
			default:
				return fmt.Errorf("unexpected product field %q — use exact Play field names", key)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p createProductInput) validate() error {
	if len(p.Listings) == 0 {
		return fmt.Errorf("supply at least one product listing")
	}
	for _, l := range p.Listings {
		if l.Title == nil || l.Description == nil {
			return fmt.Errorf("%s: each listing requires title and description", l.LanguageCode)
		}
	}
	metadata := oneTimeProductChanges{Listings: p.Listings, Tags: p.Tags, Tax: p.Tax, Restrictions: p.Restrictions}
	if err := metadata.validate(); err != nil {
		return err
	}
	if len(p.Options) == 0 || len(p.Options) > 100 {
		return fmt.Errorf("supply between 1 and 100 purchaseOptions")
	}
	seen := map[string]bool{}
	legacy := ""
	for _, o := range p.Options {
		if !optionOrOfferID.MatchString(o.ID) || seen[o.ID] {
			return fmt.Errorf("invalid or duplicate purchaseOptionId %q — use unique lowercase letters, digits and hyphens, starting with a letter or digit, up to 63 characters", o.ID)
		}
		seen[o.ID] = true
		if err := o.changes().validate(true); err != nil {
			return fmt.Errorf("purchase option %s: %w", o.ID, err)
		}
		if o.Buy != nil && o.Buy.LegacyCompatible != nil && *o.Buy.LegacyCompatible {
			if legacy != "" {
				return fmt.Errorf("only one buy option may be legacyCompatible — select either %s or %s", legacy, o.ID)
			}
			legacy = o.ID
		}
	}
	return nil
}
