package main

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type createSubscriptionInput struct {
	Listings     []subscriptionListingChange `json:"listings" jsonschema:"at least one listing including the app default language; each requires a title"`
	Tax          *subscriptionTaxChanges     `json:"taxAndComplianceSettings,omitempty"`
	Restrictions *paymentRestrictions        `json:"restrictedPaymentCountries,omitempty"`
	Plans        []initialBasePlan           `json:"basePlans,omitempty" jsonschema:"optional draft plans with unique basePlanId and initial regional prices; configure transitions and offers separately"`
}

type initialBasePlan struct {
	ID string `json:"basePlanId" jsonschema:"unique base plan ID"`
	basePlanChanges
}

// Decode the ID alongside the settings without promoting the embedded
// change decoder, which expects only the settings on a standalone plan.
func (p *initialBasePlan) UnmarshalJSON(data []byte) error {
	type settings basePlanChanges
	var decoded struct {
		ID string `json:"basePlanId"`
		settings
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return err
	}
	if err := checkBasePlanJSON(json.NewDecoder(bytes.NewReader(data)), "basePlans"); err != nil {
		return err
	}
	*p = initialBasePlan{ID: decoded.ID, basePlanChanges: basePlanChanges(decoded.settings)}
	return nil
}

func (s *createSubscriptionInput) UnmarshalJSON(data []byte) error {
	type plain createSubscriptionInput
	var decoded plain
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&decoded); err != nil {
		return fmt.Errorf("decode subscription: %w", err)
	}
	// Typed decoding accepts alternate casing, duplicate keys and nulls.
	d = json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return fmt.Errorf("expected a subscription object")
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
		switch key {
		case "basePlans":
			// Each element already passed initialBasePlan.UnmarshalJSON.
			if decoded.Plans == nil {
				return fmt.Errorf("basePlans cannot be null — omit it or supply an array")
			}
			var raw json.RawMessage
			err = d.Decode(&raw)
		case "listings", "taxAndComplianceSettings", "restrictedPaymentCountries":
			err = checkCatalogJSON(d, key)
		default:
			return fmt.Errorf("unexpected subscription field %q — use exact Play field names", key)
		}
		if err != nil {
			return err
		}
	}
	*s = createSubscriptionInput(decoded)
	return nil
}

func (s createSubscriptionInput) validate() error {
	if len(s.Listings) == 0 {
		return fmt.Errorf("supply at least one subscription listing")
	}
	for _, l := range s.Listings {
		if l.Title == nil {
			return fmt.Errorf("%s: each listing requires a title", l.LanguageCode)
		}
	}
	metadata := subscriptionChanges{Listings: s.Listings, Tax: s.Tax, Restrictions: s.Restrictions}
	if err := metadata.validate(); err != nil {
		return err
	}
	seen := map[string]bool{}
	legacy := ""
	for _, p := range s.Plans {
		if !subscriptionChildID.MatchString(p.ID) || seen[p.ID] {
			return fmt.Errorf("invalid or duplicate basePlanId %q — supply unique base plan IDs", p.ID)
		}
		seen[p.ID] = true
		if p.Transition != nil || p.ClearTransition || p.Auto != nil && p.Auto.LegacyCompatibleSubscriptionOfferID != nil {
			return fmt.Errorf("base plan %s: configure transitions and offer references separately after creation", p.ID)
		}
		if err := p.basePlanChanges.validate(true); err != nil {
			return fmt.Errorf("base plan %s: %w", p.ID, err)
		}
		regions := planRegionChanges{Regions: p.Regions, Defaults: p.Defaults}
		if err := regions.validate(); err != nil {
			return fmt.Errorf("base plan %s: %w", p.ID, err)
		}
		if p.Auto != nil && p.Auto.LegacyCompatible != nil && *p.Auto.LegacyCompatible {
			if legacy != "" {
				return fmt.Errorf("only one base plan may be legacyCompatible — select either %s or %s", legacy, p.ID)
			}
			legacy = p.ID
		}
	}
	return nil
}
