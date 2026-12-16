package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/language"
)

type subscriptionChanges struct {
	Listings       []subscriptionListingChange `json:"listings,omitempty" jsonschema:"localized edits keyed by languageCode; new listings require title"`
	RemoveListings []string                    `json:"removeListings,omitempty" jsonschema:"language codes of listings to remove; keep the app default"`
	Tax            *subscriptionTaxChanges     `json:"taxAndComplianceSettings,omitempty"`
	Restrictions   *paymentRestrictions        `json:"restrictedPaymentCountries,omitempty"`
}

type subscriptionListingChange struct {
	LanguageCode string    `json:"languageCode" jsonschema:"BCP 47 language tag such as en-US"`
	Title        *string   `json:"title,omitempty"`
	Description  *string   `json:"description,omitempty" jsonschema:"up to 200 characters; empty string clears the description"`
	Benefits     *[]string `json:"benefits,omitempty" jsonschema:"replace all benefits in order; up to four entries or [] to clear"`
}

type paymentRestrictions struct {
	RegionCodes *[]string `json:"regionCodes" jsonschema:"replace the list of ISO 3166-1 alpha-2 countries; [] clears restrictions"`
}

type subscriptionTaxChanges struct {
	Rates      map[string]subscriptionTaxRate `json:"taxRateInfoByRegionCode,omitempty" jsonschema:"regional tax settings keyed by uppercase region code"`
	AgeRatings []subscriptionAgeRating        `json:"regionalProductAgeRatingInfos,omitempty" jsonschema:"regional product age ratings; currently US only"`
	Withdrawal *string                        `json:"eeaWithdrawalRightType,omitempty"`
	Category   *string                        `json:"productTaxCategoryCode,omitempty"`
	Tokenized  *bool                          `json:"isTokenizedDigitalAsset,omitempty"`
}

// Play defines the zero enum as no telecommunications tax collected.
const noStreamingTax = "STREAMING_TAX_TYPE_UNSPECIFIED"

type subscriptionTaxRate struct {
	Tier          *string `json:"taxTier,omitempty"`
	Streaming     *bool   `json:"eligibleForStreamingServiceTaxRate,omitempty" jsonschema:"US only"`
	StreamingType *string `json:"streamingTaxType,omitempty" jsonschema:"US only; STREAMING_TAX_TYPE_UNSPECIFIED clears telecommunications tax"`
}

type subscriptionAgeRating struct {
	RegionCode string `json:"regionCode"`
	Tier       string `json:"productAgeRatingTier"`
}

// DisallowUnknownFields checks nesting and types but matches names case
// insensitively and accepts nulls and repeated keys. Check those separately.
func (c *subscriptionChanges) UnmarshalJSON(data []byte) error {
	type plain subscriptionChanges
	var decoded plain
	if err := decodeCatalogChanges(data, &decoded); err != nil {
		return fmt.Errorf("decode subscription changes: %w", err)
	}
	*c = subscriptionChanges(decoded)
	return nil
}

// Each caller supplies its own typed schema. The token pass checks spelling
// only after the decoder has checked that a field belongs in that schema.
func decodeCatalogChanges(data []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	return checkCatalogJSON(json.NewDecoder(bytes.NewReader(data)), "")
}

func checkCatalogJSON(d *json.Decoder, field string) error {
	tok, err := d.Token()
	if err != nil {
		return err
	}
	switch tok {
	case nil:
		return fmt.Errorf("null is not supported for %q — omit unchanged fields", field)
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
				if field != "taxRateInfoByRegionCode" {
					switch key {
					case "offerTags", "tag", "regionalTaxConfigs", "listings", "removeListings", "languageCode", "title", "description", "benefits",
						"taxAndComplianceSettings", "restrictedPaymentCountries", "regionCodes", "taxRateInfoByRegionCode",
						"regionalProductAgeRatingInfos", "eeaWithdrawalRightType", "productTaxCategoryCode", "isTokenizedDigitalAsset",
						"taxTier", "eligibleForStreamingServiceTaxRate", "streamingTaxType", "regionCode", "productAgeRatingTier":
					default:
						return fmt.Errorf("unexpected field %q — use exact Play field names", key)
					}
				}
			}
			if err := checkCatalogJSON(d, key); err != nil {
				return err
			}
		}
		_, err = d.Token()
	}
	return err
}

func catalogLocaleValidator() func(string) error {
	seen := map[string]bool{}
	return func(code string) error {
		tag, err := language.Parse(code)
		if err != nil || tag == language.Und || strings.Contains(code, "_") {
			return fmt.Errorf("invalid languageCode %q — use a BCP 47 tag such as en-US", code)
		}
		key := tag.String()
		if seen[key] {
			return fmt.Errorf("duplicate or conflicting listing %q — edit or remove it once", code)
		}
		seen[key] = true
		return nil
	}
}

func (c subscriptionChanges) validate() error {
	if len(c.Listings) == 0 && len(c.RemoveListings) == 0 && c.Tax == nil && c.Restrictions == nil {
		return fmt.Errorf("provide listing, tax or payment changes")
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
		if l.Title == nil && l.Description == nil && l.Benefits == nil {
			return fmt.Errorf("%s: supply a title, description or benefits", l.LanguageCode)
		}
		if l.Title != nil && strings.TrimSpace(*l.Title) == "" {
			return fmt.Errorf("%s: title cannot be blank", l.LanguageCode)
		}
		if l.Description != nil && utf8.RuneCountInString(*l.Description) > 200 {
			return fmt.Errorf("%s: description exceeds 200 characters", l.LanguageCode)
		}
		if l.Benefits != nil {
			if *l.Benefits == nil || len(*l.Benefits) > 4 {
				return fmt.Errorf("%s: supply up to four benefits or [] to clear", l.LanguageCode)
			}
			for _, b := range *l.Benefits {
				if strings.TrimSpace(b) == "" {
					return fmt.Errorf("%s: benefits cannot be blank", l.LanguageCode)
				}
			}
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

func (p paymentRestrictions) validate() error {
	codes := p.RegionCodes
	if codes == nil || *codes == nil {
		return fmt.Errorf("supply regionCodes or [] to clear payment restrictions")
	}
	countries := map[string]bool{}
	for _, code := range *codes {
		if !catalogISOCountry(code) || countries[code] {
			return fmt.Errorf("invalid or duplicate payment country %q — use unique uppercase ISO country codes", code)
		}
		countries[code] = true
	}
	return nil
}

// IsCountry also recognizes CLDR-only territories; ISO fields require
// an assigned ISO 3166-1 code.
func catalogISOCountry(code string) bool {
	r, err := language.ParseRegion(code)
	return err == nil && priceRegionPattern.MatchString(code) && r.IsCountry() && r.ISO3() != "ZZZ" && r.Canonicalize() == r
}

func subscriptionTaxRegion(code string) bool {
	r, err := language.ParseRegion(code)
	return err == nil && priceRegionPattern.MatchString(code) && r.IsCountry() && r.Canonicalize() == r
}

func (t subscriptionTaxChanges) validate() error {
	if len(t.Rates) == 0 && len(t.AgeRatings) == 0 && t.Withdrawal == nil && t.Category == nil && t.Tokenized == nil {
		return fmt.Errorf("supply at least one tax or compliance setting")
	}
	if t.Rates != nil && len(t.Rates) == 0 || t.AgeRatings != nil && len(t.AgeRatings) == 0 {
		return fmt.Errorf("omit empty regional tax or age rating collections")
	}
	if t.Category != nil && (strings.TrimSpace(*t.Category) == "" || strings.TrimSpace(*t.Category) != *t.Category) {
		return fmt.Errorf("supply a nonblank productTaxCategoryCode without surrounding whitespace")
	}
	if t.Withdrawal != nil && *t.Withdrawal != "WITHDRAWAL_RIGHT_DIGITAL_CONTENT" && *t.Withdrawal != "WITHDRAWAL_RIGHT_SERVICE" {
		return fmt.Errorf("invalid eeaWithdrawalRightType — use WITHDRAWAL_RIGHT_DIGITAL_CONTENT or WITHDRAWAL_RIGHT_SERVICE")
	}
	for n, a := range t.AgeRatings {
		if n > 0 || a.RegionCode != "US" {
			return fmt.Errorf("supply a single US regionalProductAgeRatingInfos entry")
		}
		switch a.Tier {
		case "PRODUCT_AGE_RATING_TIER_EVERYONE", "PRODUCT_AGE_RATING_TIER_THIRTEEN_AND_ABOVE", "PRODUCT_AGE_RATING_TIER_SIXTEEN_AND_ABOVE", "PRODUCT_AGE_RATING_TIER_EIGHTEEN_AND_ABOVE":
		default:
			return fmt.Errorf("invalid US productAgeRatingTier %q", a.Tier)
		}
	}
	for code, r := range t.Rates {
		if !subscriptionTaxRegion(code) {
			return fmt.Errorf("invalid tax region %q — use an uppercase country code", code)
		}
		if r.Tier == nil && r.Streaming == nil && r.StreamingType == nil {
			return fmt.Errorf("%s: supply at least one regional tax setting", code)
		}
		if code != "US" && (r.Streaming != nil || r.StreamingType != nil) {
			return fmt.Errorf("%s: streaming tax settings are supported only in the US", code)
		}
		if r.Tier != nil {
			switch *r.Tier {
			case "TAX_TIER_BOOKS_1", "TAX_TIER_NEWS_1", "TAX_TIER_NEWS_2", "TAX_TIER_MUSIC_OR_AUDIO_1", "TAX_TIER_LIVE_OR_BROADCAST_1":
			default:
				return fmt.Errorf("%s: invalid taxTier %q", code, *r.Tier)
			}
		}
		if r.StreamingType != nil {
			switch *r.StreamingType {
			case noStreamingTax, "STREAMING_TAX_TYPE_TELCO_VIDEO_RENTAL", "STREAMING_TAX_TYPE_TELCO_VIDEO_SALES", "STREAMING_TAX_TYPE_TELCO_VIDEO_MULTI_CHANNEL", "STREAMING_TAX_TYPE_TELCO_AUDIO_RENTAL", "STREAMING_TAX_TYPE_TELCO_AUDIO_SALES", "STREAMING_TAX_TYPE_TELCO_AUDIO_MULTI_CHANNEL":
			default:
				return fmt.Errorf("%s: invalid streamingTaxType %q", code, *r.StreamingType)
			}
		}
	}
	return nil
}
