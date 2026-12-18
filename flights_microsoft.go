package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// A package flight gives people in chosen groups other packages of a packaged
// app. It has submissions of its own, which go through the same steps as the
// app's but hold little more than packages.

// microsoftScope says whose submissions are meant: an app's own, or those of one
// of its flights or add-ons.
type microsoftScope struct {
	// AppID is empty for an add-on until getProduct looked up whose it is.
	AppID    string `json:"app_id"`
	FlightID string `json:"flight_id,omitempty"`
	AddOnID  string `json:"addon_id,omitempty"`
}

// microsoftFlightID is the optional flight ID in the arguments of a tool. Leaving
// it out means the app itself. An empty or null one is refused: it comes from a
// lookup that failed or a variable that is not set, and taking it for the app
// would turn an update for a few testers into one for every customer.
//
// Its schema is that of a plain string, which does not allow null either.
type microsoftFlightID string

// Set, String and Type make it a flag.
func (id *microsoftFlightID) Set(value string) error {
	if value = strings.TrimSpace(value); value == "" {
		return errors.New("the flight ID is empty — pass the ID of a flight, or leave it out to act on the app itself")
	}
	*id = microsoftFlightID(value)
	return nil
}

func (id *microsoftFlightID) String() string { return string(*id) }
func (id *microsoftFlightID) Type() string   { return "string" }

func (id *microsoftFlightID) UnmarshalJSON(data []byte) error {
	// null leaves value empty.
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	return id.Set(value)
}

// resolveMicrosoftScope validates the IDs, which become part of a URL path.
func resolveMicrosoftScope(appID string, flightID microsoftFlightID) (microsoftScope, error) {
	appID, err := resolveMicrosoftAppID(appID)
	if err != nil {
		return microsoftScope{}, err
	}
	if flightID != "" && !guidPattern.MatchString(string(flightID)) {
		return microsoftScope{}, fmt.Errorf("%q is not a flight ID — `rollout microsoft flights --app %s` lists them", string(flightID), appID)
	}
	return microsoftScope{AppID: appID, FlightID: string(flightID)}, nil
}

func (s microsoftScope) path() string {
	if s.AddOnID != "" {
		return "inappproducts/" + s.AddOnID
	}
	if s.FlightID != "" {
		return "applications/" + s.AppID + "/flights/" + s.FlightID
	}
	return "applications/" + s.AppID
}

func (s microsoftScope) submissionPath(submissionID string) string {
	return s.path() + "/submissions/" + submissionID
}

// flags are what a command takes to act on the same submissions.
func (s microsoftScope) flags() string {
	if s.AddOnID != "" {
		return "--addon " + s.AddOnID
	}
	if s.FlightID != "" {
		return "--app " + s.AppID + " --flight " + s.FlightID
	}
	return "--app " + s.AppID
}

// noun, everybody and people name the scope and its audience in messages.
func (s microsoftScope) noun() string {
	if s.AddOnID != "" {
		return "add-on"
	}
	if s.FlightID != "" {
		return "flight"
	}
	return "app"
}

func (s microsoftScope) everybody() string {
	if s.FlightID != "" {
		return "EVERYBODY in the flight"
	}
	return "EVERY customer"
}

func (s microsoftScope) people() string {
	if s.FlightID != "" {
		return "the people in the flight who have the app"
	}
	return "the customers who have the app"
}

// microsoftFlightPackagesKey is where a flight submission keeps its packages.
// Everything else about them is as in an app submission, so a flight submission
// is held in memory with its packages under microsoftPackagesKey.
const microsoftFlightPackagesKey = "flightPackages"

// microsoftFlightKeys are the fields that an update of a flight submission
// sends, by their name in memory.
var microsoftFlightKeys = []string{
	microsoftPackagesKey, "packageDeliveryOptions", "targetPublishMode", "targetPublishDate", "notesForCertification",
}

// updateBody picks what an update sends.
func (s microsoftScope) updateBody(sub microsoftSubmission) microsoftSubmission {
	keys := microsoftSettableKeys
	if s.FlightID != "" {
		keys = microsoftFlightKeys
	}
	body := microsoftSubmission{}
	for _, key := range keys {
		if value, ok := sub[key]; ok {
			body[key] = value
		}
	}
	return body
}

// wire gives an update body the field names of the request.
func (s microsoftScope) wire(body microsoftSubmission) microsoftSubmission {
	if s.FlightID == "" {
		return body
	}
	out := maps.Clone(body)
	out[microsoftFlightPackagesKey] = out[microsoftPackagesKey]
	delete(out, microsoftPackagesKey)
	return out
}

// microsoftFlight is one package flight.
type microsoftFlight struct {
	ID   string `json:"flightId"`
	Name string `json:"friendlyName"`
	// GroupIDs are the known user groups that get the packages.
	GroupIDs []string `json:"groupIds"`
	// RankHigherThan is the flight ranked right below. The documentation shows
	// both a name and an ID here.
	RankHigherThan string                  `json:"rankHigherThan"`
	LastPublished  *microsoftSubmissionRef `json:"lastPublishedFlightSubmission"`
	Pending        *microsoftSubmissionRef `json:"pendingFlightSubmission"`
}

func (f microsoftFlight) label() string { return fmt.Sprintf("%q (%s)", f.Name, f.ID) }

func (f microsoftFlight) sortedGroups() []string {
	return slices.Sorted(slices.Values(f.GroupIDs))
}

func (f microsoftFlight) groups() string {
	if len(f.GroupIDs) == 0 {
		return "no group"
	}
	return "group " + strings.Join(f.GroupIDs, ", ")
}

// microsoftProduct is an app, or one flight or add-on of it, with its
// submissions.
type microsoftProduct struct {
	microsoftScope
	// app is not loaded for an add-on.
	app    microsoftApplication
	flight microsoftFlight
	addOn  microsoftAddOn
	// flights are all flights of the app, when loadAudience was called.
	flights []microsoftFlight
}

// loadAudience reads what decides who gets the packages of a flight: the groups
// and ranks of all the app's flights, because the highest one wins. A preview
// keeps them, and a confirmation compares them.
func (c *MicrosoftClient) loadAudience(ctx context.Context, product *microsoftProduct) error {
	if product.FlightID == "" {
		return nil
	}
	flights, err := c.allFlights(ctx, product.AppID)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(flights, func(f microsoftFlight) bool { return strings.EqualFold(f.ID, product.FlightID) })
	if at < 0 {
		return fmt.Errorf("flight %s is missing from the app's list of flights — try again in a few minutes", product.FlightID)
	}
	product.flights, product.flight.GroupIDs = flights, flights[at].GroupIDs
	return nil
}

// checkAudience compares the audience with the one that a preview named.
func (p microsoftProduct) checkAudience(previewed []microsoftFlight) error {
	if !sameFlights(p.flights, previewed) {
		return errors.New("the groups or ranks of the app's flights changed since the preview, and with them who gets these packages")
	}
	return nil
}

// audience describes the people in a flight.
func (p microsoftProduct) audience() string {
	return fmt.Sprintf("the people in %s who are in no higher-ranked flight", p.flight.groups())
}

func (p microsoftProduct) publishedID() string {
	if p.AddOnID != "" {
		return p.addOn.LastPublished.id()
	}
	if p.FlightID != "" {
		return p.flight.LastPublished.id()
	}
	return p.app.LastPublished.id()
}

func (p microsoftProduct) pendingID() string {
	if p.AddOnID != "" {
		return p.addOn.Pending.id()
	}
	if p.FlightID != "" {
		return p.flight.Pending.id()
	}
	return p.app.Pending.id()
}

func (p microsoftProduct) name() string {
	if p.FlightID != "" {
		return fmt.Sprintf("the flight %q of %s", p.flight.Name, p.app.PrimaryName)
	}
	return p.app.PrimaryName
}

// MicrosoftFlightRef names the flight that a result is about. It is empty for
// the app's own submissions.
type MicrosoftFlightRef struct {
	FlightID   string `json:"flight_id,omitempty"`
	FlightName string `json:"flight_name,omitempty"`
}

func (p microsoftProduct) flightRef() MicrosoftFlightRef {
	return MicrosoftFlightRef{FlightID: p.FlightID, FlightName: p.flight.Name}
}

func (c *MicrosoftClient) getProduct(ctx context.Context, scope microsoftScope) (microsoftProduct, error) {
	out := microsoftProduct{microsoftScope: scope}
	var err error
	if scope.AddOnID != "" {
		if out.addOn, err = c.getAddOn(ctx, scope.AddOnID); err == nil {
			out.AppID = out.addOn.appID()
		}
		return out, err
	}
	if out.app, err = c.getApplication(ctx, scope.AppID); err != nil || scope.FlightID == "" {
		return out, err
	}
	out.flight, err = c.getFlight(ctx, scope)
	return out, err
}

func (c *MicrosoftClient) getFlight(ctx context.Context, scope microsoftScope) (microsoftFlight, error) {
	var flight microsoftFlight
	err := c.do(ctx, http.MethodGet, scope.path(), nil, nil, &flight)
	if isMicrosoftNotFound(err) {
		return flight, fmt.Errorf("app %s has no flight %s — `rollout microsoft flights --app %s` lists them: %w", scope.AppID, scope.FlightID, scope.AppID, err)
	}
	return flight, err
}

// listFlights returns every flight of an app.
func (c *MicrosoftClient) listFlights(ctx context.Context, appID string) (flights []microsoftFlight, truncated bool, err error) {
	truncated, err = eachMicrosoftPage(ctx, c, "applications/"+appID+"/listflights", func(flight microsoftFlight) {
		flights = append(flights, flight)
	})
	if isMicrosoftNotFound(err) && len(flights) == 0 {
		// As for apps, 404 is how the API says that there are none. The caller
		// has read the app before.
		err = nil
	}
	return flights, truncated, err
}

// microsoftPage is one page of a list.
type microsoftPage[T any] struct {
	NextLink   string `json:"@nextLink"`
	Value      []T    `json:"value"`
	TotalCount int    `json:"totalCount"`
}

// eachMicrosoftPage walks a list page by page.
func eachMicrosoftPage[T any](ctx context.Context, c *MicrosoftClient, path string, add func(T)) (truncated bool, err error) {
	return eachPage(func(token string) (string, bool, error) {
		var query url.Values
		if token != "" {
			var err error
			if query, err = url.ParseQuery(token); err != nil {
				return "", false, fmt.Errorf("unreadable next-page link: %w", err)
			}
		}
		var page microsoftPage[T]
		if err := c.do(ctx, http.MethodGet, path, query, nil, &page); err != nil {
			return "", false, err
		}
		for _, item := range page.Value {
			add(item)
		}
		if page.NextLink == "" {
			return "", false, nil
		}
		// Only the link's query is used. The request always goes to the
		// configured endpoint, whatever address the response names.
		next, err := url.Parse(page.NextLink)
		if err != nil {
			return "", false, fmt.Errorf("unreadable next-page link: %w", err)
		}
		if next.RawQuery == "" || next.RawQuery == token {
			return "", false, fmt.Errorf("the next-page link %q does not lead to another page", page.NextLink)
		}
		return next.RawQuery, true, nil
	})
}
