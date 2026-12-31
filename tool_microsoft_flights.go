package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// The package flights of a packaged app: listing, creating and deleting them.
// What a flight holds is changed with the packages and rollout tools.

// dispatchMicrosoftFlight is the route for creating and deleting flights.
const dispatchMicrosoftFlight = "flight"

// MicrosoftFlightsArgs lists the flights of an app.
type MicrosoftFlightsArgs struct {
	AppID string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
}

// MicrosoftFlightInfo is one package flight.
type MicrosoftFlightInfo struct {
	FlightID string   `json:"flight_id"`
	Name     string   `json:"name"`
	GroupIDs []string `json:"group_ids" jsonschema:"the known user groups of Partner Center that get its packages"`
	// RankHigherThan is the flight right below this one. People in several
	// groups get the packages of the highest flight.
	RankHigherThan        string `json:"rank_higher_than,omitempty" jsonschema:"the name of the flight ranked right below"`
	PublishedSubmissionID string `json:"published_submission_id,omitempty"`
	PendingSubmissionID   string `json:"pending_submission_id,omitempty"`
}

// MicrosoftFlightsResult lists the flights of an app.
type MicrosoftFlightsResult struct {
	AppID   string                `json:"app_id"`
	Name    string                `json:"name"`
	Flights []MicrosoftFlightInfo `json:"flights"`
	// Message says why the list is empty or incomplete.
	Message string `json:"message,omitempty"`
}

func (r MicrosoftFlightsResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Flights), []string{"flight_id", "name", "group_ids", "rank_higher_than", "published_submission_id", "pending_submission_id"}
}

func (r MicrosoftFlightsResult) completeness() string { return r.Message }

func runMicrosoftFlights(ctx context.Context, c *MicrosoftClient, args MicrosoftFlightsArgs) (MicrosoftFlightsResult, error) {
	const tool = "flights"
	appID, err := resolveMicrosoftAppID(args.AppID)
	if err != nil {
		return MicrosoftFlightsResult{}, err
	}
	app, err := c.getApplication(ctx, appID)
	if err != nil {
		return MicrosoftFlightsResult{}, toolError(tool, err)
	}
	flights, truncated, err := c.listFlights(ctx, appID)
	if err != nil {
		return MicrosoftFlightsResult{}, toolError(tool, err)
	}
	out := MicrosoftFlightsResult{AppID: appID, Name: app.PrimaryName, Flights: []MicrosoftFlightInfo{}}
	for _, flight := range flights {
		below := flight.RankHigherThan
		for _, other := range flights {
			if other.ID == below {
				below = other.Name
			}
		}
		out.Flights = append(out.Flights, MicrosoftFlightInfo{
			FlightID: flight.ID, Name: flight.Name, GroupIDs: append([]string{}, flight.GroupIDs...), RankHigherThan: below,
			PublishedSubmissionID: flight.LastPublished.id(), PendingSubmissionID: flight.Pending.id(),
		})
	}
	switch {
	case truncated:
		out.Message = fmt.Sprintf("only the first %d flights are listed", len(out.Flights))
	case len(out.Flights) == 0:
		out.Message = "this app has no package flights"
	}
	return out, nil
}

// microsoftFlightPayload is a staged change to the list of flights.
type microsoftFlightPayload struct {
	microsoftAccount
	// microsoftScope names the flight to delete, or just the app.
	microsoftScope
	// Create holds the fields of the new flight.
	Create *microsoftNewFlight `json:"create,omitempty"`
	// Before holds the flights that the preview described: the one to delete,
	// or all that a new one is ranked among.
	Before []microsoftFlight `json:"before"`
}

// microsoftNewFlight is the body of a request for a new flight.
type microsoftNewFlight struct {
	Name     string   `json:"friendlyName"`
	GroupIDs []string `json:"groupIds"`
	// RankHigherThan is left out to rank the flight highest.
	RankHigherThan string `json:"rankHigherThan,omitempty"`
}

// MicrosoftCreateFlightArgs creates a package flight.
type MicrosoftCreateFlightArgs struct {
	AppID     string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Name      string   `json:"name" jsonschema:"a name for the flight, which customers do not see"`
	GroupIDs  []string `json:"group_ids" jsonschema:"the IDs of the known user groups in Partner Center who get its packages"`
	RankAbove string   `json:"rank_above,omitempty" jsonschema:"the name or ID of the flight to rank right above; omit to rank highest"`
	Confirm   string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftCreateFlight(ctx context.Context, c *MicrosoftClient, args MicrosoftCreateFlightArgs) (WriteResult, error) {
	const tool = "create_flight"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, err := resolveMicrosoftAppID(args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	create := &microsoftNewFlight{Name: strings.TrimSpace(args.Name)}
	if create.Name == "" {
		return WriteResult{}, errors.New("a flight needs a name — pass --name")
	}
	for _, group := range args.GroupIDs {
		if group = strings.TrimSpace(group); group == "" {
			return WriteResult{}, errors.New("a group ID is empty")
		}
		if !slices.Contains(create.GroupIDs, group) {
			create.GroupIDs = append(create.GroupIDs, group)
		}
	}
	if len(create.GroupIDs) == 0 {
		return WriteResult{}, errors.New("a flight needs at least one group — pass --group with the ID of a known user group in Partner Center; the API cannot add one later")
	}

	app, err := c.getApplication(ctx, appID)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if app.LastPublished.id() == "" {
		return WriteResult{}, toolError(tool, errors.New("this app has no published version, which a flight needs — complete its first submission in Partner Center"))
	}
	flights, err := c.allFlights(ctx, appID)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if slices.ContainsFunc(flights, func(f microsoftFlight) bool { return strings.EqualFold(f.Name, create.Name) }) {
		return WriteResult{}, fmt.Errorf("the app already has a flight named %q — choose another name", create.Name)
	}
	rank := "the only flight"
	if len(flights) > 0 {
		rank = "above every other flight"
	}
	if above := strings.TrimSpace(args.RankAbove); above != "" {
		below, err := findFlight(flights, above)
		if err != nil {
			return WriteResult{}, err
		}
		create.RankHigherThan, rank = below.Name, "right above "+below.label()
	}

	summary := fmt.Sprintf("Create the package flight %q of %s.\n  Groups: %s\n  Rank: %s. People in several flights get the packages of the highest one.\n  It holds no packages yet, so nobody gets anything new.\n  The API cannot change its name, groups or rank later.",
		create.Name, app.PrimaryName, strings.Join(create.GroupIDs, ", "), rank)
	return c.stageFlight(tool, summary, "Confirming creates the flight at once.", false, microsoftFlightPayload{
		microsoftAccount: c.account(), microsoftScope: microsoftScope{AppID: appID}, Create: create, Before: flights,
	})
}

// findFlight finds a flight by its ID or name.
func findFlight(flights []microsoftFlight, wanted string) (microsoftFlight, error) {
	var found []microsoftFlight
	for _, flight := range flights {
		if strings.EqualFold(flight.ID, wanted) || flight.Name == wanted {
			found = append(found, flight)
		}
	}
	switch len(found) {
	case 1:
		// The API takes the name, so it has to be the only one of its kind.
		if slices.ContainsFunc(flights, func(f microsoftFlight) bool { return f.ID != found[0].ID && f.Name == found[0].Name }) {
			return microsoftFlight{}, fmt.Errorf("two flights are named %q, and the API ranks by name — create this flight in Partner Center", found[0].Name)
		}
		return found[0], nil
	case 0:
		return microsoftFlight{}, fmt.Errorf("the app has no flight %q", wanted)
	}
	return microsoftFlight{}, fmt.Errorf("two flights are named %q, and the API ranks by name — create this flight in Partner Center", wanted)
}

// allFlights is listFlights for a write, which needs to know about every flight.
func (c *MicrosoftClient) allFlights(ctx context.Context, appID string) ([]microsoftFlight, error) {
	flights, truncated, err := c.listFlights(ctx, appID)
	if err == nil && truncated {
		err = errors.New("the app has more flights than can be listed")
	}
	if err != nil {
		return nil, fmt.Errorf("list the flights: %w", err)
	}
	return flights, nil
}

// MicrosoftDeleteFlightArgs deletes a package flight.
type MicrosoftDeleteFlightArgs struct {
	AppID    string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	FlightID string `json:"flight_id" jsonschema:"the ID of the flight, as the flights tool lists it"`
	Confirm  string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftDeleteFlight(ctx context.Context, c *MicrosoftClient, args MicrosoftDeleteFlightArgs) (WriteResult, error) {
	const tool = "delete_flight"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	flightID := microsoftFlightID(strings.TrimSpace(args.FlightID))
	if flightID == "" {
		return WriteResult{}, errors.New("a flight ID is required — pass --flight with one that `rollout microsoft flights` lists")
	}
	scope, err := resolveMicrosoftScope(args.AppID, flightID)
	if err != nil {
		return WriteResult{}, err
	}
	product, err := c.getProduct(ctx, scope)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	if id := product.pendingID(); id != "" {
		return WriteResult{}, toolError(tool, fmt.Errorf("submission %s of this flight is in progress — wait for it to finish, or delete it in Partner Center first", id))
	}
	effect := "It was never published, so nobody has its packages."
	if product.publishedID() != "" {
		effect = "People who have its packages KEEP them until the app, or another flight they are in, offers a higher version."
	}
	summary := fmt.Sprintf("Delete %s (%s), for %s.\n  %s\n  This cannot be undone.", product.name(), scope.FlightID, product.flight.groups(), effect)
	return c.stageFlight(tool, summary, "Confirming deletes the flight at once.", product.publishedID() != "", microsoftFlightPayload{
		microsoftAccount: c.account(), microsoftScope: scope, Before: []microsoftFlight{product.flight},
	})
}

func (c *MicrosoftClient) stageFlight(tool, summary, note string, double bool, payload microsoftFlightPayload) (WriteResult, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return WriteResult{}, fmt.Errorf("encode the staged %s payload: %w", tool, err)
	}
	p, err := stageWrite(pendingWrite{
		Platform: microsoftPlatformName, Tool: tool, PackageName: payload.AppID, Dispatch: dispatchMicrosoftFlight,
		Summary: summary, Payload: data, ApplyNote: note, RequiresDouble: double, ScopedDelete: true,
	})
	if err != nil {
		return WriteResult{}, err
	}
	return previewResult(p), nil
}

// applyFlight creates or deletes a flight.
func (c *MicrosoftClient) applyFlight(ctx context.Context, payload microsoftFlightPayload) (*applyOutcome, error) {
	if err := c.checkAccount(payload.microsoftAccount); err != nil {
		return nil, err
	}
	if payload.Create == nil {
		return c.deleteFlight(ctx, payload)
	}
	return c.createFlight(ctx, payload)
}

// sameFlights compares the name, groups and rank of flights. The order of a list
// means nothing.
func sameFlights(a, b []microsoftFlight) bool {
	digest := func(flights []microsoftFlight) string {
		lines := make([]string, 0, len(flights))
		for _, f := range flights {
			lines = append(lines, fmt.Sprintf("%q", append([]string{f.ID, f.Name, f.RankHigherThan}, f.sortedGroups()...)))
		}
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	}
	return digest(a) == digest(b)
}

func (c *MicrosoftClient) createFlight(ctx context.Context, payload microsoftFlightPayload) (*applyOutcome, error) {
	now, err := c.allFlights(ctx, payload.AppID)
	if err != nil {
		return nil, err
	}
	if !sameFlights(now, payload.Before) {
		return nil, errors.New("the app's flights changed since the preview" + microsoftStale)
	}
	var flight microsoftFlight
	err = c.do(ctx, http.MethodPost, "applications/"+payload.AppID+"/flights", nil, payload.Create, &flight)
	if err != nil && !ambiguousMicrosoftError(err) {
		return nil, fmt.Errorf("create the flight: %w — nothing was changed", err)
	}
	if flight.ID == "" {
		// The answer got lost, or does not say which flight it is.
		if flight = c.findNewFlight(context.WithoutCancel(ctx), payload); flight.ID == "" {
			if err == nil {
				err = errors.New("the answer names no flight")
			}
			return nil, fmt.Errorf("whether the flight was created is unknown: %w — see `rollout microsoft flights %s` before you try again", err, payload.flags())
		}
	}
	outcome := &applyOutcome{EditID: flight.ID}
	created := microsoftScope{AppID: payload.AppID, FlightID: flight.ID}
	want := slices.Sorted(slices.Values(payload.Create.GroupIDs))
	if len(flight.GroupIDs) > 0 && !slices.Equal(flight.sortedGroups(), want) {
		return outcome, fmt.Errorf("flight %s was created, but for %s instead of group %s — correct it in Partner Center, or delete it with `rollout microsoft flights delete %s`",
			flight.label(), flight.groups(), strings.Join(want, ", "), created.flags())
	}
	outcome.Detail = fmt.Sprintf("The flight was created. Give it packages with `rollout microsoft packages upload %s`.", created.flags())
	return outcome, nil
}

// findNewFlight looks for the flight that a request may have created.
func (c *MicrosoftClient) findNewFlight(ctx context.Context, payload microsoftFlightPayload) microsoftFlight {
	ctx, cancel := context.WithTimeout(ctx, microsoftSettleTimeout)
	defer cancel()
	for range microsoftPollAttempts {
		if !sleepFor(ctx, microsoftPollInterval) {
			break
		}
		// The preview made sure that no other flight has this name.
		flights, _, err := c.listFlights(ctx, payload.AppID)
		at := slices.IndexFunc(flights, func(f microsoftFlight) bool { return f.Name == payload.Create.Name })
		if err == nil && at >= 0 {
			return flights[at]
		}
	}
	return microsoftFlight{}
}

func (c *MicrosoftClient) deleteFlight(ctx context.Context, payload microsoftFlightPayload) (*applyOutcome, error) {
	now, err := c.getFlight(ctx, payload.microsoftScope)
	if err != nil {
		return nil, err
	}
	before := payload.Before[0]
	if !sameFlights([]microsoftFlight{now}, payload.Before) || now.LastPublished.id() != before.LastPublished.id() || now.Pending.id() != before.Pending.id() {
		return nil, errors.New("the flight changed since the preview" + microsoftStale)
	}
	outcome := &applyOutcome{EditID: payload.FlightID, Detail: "The flight was deleted. Partner Center can take up to 30 minutes to finish."}
	err = c.do(ctx, http.MethodDelete, payload.path(), nil, nil, nil)
	switch {
	case err == nil || ambiguousMicrosoftError(err) && c.flightIsGone(context.WithoutCancel(ctx), payload.microsoftScope):
		return outcome, nil
	case ambiguousMicrosoftError(err):
		return outcome, fmt.Errorf("the answer was lost, and the flight is still there: %w — deleting can take up to 30 minutes, so see `rollout microsoft flights --app %s` before you try again", err, payload.AppID)
	}
	return outcome, fmt.Errorf("delete the flight: %w — nothing was changed", err)
}

// flightIsGone watches for a flight to disappear.
func (c *MicrosoftClient) flightIsGone(ctx context.Context, scope microsoftScope) bool {
	ctx, cancel := context.WithTimeout(ctx, microsoftSettleTimeout)
	defer cancel()
	for range microsoftPollAttempts {
		if !sleepFor(ctx, microsoftPollInterval) {
			break
		}
		if _, err := c.getFlight(ctx, scope); isMicrosoftNotFound(err) {
			return true
		}
	}
	return false
}

// --- CLI front-end ---

var (
	microsoftFlightsArgs      MicrosoftFlightsArgs
	microsoftFlightsFormat    string
	microsoftCreateFlightArgs MicrosoftCreateFlightArgs
	microsoftDeleteFlightArgs MicrosoftDeleteFlightArgs
)

var microsoftFlightsCmd = &cobra.Command{
	Use:         "flights",
	Short:       "List the package flights, which give groups of people other packages",
	Annotations: mcpTool("flights"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftFlightsArgs, microsoftFlightsFormat, runMicrosoftFlights)
	},
}

var microsoftCreateFlightCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a package flight (previews first; --confirm to apply)",
	Long: `Preview a new package flight for one or more known user groups.

Create the groups in Partner Center and copy their IDs from there: the API can
neither list nor change them. The flight holds nothing until you give it packages
with ` + "`rollout microsoft packages upload --flight`" + `.`,
	Example:     `  rollout microsoft flights create --app 9NBLGGH4R315 --name Beta --group 1152921504606962205`,
	Annotations: mcpTool("create_flight"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftCreateFlightArgs, runMicrosoftCreateFlight)
	},
}

var microsoftDeleteFlightCmd = &cobra.Command{
	Use:         "delete",
	Short:       "Delete a package flight (previews first; --confirm to apply)",
	Example:     "  rollout microsoft flights delete --app 9NBLGGH4R315 --flight 43e448df-97c9-4a43-a0bc-2a445e736bcd",
	Annotations: mcpTool("delete_flight"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftDeleteFlightArgs, runMicrosoftDeleteFlight)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftFlightsCmd, &microsoftFlightsArgs.AppID)
	addFormatFlag(microsoftFlightsCmd, &microsoftFlightsFormat)

	create := &microsoftCreateFlightArgs
	addMicrosoftAppFlag(microsoftCreateFlightCmd, &create.AppID)
	microsoftCreateFlightCmd.Flags().StringVar(&create.Name, "name", "", "name of the flight")
	microsoftCreateFlightCmd.Flags().StringSliceVar(&create.GroupIDs, "group", nil, "ID of a known user group; repeat for several")
	microsoftCreateFlightCmd.Flags().StringVar(&create.RankAbove, "rank-above", "", "name or ID of the flight to rank right above (default: highest)")
	addConfirmFlag(microsoftCreateFlightCmd, &create.Confirm)

	del := &microsoftDeleteFlightArgs
	addMicrosoftAppFlag(microsoftDeleteFlightCmd, &del.AppID)
	microsoftDeleteFlightCmd.Flags().StringVar(&del.FlightID, "flight", "", "ID of the flight, as rollout microsoft flights lists it")
	addConfirmFlag(microsoftDeleteFlightCmd, &del.Confirm)

	microsoftFlightsCmd.AddCommand(microsoftCreateFlightCmd, microsoftDeleteFlightCmd)
}
