//go:build integration

package main

import (
	"cmp"
	"os"
	"os/signal"
	"strings"
	"testing"
)

// TestIntegrationMicrosoftSubscription finds out what the submission API does
// with the price of a subscription. It creates drafts of the add-on it is given,
// deletes them again and never commits one. See "Checking subscription prices" in
// docs/microsoft.md.
func TestIntegrationMicrosoftSubscription(t *testing.T) {
	env := func(name string) string { return strings.TrimSpace(os.Getenv(name)) }
	addOn, app := env("MICROSOFT_PROBE_SUBSCRIPTION"), env("MICROSOFT_PROBE_APP")
	if addOn == "" || app == "" {
		t.Skip("set MICROSOFT_PROBE_SUBSCRIPTION and MICROSOFT_PROBE_APP to the Store IDs of a test subscription and its app")
	}
	markets, err := cleanMarkets([]string{cmp.Or(env("MICROSOFT_PROBE_MARKET"), "US")})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := loadMicrosoftConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if isLoopbackURL(cfg.BaseURL) {
		t.Fatalf("the API address is %s — this check needs the real one", cfg.BaseURL)
	}
	// Ctrl+C ends the check, and the draft is still deleted.
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt)
	defer stop()
	client, err := newMicrosoftClientFor(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	probe := &subscriptionProbe{
		client: client, AppID: app, AddOnID: addOn, Market: markets[0],
		DurableID: env("MICROSOFT_PROBE_DURABLE"), Tier: env("MICROSOFT_PROBE_TIER"),
	}
	runErr := probe.run(ctx)
	report, err := probe.scrubbed()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("report, without the account's IDs:\n%s", report)
	if runErr != nil {
		// This names the IDs, which the recovery steps need.
		t.Fatalf("the check stopped: %v", runErr)
	}
}
