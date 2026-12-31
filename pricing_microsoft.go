package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// Prices and add-ons. An add-on has submissions of its own, with a price in the
// same shape as an app's: a base tier, and markets that differ from it.
//
// The API knows price tiers only. Partner Center's current pricing allows more,
// and what does not fit comes back as "Base", or not at all.

// microsoftBasePrice is not a tier. In a market it means the base price. As the
// base price itself it stands for a price that the API cannot express.
const microsoftBasePrice = "Base"

// microsoftTierPattern matches the prices that the API can read and set.
var microsoftTierPattern = regexp.MustCompile(`^(Free|Tier[0-9]+)$`)

// microsoftUnsupportedTypePattern matches how the API refuses an add-on of a type
// that it does not manage, such as Subscription.
var microsoftUnsupportedTypePattern = regexp.MustCompile(`does not support in-app-product type: *(\w+)`)

// microsoftUnsupportedType is the type of add-on that a request was refused for,
// or empty when err is about something else.
func microsoftUnsupportedType(err error) string {
	var apiErr *microsoftAPIError
	if !errors.As(err, &apiErr) {
		return ""
	}
	if match := microsoftUnsupportedTypePattern.FindStringSubmatch(apiErr.Message); match != nil {
		return match[1]
	}
	return ""
}

// microsoftAddOn is an add-on as the API returns it.
type microsoftAddOn struct {
	ID string `json:"id"`
	// ProductID is the name that the developer gave it, which app code uses.
	ProductID string `json:"productId"`
	// Type is Durable or Consumable. The API refuses requests about others, see
	// microsoftUnsupportedType.
	Type         string `json:"productType"`
	Applications struct {
		Value []struct {
			ID string `json:"id"`
		} `json:"value"`
	} `json:"applications"`
	LastPublished *microsoftSubmissionRef `json:"lastPublishedInAppProductSubmission"`
	Pending       *microsoftSubmissionRef `json:"pendingInAppProductSubmission"`
}

// appID is the app that the add-on belongs to. There is never more than one.
func (a microsoftAddOn) appID() string {
	if len(a.Applications.Value) == 0 {
		return ""
	}
	return a.Applications.Value[0].ID
}

// microsoftAddOnID is the optional add-on ID in the arguments of a tool. An
// empty or null one is refused, as for a flight: it must not turn a question
// about an add-on into one about its app.
type microsoftAddOnID string

// Set, String and Type make it a flag.
func (id *microsoftAddOnID) Set(value string) error {
	if value = strings.TrimSpace(value); value == "" {
		return errors.New("the add-on ID is empty — pass the Store ID of an add-on, or leave it out to act on an app")
	}
	*id = microsoftAddOnID(value)
	return nil
}

func (id *microsoftAddOnID) String() string { return string(*id) }
func (id *microsoftAddOnID) Type() string   { return "string" }

func (id *microsoftAddOnID) UnmarshalJSON(data []byte) error {
	// null leaves value empty.
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return id.Set(value)
}

// resolveMicrosoftPriced names the app or add-on whose price is meant.
func resolveMicrosoftPriced(appID string, addOnID microsoftAddOnID) (microsoftScope, error) {
	if addOnID == "" {
		if strings.TrimSpace(appID) == "" {
			return microsoftScope{}, errors.New("an ID is required — pass --app with the Store ID of an app, or --addon with that of an add-on")
		}
		return resolveMicrosoftScope(appID, "")
	}
	if strings.TrimSpace(appID) != "" {
		return microsoftScope{}, errors.New("pass the ID of an app or of an add-on, not both")
	}
	if !microsoftAppIDPattern.MatchString(string(addOnID)) {
		return microsoftScope{}, fmt.Errorf("%q is not the Store ID of an add-on — it looks like 9NBLGGH4TNMP; `rollout microsoft addons` lists them", string(addOnID))
	}
	return microsoftScope{AddOnID: string(addOnID)}, nil
}

func (c *MicrosoftClient) getAddOn(ctx context.Context, id string) (microsoftAddOn, error) {
	var addOn microsoftAddOn
	err := c.do(ctx, http.MethodGet, "inappproducts/"+id, nil, nil, &addOn)
	if isMicrosoftNotFound(err) {
		return addOn, fmt.Errorf("no add-on %s in this account — `rollout microsoft addons` lists them: %w", id, err)
	}
	if kind := microsoftUnsupportedType(err); kind != "" {
		return addOn, fmt.Errorf("add-on %s has the type %s, which Microsoft's API does not give access to — use Partner Center for it: %w", id, kind, err)
	}
	return addOn, err
}

// microsoftPrices is the price in a submission.
type microsoftPrices struct {
	// Base is empty when the submission holds no price.
	Base string
	// Markets holds what differs from the base price, by market code.
	Markets map[string]string
}

func (s microsoftSubmission) prices() microsoftPrices {
	pricing := jsonObject(s["pricing"])
	out := microsoftPrices{Base: jsonText(pricing["priceId"]), Markets: map[string]string{}}
	for market, tier := range jsonObject(pricing["marketSpecificPricings"]) {
		// An entry that says "Base" is the same as none.
		if id := jsonText(tier); id != microsoftBasePrice {
			out.Markets[strings.ToUpper(market)] = id
		}
	}
	return out
}

// in returns the price that applies in a market, and whether the market has it
// from the base price.
func (p microsoftPrices) in(market string) (id string, inherited bool) {
	if id, own := p.Markets[market]; own {
		return id, false
	}
	return p.Base, true
}

// microsoftPriceStatus says what a price in a submission means.
func microsoftPriceStatus(id string) string {
	switch {
	case id == microsoftNotAvailable:
		return "not_available"
	case microsoftTierPattern.MatchString(id):
		return "priced"
	default:
		return "unknown"
	}
}

// microsoftPriceTable is what customers pay for each tier, by market.
type microsoftPriceTable struct {
	Markets []struct {
		Code     string `json:"marketCode"`
		Currency string `json:"currencyCode"`
	} `json:"markets"`
	Tiers []struct {
		// PriceID is empty for a tier that the app cannot have.
		PriceID string             `json:"priceId"`
		Prices  map[string]float64 `json:"retailPrices"`
	} `json:"tiers"`
}

// priceTable reads the price table of an app's submission. The API has none for
// add-ons.
func (c *MicrosoftClient) priceTable(ctx context.Context, scope microsoftScope, submissionID string) (*microsoftPriceTable, error) {
	var table microsoftPriceTable
	if err := c.do(ctx, http.MethodGet, scope.submissionPath(submissionID)+"/priceTiers", nil, nil, &table); err != nil {
		return nil, err
	}
	if len(table.Markets) == 0 || len(table.Tiers) == 0 {
		return nil, errors.New("the price table came back empty")
	}
	return &table, nil
}

// currencies maps the table's markets to their currency.
func (t *microsoftPriceTable) currencies() map[string]string {
	out := make(map[string]string, len(t.Markets))
	for _, market := range t.Markets {
		out[market.Code] = market.Currency
	}
	return out
}

// requireMarkets refuses markets that the Store does not have.
func (t *microsoftPriceTable) requireMarkets(markets []string) error {
	known := t.currencies()
	for _, market := range markets {
		if _, ok := known[market]; !ok {
			return fmt.Errorf("the Store has no market %s", market)
		}
	}
	return nil
}

// cleanMarkets validates market codes, and sorts them without duplicates.
func cleanMarkets(codes []string) ([]string, error) {
	seen := map[string]bool{}
	for _, code := range codes {
		code = strings.ToUpper(strings.TrimSpace(code))
		if !microsoftMarketPattern.MatchString(code) {
			return nil, fmt.Errorf("market %q is not a two-letter country code", code)
		}
		seen[code] = true
	}
	return slices.Sorted(maps.Keys(seen)), nil
}
