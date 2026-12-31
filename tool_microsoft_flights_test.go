package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testFlightID = "43e448df-97c9-4a43-a0bc-2a445e736bcd"

// newFlightFake is an app with the flight Beta, which has two packages, and the
// flight Alpha.
func newFlightFake(t *testing.T) *submissionFake {
	f := newPackageFake(t)
	for key := range f.published {
		if !slices.Contains(microsoftFlightKeys, key) && key != "id" && key != "status" {
			delete(f.published, key)
		}
	}
	f.flight = &microsoftFlight{ID: testFlightID, Name: "Beta", GroupIDs: []string{"11", "12"}, RankHigherThan: "Alpha"}
	f.otherFlights = []microsoftFlight{{ID: "671c2857-725e-4faf-9e9e-ea1191ef879c", Name: "Alpha", GroupIDs: []string{"13"}}}
	return f
}

// serveFlights answers requests about flights, and strips the flight from the
// path of one about its submissions.
func (f *submissionFake) serveFlights(w http.ResponseWriter, r *http.Request, path string) (rest string, served bool) {
	describe := func(flight microsoftFlight) microsoftFlight {
		if flight.ID == testFlightID {
			if f.published != nil {
				flight.LastPublished = &microsoftSubmissionRef{ID: f.published.text("id")}
			}
			if f.draft != nil {
				flight.Pending = &microsoftSubmissionRef{ID: f.draft.text("id")}
			}
		}
		return flight
	}
	switch call := r.Method + " " + path; call {
	case "GET ":
		f.respond(w, map[string]any{
			"id": testAppID, "primaryName": "Contoso", "packageIdentityName": f.identity, "packageFamilyName": f.identity + "_8wekyb3d8bbwe",
			"lastPublishedApplicationSubmission": map[string]any{"id": "1"},
		})
		return "", true
	case "GET /listflights":
		// One flight a page.
		flights := f.otherFlights
		if f.flight.ID != "" {
			flights = append([]microsoftFlight{*f.flight}, flights...)
		}
		if len(flights) == 0 {
			writeJSON(w, http.StatusNotFound, `{"code":"NotFound","message":"none"}`)
			return "", true
		}
		page := map[string]any{"value": []any{describe(flights[0])}, "totalCount": len(flights)}
		if r.URL.Query().Get("skip") == "" && len(flights) > 1 {
			page["@nextLink"] = "applications/" + testAppID + "/listflights?skip=1&top=1"
		} else if len(flights) > 1 {
			page["value"] = flights[1:]
		}
		f.respond(w, page)
		return "", true
	case "POST /flights":
		data, _ := io.ReadAll(r.Body)
		var created microsoftFlight
		if err := json.Unmarshal(data, &created); err != nil {
			f.t.Errorf("new flight: %v", err)
		}
		created.ID = "00000000-0000-0000-0000-000000000003"
		f.otherFlights = append(f.otherFlights, created)
		f.respond(w, created)
		return "", true
	}
	rest, ok := strings.CutPrefix(path, "/flights/"+testFlightID)
	switch {
	case !ok || f.flight.ID == "":
		writeJSON(w, http.StatusNotFound, `{"code":"NotFound","message":"no such flight"}`)
	case r.Method+rest == "GET":
		f.respond(w, describe(*f.flight))
	case r.Method+rest == "DELETE":
		f.flight.ID = ""
		w.WriteHeader(http.StatusNoContent)
	default:
		return rest, false
	}
	return "", true
}

func TestMicrosoftFlightPackages(t *testing.T) {
	t.Run("an update", func(t *testing.T) {
		f := newFlightFake(t)
		res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{
			AppID: testAppID, FlightID: testFlightID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}, Replace: []int{1},
		})
		for _, want := range []string{
			`Update the packages of the flight "Beta" of Contoso`, "REMOVE contoso.appx", "keep contoso-x86.appx",
			"EVERYBODY in the flight, at once", "Audience: the people in group 11, 12", "Publication: goes live as soon as",
		} {
			if !strings.Contains(res.Preview, want) {
				t.Errorf("preview lacks %q:\n%s", want, res.Preview)
			}
		}
		for _, wrong := range []string{"customer", "Markets", "every device the app supports"} {
			if strings.Contains(res.Preview, wrong) {
				t.Errorf("preview says %q:\n%s", wrong, res.Preview)
			}
		}
		// Only a few people get it, so it takes one confirmation.
		out := f.mustConfirm(res.ConfirmToken)
		if !strings.Contains(out.Detail, "submission status --app "+testAppID+" --flight "+testFlightID) {
			t.Errorf("detail = %s", out.Detail)
		}
		if got := f.draftPackages(); got != "Uploaded contoso-x86.appx, PendingUpload a.msix, PendingDelete contoso.appx" || len(f.archive) != 1 {
			t.Errorf("packages = %s, archive of %d", got, len(f.archive))
		}
		for _, call := range f.calls {
			if !strings.HasPrefix(call, "BLOB") && !strings.Contains(call, " /flights/"+testFlightID+"/submissions") {
				t.Errorf("a change to the flight called %s", call)
			}
		}
	})
	t.Run("the first submission", func(t *testing.T) {
		f := newFlightFake(t)
		f.published = nil
		// Nothing promises an empty start, and the documentation speaks of listings
		// and prices.
		f.firstDraft = decodeSubmission(t, `{"targetPublishMode": "Manual", "visibility": "Public", "packageDeliveryOptions": {"isMandatoryUpdate": false},
			"applicationPackages": [{"fileName": "old.msix", "fileStatus": "Uploaded"}]}`)
		res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{
			AppID: testAppID, FlightID: testFlightID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}, RolloutPercentage: 25,
		})
		for _, want := range []string{"every device the app supports", "25% of the people in the flight", "creates the first submission"} {
			if !strings.Contains(res.Preview, want) {
				t.Errorf("preview lacks %q:\n%s", want, res.Preview)
			}
		}
		f.mustConfirm(res.ConfirmToken)
		if got := f.draftPackages(); got != "PendingUpload a.msix, PendingDelete old.msix" || f.draft.text("targetPublishMode") != "Immediate" || f.draft.rollout().Percentage != 25 {
			t.Errorf("packages = %s, draft = %v", got, f.draft)
		}
	})
	t.Run("a failure leaves no draft", func(t *testing.T) {
		f := newFlightFake(t)
		res := preview(f, runMicrosoftDeletePackages, MicrosoftDeletePackagesArgs{AppID: testAppID, FlightID: testFlightID, Positions: []int{1}})
		f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
			if r.Method != http.MethodPut {
				return false
			}
			writeJSON(w, http.StatusBadRequest, `{"message":"no"}`)
			return true
		}
		if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "the draft was deleted") || f.draft != nil {
			t.Errorf("error = %v, draft = %v", err, f.draft)
		}
	})
	t.Run("the last package stays", func(t *testing.T) {
		f := newFlightFake(t)
		if _, err := runMicrosoftDeletePackages(t.Context(), f.client, MicrosoftDeletePackagesArgs{AppID: testAppID, FlightID: testFlightID, Positions: []int{1, 2}}); err == nil || !strings.Contains(err.Error(), "flights delete") {
			t.Errorf("error = %v", err)
		}
	})
}

// TestMicrosoftFlightAudienceIsBound changes who would get the packages between
// a preview and its confirmation.
func TestMicrosoftFlightAudienceIsBound(t *testing.T) {
	writes := map[string]func(f *submissionFake) WriteResult{
		"packages": func(f *submissionFake) WriteResult {
			return preview(f, runMicrosoftDeletePackages, MicrosoftDeletePackagesArgs{AppID: testAppID, FlightID: testFlightID, Positions: []int{1}})
		},
		"rollout": func(f *submissionFake) WriteResult {
			f.setRollout(true, 10, microsoftRolloutInProgress)
			return preview(f, runMicrosoftUpdateRollout, MicrosoftUpdateRolloutArgs{AppID: testAppID, FlightID: testFlightID, Percentage: 50})
		},
	}
	changes := map[string]func(f *submissionFake){
		"other groups":            func(f *submissionFake) { f.flight.GroupIDs = []string{"12", "14"} },
		"another rank":            func(f *submissionFake) { f.flight.RankHigherThan = "" },
		"another flight's rank":   func(f *submissionFake) { f.otherFlights[0].RankHigherThan = "Beta" },
		"another flight's groups": func(f *submissionFake) { f.otherFlights[0].GroupIDs = nil },
		"one flight less":         func(f *submissionFake) { f.otherFlights = nil },
	}
	for write, stage := range writes {
		for name, change := range changes {
			t.Run(write+"/"+name, func(t *testing.T) {
				f := newFlightFake(t)
				res := stage(f)
				if !strings.Contains(res.Preview, "Audience: the people in group 11, 12 who are in no higher-ranked flight") {
					t.Errorf("preview names no audience:\n%s", res.Preview)
				}
				change(f)
				if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "groups or ranks of the app's flights changed") || len(f.calls) != 0 {
					t.Errorf("error = %v after %v", err, f.calls)
				}
			})
		}
	}
}

// TestMicrosoftFlightAudienceChangesWhileApplying drops a higher flight, which
// moves its people to this one, after the write has begun.
func TestMicrosoftFlightAudienceChangesWhileApplying(t *testing.T) {
	for name, tc := range map[string]struct {
		during  string
		commits int
	}{
		"while uploading":             {"BLOB blocklist", 0},
		"before the commit is resent": {"POST /flights/" + testFlightID + "/submissions/200/commit", 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFlightFake(t)
			res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, FlightID: testFlightID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}})
			commits := 0
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call == tc.during {
					f.otherFlights = nil
				}
				if !strings.HasSuffix(call, "/commit") {
					return false
				}
				// The commit never arrives.
				commits++
				writeJSON(w, http.StatusGatewayTimeout, `{}`)
				return true
			}
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), "groups or ranks of the app's flights changed") || !strings.Contains(err.Error(), "the draft was deleted") || f.draft != nil {
				t.Errorf("error = %v, draft = %v", err, f.draft)
			}
			if commits != tc.commits {
				t.Errorf("calls = %v", f.calls)
			}
		})
	}
}

func TestMicrosoftFlightRollout(t *testing.T) {
	f := newFlightFake(t)
	f.setRollout(true, 10, microsoftRolloutInProgress)
	state, err := runMicrosoftRollout(t.Context(), f.client, MicrosoftRolloutArgs{AppID: testAppID, FlightID: testFlightID})
	if err != nil || state.FlightName != "Beta" || state.Percentage != 10 || state.Message != "the flight takes no other update until the rollout is finalized or halted" {
		t.Errorf("rollout = %+v, %v", state, err)
	}
	_, err = runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, FlightID: testFlightID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}})
	if err == nil || !strings.Contains(err.Error(), "rollout finalize --app "+testAppID+" --flight "+testFlightID) {
		t.Errorf("error = %v", err)
	}
	res := preview(f, runMicrosoftFinalizeRollout, MicrosoftEndRolloutArgs{AppID: testAppID, FlightID: testFlightID})
	if !strings.Contains(res.Preview, "EVERYBODY in the flight gets the new packages") {
		t.Errorf("preview = %s", res.Preview)
	}
	f.mustConfirmTwice(res.ConfirmToken)
	if len(f.calls) != 1 || f.calls[0] != "POST /flights/"+testFlightID+"/submissions/100/finalizepackagerollout" || f.published.rollout().stage() != "finalized" {
		t.Errorf("calls = %v", f.calls)
	}
}

func TestMicrosoftFlightReads(t *testing.T) {
	f := newFlightFake(t)
	f.flight.RankHigherThan = f.otherFlights[0].ID
	got, err := runMicrosoftFlights(t.Context(), f.client, MicrosoftFlightsArgs{AppID: testAppID})
	if err != nil || len(got.Flights) != 2 || got.Message != "" {
		t.Fatalf("flights = %+v, %v", got, err)
	}
	if beta := got.Flights[0]; beta.FlightID != testFlightID || beta.RankHigherThan != "Alpha" || beta.PublishedSubmissionID != "100" || strings.Join(beta.GroupIDs, " ") != "11 12" {
		t.Errorf("flight = %+v", beta)
	}
	packages, err := runMicrosoftPackages(t.Context(), f.client, MicrosoftPackagesArgs{AppID: testAppID, FlightID: testFlightID})
	if err != nil || len(packages.Packages) != 2 || packages.FlightName != "Beta" {
		t.Errorf("packages = %+v, %v", packages, err)
	}
	status, err := runMicrosoftSubmissionStatus(t.Context(), f.client, MicrosoftSubmissionStatusArgs{AppID: testAppID, FlightID: testFlightID})
	if err != nil || status.SubmissionID != "100" || status.Stage != "published" || status.FlightID != testFlightID {
		t.Errorf("status = %+v, %v", status, err)
	}

	f.published = nil
	packages, err = runMicrosoftPackages(t.Context(), f.client, MicrosoftPackagesArgs{AppID: testAppID, FlightID: testFlightID})
	if err != nil || packages.Message != "this flight has no published version yet" {
		t.Errorf("packages of a new flight = %+v, %v", packages, err)
	}
	status, err = runMicrosoftSubmissionStatus(t.Context(), f.client, MicrosoftSubmissionStatusArgs{AppID: testAppID, FlightID: testFlightID})
	if err != nil || !strings.Contains(status.Message, "packages upload --app "+testAppID+" --flight "+testFlightID) {
		t.Errorf("status of a new flight = %+v, %v", status, err)
	}

	f.flight.ID, f.otherFlights = "", nil
	if got, err = runMicrosoftFlights(t.Context(), f.client, MicrosoftFlightsArgs{AppID: testAppID}); err != nil || got.Message != "this app has no package flights" {
		t.Errorf("flights = %+v, %v", got, err)
	}
	for flight, want := range map[string]string{testFlightID: "has no flight", "Beta": "is not a flight ID"} {
		if _, err := runMicrosoftPackages(t.Context(), f.client, MicrosoftPackagesArgs{AppID: testAppID, FlightID: microsoftFlightID(flight)}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v", flight, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("reading wrote: %v", f.calls)
	}
}

var gammaFlight = MicrosoftCreateFlightArgs{AppID: testAppID, Name: " Gamma ", GroupIDs: []string{"14", "15", "14"}}

func TestMicrosoftCreateFlight(t *testing.T) {
	f := newFlightFake(t)
	args := gammaFlight
	args.RankAbove = "Alpha"
	res := preview(f, runMicrosoftCreateFlight, args)
	for _, want := range []string{`Create the package flight "Gamma" of Contoso`, "Groups: 14, 15", `Rank: right above "Alpha"`, "cannot change"} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview lacks %q:\n%s", want, res.Preview)
		}
	}
	out := f.mustConfirm(res.ConfirmToken)
	created := f.otherFlights[len(f.otherFlights)-1]
	if created.Name != "Gamma" || created.RankHigherThan != "Alpha" || strings.Join(created.GroupIDs, " ") != "14 15" {
		t.Errorf("flight = %+v", created)
	}
	if out.EditID != created.ID || !strings.Contains(out.Detail, "--flight "+created.ID) || len(f.calls) != 1 {
		t.Errorf("result = %+v after %v", out, f.calls)
	}

	if res := preview(newFlightFake(t), runMicrosoftCreateFlight, gammaFlight); !strings.Contains(res.Preview, "above every other flight") {
		t.Errorf("preview = %s", res.Preview)
	}
}

func TestMicrosoftCreateFlightRules(t *testing.T) {
	tests := []struct {
		name   string
		change func(*MicrosoftCreateFlightArgs)
		want   string
	}{
		{"no name", func(a *MicrosoftCreateFlightArgs) { a.Name = " " }, "needs a name"},
		{"no group", func(a *MicrosoftCreateFlightArgs) { a.GroupIDs = nil }, "at least one group"},
		{"an empty group", func(a *MicrosoftCreateFlightArgs) { a.GroupIDs = []string{""} }, "group ID is empty"},
		{"a taken name", func(a *MicrosoftCreateFlightArgs) { a.Name = "beta" }, "already has a flight"},
		{"an unknown rank", func(a *MicrosoftCreateFlightArgs) { a.RankAbove = "Omega" }, `no flight "Omega"`},
		{"a rank by a name that two have", func(a *MicrosoftCreateFlightArgs) { a.RankAbove = "Twin" }, "two flights are named"},
		{"a rank by the ID of a twin", func(a *MicrosoftCreateFlightArgs) { a.RankAbove = "twin-1" }, "two flights are named"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFlightFake(t)
			f.otherFlights = append(f.otherFlights, microsoftFlight{ID: "twin-1", Name: "Twin"}, microsoftFlight{ID: "twin-2", Name: "Twin"})
			args := gammaFlight
			tc.change(&args)
			if _, err := runMicrosoftCreateFlight(t.Context(), f.client, args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
	f := newSubmissionFake(t)
	f.published = nil
	if _, err := runMicrosoftCreateFlight(t.Context(), f.client, gammaFlight); err == nil || !strings.Contains(err.Error(), "no published version") {
		t.Errorf("error = %v", err)
	}
}

func TestMicrosoftDeleteFlight(t *testing.T) {
	args := MicrosoftDeleteFlightArgs{AppID: testAppID, FlightID: testFlightID}
	f := newFlightFake(t)
	res := preview(f, runMicrosoftDeleteFlight, args)
	if !strings.Contains(res.Preview, "KEEP them") || !strings.Contains(res.Preview, "group 11, 12") {
		t.Errorf("preview = %s", res.Preview)
	}
	f.mustConfirmTwice(res.ConfirmToken)
	if f.flight.ID != "" || len(f.calls) != 1 {
		t.Errorf("calls = %v", f.calls)
	}

	unpublished := newFlightFake(t)
	unpublished.published = nil
	unpublished.mustConfirm(preview(unpublished, runMicrosoftDeleteFlight, args).ConfirmToken)

	busy := newFlightFake(t)
	busy.draft = microsoftSubmission{"id": "200", "status": microsoftPendingCommit}
	if _, err := runMicrosoftDeleteFlight(t.Context(), busy.client, args); err == nil || !strings.Contains(err.Error(), "submission 200 of this flight is in progress") {
		t.Errorf("error = %v", err)
	}
	if _, err := runMicrosoftDeleteFlight(t.Context(), busy.client, MicrosoftDeleteFlightArgs{AppID: testAppID}); err == nil || !strings.Contains(err.Error(), "flight ID is required") {
		t.Errorf("error = %v", err)
	}
}

// TestMicrosoftFlightAnswers covers requests that are refused, whose answer gets
// lost, or that no longer fit the preview.
func TestMicrosoftFlightAnswers(t *testing.T) {
	create := func(ctx context.Context, c *MicrosoftClient) (WriteResult, error) {
		return runMicrosoftCreateFlight(ctx, c, gammaFlight)
	}
	remove := func(ctx context.Context, c *MicrosoftClient) (WriteResult, error) {
		return runMicrosoftDeleteFlight(ctx, c, MicrosoftDeleteFlightArgs{AppID: testAppID, FlightID: testFlightID})
	}
	gamma := microsoftFlight{ID: "00000000-0000-0000-0000-000000000003", Name: "Gamma", GroupIDs: []string{"15", "14"}}
	tests := []struct {
		name   string
		run    func(context.Context, *MicrosoftClient) (WriteResult, error)
		before func(f *submissionFake) // between preview and confirmation
		answer func(f *submissionFake) (status int, body string)
		want   string // empty means applied
		calls  int
	}{
		{name: "create refused", run: create, want: "nothing was changed", calls: 1,
			answer: func(*submissionFake) (int, string) { return http.StatusConflict, `{"message":"no"}` }},
		{name: "create lost, but it went through", run: create, calls: 1,
			answer: func(f *submissionFake) (int, string) {
				f.otherFlights = append(f.otherFlights, gamma)
				return http.StatusGatewayTimeout, `{}`
			}},
		{name: "create lost", run: create, want: "is unknown", calls: 1,
			answer: func(*submissionFake) (int, string) { return http.StatusGatewayTimeout, `{}` }},
		{name: "create without an ID", run: create, want: "names no flight", calls: 1,
			answer: func(*submissionFake) (int, string) { return http.StatusOK, `{}` }},
		{name: "create for other groups", run: create, want: "for group 9 instead of group 14, 15", calls: 1,
			answer: func(*submissionFake) (int, string) {
				return http.StatusOK, `{"flightId":"` + gamma.ID + `","friendlyName":"Gamma","groupIds":["9"]}`
			}},
		{name: "create after another one", run: create, want: "flights changed since the preview",
			before: func(f *submissionFake) { f.otherFlights = append(f.otherFlights, gamma) }},
		{name: "create from another account", run: create, want: "different Partner Center sign-in",
			before: func(f *submissionFake) { f.client.cfg.ClientID = testTenantID }},
		{name: "delete refused", run: remove, want: "nothing was changed", calls: 1,
			answer: func(*submissionFake) (int, string) { return http.StatusConflict, `{"message":"no"}` }},
		{name: "delete lost, but it went through", run: remove, calls: 1,
			answer: func(f *submissionFake) (int, string) { f.flight.ID = ""; return http.StatusGatewayTimeout, `{}` }},
		{name: "delete lost", run: remove, want: "still there", calls: 1,
			answer: func(*submissionFake) (int, string) { return http.StatusGatewayTimeout, `{}` }},
		{name: "delete after an update", run: remove, want: "flight changed since the preview",
			before: func(f *submissionFake) { f.draft = microsoftSubmission{"id": "200"} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFlightFake(t)
			res, err := tc.run(t.Context(), f.client)
			if err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				tc.before(f)
			}
			f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
				if r.Method == http.MethodGet || tc.answer == nil {
					return false
				}
				status, body := tc.answer(f)
				writeJSON(w, status, body)
				return true
			}
			out, err := f.confirm(res.ConfirmToken)
			if err == nil && out.ConfirmToken != "" {
				out, err = f.confirm(out.ConfirmToken)
			}
			if tc.want == "" {
				if err != nil || !out.Applied {
					t.Errorf("confirm = %+v, %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if len(f.calls) != tc.calls {
				t.Errorf("calls = %v", f.calls)
			}
		})
	}
}

// TestMicrosoftEmptyFlightOverMCP is an agent passing on a lookup that found
// nothing. Only leaving the ID out may mean the app itself.
func TestMicrosoftEmptyFlightOverMCP(t *testing.T) {
	f := newPackageFake(t)
	session := connectTestMCP(t, func(_ context.Context, server *mcp.Server) error {
		addTool(&toolRegistrar{server: server, prefix: "microsoft_"}, f.client, "upload_packages", "test", runMicrosoftUploadPackages)
		return nil
	})
	path := writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))
	for name, flight := range map[string]any{"null": nil, "empty": "", "blank": " ", "left out": false} {
		args := map[string]any{"app_id": testAppID, "files": []string{path}, "flight_id": flight}
		if name == "left out" {
			delete(args, "flight_id")
		}
		res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "microsoft_upload_packages", Arguments: args})
		refused := err != nil || res.IsError
		if refused != (name != "left out") {
			t.Errorf("%s: result = %+v, %v", name, res, err)
		}
		// The type holds without the schema, too.
		var id microsoftFlightID
		if data, err := json.Marshal(flight); err != nil || json.Unmarshal(data, &id) == nil {
			t.Errorf("%s: decoded as %q, %v", name, id, err)
		}
	}
}

// TestMicrosoftEmptyFlightFlag is a script whose variable for the flight is not
// set. That must not turn into an update for every customer.
func TestMicrosoftEmptyFlightFlag(t *testing.T) {
	setMicrosoftEnv(t)
	for _, args := range [][]string{
		{"packages", "upload", "--file", "a.msix"}, {"packages", "delete", "--position", "1"}, {"rollout", "finalize"}, {"submission", "status"},
	} {
		rootCmd.SetArgs(append(append([]string{"microsoft"}, args...), "--app", testAppID, "--flight", ""))
		rootCmd.SetOut(io.Discard)
		rootCmd.SetErr(io.Discard)
		t.Cleanup(func() {
			rootCmd.SetArgs(nil)
			rootCmd.SetOut(nil)
			rootCmd.SetErr(nil)
			microsoftUploadPackagesArgs, microsoftDeletePackagesArgs = MicrosoftUploadPackagesArgs{}, MicrosoftDeletePackagesArgs{}
			microsoftFinalizeRolloutArgs, microsoftSubmissionStatusArgs = MicrosoftEndRolloutArgs{}, MicrosoftSubmissionStatusArgs{}
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		if err := rootCmd.ExecuteContext(ctx); err == nil || !strings.Contains(err.Error(), "flight ID is empty") {
			t.Errorf("%v: error = %v", args, err)
		}
		cancel()
	}
}
