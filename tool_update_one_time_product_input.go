package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

type oneTimeProductChanges struct {
	Listings       []oneTimeListingChange    `json:"listings,omitempty" jsonschema:"localized edits keyed by languageCode; new listings require title and description"`
	RemoveListings []string                  `json:"removeListings,omitempty" jsonschema:"language codes to remove; keep at least one listing"`
	Tags           *[]oneTimeOfferTag        `json:"offerTags,omitempty" jsonschema:"replace all product tags; at most 20 unique tags or [] to clear"`
	Tax            *oneTimeProductTaxChanges `json:"taxAndComplianceSettings,omitempty"`
	Restrictions   *paymentRestrictions      `json:"restrictedPaymentCountries,omitempty"`
}

type oneTimeListingChange struct {
	LanguageCode string  `json:"languageCode" jsonschema:"BCP 47 language tag such as en-US"`
	Title        *string `json:"title,omitempty" jsonschema:"nonblank title of up to 55 characters"`
	Description  *string `json:"description,omitempty" jsonschema:"nonblank description of up to 200 characters"`
}

type oneTimeOfferTag struct {
	Tag string `json:"tag" jsonschema:"up to 20 lowercase letters, digits and interior hyphens"`
}

type oneTimeProductTaxChanges struct {
	Rates      []oneTimeRegionalTaxConfig `json:"regionalTaxConfigs,omitempty" jsonschema:"regional tax settings keyed by regionCode"`
	AgeRatings []subscriptionAgeRating    `json:"regionalProductAgeRatingInfos,omitempty" jsonschema:"regional product age ratings; currently US only"`
	Category   *string                    `json:"productTaxCategoryCode,omitempty"`
	Tokenized  *bool                      `json:"isTokenizedDigitalAsset,omitempty"`
}

type oneTimeRegionalTaxConfig struct {
	RegionCode string `json:"regionCode" jsonschema:"uppercase ISO 3166-1 alpha-2 region"`
	subscriptionTaxRate
}

func (c *oneTimeProductChanges) UnmarshalJSON(data []byte) error {
	type plain oneTimeProductChanges
	var decoded plain
	if err := decodeCatalogChanges(data, &decoded); err != nil {
		return fmt.Errorf("decode one-time product changes: %w", err)
	}
	*c = oneTimeProductChanges(decoded)
	return nil
}

var oneTimeTagPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,18}[a-z0-9])?$`)

func (c oneTimeProductChanges) validate() error {
	if len(c.Listings) == 0 && len(c.RemoveListings) == 0 && c.Tags == nil && c.Tax == nil && c.Restrictions == nil {
		return fmt.Errorf("provide listing, tag, tax or payment changes")
	}
	if c.Listings != nil && len(c.Listings) == 0 || c.RemoveListings != nil && len(c.RemoveListings) == 0 {
		return fmt.Errorf("omit empty listings or removeListings; use explicit language codes for removal")
	}
	checkLocale := catalogLocaleValidator()
	for _, code := range c.RemoveListings {
		if err := checkLocale(code); err != nil {
			return err
		}
	}
	for _, l := range c.Listings {
		if err := checkLocale(l.LanguageCode); err != nil {
			return err
		}
		if l.Title == nil && l.Description == nil {
			return fmt.Errorf("%s: supply a title or description", l.LanguageCode)
		}
		if l.Title != nil && (strings.TrimSpace(*l.Title) == "" || utf8.RuneCountInString(*l.Title) > 55) {
			return fmt.Errorf("%s: supply a nonblank title of up to 55 characters", l.LanguageCode)
		}
		if l.Description != nil && (strings.TrimSpace(*l.Description) == "" || utf8.RuneCountInString(*l.Description) > 200) {
			return fmt.Errorf("%s: supply a nonblank description of up to 200 characters", l.LanguageCode)
		}
	}
	if c.Tags != nil {
		if *c.Tags == nil || len(*c.Tags) > 20 {
			return fmt.Errorf("supply up to 20 offerTags or [] to clear")
		}
		seen := map[string]bool{}
		for _, v := range *c.Tags {
			if !oneTimeTagPattern.MatchString(v.Tag) || seen[v.Tag] {
				return fmt.Errorf("invalid or duplicate tag %q — use up to 20 lowercase letters, digits and interior hyphens", v.Tag)
			}
			seen[v.Tag] = true
		}
	}
	if c.Restrictions != nil {
		if err := c.Restrictions.validate(); err != nil {
			return err
		}
	}
	if c.Tax != nil {
		return c.Tax.validate()
	}
	return nil
}

func (t oneTimeProductTaxChanges) validate() error {
	// Play uses a keyed array for products and a map for subscriptions.
	// Once duplicates and ISO region codes are checked, the tax rules match.
	shared := subscriptionTaxChanges{AgeRatings: t.AgeRatings, Category: t.Category, Tokenized: t.Tokenized}
	if t.Rates != nil {
		shared.Rates = make(map[string]subscriptionTaxRate, len(t.Rates))
		for _, r := range t.Rates {
			if _, dup := shared.Rates[r.RegionCode]; dup || !catalogISOCountry(r.RegionCode) {
				return fmt.Errorf("invalid or duplicate tax region %q — use unique uppercase ISO country codes", r.RegionCode)
			}
			shared.Rates[r.RegionCode] = r.subscriptionTaxRate
		}
	}
	return shared.validate()
}
