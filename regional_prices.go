package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// Play Money stores whole units as an int64 string and fractions as billionths.
// Keep both exact through parsing, preview, token persistence and PATCH.
type regionalMoney struct {
	Currency string `json:"currencyCode"`
	Units    int64  `json:"units,string"`
	Nanos    int32  `json:"nanos"`
}

func (m regionalMoney) String() string {
	amount := fmt.Sprintf("%s %d", m.Currency, m.Units)
	if m.Nanos == 0 {
		return amount
	}
	return amount + strings.TrimRight(fmt.Sprintf(".%09d", m.Nanos), "0")
}

type regionPriceChange struct {
	Region        string
	Before, After regionalMoney
}

var regionsVersionPattern = regexp.MustCompile(`^[0-9]{4}/(0[1-9]|1[0-2])$`)

var moneyPattern = regexp.MustCompile(`^([A-Z]{3}):([0-9]+)(?:\.([0-9]{1,9}))?$`)
var priceRegionPattern = regexp.MustCompile(`^[A-Z]{2}$`)

func parsePrice(value string) (regionalMoney, error) {
	parts := moneyPattern.FindStringSubmatch(value)
	if parts == nil {
		return regionalMoney{}, fmt.Errorf("invalid price %q — use CURRENCY:AMOUNT with up to 9 decimal places, e.g. USD:4.99", value)
	}
	units, err := strconv.ParseInt(parts[2], 10, 64)
	nanos, _ := strconv.Atoi((parts[3] + "000000000")[:9])
	if err != nil || units == 0 && nanos == 0 {
		return regionalMoney{}, fmt.Errorf("invalid amount in %q — use a positive price within Play's Money range", value)
	}
	return regionalMoney{parts[1], units, int32(nanos)}, nil
}

func parseRegionalPrices(entries []string) ([]regionPriceChange, error) {
	if len(entries) == 0 {
		return nil, fmt.Errorf("pass at least one --price REGION:CURRENCY:AMOUNT, e.g. IN:INR:199")
	}
	var changes []regionPriceChange
	seen := map[string]bool{}
	for _, entry := range entries {
		region, value, _ := strings.Cut(entry, ":")
		if !priceRegionPattern.MatchString(region) {
			return nil, fmt.Errorf("invalid price %q — use REGION:CURRENCY:AMOUNT with up to 9 decimal places, e.g. US:USD:4.99", entry)
		}
		price, err := parsePrice(value)
		if err != nil {
			return nil, fmt.Errorf("invalid regional price %q — use REGION:CURRENCY:AMOUNT: %w", entry, err)
		}
		if seen[region] {
			return nil, fmt.Errorf("duplicate region %s — specify each price once", region)
		}
		seen[region] = true
		changes = append(changes, regionPriceChange{Region: region, After: price})
	}
	return changes, nil
}

func appendPriceChanges(summary *strings.Builder, prices []regionPriceChange) error {
	changed := false
	for _, price := range prices {
		if price.Before != price.After {
			fmt.Fprintf(summary, "\n  %s: %s → %s", price.Region, price.Before, price.After)
			changed = true
		}
	}
	if !changed {
		return fmt.Errorf("all requested prices already match — nothing to change")
	}
	return nil
}

// Capture every requested price at preview, including unchanged entries.
// At confirmation compare them all before sending the replacement array.
func mergeRegionalPrices(target map[string]json.RawMessage, field, label string, prices []regionPriceChange, confirm bool) error {
	var configs []map[string]json.RawMessage
	if raw := target[field]; raw != nil {
		if err := json.Unmarshal(raw, &configs); err != nil {
			return fmt.Errorf("read regional configs: %w", err)
		}
	}
	byRegion := make(map[string]map[string]json.RawMessage, len(configs))
	for _, config := range configs {
		var region string
		if err := json.Unmarshal(config["regionCode"], &region); err != nil {
			return fmt.Errorf("read region code: %w", err)
		}
		byRegion[region] = config
	}
	for n, change := range prices {
		config := byRegion[change.Region]
		if config == nil {
			return fmt.Errorf("unknown region %s on %s — check the region and preview again", change.Region, label)
		}
		var current regionalMoney
		if raw := config["price"]; raw != nil {
			if err := json.Unmarshal(raw, &current); err != nil {
				return fmt.Errorf("read %s price: %w", change.Region, err)
			}
		}
		if confirm && current != change.Before {
			return fmt.Errorf("%s price changed since preview — run a fresh preview before confirming", change.Region)
		}
		if current.Currency == "" {
			return fmt.Errorf("%s has no local price to verify the currency — set it in Play Console first", change.Region)
		}
		if current.Currency != change.After.Currency {
			return fmt.Errorf("%s currency mismatch — use %s instead of %s", change.Region, current.Currency, change.After.Currency)
		}
		if !confirm {
			prices[n].Before = current
		} else if current != change.After {
			config["price"], _ = json.Marshal(change.After)
		}
	}
	if confirm {
		raw, err := json.Marshal(configs)
		if err != nil {
			return fmt.Errorf("encode regional prices: %w", err)
		}
		target[field] = raw
	}
	return nil
}

func priceLock(resource, pkg, product string) (*flock.Flock, error) {
	dir, err := stateDir()
	if err != nil {
		return nil, fmt.Errorf("locate %s price lock: %w", resource, err)
	}
	key := sha256.Sum256([]byte(pkg + "\x00" + product))
	return flock.New(filepath.Join(dir, fmt.Sprintf("%s-%x.lock", resource, key))), nil
}

func acquirePriceLock(ctx context.Context, resource, pkg, product string) (*flock.Flock, error) {
	lock, err := priceLock(resource, pkg, product)
	if err != nil {
		return nil, err
	}
	if ok, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return nil, fmt.Errorf("lock %s prices: %w", resource, err)
	} else if !ok {
		return nil, fmt.Errorf("%s price update busy — preview again", resource)
	}
	return lock, nil
}
