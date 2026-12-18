package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// Changing the price of a packaged app. A new base price reaches every market
// without a price of its own, so the preview works out each market's price before
// and after from Microsoft's price table. The confirmation does so again and
// compares.

// microsoftPriceEdit is a staged price change.
type microsoftPriceEdit struct {
	// Base is the new base price, or empty to keep it.
	Base string `json:"base,omitempty"`
	// Markets maps a market to its new price. An empty one makes the market
	// follow the base price again.
	Markets map[string]string `json:"markets,omitempty"`
	// Changes are the previewed effects.
	Changes []microsoftPriceChange `json:"changes"`
}

// microsoftPriceChange is what the edit does to the price in one market.
type microsoftPriceChange struct {
	Market   string `json:"market"`
	From     string `json:"from"`
	To       string `json:"to"`
	Currency string `json:"currency"`
	// Old is missing when the price table has no amount for the former price.
	Old *float64 `json:"old,omitempty"`
	New float64  `json:"new"`
	// Inherited is whether the new price is the base price.
	Inherited bool `json:"inherited,omitempty"`
}

// apply writes the prices into a submission. Everything else in its pricing
// section stays as it is.
func (e *microsoftPriceEdit) apply(sub microsoftSubmission) error {
	pricing := jsonObject(sub["pricing"])
	if pricing == nil {
		return errors.New("the submission has no pricing section")
	}
	if e.Base != "" {
		pricing["priceId"] = e.Base
	}
	if len(e.Markets) == 0 {
		return nil
	}
	own := jsonObject(pricing["marketSpecificPricings"])
	if own == nil {
		own = map[string]any{}
		pricing["marketSpecificPricings"] = own
	}
	for market, id := range e.Markets {
		// The API may spell a market in lower case.
		for key := range own {
			if strings.EqualFold(key, market) {
				delete(own, key)
			}
		}
		if id != "" {
			own[market] = id
		}
	}
	return nil
}

// plan checks the edit against the published prices and the price table, and
// works out what it changes.
func (e *microsoftPriceEdit) plan(before microsoftPrices, table *microsoftPriceTable) ([]microsoftPriceChange, error) {
	amounts := map[string]map[string]float64{}
	for _, tier := range table.Tiers {
		amounts[tier.PriceID] = tier.Prices
	}
	after := microsoftPrices{Base: before.Base, Markets: maps.Clone(before.Markets)}
	if e.Base != "" {
		if microsoftPriceStatus(before.Base) == "not_available" {
			return nil, errors.New("the app is only sold in markets with a price of their own, and a base price would start selling it in all others — make this change in Partner Center")
		}
		if _, ok := amounts[e.Base]; !ok {
			return nil, unknownTier(e.Base)
		}
		after.Base = e.Base
	}
	if err := table.requireMarkets(slices.Sorted(maps.Keys(e.Markets))); err != nil {
		return nil, err
	}
	for _, market := range slices.Sorted(maps.Keys(e.Markets)) {
		was, inherited := before.in(market)
		switch id := e.Markets[market]; {
		case microsoftPriceStatus(was) == "not_available" && !inherited:
			return nil, fmt.Errorf("the app is not sold in %s — start selling there first, with `rollout microsoft details set --include-market %s`", market, market)
		case microsoftPriceStatus(was) == "not_available":
			return nil, fmt.Errorf("the app is not sold in %s, because it has no base price — make this change in Partner Center", market)
		case microsoftPriceStatus(was) == "unknown":
			return nil, fmt.Errorf("the API names the price in %s %q, which rollout does not know — make this change in Partner Center", market, was)
		case id == "" && microsoftPriceStatus(after.Base) != "priced":
			return nil, fmt.Errorf("the app has no base price that %s could follow", market)
		case id == "":
			delete(after.Markets, market)
		case amounts[id] == nil:
			return nil, unknownTier(id)
		default:
			after.Markets[market] = id
		}
	}

	var changes []microsoftPriceChange
	currencies := table.currencies()
	for _, market := range slices.Sorted(maps.Keys(currencies)) {
		from, _ := before.in(market)
		to, inherited := after.in(market)
		if from == to {
			continue
		}
		now, ok := amounts[to][market]
		if !ok {
			return nil, fmt.Errorf("%s has no amount in %s, so that market needs a price of its own", to, market)
		}
		change := microsoftPriceChange{Market: market, From: from, To: to, Currency: currencies[market], New: now, Inherited: inherited}
		if old, ok := amounts[from][market]; ok {
			change.Old = &old
		}
		changes = append(changes, change)
	}
	return changes, nil
}

func unknownTier(id string) error {
	return fmt.Errorf("%q is not a price this app can have — `rollout microsoft pricing tiers` lists them", id)
}

// makesFree is whether customers somewhere stop paying. Whoever gets the app
// then keeps it.
func (e *microsoftPriceEdit) makesFree() bool {
	return e != nil && slices.ContainsFunc(e.Changes, func(c microsoftPriceChange) bool { return c.New == 0 })
}

func (c microsoftPriceChange) amounts() string {
	old := c.From
	if c.Old != nil {
		old = strconv.FormatFloat(*c.Old, 'f', -1, 64)
	}
	return fmt.Sprintf("%s → %s %s", old, strconv.FormatFloat(c.New, 'f', -1, 64), c.Currency)
}

// describe lists the changes for a preview: every market by name, and amounts
// for each one that was asked for and some of those that follow the base price.
func (e *microsoftPriceEdit) describe(before microsoftSubmission) []string {
	prices := before.prices()
	var out, followers, codes []string
	raised, lowered := 0, 0
	for _, c := range e.Changes {
		switch {
		case c.Old != nil && c.New > *c.Old:
			raised++
		case c.Old != nil && c.New < *c.Old:
			lowered++
		}
		if _, named := e.Markets[c.Market]; !named {
			codes = append(codes, c.Market)
			if len(followers) < 10 || c.Market == microsoftReferenceMarket {
				followers = append(followers, c.Market+" "+c.amounts())
			}
		}
	}
	if e.Base != "" && e.Base != prices.Base {
		out = append(out, fmt.Sprintf("base price: %s → %s", prices.Base, e.Base))
		if len(codes) > 0 {
			out = append(out, fmt.Sprintf("  changes %d markets that follow it: %s", len(codes), strings.Join(codes, ", ")))
			out = append(out, "  for example "+strings.Join(followers, "; "))
		}
	}
	for _, market := range slices.Sorted(maps.Keys(e.Markets)) {
		was, inherited := prices.in(market)
		if inherited {
			was = "the base price"
		}
		is := e.Markets[market]
		if is == "" {
			is = "the base price"
		}
		line := fmt.Sprintf("%s: %s → %s", market, was, is)
		if at := slices.IndexFunc(e.Changes, func(c microsoftPriceChange) bool { return c.Market == market }); at >= 0 {
			line += " (" + e.Changes[at].amounts() + ")"
		} else {
			line += " (customers pay the same)"
		}
		out = append(out, line)
	}
	if raised+lowered > 0 {
		out = append(out, fmt.Sprintf("the price rises in %d markets and falls in %d", raised, lowered))
	}
	var kept []string
	for _, market := range slices.Sorted(maps.Keys(prices.Markets)) {
		if _, named := e.Markets[market]; !named {
			kept = append(kept, market+" "+prices.Markets[market])
		}
	}
	if len(kept) > 0 {
		out = append(out, "unchanged markets with a setting of their own: "+strings.Join(kept, ", "))
	}
	return out
}

// planPrices runs plan with the current price table.
func (c *MicrosoftClient) planPrices(ctx context.Context, base *microsoftBase, edit *microsoftPriceEdit) ([]microsoftPriceChange, error) {
	table, err := c.priceTable(ctx, base.microsoftScope, base.publishedID())
	if err != nil {
		return nil, fmt.Errorf("read the price table: %w", err)
	}
	return edit.plan(base.sub.prices(), table)
}

// checkPrices makes sure that a staged price change still does what its preview
// said.
func (c *MicrosoftClient) checkPrices(ctx context.Context, base *microsoftBase, edit *microsoftPriceEdit) error {
	if edit == nil {
		return nil
	}
	changes, err := c.planPrices(ctx, base, edit)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(changes, edit.Changes) {
		return errors.New("the price table changed since the preview, and with it what customers would pay" + microsoftStale)
	}
	return nil
}
