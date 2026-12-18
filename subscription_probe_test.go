package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// A check of what the submission API does with the price of a subscription. It
// lives in test code so that the binary gets no way to change one: lowering the
// price of a published subscription cannot be undone.
//
// It only ever works in drafts that it creates and deletes again. The live run is
// TestIntegrationMicrosoftSubscription, and the tests below cover this code
// offline.

// subscriptionProbe names the test subscription and the prices to try.
type subscriptionProbe struct {
	client         *MicrosoftClient
	AppID, AddOnID string
	// DurableID is a one-time add-on to compare the subscription with, if any.
	DurableID string
	// Tier is a lower price to try. Without it, the price table names one.
	Tier string
	// Market is where a price of its own is tried.
	Market string

	guard  *probeGuard
	report probeReport
}

// probeReport is the evidence. It holds no listing text, and scrubbed replaces
// the IDs.
type probeReport struct {
	Subscription probeProduct  `json:"subscription"`
	Durable      *probeProduct `json:"durable,omitempty"`
	// Tables says whether each price table could be read.
	Tables map[string]string `json:"price_tables"`
	Cases  []probeCase       `json:"cases"`
	// PublishedUnchanged is set at the end, after reading it again.
	PublishedUnchanged bool     `json:"published_unchanged"`
	PublishedDiffers   []string `json:"published_fields_changed,omitempty"`
	NoDraftLeft        bool     `json:"no_draft_left"`
	Publication        string   `json:"publication"`
}

// probeProduct is what may tell a subscription from a one-time add-on.
type probeProduct struct {
	Type             string   `json:"product_type"`
	Lifetime         string   `json:"lifetime"`
	Fields           []string `json:"fields"`
	SubmissionFields []string `json:"submission_fields"`
	Pricing          any      `json:"pricing"`
}

// probeCase is one attempted change.
type probeCase struct {
	Name string `json:"name"`
	// Outcome is saved, saved_with_changes (the price is as sent, other fields
	// are not), not_saved_as_sent, refused, auth_error, failed or not_tested.
	Outcome string `json:"outcome"`
	// Decrease says what shows that the new price is lower.
	Decrease string `json:"decrease,omitempty"`
	Sent     any    `json:"sent_pricing,omitempty"`
	Saved    any    `json:"saved_pricing,omitempty"`
	// CopyDiffers names what a new draft does not share with the published
	// version, and Changed what was not saved as sent.
	CopyDiffers []string `json:"fields_not_copied_to_the_draft,omitempty"`
	Changed     []string `json:"fields_not_saved_as_sent,omitempty"`
	Detail      string   `json:"detail,omitempty"`
	Cleanup     string   `json:"cleanup,omitempty"`
}

// probeGuard lets through reads, new drafts of one add-on, and changes to the
// drafts that the probe created. Nothing else leaves this machine, least of all
// a commit.
type probeGuard struct {
	next  http.RoundTripper
	addOn string
	owned map[string]bool
}

func (g *probeGuard) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet && !g.allows(r) {
		return nil, fmt.Errorf("the subscription check does not send %s %s", r.Method, r.URL.Path)
	}
	return g.next.RoundTrip(r)
}

func (g *probeGuard) allows(r *http.Request) bool {
	_, path, _ := strings.Cut(r.URL.Path, microsoftAPIPath+"/")
	submissions := microsoftScope{AddOnID: g.addOn}.path() + "/submissions"
	if path == submissions {
		return r.Method == http.MethodPost
	}
	id, ok := strings.CutPrefix(path, submissions+"/")
	return ok && g.owned[id] && (r.Method == http.MethodPut || r.Method == http.MethodDelete)
}

// probeVolatileKeys are a submission's identity and state.
var probeVolatileKeys = []string{"id", "status", "statusDetails", "fileUploadUrl", "friendlyName"}

// probeContent is everything in a submission but its identity and state. Unlike
// canonical, which the writes compare by, it leaves nothing else out: a field
// that the API changes or drops is what this check is to find.
func probeContent(sub microsoftSubmission) map[string]any {
	out := maps.Clone(map[string]any(sub))
	for _, key := range probeVolatileKeys {
		delete(out, key)
	}
	return out
}

// probeDifferences names the fields that differ, as paths without any content.
func probeDifferences(a, b microsoftSubmission) []string {
	var out []string
	var walk func(path string, a, b any)
	walk = func(path string, a, b any) {
		switch x := a.(type) {
		case map[string]any:
			if y, ok := b.(map[string]any); ok {
				keys := maps.Clone(x)
				maps.Copy(keys, y)
				for key := range keys {
					v, inA := x[key]
					w, inB := y[key]
					if inA != inB {
						out = append(out, strings.TrimPrefix(path+"."+key, "."))
						continue
					}
					walk(path+"."+key, v, w)
				}
				return
			}
		case []any:
			if y, ok := b.([]any); ok && len(x) == len(y) {
				for i := range x {
					walk(fmt.Sprintf("%s[%d]", path, i), x[i], y[i])
				}
				return
			}
		case json.Number:
			// 1.50 and 1.5 are the same number.
			if y, ok := b.(json.Number); ok {
				v, err1 := x.Float64()
				w, err2 := y.Float64()
				if err1 == nil && err2 == nil && v == w {
					return
				}
			}
		}
		if !reflect.DeepEqual(a, b) {
			out = append(out, strings.TrimPrefix(path, "."))
		}
	}
	walk("", probeContent(a), probeContent(b))
	slices.Sort(out)
	return out
}

// isProbePrice is whether a path is part of the price, and not a field that
// merely sits next to it.
func isProbePrice(path string) bool {
	return path == "pricing" || strings.HasPrefix(path, "pricing.priceId") || strings.HasPrefix(path, "pricing.marketSpecificPricings")
}

func (p *subscriptionProbe) scope() microsoftScope {
	return microsoftScope{AppID: p.AppID, AddOnID: p.AddOnID}
}

// describe reads an add-on and its published submission.
func (p *subscriptionProbe) describe(ctx context.Context, id string) (microsoftAddOn, microsoftSubmission, probeProduct, error) {
	scope := microsoftScope{AddOnID: id}
	var raw map[string]any
	if err := p.client.do(ctx, http.MethodGet, scope.path(), nil, nil, &raw); err != nil {
		return microsoftAddOn{}, nil, probeProduct{}, fmt.Errorf("read add-on %s: %w", id, err)
	}
	addOn, err := p.client.getAddOn(ctx, id)
	if err != nil {
		return addOn, nil, probeProduct{}, err
	}
	if addOn.LastPublished.id() == "" {
		return addOn, nil, probeProduct{}, fmt.Errorf("add-on %s has no published version", id)
	}
	sub, err := p.client.getSubmission(ctx, scope, addOn.LastPublished.id())
	if err != nil {
		return addOn, nil, probeProduct{}, fmt.Errorf("read the published submission of %s: %w", id, err)
	}
	return addOn, sub, probeProduct{
		Type: addOn.Type, Lifetime: sub.text("lifetime"), Pricing: sub["pricing"],
		Fields: slices.Sorted(maps.Keys(raw)), SubmissionFields: slices.Sorted(maps.Keys(sub)),
	}, nil
}

// run gathers the evidence. The report is filled in as far as it got, also when
// there is an error.
func (p *subscriptionProbe) run(ctx context.Context) error {
	if p.AppID == "" || p.AddOnID == "" {
		return errors.New("name the test subscription and the app it belongs to")
	}
	for _, id := range []string{p.AppID, p.AddOnID, p.DurableID} {
		if id != "" && !microsoftAppIDPattern.MatchString(id) {
			return fmt.Errorf("%q is not a Store ID", id)
		}
	}
	p.report.Publication = "not_tested: this check never commits a submission"
	p.guard = &probeGuard{next: p.client.http.Transport, addOn: p.AddOnID, owned: map[string]bool{}}
	guarded := *p.client.http
	guarded.Transport = p.guard
	client := *p.client
	client.http = &guarded
	p.client = &client

	addOn, published, product, err := p.describe(ctx, p.AddOnID)
	if err != nil {
		return err
	}
	p.report.Subscription = product
	if !strings.EqualFold(addOn.appID(), p.AppID) {
		return fmt.Errorf("add-on %s belongs to app %q, not to the one you named", p.AddOnID, addOn.appID())
	}
	if addOn.Type == "Consumable" {
		return fmt.Errorf("add-on %s is a %s, not a subscription", p.AddOnID, addOn.Type)
	}
	if id := addOn.Pending.id(); id != "" {
		return fmt.Errorf("submission %s is already in progress, so nothing was tried — finish or delete it in Partner Center first", id)
	}
	if p.DurableID != "" {
		_, _, durable, err := p.describe(ctx, p.DurableID)
		if err != nil {
			return err
		}
		p.report.Durable = &durable
	}

	table, source := p.readTables(ctx, addOn)
	before := published.prices()
	p.report.Cases = []probeCase{{Name: "base price"}, {Name: "price in one market"}}
	for i, change := range []struct {
		markets []string
		apply   func(pricing map[string]any, tier string)
	}{
		{p.followers(table, before), func(pricing map[string]any, tier string) { pricing["priceId"] = tier }},
		{[]string{p.Market}, func(pricing map[string]any, tier string) {
			own := maps.Clone(jsonObject(pricing["marketSpecificPricings"]))
			if own == nil {
				own = map[string]any{}
			}
			own[p.Market] = tier
			pricing["marketSpecificPricings"] = own
		}},
	} {
		result := &p.report.Cases[i]
		tier, decrease, err := p.lowerTier(table, source, before, change.markets)
		if err == nil && i == 1 && microsoftPriceStatus(before.Base) == "unknown" {
			err = fmt.Errorf("the base price is %q, which the API does not take back", before.Base)
		}
		if err != nil {
			result.Outcome, result.Detail = "not_tested", err.Error()
			continue
		}
		result.Decrease = decrease
		if err := p.try(ctx, published, result, func(pricing map[string]any) { change.apply(pricing, tier) }); err != nil {
			return err
		}
	}
	return p.verifyUntouched(ctx, published)
}

// readTables looks for a price table that covers the subscription. Only the one
// for apps is documented, so the add-on's is an experiment.
func (p *subscriptionProbe) readTables(ctx context.Context, addOn microsoftAddOn) (table *microsoftPriceTable, source string) {
	p.report.Tables = map[string]string{}
	read := func(name string, scope microsoftScope, submissionID string) {
		found, err := p.client.priceTable(ctx, scope, submissionID)
		if err != nil {
			p.report.Tables[name] = err.Error()
			return
		}
		p.report.Tables[name] = fmt.Sprintf("read: %d tiers, %d markets", len(found.Tiers), len(found.Markets))
		if table == nil {
			table, source = found, name+"'s price table"
		}
	}
	read("add-on", p.scope(), addOn.LastPublished.id())
	if app, err := p.client.getApplication(ctx, p.AppID); err != nil {
		p.report.Tables["app"] = err.Error()
	} else if app.LastPublished.id() == "" {
		p.report.Tables["app"] = "the app has no published version"
	} else {
		read("app", microsoftScope{AppID: p.AppID}, app.LastPublished.id())
	}
	return table, source
}

// followers are the markets that a new base price applies to.
func (p *subscriptionProbe) followers(table *microsoftPriceTable, prices microsoftPrices) []string {
	if table == nil {
		return nil
	}
	var out []string
	for _, market := range table.Markets {
		if _, own := prices.Markets[market.Code]; !own {
			out = append(out, market.Code)
		}
	}
	return out
}

// lowerTier picks the price to try: the named one, or else the next lower one.
// The table has to show that it is lower in every market that it applies to. A
// named price may go untested for that, because it never leaves a draft.
func (p *subscriptionProbe) lowerTier(table *microsoftPriceTable, source string, before microsoftPrices, markets []string) (tier, decrease string, err error) {
	current := []string{before.Base}
	if len(markets) > 0 {
		current = nil
		for _, market := range markets {
			id, _ := before.in(market)
			current = append(current, id)
		}
	}
	if slices.Contains(current, microsoftNotAvailable) {
		return "", "", errors.New("the add-on is not sold in every affected market, so there is no price to lower there")
	}
	if slices.Contains(current, "Free") {
		return "", "", errors.New("the add-on is already free in an affected market")
	}
	amounts := map[string]map[string]float64{}
	if table != nil {
		for _, t := range table.Tiers {
			amounts[t.PriceID] = t.Prices
		}
	}
	// compare returns the smallest known price cut across the markets, as a share
	// of the price. It is not positive when the price is known to rise or stay the
	// same somewhere. It is complete when the table covers every market.
	compare := func(next string) (cut float64, complete bool) {
		if len(markets) == 0 {
			// Without a table, the markets that follow the base price are unknown.
			if next == before.Base {
				return 0, false
			}
			return 1, false
		}
		cut, complete = 1, true
		for _, market := range markets {
			id, _ := before.in(market)
			old, ok := amounts[id][market]
			now, ok2 := amounts[next][market]
			switch {
			case id == next:
				cut = min(cut, 0)
			case !ok || !ok2:
				complete = false
			case old <= 0:
				cut = min(cut, 0)
			default:
				cut = min(cut, (old-now)/old)
			}
		}
		return cut, complete
	}
	proof := "lower in every affected market according to the " + source
	if p.Tier != "" {
		if !microsoftTierPattern.MatchString(p.Tier) {
			return "", "", fmt.Errorf("%q is not a price tier", p.Tier)
		}
		cut, complete := compare(p.Tier)
		switch {
		case cut <= 0:
			return "", "", fmt.Errorf("%s is not lower in every affected market", p.Tier)
		case !complete:
			return p.Tier, "unproven: no price table covers both prices in every affected market", nil
		}
		return p.Tier, proof, nil
	}
	best := 1.0
	for _, id := range slices.Sorted(maps.Keys(amounts)) {
		if !strings.HasPrefix(id, "Tier") {
			continue
		}
		if cut, complete := compare(id); complete && cut > 0 && cut < best {
			tier, best = id, cut
		}
	}
	if tier == "" {
		return "", "", errors.New("no price table shows a lower tier for every affected market — name one to try")
	}
	return tier, proof, nil
}

// try makes one change in a draft of its own and deletes the draft. A refusal is
// a result. An error means that the check has to stop.
func (p *subscriptionProbe) try(ctx context.Context, published microsoftSubmission, result *probeCase, change func(pricing map[string]any)) error {
	if err := ctx.Err(); err != nil {
		result.Outcome, result.Detail = "not_tested", err.Error()
		return err
	}
	path := p.scope().path() + "/submissions"
	// Giving up now would lose the ID of a draft that gets created anyway, and
	// with it the way to delete it.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	draft, err := p.client.submissionCall(createCtx, http.MethodPost, path, nil)
	if err != nil {
		result.record("create a draft", err)
		if ambiguousMicrosoftError(err) {
			// Nothing proves that a draft found now is this one.
			return fmt.Errorf("create a draft: %w — it may exist anyway; if Partner Center shows a draft of the add-on that nobody else started, delete it there", err)
		}
		return nil
	}
	id := draft.text("id")
	if id == "" || !microsoftAppIDPattern.MatchString(id) {
		return errors.New("a draft was created, but the answer does not say which — delete it in Partner Center")
	}
	p.guard.owned[id] = true
	stopped := ctx.Err()
	if stopped != nil {
		result.Outcome, result.Detail = "not_tested", stopped.Error()
	} else {
		p.attempt(ctx, published, draft, result, change)
	}
	if err := p.discard(ctx, id); err != nil {
		result.Cleanup = "failed: " + err.Error()
		return err
	}
	result.Cleanup = "the draft was deleted"
	return stopped
}

// attempt changes the price in the draft and reads it back.
func (p *subscriptionProbe) attempt(ctx context.Context, published, draft microsoftSubmission, result *probeCase, change func(pricing map[string]any)) {
	result.CopyDiffers = probeDifferences(published, draft)
	if slices.ContainsFunc(result.CopyDiffers, isProbePrice) {
		result.Outcome, result.Detail = "failed", "the draft does not have the price of the published version"
		return
	}
	body, err := draft.clone()
	if err != nil {
		result.record("copy the draft", err)
		return
	}
	for _, key := range probeVolatileKeys {
		delete(body, key)
	}
	pricing := jsonObject(body["pricing"])
	if pricing == nil {
		result.Outcome, result.Detail = "failed", "the draft holds no price"
		return
	}
	change(pricing)
	result.Sent = pricing
	path := p.scope().submissionPath(draft.text("id"))
	if _, err := p.client.submissionCall(ctx, http.MethodPut, path, body); err != nil {
		result.record("update the draft", err)
		return
	}
	saved, err := p.client.submissionCall(ctx, http.MethodGet, path, nil)
	if err != nil {
		result.record("read the draft back", err)
		return
	}
	result.Saved = saved["pricing"]
	result.Changed = probeDifferences(body, saved)
	switch {
	case len(result.Changed) == 0:
		result.Outcome = "saved"
	case slices.ContainsFunc(result.Changed, isProbePrice):
		result.Outcome = "not_saved_as_sent"
	default:
		result.Outcome = "saved_with_changes"
	}
}

// record sorts a failure into what it says about the API.
func (r *probeCase) record(step string, err error) {
	r.Outcome, r.Detail = "failed", step+": "+err.Error()
	var authErr *microsoftAuthError
	var apiErr *microsoftAPIError
	switch {
	case errors.As(err, &authErr):
		r.Outcome = "auth_error"
	case !errors.As(err, &apiErr):
	case apiErr.Status == http.StatusUnauthorized || apiErr.Status == http.StatusForbidden:
		r.Outcome = "auth_error"
	case apiErr.isClientError() && !apiErr.isThrottled() && apiErr.Status != http.StatusRequestTimeout:
		r.Outcome = "refused"
	}
}

// discard deletes a draft of the probe's own, and makes sure that it is gone. It
// goes on after the caller has given up.
func (p *subscriptionProbe) discard(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	var last error
	for range 3 {
		status, err := p.client.submissionStatus(ctx, p.scope(), id)
		if err == nil && status.Status != microsoftPendingCommit {
			return fmt.Errorf("draft %s is now %s, so somebody else sent it off and it was left alone — check in Partner Center whether it gets published", id, status.Status)
		}
		if err == nil {
			err = p.client.do(ctx, http.MethodDelete, p.scope().submissionPath(id), nil, nil, nil)
		}
		if err == nil || isMicrosoftNotFound(err) {
			addOn, readErr := p.client.getAddOn(ctx, p.AddOnID)
			if readErr == nil && addOn.Pending.id() != id {
				return nil
			}
			if err = readErr; err == nil {
				err = errors.New("the add-on still names it as in progress")
			}
		}
		last = err
		if !sleepFor(ctx, microsoftPollInterval) {
			break
		}
	}
	return fmt.Errorf("draft %s could not be deleted: %w — this check published nothing; delete the draft in Partner Center, on the add-on's page", id, last)
}

// verifyUntouched reads the published version again.
func (p *subscriptionProbe) verifyUntouched(ctx context.Context, published microsoftSubmission) error {
	addOn, now, _, err := p.describe(ctx, p.AddOnID)
	if err != nil {
		return fmt.Errorf("check the published version afterwards: %w", err)
	}
	p.report.NoDraftLeft = addOn.Pending.id() == ""
	p.report.PublishedDiffers = probeDifferences(published, now)
	p.report.PublishedUnchanged = addOn.LastPublished.id() == published.text("id") && len(p.report.PublishedDiffers) == 0
	if !p.report.NoDraftLeft || !p.report.PublishedUnchanged {
		return errors.New("the add-on is not as it was before — look at it in Partner Center")
	}
	return nil
}

var (
	correlationPattern = regexp.MustCompile(` \[correlation ID [^\]]*\]`)
	longNumberPattern  = regexp.MustCompile(`\b[0-9]{6,}\b`)
	probeURLPattern    = regexp.MustCompile(`https?://[^\s"\\]+`)
)

// scrubbed renders the report without the account's IDs and addresses.
func (p *subscriptionProbe) scrubbed() (string, error) {
	data, err := json.MarshalIndent(p.report, "", "  ")
	if err != nil {
		return "", err
	}
	return p.scrub(string(data)), nil
}

func (p *subscriptionProbe) scrub(text string) string {
	text = correlationPattern.ReplaceAllString(text, "")
	text = probeURLPattern.ReplaceAllString(text, "<address>")
	for id, name := range map[string]string{p.AppID: "<app>", p.AddOnID: "<subscription>", p.DurableID: "<durable>"} {
		if id != "" {
			text = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(id)).ReplaceAllString(text, name)
		}
	}
	return longNumberPattern.ReplaceAllString(text, "<submission>")
}

// --- offline tests ---

// subscriptionFake is an account with one subscription.
type subscriptionFake struct {
	t *testing.T
	// mu serializes requests: one whose caller gave up is still being handled
	// when the next arrives.
	mu        sync.Mutex
	client    *MicrosoftClient
	published microsoftSubmission
	draft     microsoftSubmission
	drafts    int
	calls     []string
	// intercept returns true when it answered the call itself.
	intercept func(w http.ResponseWriter, r *http.Request, call string) bool
	addOnType string
	noTable   bool
	table     string
}

const probeSubscription = `{"id":"1152921504600000300","status":"Published","fileUploadUrl":"","friendlyName":"Submission 1",
  "contentType":"OnlineDownload","keywords":["pro"],"lifetime":"OneMonth","futureField":{"keep":1.50},
  "listings":{"en":{"title":"Pro","description":"Secret plans","icon":{"fileName":"pro.png","fileStatus":"Uploaded"}}},
  "pricing":{"priceId":"Tier5","marketSpecificPricings":{"DE":"Tier5"},"sales":[],"isAdvancedPricingModel":true},
  "targetPublishMode":"Immediate","targetPublishDate":"1601-01-01T00:00:00Z","tag":"","visibility":"Hidden"}`

const probeTable = `{"markets":[{"marketCode":"US","currencyCode":"USD"},{"marketCode":"DE","currencyCode":"EUR"},{"marketCode":"JP","currencyCode":"JPY"}],"tiers":[
  {"priceId":"Free","retailPrices":{"US":0,"DE":0,"JP":0}},
  {"priceId":"Tier2","retailPrices":{"US":1.99,"DE":1.99,"JP":200}},
  {"priceId":"Tier3","retailPrices":{"US":3.99,"DE":3.99,"JP":600}},
  {"priceId":"Tier5","retailPrices":{"US":4.99,"DE":4.99,"JP":500}},
  {"priceId":"Tier9","retailPrices":{"US":9.99,"DE":9.99,"JP":900}}]}`

func newSubscriptionFake(t *testing.T) (*subscriptionFake, *subscriptionProbe) {
	t.Helper()
	setMicrosoftEnv(t)
	for _, v := range []*time.Duration{&retryBaseDelay, &microsoftPollInterval} {
		original := *v
		*v = time.Millisecond
		t.Cleanup(func() { *v = original })
	}
	f := &subscriptionFake{t: t, addOnType: "Durable", table: probeTable, published: decodeSubmission(t, probeSubscription)}
	store := newFakeStore(t)
	store.api = f.serve
	f.client = store.client(t, mustLoadMicrosoft(t))
	return f, &subscriptionProbe{client: f.client, AppID: testAppID, AddOnID: testAddOnID, Market: "US"}
}

func (f *subscriptionFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	call := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/"+microsoftAPIPath+"/inappproducts/"+testAddOnID)
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, call)
	}
	if f.intercept != nil && f.intercept(w, r, call) {
		return
	}
	send := func(v any) {
		data, err := json.Marshal(v)
		if err != nil {
			f.t.Error(err)
		}
		writeJSON(w, http.StatusOK, string(data))
	}
	draftPath := "/submissions/" + f.draft.text("id")
	switch {
	case strings.HasSuffix(call, "/priceTiers"):
		if f.noTable || !strings.Contains(call, "/applications/") {
			writeJSON(w, http.StatusNotFound, `{"message":"no such resource"}`)
			return
		}
		writeJSON(w, http.StatusOK, f.table)
	case strings.HasSuffix(call, "/applications/"+testAppID):
		writeJSON(w, http.StatusOK, `{"id":"`+testAppID+`","lastPublishedApplicationSubmission":{"id":"100"}}`)
	case call == "GET ":
		addOn := map[string]any{"id": testAddOnID, "productId": "pro_monthly", "productType": f.addOnType,
			"applications":                        map[string]any{"value": []any{map[string]any{"id": testAppID}}},
			"lastPublishedInAppProductSubmission": map[string]any{"id": f.published.text("id")}}
		if f.draft != nil {
			addOn["pendingInAppProductSubmission"] = map[string]any{"id": f.draft.text("id")}
		}
		send(addOn)
	case call == "GET /submissions/"+f.published.text("id"):
		send(f.published)
	case call == "POST /submissions":
		draft, err := f.published.clone()
		if err != nil {
			f.t.Error(err)
		}
		f.drafts++
		draft["id"], draft["status"] = fmt.Sprintf("115292150460000040%d", f.drafts), microsoftPendingCommit
		draft["fileUploadUrl"] = "https://storage.example/upload.zip?" + testSignature
		f.draft = draft
		send(draft)
	case f.draft == nil:
		writeJSON(w, http.StatusNotFound, `{}`)
	case call == "GET "+draftPath:
		send(f.draft)
	case call == "GET "+draftPath+"/status":
		send(map[string]any{"status": f.draft["status"]})
	case call == "PUT "+draftPath:
		data, _ := io.ReadAll(r.Body)
		next := decodeSubmission(f.t, string(data))
		for _, key := range probeVolatileKeys {
			if _, sent := next[key]; sent {
				f.t.Errorf("the update sends %s", key)
			}
			next[key] = f.draft[key]
		}
		f.draft = next
		send(next)
	case call == "DELETE "+draftPath:
		f.draft = nil
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("unexpected call %s", call)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (p *subscriptionProbe) outcomes() string {
	var out []string
	for _, c := range p.report.Cases {
		out = append(out, c.Outcome)
	}
	return strings.Join(out, " ")
}

func TestSubscriptionProbe(t *testing.T) {
	f, p := newSubscriptionFake(t)
	if err := p.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.outcomes() != "saved saved" || !p.report.PublishedUnchanged || !p.report.NoDraftLeft {
		t.Errorf("report = %+v", p.report)
	}
	// Tier3 costs less in the US and more in Japan, which follows the base price.
	base, market := jsonObject(p.report.Cases[0].Saved), jsonObject(p.report.Cases[1].Saved)
	if base["priceId"] != "Tier2" || jsonObject(base["marketSpecificPricings"])["US"] != nil {
		t.Errorf("base case saved %v", base)
	}
	if own := jsonObject(market["marketSpecificPricings"]); market["priceId"] != "Tier5" || own["US"] != "Tier3" || own["DE"] != "Tier5" {
		t.Errorf("market case saved %v", market)
	}
	for _, call := range f.calls {
		if strings.Contains(call, "commit") {
			t.Errorf("the check sent %s", call)
		}
	}
	if len(f.calls) != 6 || f.draft != nil {
		t.Errorf("calls = %v", f.calls)
	}
	text, err := p.scrubbed()
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{testAppID, testAddOnID, "11529215", "s3cret", "storage.example", "Secret plans", "pro_monthly"} {
		if strings.Contains(text, secret) {
			t.Errorf("the report contains %q:\n%s", secret, text)
		}
	}
	if !strings.Contains(text, `"lifetime": "OneMonth"`) || !strings.Contains(text, "never commits") {
		t.Errorf("report = %s", text)
	}
}

func TestSubscriptionProbeStopsBeforeADraft(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*subscriptionFake, *subscriptionProbe)
		want string
	}{
		"nothing named":       {func(_ *subscriptionFake, p *subscriptionProbe) { p.AddOnID = "" }, "name the test subscription"},
		"another app":         {func(_ *subscriptionFake, p *subscriptionProbe) { p.AppID = "9NOTHERAPP" }, "belongs to app"},
		"a consumable":        {func(f *subscriptionFake, _ *subscriptionProbe) { f.addOnType = "Consumable" }, "not a subscription"},
		"a draft in progress": {func(f *subscriptionFake, _ *subscriptionProbe) { f.draft = microsoftSubmission{"id": "7"} }, "already in progress"},
		"never published":     {func(f *subscriptionFake, _ *subscriptionProbe) { f.published = nil }, "no published version"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSubscriptionFake(t)
			tc.set(f, p)
			if err := p.run(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if len(f.calls) != 0 {
				t.Errorf("calls = %v", f.calls)
			}
		})
	}
}

func TestSubscriptionProbeChoosesPrices(t *testing.T) {
	for name, tc := range map[string]struct {
		set  func(*subscriptionFake, *subscriptionProbe)
		want string
		note string
	}{
		"no table and no tier":          {func(f *subscriptionFake, _ *subscriptionProbe) { f.noTable = true }, "not_tested not_tested", "name one to try"},
		"no table":                      {func(f *subscriptionFake, p *subscriptionProbe) { f.noTable, p.Tier = true, "Tier2" }, "saved saved", "unproven"},
		"a higher tier":                 {func(_ *subscriptionFake, p *subscriptionProbe) { p.Tier = "Tier9" }, "not_tested not_tested", "not lower"},
		"higher in one market":          {func(_ *subscriptionFake, p *subscriptionProbe) { p.Tier = "Tier3" }, "not_tested saved", "not lower"},
		"the same tier":                 {func(_ *subscriptionFake, p *subscriptionProbe) { p.Tier = "Tier5" }, "not_tested not_tested", "not lower"},
		"the same tier without a table": {func(f *subscriptionFake, p *subscriptionProbe) { f.noTable, p.Tier = true, "Tier5" }, "not_tested not_tested", "not lower"},
		"higher in Japan, unknown in the US": {func(f *subscriptionFake, p *subscriptionProbe) {
			f.table, p.Tier = strings.Replace(probeTable, `{"US":3.99,`, `{`, 1), "Tier3"
		}, "not_tested saved", "not lower"},
		"lower in Japan, unknown in the US": {func(f *subscriptionFake, p *subscriptionProbe) {
			f.table, p.Tier = strings.Replace(probeTable, `{"US":1.99,`, `{`, 1), "Tier2"
		}, "saved saved", "unproven"},
		"not sold where it would be tried": {func(f *subscriptionFake, p *subscriptionProbe) {
			jsonObject(f.published["pricing"])["marketSpecificPricings"], p.Tier = map[string]any{"US": "NotAvailable"}, "Tier2"
		}, "saved not_tested", "lower in every"},
		"not sold by default": {func(f *subscriptionFake, p *subscriptionProbe) {
			jsonObject(f.published["pricing"])["priceId"], p.Tier = "NotAvailable", "Tier2"
		}, "not_tested not_tested", "no price to lower"},
		"not sold by default, without a table": {func(f *subscriptionFake, p *subscriptionProbe) {
			f.noTable, jsonObject(f.published["pricing"])["priceId"], p.Tier = true, "NotAvailable", "Tier2"
		}, "not_tested not_tested", "no price to lower"},
		"free, without a table": {func(f *subscriptionFake, p *subscriptionProbe) {
			f.noTable, jsonObject(f.published["pricing"])["priceId"], p.Tier = true, "Free", "Tier2"
		}, "not_tested not_tested", "already free"},
		"not a tier": {func(_ *subscriptionFake, p *subscriptionProbe) { p.Tier = "2.99" }, "not_tested not_tested", "not a price tier"},
		"current pricing": {func(f *subscriptionFake, p *subscriptionProbe) {
			jsonObject(f.published["pricing"])["priceId"], p.Tier = "Base", "Tier2"
		}, "saved not_tested", "unproven"},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSubscriptionFake(t)
			tc.set(f, p)
			if err := p.run(t.Context()); err != nil {
				t.Fatal(err)
			}
			first := p.report.Cases[0]
			if p.outcomes() != tc.want || !strings.Contains(first.Detail+first.Decrease, tc.note) || f.draft != nil {
				t.Errorf("cases = %+v", p.report.Cases)
			}
		})
	}
}

func TestSubscriptionProbeReportsFailures(t *testing.T) {
	answer := func(method string, status int) func(*subscriptionFake) {
		return func(f *subscriptionFake) {
			f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
				if r.Method != method {
					return false
				}
				writeJSON(w, status, `{"code":"InvalidParameterValue","message":"no"}`)
				return true
			}
		}
	}
	// saving changes what the draft holds after each update.
	saving := func(change func(draft microsoftSubmission)) func(*subscriptionFake) {
		return func(f *subscriptionFake) {
			f.intercept = func(_ http.ResponseWriter, r *http.Request, call string) bool {
				if r.Method == http.MethodGet && f.draft != nil && strings.HasSuffix(call, f.draft.text("id")) {
					change(f.draft)
				}
				return false
			}
		}
	}
	for name, tc := range map[string]struct {
		set    func(*subscriptionFake)
		want   string
		drafts int
	}{
		"the update is refused":        {answer("PUT", 400), "refused refused", 2},
		"no permission to create":      {answer("POST", 403), "auth_error auth_error", 0},
		"no permission to update":      {answer("PUT", 401), "auth_error auth_error", 2},
		"the update fails":             {answer("PUT", 500), "failed failed", 2},
		"the price is not saved":       {saving(func(d microsoftSubmission) { jsonObject(d["pricing"])["priceId"] = "Free" }), "not_saved_as_sent not_saved_as_sent", 2},
		"an unknown field is not kept": {saving(func(d microsoftSubmission) { delete(d, "futureField") }), "saved_with_changes saved_with_changes", 2},
	} {
		t.Run(name, func(t *testing.T) {
			f, p := newSubscriptionFake(t)
			tc.set(f)
			if err := p.run(t.Context()); err != nil {
				t.Fatal(err)
			}
			if p.outcomes() != tc.want || f.drafts != tc.drafts || f.draft != nil || !p.report.NoDraftLeft {
				t.Errorf("drafts = %d, cases = %+v", f.drafts, p.report.Cases)
			}
			if name == "an unknown field is not kept" && !slices.Equal(p.report.Cases[0].Changed, []string{"futureField"}) {
				t.Errorf("changed = %v", p.report.Cases[0].Changed)
			}
		})
	}
}

func TestSubscriptionProbeCleansUp(t *testing.T) {
	t.Run("after the caller gave up", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		ctx, cancel := context.WithCancel(t.Context())
		f.intercept = func(_ http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method == http.MethodPut {
				cancel()
			}
			return false
		}
		if err := p.run(ctx); err == nil || f.draft != nil || f.drafts != 1 {
			t.Errorf("error = %v, drafts = %d, left = %v", err, f.drafts, f.draft)
		}
	})
	t.Run("after the caller gave up while the draft was created", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		ctx, cancel := context.WithCancel(t.Context())
		f.intercept = func(_ http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method == http.MethodPost {
				cancel()
				// Long enough for a request that follows ctx to break off.
				time.Sleep(50 * time.Millisecond)
			}
			return false
		}
		err := p.run(ctx)
		if !errors.Is(err, context.Canceled) || f.draft != nil || len(f.calls) != 2 || !strings.HasPrefix(f.calls[1], "DELETE") {
			t.Errorf("error = %v, calls = %v, left = %v", err, f.calls, f.draft)
		}
		if first := p.report.Cases[0]; first.Outcome != "not_tested" || first.Cleanup != "the draft was deleted" {
			t.Errorf("case = %+v", first)
		}
	})
	t.Run("a draft that stays stops the check", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method != http.MethodDelete {
				return false
			}
			writeJSON(w, http.StatusInternalServerError, `{"message":"try later"}`)
			return true
		}
		err := p.run(t.Context())
		if err == nil || !strings.Contains(err.Error(), "delete the draft in Partner Center") || f.drafts != 1 {
			t.Errorf("error = %v, drafts = %d", err, f.drafts)
		}
		if !strings.HasPrefix(p.report.Cases[0].Cleanup, "failed") {
			t.Errorf("cleanup = %q", p.report.Cases[0].Cleanup)
		}
	})
	t.Run("a draft that stays although its deletion succeeded", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method != http.MethodDelete {
				return false
			}
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		if err := p.run(t.Context()); err == nil || !strings.Contains(err.Error(), "still names it") || f.drafts != 1 {
			t.Errorf("error = %v, drafts = %d", err, f.drafts)
		}
	})
	t.Run("a draft that was sent off is left alone", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		f.intercept = func(_ http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method == http.MethodPut {
				f.draft["status"] = microsoftCommitStarted
			}
			return false
		}
		err := p.run(t.Context())
		if err == nil || !strings.Contains(err.Error(), "is now CommitStarted") || strings.Contains(err.Error(), "nothing") || slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "DELETE") }) {
			t.Errorf("error = %v, calls = %v", err, f.calls)
		}
	})
	t.Run("a draft whose creation got lost is not touched", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method != http.MethodPost {
				return false
			}
			f.draft = microsoftSubmission{"id": "9", "status": microsoftPendingCommit}
			writeJSON(w, http.StatusGatewayTimeout, `{}`)
			return true
		}
		if err := p.run(t.Context()); err == nil || !strings.Contains(err.Error(), "may exist") || len(f.calls) != 1 {
			t.Errorf("error = %v, calls = %v", err, f.calls)
		}
	})
	t.Run("a changed published version is reported", func(t *testing.T) {
		f, p := newSubscriptionFake(t)
		f.intercept = func(_ http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method == http.MethodDelete && f.drafts == 2 {
				f.published["visibility"] = "Public"
			}
			return false
		}
		if err := p.run(t.Context()); err == nil || p.report.PublishedUnchanged {
			t.Errorf("error = %v, report = %+v", err, p.report)
		}
	})
}

// Writes ignore some of these fields when they compare submissions. Here each one
// is evidence.
func TestSubscriptionProbeComparesEveryField(t *testing.T) {
	const before = `{"id":"1","status":"Published","pricing":{"priceId":"Tier5","sales":[],"isAdvancedPricingModel":true},"keywords":["a","b"],"listings":{"en":{"icon":{"id":"7"}}},"n":1.50}`
	for after, want := range map[string]string{
		`{"id":"2","status":"PendingCommit","pricing":{"priceId":"Tier5","sales":[],"isAdvancedPricingModel":true},"keywords":["a","b"],"listings":{"en":{"icon":{"id":"7"}}},"n":1.5}`: "",
		`{"pricing":{"priceId":"Tier5","isAdvancedPricingModel":false},"keywords":["a"],"listings":{"en":{"icon":{}}},"n":2,"new":null}`:                                                "keywords listings.en.icon.id n new pricing.isAdvancedPricingModel pricing.sales",
		`{"pricing":{"priceId":"Tier2","sales":[],"isAdvancedPricingModel":true},"keywords":["b","a"],"listings":{},"n":1.5}`:                                                           "keywords[0] keywords[1] listings.en pricing.priceId",
		`{"pricing":{"priceId":"Tier5","sales":[],"isAdvancedPricingModel":true},"keywords":["a","b","c"],"listings":{"en":{"icon":{"id":"7"}}},"n":1.5}`:                               "keywords",
	} {
		if got := strings.Join(probeDifferences(decodeSubmission(t, before), decodeSubmission(t, after)), " "); got != want {
			t.Errorf("differences = %q, want %q", got, want)
		}
	}
}

func TestSubscriptionProbeReportsAnInexactCopy(t *testing.T) {
	f, p := newSubscriptionFake(t)
	f.intercept = func(_ http.ResponseWriter, r *http.Request, call string) bool {
		if r.Method == http.MethodGet && f.draft == nil && strings.HasSuffix(call, f.published.text("id")) {
			f.published["tag"] = "pro"
		} else if r.Method == http.MethodPost {
			f.published["tag"] = "other"
		}
		return false
	}
	if err := p.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if first := p.report.Cases[0]; first.Outcome != "saved" || !slices.Equal(first.CopyDiffers, []string{"tag"}) {
		t.Errorf("case = %+v", first)
	}
}

func TestSubscriptionProbeNeedsTheSamePrice(t *testing.T) {
	f, p := newSubscriptionFake(t)
	f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
		if r.Method == http.MethodPost {
			f.draft = microsoftSubmission{"id": "400", "status": microsoftPendingCommit, "pricing": map[string]any{"priceId": "Tier9"}}
			writeJSON(w, http.StatusOK, `{"id":"400","status":"PendingCommit","pricing":{"priceId":"Tier9"}}`)
			return true
		}
		return false
	}
	if err := p.run(t.Context()); err != nil {
		t.Fatal(err)
	}
	if p.outcomes() != "failed failed" || f.draft != nil || slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "PUT") }) {
		t.Errorf("calls = %v, cases = %+v", f.calls, p.report.Cases)
	}
}

func TestSubscriptionProbeScrubsItsReport(t *testing.T) {
	p := &subscriptionProbe{AppID: testAppID, AddOnID: testAddOnID}
	p.report.Cases = []probeCase{{Detail: "get https://api.example/v1.0/my/inappproducts/x?sig=s3cret: submission 1152921504600000400 of " +
		strings.ToLower(testAddOnID) + " in " + testAppID + " [correlation ID 6f1c-aa]"}}
	text, err := p.scrubbed()
	if err != nil {
		t.Fatal(err)
	}
	if want := `"detail": "get <address> submission <submission> of <subscription> in <app>"`; !strings.Contains(strings.NewReplacer(`\u003c`, "<", `\u003e`, ">").Replace(text), want) {
		t.Errorf("report = %s", text)
	}
}

func TestProbeGuard(t *testing.T) {
	g := &probeGuard{addOn: "A", owned: map[string]bool{"1": true}}
	g.next = roundTripFunc(func(*http.Request) (*http.Response, error) { return &http.Response{StatusCode: 200}, nil })
	for call, want := range map[string]bool{
		"GET applications/X":                        true,
		"POST inappproducts/A/submissions":          true,
		"PUT inappproducts/A/submissions/1":         true,
		"DELETE inappproducts/A/submissions/1":      true,
		"POST inappproducts/A/submissions/1/commit": false,
		"PUT inappproducts/A/submissions/2":         false,
		"DELETE inappproducts/A/submissions/2":      false,
		"DELETE inappproducts/A":                    false,
		"POST inappproducts/B/submissions":          false,
		"POST applications/A/submissions":           false,
		"POST inappproducts":                        false,
	} {
		method, path, _ := strings.Cut(call, " ")
		req, err := http.NewRequestWithContext(t.Context(), method, "https://api.example/"+microsoftAPIPath+"/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := g.RoundTrip(req)
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if (err == nil) != want {
			t.Errorf("%s: %v", call, err)
		}
	}
}
