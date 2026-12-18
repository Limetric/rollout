package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// Reading prices. Which tier applies comes from the published submission, and
// what customers pay for it from Microsoft's price table. An amount is never
// worked out from a tier's number.

// microsoftReferenceMarket is shown when no market is asked for, so that there
// is an amount to go by.
const microsoftReferenceMarket = "US"

// MicrosoftPricingArgs reads the price of an app or an add-on.
type MicrosoftPricingArgs struct {
	AppID      string           `json:"app_id,omitempty" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	AddOnID    microsoftAddOnID `json:"addon_id,omitempty" jsonschema:"the Store ID of an add-on, instead of app_id"`
	Markets    []string         `json:"markets,omitempty" jsonschema:"two-letter codes of the markets to show; omit for those that differ from the base price, and the US"`
	AllMarkets bool             `json:"all_markets,omitempty" jsonschema:"show every market of the Store; apps only"`
}

// MicrosoftMarketPrice is the price in one market.
type MicrosoftMarketPrice struct {
	Market string `json:"market"`
	Status string `json:"status" jsonschema:"priced, not_available (not sold there), unverified (the base price, if the Store has this market at all), or unknown (the API does not say)"`
	// PriceID is as Partner Center names it, including a name that rollout does
	// not know.
	PriceID   string   `json:"price_id,omitempty" jsonschema:"Free, or the price tier"`
	Inherited bool     `json:"inherited" jsonschema:"whether the market has no setting of its own and follows the base price"`
	Amount    *float64 `json:"amount,omitempty" jsonschema:"what customers pay, from Microsoft's price table"`
	Currency  string   `json:"currency,omitempty"`
}

// MicrosoftPricingResult is the published price.
type MicrosoftPricingResult struct {
	MicrosoftAppState
	AddOnID           string `json:"addon_id,omitempty"`
	AddOnType         string `json:"addon_type,omitempty" jsonschema:"the type of the add-on as Partner Center names it"`
	MayBeSubscription bool   `json:"may_be_subscription,omitempty" jsonschema:"whether the add-on can be a subscription; the API does not tell one from a one-time add-on"`

	BasePriceID string                 `json:"base_price_id,omitempty" jsonschema:"the price in every market that has no own one: Free, or a price tier"`
	BaseStatus  string                 `json:"base_status,omitempty" jsonschema:"priced, not_available, or unknown"`
	FreeTrial   string                 `json:"free_trial,omitempty"`
	Markets     []MicrosoftMarketPrice `json:"markets"`
	// Notes say what this does not show.
	Notes []string `json:"notes,omitempty"`
}

func (r MicrosoftPricingResult) tableRows() ([]json.RawMessage, []string) {
	rows := r.Markets
	if r.BaseStatus != "" {
		rows = append([]MicrosoftMarketPrice{{Market: "base", Status: r.BaseStatus, PriceID: r.BasePriceID}}, rows...)
	}
	return jsonRows(rows), []string{"market", "status", "price_id", "inherited", "amount", "currency"}
}

func (r MicrosoftPricingResult) completeness() string {
	notes := r.Notes
	if note := r.MicrosoftAppState.completeness(); note != "" {
		notes = append([]string{note}, notes...)
	}
	return strings.Join(notes, "\n")
}

func runMicrosoftPricing(ctx context.Context, c *MicrosoftClient, args MicrosoftPricingArgs) (MicrosoftPricingResult, error) {
	const tool = "pricing"
	scope, err := resolveMicrosoftPriced(args.AppID, args.AddOnID)
	if err != nil {
		return MicrosoftPricingResult{}, err
	}
	markets, err := cleanMarkets(args.Markets)
	if err != nil {
		return MicrosoftPricingResult{}, err
	}
	switch {
	case args.AllMarkets && len(markets) > 0:
		return MicrosoftPricingResult{}, errors.New("choose between some markets and all markets")
	case args.AllMarkets && scope.AddOnID != "":
		return MicrosoftPricingResult{}, errors.New("the API has no list of markets for add-ons — name the markets to show")
	}
	product, err := c.getProduct(ctx, scope)
	if err != nil {
		return MicrosoftPricingResult{}, toolError(tool, err)
	}
	out := MicrosoftPricingResult{
		MicrosoftAppState: MicrosoftAppState{AppID: product.AppID, Name: product.app.PrimaryName},
		Markets:           []MicrosoftMarketPrice{},
	}
	if scope.AddOnID != "" {
		out.Name, out.AddOnID, out.AddOnType = product.addOn.ProductID, scope.AddOnID, product.addOn.Type
		out.MayBeSubscription = product.addOn.mayBeSubscription()
	}
	sub, err := c.readPublishedOf(ctx, product, &out.MicrosoftAppState)
	if err != nil {
		return MicrosoftPricingResult{}, toolError(tool, err)
	}
	if sub == nil {
		return out, nil
	}

	prices := sub.prices()
	out.BasePriceID, out.BaseStatus = prices.Base, microsoftPriceStatus(prices.Base)
	out.FreeTrial = jsonText(jsonObject(sub["pricing"])["trialPeriod"])
	table := &microsoftPriceTable{}
	if scope.AddOnID != "" {
		out.Notes = append(out.Notes, "the API has no price table for add-ons, so amounts are missing — Partner Center shows what each tier costs")
	} else if found, err := c.priceTable(ctx, scope, out.PublishedSubmissionID); err == nil {
		if err := found.requireMarkets(markets); err != nil {
			return MicrosoftPricingResult{}, toolError(tool, err)
		}
		table = found
	} else if ctx.Err() != nil || args.AllMarkets {
		return MicrosoftPricingResult{}, toolError(tool, err)
	} else {
		// The price itself is known. Only the amounts are not.
		out.Notes = append(out.Notes, "amounts are missing, because the price table could not be read: "+err.Error())
	}

	currencies := table.currencies()
	if len(markets) == 0 {
		markets = slices.AppendSeq([]string{microsoftReferenceMarket}, maps.Keys(prices.Markets))
		if args.AllMarkets {
			markets = slices.AppendSeq(markets, maps.Keys(currencies))
		}
		slices.Sort(markets)
		markets = slices.Compact(markets)
	}
	amounts := map[string]map[string]float64{}
	for _, tier := range table.Tiers {
		amounts[tier.PriceID] = tier.Prices
	}
	var unverified []string
	for _, market := range markets {
		id, inherited := prices.in(market)
		price := MicrosoftMarketPrice{Market: market, PriceID: id, Status: microsoftPriceStatus(id), Inherited: inherited}
		if amount, ok := amounts[id][market]; ok && price.Status == "priced" {
			price.Amount, price.Currency = &amount, currencies[market]
		}
		// A market that was asked for may not exist. Without a table, only one with
		// a price of its own is known to.
		if len(currencies) == 0 && inherited && market != microsoftReferenceMarket && price.Status == "priced" {
			price.Status = "unverified"
			unverified = append(unverified, market)
		}
		out.Markets = append(out.Markets, price)
	}
	if len(unverified) > 0 {
		out.Notes = append(out.Notes, "could not check that the Store has these markets, which show the base price: "+strings.Join(unverified, ", "))
	}

	switch prices.Base {
	case microsoftBasePrice:
		out.Notes = append(out.Notes, "the price was set with Partner Center's current pricing, which the API cannot read — look it up in Partner Center")
	case "":
		out.Notes = append(out.Notes, "the published submission came back without a price — look it up in Partner Center")
	default:
		out.Notes = append(out.Notes, "the API reports price tiers only: free-form prices, scheduled changes and sales that were set in Partner Center are missing here")
	}
	return out, nil
}

// MicrosoftPriceTiersArgs lists the price tiers of an app.
type MicrosoftPriceTiersArgs struct {
	AppID   string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Markets []string `json:"markets" jsonschema:"two-letter codes of the markets to show amounts for"`
}

// MicrosoftPriceTier is one tier, with its amounts.
type MicrosoftPriceTier struct {
	PriceID string             `json:"price_id" jsonschema:"Free, or the price tier"`
	Amounts map[string]float64 `json:"amounts" jsonschema:"what customers pay, by market; a market without the tier is missing"`
}

// MicrosoftPriceTiersResult lists the price tiers of an app.
type MicrosoftPriceTiersResult struct {
	AppID      string               `json:"app_id"`
	Name       string               `json:"name"`
	Currencies map[string]string    `json:"currencies" jsonschema:"the currency of the amounts, by market"`
	Tiers      []MicrosoftPriceTier `json:"tiers"`
	Message    string               `json:"message,omitempty"`
}

func (r MicrosoftPriceTiersResult) tableRows() ([]json.RawMessage, []string) {
	type row struct {
		PriceID  string  `json:"price_id"`
		Market   string  `json:"market"`
		Amount   float64 `json:"amount"`
		Currency string  `json:"currency"`
	}
	var rows []row
	for _, tier := range r.Tiers {
		for _, market := range slices.Sorted(maps.Keys(tier.Amounts)) {
			rows = append(rows, row{tier.PriceID, market, tier.Amounts[market], r.Currencies[market]})
		}
	}
	return jsonRows(rows), []string{"price_id", "market", "amount", "currency"}
}

func (r MicrosoftPriceTiersResult) completeness() string { return r.Message }

func runMicrosoftPriceTiers(ctx context.Context, c *MicrosoftClient, args MicrosoftPriceTiersArgs) (MicrosoftPriceTiersResult, error) {
	const tool = "price_tiers"
	scope, err := resolveMicrosoftScope(args.AppID, "")
	if err != nil {
		return MicrosoftPriceTiersResult{}, err
	}
	markets, err := cleanMarkets(args.Markets)
	if err != nil {
		return MicrosoftPriceTiersResult{}, err
	}
	if len(markets) == 0 {
		return MicrosoftPriceTiersResult{}, errors.New("name at least one market to show amounts for, such as US")
	}
	product, err := c.getProduct(ctx, scope)
	if err != nil {
		return MicrosoftPriceTiersResult{}, toolError(tool, err)
	}
	out := MicrosoftPriceTiersResult{AppID: scope.AppID, Name: product.app.PrimaryName, Currencies: map[string]string{}, Tiers: []MicrosoftPriceTier{}}
	// Before the first release, the submission in progress has the table.
	submissionID := cmp.Or(product.publishedID(), product.pendingID())
	if submissionID == "" {
		out.Message = "this app has no submission yet, and the price table comes with one — start the first one in Partner Center"
		return out, nil
	}
	table, err := c.priceTable(ctx, scope, submissionID)
	if err != nil {
		return MicrosoftPriceTiersResult{}, toolError(tool, err)
	}
	if err := table.requireMarkets(markets); err != nil {
		return MicrosoftPriceTiersResult{}, toolError(tool, err)
	}
	currencies := table.currencies()
	for _, market := range markets {
		out.Currencies[market] = currencies[market]
	}
	for _, tier := range table.Tiers {
		if tier.PriceID == "" {
			continue
		}
		row := MicrosoftPriceTier{PriceID: tier.PriceID, Amounts: map[string]float64{}}
		for _, market := range markets {
			if amount, ok := tier.Prices[market]; ok {
				row.Amounts[market] = amount
			}
		}
		if len(row.Amounts) > 0 {
			out.Tiers = append(out.Tiers, row)
		}
	}
	return out, nil
}

// MicrosoftUpdatePricingArgs changes the price of an app.
type MicrosoftUpdatePricingArgs struct {
	AppID       string            `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	BasePriceID string            `json:"base_price_id,omitempty" jsonschema:"the new price in every market without an own one, as price_tiers lists it; omit to keep it"`
	Markets     map[string]string `json:"market_price_ids,omitempty" jsonschema:"the new price ID by two-letter market code; markets left out keep their setting"`
	FollowBase  []string          `json:"follow_base,omitempty" jsonschema:"markets that give up their own price and follow the base price again"`
	Confirm     string            `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

// priceEdit resolves the arguments.
func (a MicrosoftUpdatePricingArgs) priceEdit() (*microsoftPriceEdit, error) {
	edit := &microsoftPriceEdit{Markets: map[string]string{}}
	var err error
	if a.BasePriceID != "" {
		if edit.Base, err = cleanPriceID(a.BasePriceID); err != nil {
			return nil, err
		}
	}
	for market, id := range a.Markets {
		code, err := cleanMarkets([]string{market})
		if err != nil {
			return nil, err
		}
		if _, twice := edit.Markets[code[0]]; twice {
			return nil, fmt.Errorf("market %s is named twice", code[0])
		}
		if edit.Markets[code[0]], err = cleanPriceID(id); err != nil {
			return nil, fmt.Errorf("market %s: %w", code[0], err)
		}
	}
	follow, err := cleanMarkets(a.FollowBase)
	if err != nil {
		return nil, err
	}
	for _, market := range follow {
		if _, priced := edit.Markets[market]; priced {
			return nil, fmt.Errorf("market %s cannot both get a price and follow the base price", market)
		}
		edit.Markets[market] = ""
	}
	if edit.Base == "" && len(edit.Markets) == 0 {
		return nil, errors.New("nothing to change — pass a base price, the price of a market, or a market that is to follow the base price")
	}
	return edit, nil
}

// cleanPriceID settles the spelling of a price ID. Whether the app can have it
// is for the price table to say.
func cleanPriceID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if strings.EqualFold(id, "free") {
		return "Free", nil
	}
	if len(id) > 4 && strings.EqualFold(id[:4], "tier") {
		id = "Tier" + id[4:]
	}
	if !microsoftTierPattern.MatchString(id) {
		return "", fmt.Errorf("%q is not a price ID such as Tier1012 or Free — `rollout microsoft pricing tiers` lists them with their amounts", id)
	}
	return id, nil
}

func runMicrosoftUpdatePricing(ctx context.Context, c *MicrosoftClient, args MicrosoftUpdatePricingArgs) (WriteResult, error) {
	const tool = "update_pricing"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	scope, err := resolveMicrosoftScope(args.AppID, "")
	if err != nil {
		return WriteResult{}, err
	}
	edit, err := args.priceEdit()
	if err != nil {
		return WriteResult{}, err
	}
	base, err := c.writableBase(ctx, scope)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if edit.Changes, err = c.planPrices(ctx, base, edit); err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	warnings := []string{"the API does not show free-form prices, scheduled price changes or sales that were set in Partner Center — check there that the app has none"}
	if edit.makesFree() {
		warnings = append(warnings, "customers who get the app while it is free keep it")
	}
	return c.previewMicrosoftWrite(tool, "Change the price", base, microsoftEdits{Prices: edit}, warnings, false)
}

// parseMarketPrices reads MARKET=PRICE pairs.
func parseMarketPrices(pairs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range pairs {
		market, id, ok := strings.Cut(pair, "=")
		market = strings.ToUpper(strings.TrimSpace(market))
		if !ok {
			return nil, fmt.Errorf("%q is not a market and a price, such as DE=Tier1012", pair)
		}
		if _, twice := out[market]; twice {
			return nil, fmt.Errorf("market %s is named twice", market)
		}
		out[market] = id
	}
	return out, nil
}

// --- CLI front-end ---

var (
	microsoftPricingArgs      MicrosoftPricingArgs
	microsoftPricingFormat    string
	microsoftPriceTiersArgs   MicrosoftPriceTiersArgs
	microsoftPriceTiersFormat string
	microsoftSetPricingArgs   MicrosoftUpdatePricingArgs
	microsoftSetMarketPrices  []string
)

var microsoftPricingCmd = &cobra.Command{
	Use:   "pricing",
	Short: "Show the published price of an app or add-on, and the markets that differ",
	Long: `Show the base price of a packaged app or an add-on, and the markets that
differ from it. The US is always shown. Every market that is not listed follows
the base price.

The API reports price tiers only. A price that was set with Partner Center's
current pricing comes back as unknown.`,
	Annotations: mcpTool("pricing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftPricingArgs, microsoftPricingFormat, runMicrosoftPricing)
	},
}

var microsoftPriceTiersCmd = &cobra.Command{
	Use:         "tiers",
	Short:       "List the price tiers an app can have, with their amounts",
	Annotations: mcpTool("price_tiers"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftPriceTiersArgs, microsoftPriceTiersFormat, runMicrosoftPriceTiers)
	},
}

var microsoftSetPricingCmd = &cobra.Command{
	Use:   "set",
	Short: "Change the price of an app (previews first; --confirm to apply)",
	Long: `Preview a new price for a packaged app. Prices are tiers, which
"rollout microsoft pricing tiers" lists with their amounts.

A new base price applies in every market without a price of its own. Markets that
are not named keep their setting. Add-ons can only be priced in Partner Center.`,
	Example: `  rollout microsoft pricing set --app 9NBLGGH4R315 --base Tier1052
  rollout microsoft pricing set --app 9NBLGGH4R315 --market DE=Tier1042,JP=Tier1032
  rollout microsoft pricing set --app 9NBLGGH4R315 --follow-base DE`,
	Annotations: mcpTool("update_pricing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := refuseEmptyFlags(cmd); err != nil {
			return err
		}
		args := microsoftSetPricingArgs
		var err error
		if args.Markets, err = parseMarketPrices(microsoftSetMarketPrices); err != nil {
			return err
		}
		return runMicrosoftWrite(cmd, args, runMicrosoftUpdatePricing)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftPricingCmd, &microsoftPricingArgs.AppID)
	f := microsoftPricingCmd.Flags()
	f.Var(&microsoftPricingArgs.AddOnID, "addon", "Store ID of an add-on, as rollout microsoft addons lists it, instead of --app")
	f.StringSliceVar(&microsoftPricingArgs.Markets, "market", nil, "only these markets, such as US,DE")
	f.BoolVar(&microsoftPricingArgs.AllMarkets, "all-markets", false, "every market of the Store (apps only)")
	addFormatFlag(microsoftPricingCmd, &microsoftPricingFormat)

	addMicrosoftAppFlag(microsoftPriceTiersCmd, &microsoftPriceTiersArgs.AppID)
	microsoftPriceTiersCmd.Flags().StringSliceVar(&microsoftPriceTiersArgs.Markets, "market", nil, "markets to show amounts for, such as US,DE")
	addFormatFlag(microsoftPriceTiersCmd, &microsoftPriceTiersFormat)
	microsoftPricingCmd.AddCommand(microsoftPriceTiersCmd)

	addMicrosoftAppFlag(microsoftSetPricingCmd, &microsoftSetPricingArgs.AppID)
	f = microsoftSetPricingCmd.Flags()
	f.StringVar(&microsoftSetPricingArgs.BasePriceID, "base", "", "new base price, such as Tier1052 or Free")
	f.StringSliceVar(&microsoftSetMarketPrices, "market", nil, "new price of a market, such as DE=Tier1042")
	f.StringSliceVar(&microsoftSetPricingArgs.FollowBase, "follow-base", nil, "markets that follow the base price again")
	addConfirmFlag(microsoftSetPricingCmd, &microsoftSetPricingArgs.Confirm)
	microsoftPricingCmd.AddCommand(microsoftSetPricingCmd)
}
