package main

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Bind the reviewed offer to the price and availability of every market it
// touches, including markets removed by this change. Ignore sibling plans.
func offerPlanTerms(plan, old, next map[string]any) (map[string]any, error) {
	settings := plan[autoPlanKey].(map[string]any)
	period := settings["billingPeriodDuration"].(string)
	_, markets, err := indexCatalogueRows(plan["regionalConfigs"], "regionCode")
	if err != nil {
		return nil, err
	}
	used := map[string]any{}
	basis := map[string]any{"state": plan["state"], "billingPeriodDuration": period, "markets": used}
	if plan["transitionTargetConfig"] != nil {
		basis["transitionTargetConfig"] = plan["transitionTargetConfig"]
	}
	// A price drop or disabled market may be why the operator is editing
	// the offer. Pin the old markets but validate only their replacements.
	if old != nil {
		rows, _, err := indexCatalogueRows(old["regionalConfigs"], "regionCode")
		if err != nil {
			return nil, err
		}
		for _, v := range rows {
			code := v.(map[string]any)["regionCode"].(string)
			used[code] = markets[strings.ToLower(code)]
		}
		if old["otherRegionsConfig"] != nil {
			basis["otherRegionsConfig"] = plan["otherRegionsConfig"]
		}
		for _, v := range old["phases"].([]any) {
			if v.(map[string]any)["otherRegionsConfig"] != nil {
				basis["otherRegionsConfig"] = plan["otherRegionsConfig"]
			}
		}
	}
	type fields subscriptionOfferChanges
	var offer fields
	if err := json.Unmarshal(jsonRow(next), &offer); err != nil {
		return nil, err
	}
	for _, r := range offer.Regions {
		parent := markets[strings.ToLower(r.Code)]
		if parent == nil || parent["regionCode"] != r.Code {
			return nil, fmt.Errorf("missing parent market %s", r.Code)
		}
		if r.Available != nil && *r.Available && parent["newSubscriberAvailability"] != true {
			return nil, fmt.Errorf("base plan is unavailable in %s", r.Code)
		}
		used[r.Code] = parent
	}
	future, _ := plan["otherRegionsConfig"].(map[string]any)
	if offer.Future != nil {
		basis["otherRegionsConfig"] = future
		if offer.Future.Available != nil && *offer.Future.Available && future["newSubscriberAvailability"] != true {
			return nil, fmt.Errorf("enable future markets on the base plan first")
		}
	}
	for _, phase := range offer.Phases {
		if phase.Count > 1 && phase.Duration != period {
			return nil, fmt.Errorf("repeating phase duration must match the base plan period %s", period)
		}
		for _, r := range phase.Regions {
			parent := markets[strings.ToLower(r.Code)]
			// A disabled base-plan market can omit its price. Availability
			// was checked above, and a free phase needs no price comparison.
			_, priced := parent["price"]
			available, specified := parent["newSubscriberAvailability"]
			if !priced && (!specified || available == false) && r.Free != nil {
				continue
			}
			if err := checkOfferAmount(parent["price"], r.Price, r.Absolute, period == phase.Duration); err != nil {
				return nil, fmt.Errorf("%s: %w", r.Code, err)
			}
		}
		if f := phase.Future; f != nil {
			basis["otherRegionsConfig"] = future
			for _, key := range []string{"usdPrice", "eurPrice"} {
				var price, discount *regionMoneyInput
				if f.Prices != nil {
					price = f.Prices.USD
					if key == "eurPrice" {
						price = f.Prices.EUR
					}
				}
				if f.Absolute != nil {
					discount = f.Absolute.USD
					if key == "eurPrice" {
						discount = f.Absolute.EUR
					}
				}
				if err := checkOfferAmount(future[key], price, discount, period == phase.Duration); err != nil {
					return nil, fmt.Errorf("future %s: %w", key, err)
				}
			}
		}
	}
	return basis, nil
}

func checkOfferAmount(raw any, price, discount *regionMoneyInput, samePeriod bool) error {
	var base regionalMoney
	if json.Unmarshal(jsonRow(raw), &base) != nil || !validQuoteMoney(&base, "", false) {
		return fmt.Errorf("check the missing or invalid parent price in Play Console")
	}
	input := price
	if discount != nil {
		input = discount
	}
	if input == nil {
		return nil
	}
	amount, err := input.money(base.Currency)
	if err != nil {
		return err
	}
	if samePeriod && (amount.Units > base.Units || amount.Units == base.Units && (amount.Nanos > base.Nanos || discount != nil && amount.Nanos == base.Nanos)) {
		return fmt.Errorf("price must not exceed %s and a discount must leave a positive price", base.String())
	}
	return nil
}
