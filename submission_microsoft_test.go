package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testAppID = "9NBLGGH4R315"

// publishedSubmission is a live app with two locales, prices, packages and a
// field rollout has never heard of: everything an update must leave alone.
const publishedSubmission = `{
  "id": "100", "status": "Published", "statusDetails": {"errors": []}, "fileUploadUrl": "", "friendlyName": "Submission 4",
  "applicationCategory": "BooksAndReference_EReader",
  "pricing": {"trialPeriod": "FifteenDays", "marketSpecificPricings": {"US": "Tier5", "CN": "NotAvailable"}, "sales": [], "priceId": "Tier2", "isAdvancedPricingModel": true},
  "visibility": "Public", "targetPublishMode": "Immediate", "targetPublishDate": "1601-01-01T00:00:00Z",
  "listings": {
    "en-us": {"baseListing": {
      "title": "Contoso", "description": "An e-reader", "releaseNotes": "First release", "keywords": ["epub"], "features": ["Offline"],
      "privacyPolicy": "", "futureField": {"keep": 1.50},
      "images": [
        {"fileName": "home.png", "fileStatus": "Uploaded", "id": "1", "imageType": "Screenshot", "description": "Home"},
        {"fileName": "logo.png", "fileStatus": "Uploaded", "id": "2", "imageType": "StoreLogoSquare", "description": ""},
        {"fileName": "settings.png", "fileStatus": "Uploaded", "id": "3", "imageType": "Screenshot", "description": "Settings"}
      ]}, "platformOverrides": {"Windows81": {"title": "Contoso 8"}}},
    "de-de": {"baseListing": {"title": "Contoso DE", "description": "Ein E-Reader",
      "images": [{"fileName": "start.png", "fileStatus": "Uploaded", "id": "4", "imageType": "Screenshot", "description": ""}]}, "platformOverrides": {}}
  },
  "hardwarePreferences": ["Touch"], "automaticBackupEnabled": true, "canInstallOnRemovableMedia": true, "isGameDvrEnabled": true,
  "gamingOptions": [], "hasExternalInAppProducts": false, "meetAccessibilityGuidelines": true, "notesForCertification": "login: hunter2",
  "applicationPackages": [{"fileName": "contoso.appx", "fileStatus": "Uploaded", "id": "7", "version": "1.0.0.0", "architecture": "x64"}],
  "packageDeliveryOptions": {"packageRollout": {"isPackageRollout": false, "packageRolloutPercentage": 0.0, "packageRolloutStatus": "PackageRolloutComplete", "fallbackSubmissionId": "99"}, "isMandatoryUpdate": false},
  "enterpriseLicensing": "Online", "allowTargetFutureDeviceFamilies": {"Desktop": true},
  "trailers": [{"id": "50", "videoFileName": "intro.mp4", "videoFileId": "51", "trailerAssets": {
    "en-us": {"title": "Intro", "imageList": [{"fileName": "intro.png", "id": "52", "description": ""}]},
    "de-de": {"title": "Vorstellung", "imageList": [{"fileName": "intro-de.png", "id": "53", "description": ""}]}}}]
}`

// signature stands in for the secret part of a storage address. The bare + is
// how Microsoft hands it out.
const testSignature = "sig=s3cret+signature"

// submissionFake is an account with one app, following the API's lifecycle:
// one draft at a time, created as a copy, changed, committed or deleted.
type submissionFake struct {
	t *testing.T
	// mu serializes requests: one whose caller gave up is still being handled
	// when the next arrives.
	mu        sync.Mutex
	store     *fakeStore
	client    *MicrosoftClient
	published microsoftSubmission
	// draft is the submission in progress, or nil.
	draft microsoftSubmission
	// calls records every write, such as "POST /commit".
	calls []string
	// intercept runs before the default behavior and returns true to replace it.
	intercept func(w http.ResponseWriter, r *http.Request, call string) bool
	// statuses are what the status endpoint reports after a commit, the last
	// one repeating.
	statuses []string
	// firstDraft is what the first submission of a flight starts with.
	firstDraft microsoftSubmission
	blocks     map[string][]byte
	archive    map[string][]byte
	advanced   bool
	// flight, when set, is a flight of the app. The submissions above are then
	// the flight's, and those of the app are out of reach.
	flight *microsoftFlight
	// otherFlights are the rest of the app's flights.
	otherFlights []microsoftFlight
	// identity is the app's package identity name, when a test needs one.
	identity string
}

func newSubmissionFake(t *testing.T) *submissionFake {
	t.Helper()
	setMicrosoftEnv(t)
	for _, v := range []*time.Duration{&retryBaseDelay, &microsoftPollInterval} {
		original := *v
		*v = time.Millisecond
		t.Cleanup(func() { *v = original })
	}
	f := &submissionFake{t: t, blocks: map[string][]byte{}, advanced: true, statuses: []string{"CommitStarted", "PreProcessing"}}
	f.published = decodeSubmission(t, publishedSubmission)
	f.store = newFakeStore(t)
	f.store.api = f.serve
	f.client = f.store.client(t, mustLoadMicrosoft(t))
	f.client.upload.Transport = handlerTransport(f.serveBlob)
	return f
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// handlerTransport answers requests from a handler, so that the storage host can
// have a name of its own.
func handlerTransport(handler http.HandlerFunc) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		handler(w, r)
		return w.Result(), nil
	})
}

func decodeSubmission(t *testing.T, data string) microsoftSubmission {
	t.Helper()
	sub, err := decodeMicrosoftSubmission([]byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func (f *submissionFake) copyOf(sub microsoftSubmission) microsoftSubmission {
	f.t.Helper()
	out, err := sub.clone()
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *submissionFake) respond(w http.ResponseWriter, v any) {
	if sub, ok := v.(microsoftSubmission); ok && f.flight != nil {
		out := maps.Clone(sub)
		out[microsoftFlightPackagesKey] = out[microsoftPackagesKey]
		delete(out, microsoftPackagesKey)
		v = out
	}
	data, err := json.Marshal(v)
	if err != nil {
		f.t.Error(err)
	}
	writeJSON(w, http.StatusOK, string(data))
}

func (f *submissionFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/"+microsoftAPIPath+"/applications/"+testAppID)
	call := r.Method + " " + path
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, call)
	}
	if f.intercept != nil && f.intercept(w, r, call) {
		return
	}
	if f.flight != nil {
		var served bool
		if path, served = f.serveFlights(w, r, path); served {
			return
		}
		call = r.Method + " " + path
	}
	draftID := f.draft.text("id")
	switch {
	case call == "GET ":
		app := map[string]any{"id": testAppID, "primaryName": "Contoso", "hasAdvancedListingPermission": f.advanced}
		if f.identity != "" {
			app["packageIdentityName"], app["packageFamilyName"] = f.identity, f.identity+"_8wekyb3d8bbwe"
		}
		if f.published != nil {
			app["lastPublishedApplicationSubmission"] = map[string]any{"id": f.published.text("id")}
		}
		if f.draft != nil {
			app["pendingApplicationSubmission"] = map[string]any{"id": draftID}
		}
		f.respond(w, app)
	case call == "GET /submissions/100":
		f.respond(w, f.published)
	case call == "GET /submissions/100/status":
		f.respond(w, map[string]any{"status": "Published"})
	case strings.HasPrefix(path, "/submissions/100/"):
		f.serveRollout(w, call, r.URL.Query().Get("percentage"))
	case call == "POST /submissions":
		if f.draft != nil {
			writeJSON(w, http.StatusConflict, `{"code":"InvalidState","message":"a submission is in progress"}`)
			return
		}
		f.draft = f.copyOf(f.published)
		if f.published == nil {
			f.draft = f.copyOf(f.firstDraft)
		}
		f.draft["id"], f.draft["status"] = "200", microsoftPendingCommit
		f.draft["fileUploadUrl"] = "https://storage.example/container/upload.zip?" + testSignature
		// A clone's files get new IDs, as far as anyone has promised.
		for _, locale := range f.draft.locales() {
			for _, item := range jsonList(f.draft.baseListing(locale)["images"]) {
				jsonObject(item)["id"] = "new-" + jsonText(jsonObject(item)["id"])
			}
		}
		f.respond(w, f.draft)
	case f.draft == nil || !strings.HasPrefix(path, "/submissions/"+draftID):
		writeJSON(w, http.StatusNotFound, `{"code":"NotFound","message":"no such submission"}`)
	case call == "GET /submissions/200":
		f.respond(w, f.draft)
	case call == "GET /submissions/200/status":
		f.respond(w, map[string]any{"status": f.nextStatus(), "statusDetails": map[string]any{
			"errors": []any{map[string]any{"code": "InvalidArchive", "details": "the ZIP is unreadable"}}}})
	case call == "PUT /submissions/200":
		data, _ := io.ReadAll(r.Body)
		next := decodeSubmission(f.t, string(data))
		if f.flight != nil {
			for key := range next {
				if key != microsoftFlightPackagesKey && (key == microsoftPackagesKey || !slices.Contains(microsoftFlightKeys, key)) {
					f.t.Errorf("the update of a flight sends %s", key)
				}
			}
			next[microsoftPackagesKey] = next[microsoftFlightPackagesKey]
			delete(next, microsoftFlightPackagesKey)
		}
		for _, key := range []string{"id", "status", "fileUploadUrl"} {
			if _, sent := next[key]; sent {
				f.t.Errorf("the update sends %s, which is not part of the request", key)
			}
			next[key] = f.draft[key]
		}
		// Partner Center adds details of its own to a package that is yet to
		// arrive.
		for _, item := range jsonList(next[microsoftPackagesKey]) {
			if pkg := jsonObject(item); pkg["fileStatus"] == "PendingUpload" {
				pkg["id"], pkg["architecture"], pkg["languages"] = "new", "Neutral", []any{"en-us"}
			}
		}
		f.draft = next
		f.respond(w, f.draft)
	case call == "POST /submissions/200/commit":
		f.draft["status"] = microsoftCommitStarted
		writeJSON(w, http.StatusAccepted, `{"status":"CommitStarted"}`)
	case call == "DELETE /submissions/200":
		f.draft = nil
		w.WriteHeader(http.StatusNoContent)
	default:
		f.t.Errorf("unexpected call %s", call)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (f *submissionFake) nextStatus() string {
	if f.draft.text("status") == microsoftPendingCommit {
		return microsoftPendingCommit
	}
	status := f.statuses[0]
	if len(f.statuses) > 1 {
		f.statuses = f.statuses[1:]
	}
	return status
}

// serveBlob stands in for Azure Storage.
func (f *submissionFake) serveBlob(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("sig") != "s3cret+signature" {
		f.t.Errorf("signature arrived as %q", q.Get("sig"))
	}
	if r.Header.Get("Authorization") != "" {
		f.t.Error("the storage service was sent the Partner Center token")
	}
	f.calls = append(f.calls, "BLOB "+q.Get("comp"))
	if f.intercept != nil && f.intercept(w, r, "BLOB "+q.Get("comp")) {
		return
	}
	body, _ := io.ReadAll(r.Body)
	if q.Get("comp") == "block" {
		f.blocks[q.Get("blockid")] = body
		w.WriteHeader(http.StatusCreated)
		return
	}
	var list struct {
		Latest []string `xml:"Latest"`
	}
	if err := xml.Unmarshal(body, &list); err != nil {
		f.t.Errorf("block list: %v", err)
	}
	var whole []byte
	for _, id := range list.Latest {
		whole = append(whole, f.blocks[id]...)
	}
	archive, err := zip.NewReader(bytes.NewReader(whole), int64(len(whole)))
	if err != nil {
		f.t.Errorf("uploaded archive: %v", err)
		return
	}
	f.archive = map[string][]byte{}
	for _, entry := range archive.File {
		file, err := entry.Open()
		if err != nil {
			f.t.Error(err)
			continue
		}
		f.archive[entry.Name], _ = io.ReadAll(file)
		file.Close()
	}
	w.WriteHeader(http.StatusCreated)
}

// preview runs a handler and returns the staged write.
func preview[A any](f *submissionFake, run func(context.Context, *MicrosoftClient, A) (WriteResult, error), args A) WriteResult {
	f.t.Helper()
	res, err := run(f.t.Context(), f.client, args)
	if err != nil {
		f.t.Fatalf("preview: %v", err)
	}
	if res.Applied || res.ConfirmToken == "" {
		f.t.Fatalf("preview = %+v, want a confirm token", res)
	}
	if len(f.calls) != 0 {
		f.t.Fatalf("the preview wrote: %v", f.calls)
	}
	return res
}

func (f *submissionFake) confirm(token string) (ConfirmResult, error) {
	return runConfirm(f.t.Context(), f.client, token)
}

// mustConfirmTwice is mustConfirm for a write that asks again.
func (f *submissionFake) mustConfirmTwice(token string) {
	f.t.Helper()
	first, err := f.confirm(token)
	if err != nil || first.Applied || first.ConfirmToken == "" || len(f.calls) != 0 {
		f.t.Fatalf("first confirm = %+v, %v after %v; want a second token and no write", first, err, f.calls)
	}
	f.mustConfirm(first.ConfirmToken)
}

func (f *submissionFake) mustConfirm(token string) ConfirmResult {
	f.t.Helper()
	res, err := f.confirm(token)
	if err != nil || !res.Applied {
		f.t.Fatalf("confirm = %+v, %v", res, err)
	}
	return res
}

// writePNG writes a file with a valid PNG header of the given size. seed makes
// the content unique.
func writePNG(t *testing.T, path string, width, height int, seed string) string {
	t.Helper()
	data := append([]byte{}, pngMagic...)
	data = append(data, 0, 0, 0, 13, 'I', 'H', 'D', 'R')
	data = binary.BigEndian.AppendUint32(data, uint32(width))
	data = binary.BigEndian.AppendUint32(data, uint32(height))
	data = append(data, seed...)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func auditText(t *testing.T) string {
	t.Helper()
	dir, err := stateDir()
	if err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "audit.log"))
	return string(data)
}

var releaseNotesEdit = MicrosoftUpdateListingArgs{AppID: testAppID, Locale: "en-US", ReleaseNotes: "Faster startup"}

// --- applying a write ---

func TestMicrosoftUpdateChangesOnlyWhatWasAsked(t *testing.T) {
	f := newSubmissionFake(t)
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	for _, want := range []string{
		`en-us release_notes: "First release" → "Faster startup"`, "every market except CN", "Visibility: Public",
		"goes live as soon as it passes certification",
	} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview does not say %q:\n%s", want, res.Preview)
		}
	}

	out := f.mustConfirm(res.ConfirmToken)
	if want := "POST /submissions,PUT /submissions/200,POST /submissions/200/commit"; strings.Join(f.calls, ",") != want {
		t.Errorf("calls = %v", f.calls)
	}
	if out.EditID != "200" || !strings.Contains(out.Detail, "PreProcessing") {
		t.Errorf("result = %+v", out)
	}
	if diff := submissionDifferences(f.published, f.draft); len(diff) != 1 || diff[0] != "listings.en-us.baseListing.releaseNotes" {
		t.Errorf("the submission differs in %v", diff)
	}
	// Fields rollout does not know, and how numbers are written, survive too.
	raw, _ := json.Marshal(f.draft)
	for _, want := range []string{`"futureField":{"keep":1.50}`, `"packageRolloutPercentage":0.0`, `"US":"Tier5"`, `"title":"Contoso 8"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the submission lost %s", want)
		}
	}
}

func TestMicrosoftUnchangedInputIsANoOp(t *testing.T) {
	f := newSubmissionFake(t)
	for name, run := range map[string]func() (WriteResult, error){
		"listing": func() (WriteResult, error) {
			return runMicrosoftUpdateListing(t.Context(), f.client, MicrosoftUpdateListingArgs{
				AppID: testAppID, Locale: "en-us", ReleaseNotes: "First release", Features: []string{"Offline"}, Clear: []string{"short_title"},
			})
		},
		"order": func() (WriteResult, error) {
			return runMicrosoftReorderImages(t.Context(), f.client, MicrosoftReorderImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Order: []int{1, 2}})
		},
		"details": func() (WriteResult, error) {
			on := true
			return runMicrosoftUpdateDetails(t.Context(), f.client, MicrosoftUpdateDetailsArgs{
				AppID: testAppID, Visibility: "public", GameDVR: &on, ExcludeMarkets: []string{"cn"}, IncludeMarkets: []string{"DE"},
			})
		},
	} {
		res, err := run()
		if err != nil || res.ConfirmToken != "" || !strings.Contains(res.Detail, "nothing to do") {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
	}
}

// TestMicrosoftConfirmRefusesStalePreview covers everything that can move
// between a preview and its confirmation. None of it may leave a draft behind.
func TestMicrosoftConfirmRefusesStalePreview(t *testing.T) {
	tests := []struct {
		name   string
		change func(f *submissionFake)
		want   string
	}{
		{"another submission was published", func(f *submissionFake) {
			f.published["id"] = "101"
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "GET /submissions/101" {
					return false
				}
				f.respond(w, f.published)
				return true
			}
		}, "changed since the preview"},
		{"the published content changed", func(f *submissionFake) {
			f.published.baseListing("de-de")["description"] = "Neu"
		}, "changed since the preview"},
		{"someone started a draft", func(f *submissionFake) {
			f.draft = microsoftSubmission{"id": "200", "status": microsoftPendingCommit}
		}, "submission 200 is already in progress (PendingCommit)"},
		{"a package rollout started", func(f *submissionFake) {
			jsonObject(jsonObject(f.published["packageDeliveryOptions"])["packageRollout"])["packageRolloutStatus"] = "PackageRolloutInProgress"
		}, "gradual package rollout"},
		{"another account", func(f *submissionFake) { f.client.cfg.TenantID = testClientID }, "different Partner Center sign-in"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSubmissionFake(t)
			res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
			tc.change(f)
			if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if len(f.calls) != 0 {
				t.Errorf("calls = %v, want none", f.calls)
			}
		})
	}
}

// TestMicrosoftFailedWriteDeletesItsDraft covers each step between creating the
// draft and committing it.
func TestMicrosoftFailedWriteDeletesItsDraft(t *testing.T) {
	fail := func(target string, status int, body string) func(*submissionFake) {
		return func(f *submissionFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != target {
					return false
				}
				writeJSON(w, status, body)
				return true
			}
		}
	}
	tests := []struct {
		name  string
		setup func(f *submissionFake)
		want  string
	}{
		{"update refused", fail("PUT /submissions/200", 400, `{"code":"InvalidParameterValue","message":"listings.en-us.title is not reserved"}`), "listings.en-us.title is not reserved"},
		{"upload refused", fail("BLOB block", 403, ``), "answered 403"},
		{"block list refused", fail("BLOB blocklist", 400, ``), "answered 400"},
		{"commit refused", fail("POST /submissions/200/commit", 409, `{"code":"InvalidState","message":"not now"}`), "not now"},
		{"copy is not the published version", func(f *submissionFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "POST /submissions" {
					return false
				}
				f.draft = f.copyOf(f.published)
				f.draft["id"], f.draft["status"] = "200", microsoftPendingCommit
				jsonObject(f.draft["pricing"])["priceId"] = "Free"
				f.respond(w, f.draft)
				return true
			}
		}, "differs in pricing.priceId"},
		{"draft was not saved as sent", func(f *submissionFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "GET /submissions/200" {
					return false
				}
				f.draft.baseListing("de-de")["description"] = "lost"
				return false
			}
		}, "differs in listings.de-de.baseListing.description"},
		{"content refused after the commit", func(f *submissionFake) {
			f.statuses = []string{"CommitStarted", "CommitFailed"}
		}, "InvalidArchive: the ZIP is unreadable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSubmissionFake(t)
			png := writePNG(t, filepath.Join(t.TempDir(), "new.png"), 1920, 1080, "new")
			res := preview(f, runMicrosoftUploadImages, MicrosoftUploadImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Files: []string{png}})
			tc.setup(f)
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "the draft was deleted") {
				t.Fatalf("error = %v, want %q and the cleanup", err, tc.want)
			}
			if f.draft != nil || f.calls[len(f.calls)-1] != "DELETE /submissions/200" {
				t.Errorf("the draft is still there after %v", f.calls)
			}
			if log := auditText(t); !strings.Contains(log, `"applied":false`) || strings.Contains(log+err.Error(), "s3cret") {
				t.Errorf("audit log or error is wrong: %s\n%v", log, err)
			}
		})
	}
}

// TestMicrosoftCleanupLeavesACommittedSubmission is someone pressing Submit in
// Partner Center while the draft was being prepared.
func TestMicrosoftCleanupLeavesACommittedSubmission(t *testing.T) {
	f := newSubmissionFake(t)
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	f.statuses = []string{"Certification"}
	f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "GET /submissions/200" {
			f.draft["status"] = "Certification"
		}
		return false
	}
	_, err := f.confirm(res.ConfirmToken)
	if err == nil || !strings.Contains(err.Error(), "is now Certification, so it was left alone") || f.draft == nil {
		t.Errorf("error = %v, kept = %v", err, f.draft != nil)
	}
}

func TestMicrosoftFailedCleanupNamesTheDraft(t *testing.T) {
	f := newSubmissionFake(t)
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
		if r.Method != http.MethodPut && r.Method != http.MethodDelete {
			return false
		}
		writeJSON(w, 400, `{"message":"no"}`)
		return true
	}
	_, err := f.confirm(res.ConfirmToken)
	if err == nil || !strings.Contains(err.Error(), "draft 200 could not be deleted") {
		t.Errorf("error = %v", err)
	}
}

// TestMicrosoftCleanupSurvivesCancellation is Ctrl-C in the middle of a write.
func TestMicrosoftCleanupSurvivesCancellation(t *testing.T) {
	f := newSubmissionFake(t)
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	ctx, cancel := context.WithCancel(t.Context())
	f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "PUT /submissions/200" {
			cancel()
		}
		return false
	}
	if _, err := runConfirm(ctx, f.client, res.ConfirmToken); err == nil {
		t.Fatal("a canceled write succeeded")
	}
	if f.draft != nil {
		t.Error("the draft was left behind")
	}
}

// TestMicrosoftLostCreateAnswer makes sure a draft that cannot be proved to be
// this call's is reported and not deleted.
func TestMicrosoftLostCreateAnswer(t *testing.T) {
	f := newSubmissionFake(t)
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "POST /submissions" {
			return false
		}
		writeJSON(w, http.StatusBadGateway, ``)
		return true
	}
	_, err := f.confirm(res.ConfirmToken)
	if err == nil || !strings.Contains(err.Error(), "may still have worked") || len(f.calls) != 1 {
		t.Errorf("error = %v after %v", err, f.calls)
	}
}

func TestMicrosoftLostCommitAnswer(t *testing.T) {
	const commit = "POST /submissions/200/commit"
	tests := []struct {
		name string
		// took is whether the commit with the lost answer went through.
		took, statusDown, alwaysLost bool
		commits                      int
		want                         string // empty means applied
	}{
		{name: "it went through", took: true, commits: 1},
		{name: "it never arrived", commits: 2},
		{name: "it never arrives", alwaysLost: true, commits: 2, want: "is unknown"},
		{name: "nobody can tell", took: true, statusDown: true, commits: 1, want: "is unknown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSubmissionFake(t)
			res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
			commits := 0
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				switch {
				case call == commit:
					commits++
					if commits > 1 && !tc.alwaysLost {
						return false
					}
					if tc.took {
						f.draft["status"] = microsoftCommitStarted
					}
				case tc.statusDown && commits > 0 && strings.HasSuffix(call, "/status"):
				default:
					return false
				}
				writeJSON(w, http.StatusGatewayTimeout, ``)
				return true
			}
			out, err := f.confirm(res.ConfirmToken)
			if commits != tc.commits {
				t.Errorf("committed %d times, want %d", commits, tc.commits)
			}
			if tc.want == "" {
				if err != nil || !out.Applied {
					t.Errorf("confirm = %+v, %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "submission status --app") {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if f.draft == nil {
				t.Error("a submission that may be in certification was deleted")
			}
		})
	}
}

// TestMicrosoftLateCommit is a first commit that lands only after its status
// was checked, so that the second one is refused.
func TestMicrosoftLateCommit(t *testing.T) {
	f := newSubmissionFake(t)
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	commits := 0
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "POST /submissions/200/commit" {
			return false
		}
		if commits++; commits == 1 {
			writeJSON(w, http.StatusGatewayTimeout, ``)
		} else {
			f.draft["status"] = microsoftCommitStarted
			writeJSON(w, http.StatusConflict, `{"message":"already committed"}`)
		}
		return true
	}
	f.mustConfirm(res.ConfirmToken)
}

func TestMicrosoftCertificationRejectionKeepsTheSubmission(t *testing.T) {
	f := newSubmissionFake(t)
	f.statuses = []string{"CertificationFailed"}
	res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
	_, err := f.confirm(res.ConfirmToken)
	if err == nil || !strings.Contains(err.Error(), "ended as CertificationFailed") || f.draft == nil {
		t.Errorf("error = %v, draft kept = %v", err, f.draft != nil)
	}
}

func TestMicrosoftRefusesAppsWithoutABase(t *testing.T) {
	f := newSubmissionFake(t)
	f.published = nil
	if _, err := runMicrosoftUpdateListing(t.Context(), f.client, releaseNotesEdit); err == nil || !strings.Contains(err.Error(), "first submission in Partner Center") {
		t.Errorf("error = %v", err)
	}
	if _, err := runMicrosoftUpdateListing(t.Context(), f.client, MicrosoftUpdateListingArgs{AppID: "../x", Locale: "en-us", Title: "x"}); err == nil || !strings.Contains(err.Error(), "not a Store ID") {
		t.Errorf("error = %v", err)
	}
}

// --- listing text ---

func TestMicrosoftListingFieldRules(t *testing.T) {
	long := strings.Repeat("ü", 1501)
	dir := t.TempDir()
	file := func(body string) string {
		path := filepath.Join(dir, fmt.Sprintf("%x.json", len(body)))
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	tests := []struct {
		name string
		args MicrosoftUpdateListingArgs
		want string
	}{
		{"nothing given", MicrosoftUpdateListingArgs{Locale: "en-us"}, "nothing to change"},
		{"unknown locale", MicrosoftUpdateListingArgs{Locale: "fr-fr", Title: "x"}, "it has de-de, en-us"},
		{"too long", MicrosoftUpdateListingArgs{Locale: "en-us", ReleaseNotes: long}, "en-us release_notes is 1501 characters; the limit is 1500"},
		{"too many", MicrosoftUpdateListingArgs{Locale: "en-us", Features: make([]string, 21)}, "has 21 entries; the limit is 20"},
		{"empty entry", MicrosoftUpdateListingArgs{Locale: "en-us", Features: []string{"a", " "}}, "features entry 2 is empty"},
		{"set and cleared", MicrosoftUpdateListingArgs{Locale: "en-us", Title: "x", Clear: []string{"title"}}, "both set and cleared"},
		{"required field", MicrosoftUpdateListingArgs{Locale: "en-us", Clear: []string{"description"}}, "cannot be cleared"},
		{"unknown field", MicrosoftUpdateListingArgs{Locale: "en-us", Clear: []string{"notes"}}, "unknown listing field"},
		{"Partner Center field", MicrosoftUpdateListingArgs{Locale: "en-us", FromFile: file(`{"website":"https://x"}`)}, "only be changed in Partner Center"},
		{"wrong type in file", MicrosoftUpdateListingArgs{Locale: "en-us", FromFile: file(`{"features":"one"}`)}, "must be a list"},
		{"null in file", MicrosoftUpdateListingArgs{Locale: "en-us", FromFile: file(`{"title":null}`)}, "must be a string"},
	}
	f := newSubmissionFake(t)
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.args.AppID = testAppID
			if _, err := runMicrosoftUpdateListing(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestMicrosoftClearingIsExplicit(t *testing.T) {
	f := newSubmissionFake(t)
	path := filepath.Join(t.TempDir(), "listing.json")
	if err := os.WriteFile(path, []byte(`{"release_notes":"","title":"Contoso Reader"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res := preview(f, runMicrosoftUpdateListing, MicrosoftUpdateListingArgs{AppID: testAppID, Locale: "en-us", FromFile: path, Clear: []string{"keywords"}})
	f.mustConfirm(res.ConfirmToken)
	listing := f.draft.baseListing("en-us")
	if listing["releaseNotes"] != "" || listing["title"] != "Contoso Reader" || listing["description"] != "An e-reader" {
		t.Errorf("listing = %v", listing)
	}
	if keywords, ok := listing["keywords"].([]any); !ok || len(keywords) != 0 {
		t.Errorf("keywords = %v, want an empty list", listing["keywords"])
	}
}

// --- images and trailers ---

// names lists a locale's images of one type in the draft, in order.
func (f *submissionFake) names(locale, kind string) string {
	var out []string
	for _, image := range imagesOfType(jsonList(f.draft.baseListing(locale)["images"]), kind) {
		out = append(out, image.FileName)
	}
	return strings.Join(out, ",")
}

func TestMicrosoftUploadImages(t *testing.T) {
	f := newSubmissionFake(t)
	dir := t.TempDir()
	one := writePNG(t, filepath.Join(dir, "1.png"), 1366, 768, "one")
	// Portrait is fine too, and the content spans several blocks.
	two := writePNG(t, filepath.Join(dir, "2.png"), 1080, 1920, strings.Repeat("x", 2*microsoftBlockSize))
	res := preview(f, runMicrosoftUploadImages, MicrosoftUploadImagesArgs{
		AppID: testAppID, Locale: "en-us", Type: "screenshot", Files: []string{one, two}, Captions: []string{"First", ""}, Replace: []int{2, 1},
	})
	for _, want := range []string{"1. upload 2.png (1080×1920", "2. upload 1.png", "REMOVE home.png (position 1)", "REMOVE settings.png (position 2)"} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview does not say %q:\n%s", want, res.Preview)
		}
	}
	// Confirming works from another directory.
	t.Chdir(t.TempDir())
	f.mustConfirmTwice(res.ConfirmToken)

	images := imagesOfType(jsonList(f.draft.baseListing("en-us")["images"]), "Screenshot")
	if len(images) != 2 || images[1].Caption != "First" {
		t.Fatalf("images = %+v", images)
	}
	for i, path := range []string{two, one} {
		want, _ := os.ReadFile(path)
		if !bytes.Equal(f.archive[images[i].FileName], want) {
			t.Errorf("the archive does not hold %s as %q", path, images[i].FileName)
		}
	}
	// Removal is an explicit mark, and the other type is untouched.
	raw, _ := json.Marshal(f.draft.baseListing("en-us")["images"])
	if strings.Count(string(raw), `"fileStatus":"PendingDelete"`) != 2 || strings.Count(string(raw), `"fileStatus":"PendingUpload"`) != 2 || f.names("en-us", "StoreLogoSquare") != "logo.png" {
		t.Errorf("images = %s", raw)
	}
	if strings.Contains(auditText(t), "s3cret") {
		t.Error("the audit log holds the signed address")
	}
}

func TestMicrosoftReorderAndDeleteImages(t *testing.T) {
	t.Run("reorder", func(t *testing.T) {
		f := newSubmissionFake(t)
		res := preview(f, runMicrosoftReorderImages, MicrosoftReorderImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Order: []int{2, 1}})
		f.mustConfirm(res.ConfirmToken)
		if got := f.names("en-us", "Screenshot"); got != "settings.png,home.png" {
			t.Errorf("order = %s", got)
		}
		if slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "BLOB") }) {
			t.Error("reordering uploaded something")
		}
	})
	t.Run("delete", func(t *testing.T) {
		f := newSubmissionFake(t)
		res := preview(f, runMicrosoftDeleteImages, MicrosoftDeleteImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Positions: []int{1}})
		f.mustConfirm(res.ConfirmToken)
		if got := f.names("en-us", "Screenshot"); got != "settings.png" {
			t.Errorf("images = %s", got)
		}
	})
}

func TestMicrosoftImageRules(t *testing.T) {
	f := newSubmissionFake(t)
	dir := t.TempDir()
	good := writePNG(t, filepath.Join(dir, "good.png"), 1920, 1080, "good")
	same := writePNG(t, filepath.Join(dir, "same.png"), 1920, 1080, "good")
	small := writePNG(t, filepath.Join(dir, "small.png"), 800, 600, "small")
	logo := writePNG(t, filepath.Join(dir, "logo.png"), 1080, 1080, "logo")
	fake := filepath.Join(dir, "fake.png")
	if err := os.WriteFile(fake, []byte("GIF89a and then some more bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var many []string
	for i := range 9 {
		many = append(many, writePNG(t, filepath.Join(dir, fmt.Sprintf("m%d.png", i)), 1920, 1080, fmt.Sprint(i)))
	}
	tests := []struct {
		name string
		args MicrosoftUploadImagesArgs
		want string
	}{
		{"no files", MicrosoftUploadImagesArgs{Type: "Screenshot"}, "no files given"},
		{"unknown type", MicrosoftUploadImagesArgs{Type: "Banner", Files: []string{good}}, "unknown image type"},
		{"missing file", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{filepath.Join(dir, "nope.png")}}, "en-us Screenshot"},
		{"not a PNG", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{fake}}, "is not a PNG"},
		{"too small", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{small}}, "between 1366×768 and 3840×2160"},
		{"wrong size", MicrosoftUploadImagesArgs{Type: "Icon", Files: []string{logo}}, "must be 300×300"},
		{"duplicate", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{good, same}}, "are the same image"},
		{"too many", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: many}, "would hold 11 images; the Store takes 10"},
		{"slot taken", MicrosoftUploadImagesArgs{Type: "StoreLogoSquare", Files: []string{logo}}, "pass --replace"},
		{"no such position", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{good}, Replace: []int{3}}, "position 3"},
		{"captions do not match", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{good}, Captions: []string{"a", "b"}}, "one per file"},
		{"caption too long", MicrosoftUploadImagesArgs{Type: "Screenshot", Files: []string{good}, Captions: []string{strings.Repeat("a", 201)}}, "the limit is 200"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.args.AppID, tc.args.Locale = testAppID, "en-us"
			if _, err := runMicrosoftUploadImages(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := runMicrosoftReorderImages(t.Context(), f.client, MicrosoftReorderImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Order: []int{2}}); err == nil || !strings.Contains(err.Error(), "1 of 2 positions") {
		t.Errorf("a partial order = %v", err)
	}
	if _, err := runMicrosoftDeleteImages(t.Context(), f.client, MicrosoftDeleteImagesArgs{AppID: testAppID, Locale: "de-de", Type: "Screenshot", Positions: []int{1}}); err == nil || !strings.Contains(err.Error(), "without screenshots") {
		t.Errorf("deleting the last screenshot = %v", err)
	}
}

// TestMicrosoftBulkRemovalTakesTwoConfirmations covers more than one image at
// once, and every command that can empty a type.
func TestMicrosoftBulkRemovalTakesTwoConfirmations(t *testing.T) {
	for name, stage := range map[string]func(f *submissionFake) WriteResult{
		"two of three": func(f *submissionFake) WriteResult {
			base := f.published.baseListing("en-us")
			base["images"] = append(jsonList(base["images"]), map[string]any{"fileName": "third.png", "imageType": "Screenshot"})
			return preview(f, runMicrosoftDeleteImages, MicrosoftDeleteImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Positions: []int{1, 2}})
		},
		"the only logo": func(f *submissionFake) WriteResult {
			return preview(f, runMicrosoftDeleteImages, MicrosoftDeleteImagesArgs{AppID: testAppID, Locale: "en-us", Type: "StoreLogoSquare", Positions: []int{1}})
		},
		"sync without a logo": func(f *submissionFake) WriteResult {
			dir := t.TempDir()
			writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/1.png"), 1920, 1080, "x")
			return preview(f, runMicrosoftSyncListing, MicrosoftSyncListingArgs{AppID: testAppID, Dir: dir, Images: true, DeleteMissing: true})
		},
		"sync that keeps one of three": func(f *submissionFake) WriteResult {
			dir := t.TempDir()
			path := writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/1.png"), 1920, 1080, "kept")
			writePNG(t, filepath.Join(dir, "en-us/images/StoreLogoSquare.png"), 1080, 1080, "logo")
			rule, _ := packagedSchema.imageRule("Screenshot")
			file, err := stageMicrosoftImage(path, "en-us", rule)
			if err != nil {
				t.Fatal(err)
			}
			base := f.published.baseListing("en-us")
			base["images"] = append(jsonList(base["images"]), map[string]any{"fileName": file.Name, "imageType": "Screenshot"})
			return preview(f, runMicrosoftSyncListing, MicrosoftSyncListingArgs{AppID: testAppID, Dir: dir, Images: true, DeleteMissing: true})
		},
		"one in each of two locales": func(f *submissionFake) WriteResult {
			dir := t.TempDir()
			writePNG(t, filepath.Join(dir, "en-us/images/StoreLogoSquare.png"), 1080, 1080, "logo")
			writePNG(t, filepath.Join(dir, "de-de/images/StoreLogoSquare.png"), 1080, 1080, "logo")
			base := f.published.baseListing("de-de")
			base["images"] = append(jsonList(base["images"]), map[string]any{"fileName": "logo-de.png", "imageType": "StoreLogoSquare"})
			return preview(f, runMicrosoftSyncListing, MicrosoftSyncListingArgs{AppID: testAppID, Dir: dir, Images: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSubmissionFake(t)
			f.mustConfirmTwice(stage(f).ConfirmToken)
		})
	}
}

// TestMicrosoftRefusesPricesTheAPICannotKeep is the pricing Partner Center uses
// for new prices. It applies to every write, and again when confirming.
func TestMicrosoftRefusesPricesTheAPICannotKeep(t *testing.T) {
	for _, price := range []any{"Base", "", nil} {
		f := newSubmissionFake(t)
		res := preview(f, runMicrosoftUpdateListing, releaseNotesEdit)
		jsonObject(f.published["pricing"])["priceId"] = price
		if _, err := runMicrosoftUpdateListing(t.Context(), f.client, releaseNotesEdit); err == nil || !strings.Contains(err.Error(), "make this change in Partner Center") {
			t.Errorf("%v: preview = %v", price, err)
		}
		if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "make this change in Partner Center") || len(f.calls) != 0 {
			t.Errorf("%v: confirm = %v after %v", price, err, f.calls)
		}
	}
}

// TestMicrosoftMarketsWithoutABasePrice is an app sold only where it has a
// price of its own, so a market nobody mentioned is not for sale.
func TestMicrosoftMarketsWithoutABasePrice(t *testing.T) {
	f := newSubmissionFake(t)
	jsonObject(f.published["pricing"])["priceId"] = microsoftNotAvailable
	for _, market := range []string{"DE", "CN"} {
		if _, err := runMicrosoftUpdateDetails(t.Context(), f.client, MicrosoftUpdateDetailsArgs{AppID: testAppID, IncludeMarkets: []string{market}}); err == nil || !strings.Contains(err.Error(), "no base price to sell at in "+market) {
			t.Errorf("including %s = %v", market, err)
		}
	}
	for _, args := range []MicrosoftUpdateDetailsArgs{{IncludeMarkets: []string{"US"}}, {ExcludeMarkets: []string{"DE"}}} {
		args.AppID = testAppID
		if res, err := runMicrosoftUpdateDetails(t.Context(), f.client, args); err != nil || res.ConfirmToken != "" {
			t.Errorf("%+v = %+v, %v", args, res, err)
		}
	}
}

// TestMicrosoftRecognizesItsOwnUploads starts from an app whose second
// screenshot came from an earlier upload.
func TestMicrosoftRecognizesItsOwnUploads(t *testing.T) {
	f := newSubmissionFake(t)
	dir := t.TempDir()
	shot := writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/1.png"), 1920, 1080, "shot")
	rule, _ := packagedSchema.imageRule("Screenshot")
	staged, err := stageMicrosoftImage(shot, "en-us", rule)
	if err != nil {
		t.Fatal(err)
	}
	jsonObject(jsonList(f.published.baseListing("en-us")["images"])[2])["fileName"] = staged.Name
	args := MicrosoftUploadImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Files: []string{shot}}

	if _, err := runMicrosoftUploadImages(t.Context(), f.client, args); err == nil || !strings.Contains(err.Error(), "already there at position 2") {
		t.Errorf("uploading it again = %v", err)
	}
	// In its own place, it is a way to change the caption.
	args.Replace = []int{2}
	if res, err := runMicrosoftUploadImages(t.Context(), f.client, args); err != nil || res.ConfirmToken != "" {
		t.Errorf("replacing it with itself = %+v, %v", res, err)
	}
	args.Captions = []string{"New caption"}
	res := preview(f, runMicrosoftUploadImages, args)
	if !strings.Contains(res.Preview, `caption "New caption"`) {
		t.Errorf("preview:\n%s", res.Preview)
	}
	f.mustConfirm(res.ConfirmToken)
	if diff := imagesOfType(jsonList(f.draft.baseListing("en-us")["images"]), "Screenshot"); diff[1].Caption != "New caption" || diff[1].FileName != staged.Name || f.archive != nil {
		t.Errorf("images = %+v, archive = %v", diff, f.archive)
	}

	f.draft, f.calls = nil, nil
	writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/2.png"), 1920, 1080, "shot")
	if _, err := runMicrosoftSyncListing(t.Context(), f.client, MicrosoftSyncListingArgs{AppID: testAppID, Dir: dir, Images: true}); err == nil || !strings.Contains(err.Error(), "are the same image") {
		t.Errorf("syncing a duplicate = %v", err)
	}
}

func TestMicrosoftChangedFileIsRefused(t *testing.T) {
	f := newSubmissionFake(t)
	path := writePNG(t, filepath.Join(t.TempDir(), "a.png"), 1920, 1080, "before")
	res := preview(f, runMicrosoftUploadImages, MicrosoftUploadImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Files: []string{path}})
	writePNG(t, path, 1920, 1080, "after!")
	t.Setenv("TMPDIR", t.TempDir())
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "changed since the preview") {
		t.Errorf("error = %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v, want no draft", f.calls)
	}
	if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
		t.Errorf("the upload archive was left in %s", os.TempDir())
	}
}

func TestMicrosoftUploadRetriesStorage(t *testing.T) {
	f := newSubmissionFake(t)
	path := writePNG(t, filepath.Join(t.TempDir(), "a.png"), 1920, 1080, "x")
	res := preview(f, runMicrosoftUploadImages, MicrosoftUploadImagesArgs{AppID: testAppID, Locale: "en-us", Type: "Screenshot", Files: []string{path}})
	failed := false
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "BLOB block" || failed {
			return false
		}
		failed = true
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	}
	f.mustConfirm(res.ConfirmToken)
	if !failed || len(f.archive) != 1 {
		t.Errorf("archive = %v", f.archive)
	}
}

// TestMicrosoftUploadErrorHidesTheAddress covers failures below HTTP, where
// Go's own error quotes the whole URL.
func TestMicrosoftUploadErrorHidesTheAddress(t *testing.T) {
	f := newSubmissionFake(t)
	f.client.upload.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("connection reset")
	})
	archive := writePNG(t, filepath.Join(t.TempDir(), "a.zip"), 1, 1, "x")
	err := f.client.uploadArchive(t.Context(), "https://storage.example/container/upload.zip?"+testSignature, archive)
	if err == nil || !strings.Contains(err.Error(), "connection reset") || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "storage.example") {
		t.Errorf("error = %v", err)
	}
	f.client.cfg.BaseURL = defaultMicrosoftBaseURL
	for _, address := range []string{"", "http://storage.example/x?" + testSignature, "://" + testSignature} {
		if err := f.client.uploadArchive(t.Context(), address, archive); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: %v", address, err)
		}
	}
}

func TestMicrosoftTrailers(t *testing.T) {
	dir := t.TempDir()
	thumb := writePNG(t, filepath.Join(dir, "thumb.png"), 1920, 1080, "thumb")
	video := filepath.Join(dir, "tour.mp4")
	if err := os.WriteFile(video, []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	upload := MicrosoftUploadTrailerArgs{AppID: testAppID, Video: video, Thumbnail: thumb, Title: "Tour", Locales: []string{"en-US"}}

	t.Run("add, then everything else stays", func(t *testing.T) {
		f := newSubmissionFake(t)
		res := preview(f, runMicrosoftUploadTrailer, upload)
		if !strings.Contains(res.Preview, "1. keep intro.mp4") || !strings.Contains(res.Preview, `en-us: title "Tour"`) {
			t.Errorf("preview:\n%s", res.Preview)
		}
		f.mustConfirm(res.ConfirmToken)
		trailers := jsonList(f.draft["trailers"])
		if len(trailers) != 2 || jsonText(jsonObject(trailers[0])["videoFileId"]) != "51" {
			t.Fatalf("trailers = %v", trailers)
		}
		added := readTrailer(trailers[1], 2)
		if string(f.archive[added.VideoFile]) != "video" || len(f.archive[added.Locales[0].ThumbnailFile]) == 0 {
			t.Errorf("archive = %v for %+v", f.archive, added)
		}
	})
	t.Run("delete", func(t *testing.T) {
		f := newSubmissionFake(t)
		res := preview(f, runMicrosoftDeleteTrailers, MicrosoftDeleteTrailersArgs{AppID: testAppID, Positions: []int{1}})
		if !strings.Contains(res.Preview, "REMOVE intro.mp4") {
			t.Errorf("preview:\n%s", res.Preview)
		}
		f.mustConfirmTwice(res.ConfirmToken) // it is the only trailer
		if len(jsonList(f.draft["trailers"])) != 0 {
			t.Error("the trailer is still there")
		}
	})
	t.Run("reorder", func(t *testing.T) {
		f := newSubmissionFake(t)
		f.published["trailers"] = append(jsonList(f.published["trailers"]), map[string]any{"videoFileName": "second.mp4", "trailerAssets": map[string]any{}})
		res := preview(f, runMicrosoftReorderTrailers, MicrosoftReorderTrailersArgs{AppID: testAppID, Order: []int{2, 1}})
		f.mustConfirm(res.ConfirmToken)
		if first := readTrailer(jsonList(f.draft["trailers"])[0], 1); first.VideoFile != "second.mp4" {
			t.Errorf("first trailer = %+v", first)
		}
	})
	t.Run("same video, new title", func(t *testing.T) {
		f := newSubmissionFake(t)
		staged, err := stageMicrosoftVideo(video)
		if err != nil {
			t.Fatal(err)
		}
		jsonObject(jsonList(f.published["trailers"])[0])["videoFileName"] = staged.Name
		again := upload
		if _, err := runMicrosoftUploadTrailer(t.Context(), f.client, again); err == nil || !strings.Contains(err.Error(), "already one of the app's trailers") {
			t.Errorf("error = %v", err)
		}
		again.Replace, again.Locales = 1, []string{"en-us", "de-de"}
		preview(f, runMicrosoftUploadTrailer, again)
	})
	t.Run("rules", func(t *testing.T) {
		f := newSubmissionFake(t)
		partial, avi, untitled := upload, upload, upload
		partial.Replace, avi.Video, untitled.Title = 1, "tour.avi", ""
		for want, args := range map[string]MicrosoftUploadTrailerArgs{
			"also shown in de-de": partial, "not an .mp4 or .mov": avi, "a trailer needs": untitled,
		} {
			if _, err := runMicrosoftUploadTrailer(t.Context(), f.client, args); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want %q", err, want)
			}
		}
		f.advanced = false
		if _, err := runMicrosoftUploadTrailer(t.Context(), f.client, upload); err == nil || !strings.Contains(err.Error(), "no permission for trailers") {
			t.Errorf("error = %v", err)
		}
	})
}

// --- properties ---

func TestMicrosoftUpdateDetails(t *testing.T) {
	f := newSubmissionFake(t)
	off := false
	res := preview(f, runMicrosoftUpdateDetails, MicrosoftUpdateDetailsArgs{
		AppID: testAppID, Category: "Productivity", PublishMode: "manual", GameDVR: &off, CertificationNotes: "login: s3cret",
		ExcludeMarkets: []string{"br"}, IncludeMarkets: []string{"CN"}, Clear: []string{"hardware_preferences"},
	})
	for _, want := range []string{"stop selling in: BR", "at the base price, in: CN", "every market except BR", "waits after certification until you publish", "game_dvr: \"true\" → \"false\""} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview does not say %q:\n%s", want, res.Preview)
		}
	}
	// Testers get logins in these notes, and the summary goes to the audit log.
	if strings.Contains(res.Preview, "s3cret") || strings.Contains(res.Preview, "hunter2") {
		t.Errorf("the preview shows the certification notes:\n%s", res.Preview)
	}
	f.mustConfirm(res.ConfirmToken)
	diff := submissionDifferences(f.published, f.draft)
	want := []string{
		"applicationCategory", "hardwarePreferences", "isGameDvrEnabled", "notesForCertification",
		"pricing.marketSpecificPricings.BR", "pricing.marketSpecificPricings.CN", "targetPublishMode",
	}
	if !slices.Equal(diff, want) {
		t.Errorf("the submission differs in %v", diff)
	}
}

func TestMicrosoftDetailsRules(t *testing.T) {
	f := newSubmissionFake(t)
	for want, args := range map[string]MicrosoftUpdateDetailsArgs{
		"nothing to change":         {},
		"is not in the API's form":  {Category: "Books & reference"},
		"visibility cannot be":      {Visibility: "secret"},
		"publish_mode cannot be":    {PublishMode: "SpecificDate"},
		"is in the past":            {PublishAt: "2020-01-01T00:00:00Z"},
		"is not a time with a zone": {PublishAt: "2099-01-01"},
		"a mode of its own":         {PublishAt: "2099-01-01T00:00:00Z", PublishMode: "manual"},
		"two-letter country code":   {ExcludeMarkets: []string{"USA"}},
		"US has its own price":      {ExcludeMarkets: []string{"US"}},
		"both excluded and":         {ExcludeMarkets: []string{"BR"}, IncludeMarkets: []string{"br"}},
		"cannot be cleared":         {Clear: []string{"category"}},
		"hardware_preferences cann": {HardwarePreferences: []string{"Pen"}},
	} {
		args.AppID = testAppID
		if _, err := runMicrosoftUpdateDetails(t.Context(), f.client, args); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
	res := preview(f, runMicrosoftUpdateDetails, MicrosoftUpdateDetailsArgs{AppID: testAppID, PublishAt: "2099-01-01T02:00:00+02:00"})
	if !strings.Contains(res.Preview, "goes live at 2099-01-01T00:00:00Z") {
		t.Errorf("preview:\n%s", res.Preview)
	}
	f.mustConfirm(res.ConfirmToken)
}

// --- sync ---

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestMicrosoftSyncSeveralLocales(t *testing.T) {
	f := newSubmissionFake(t)
	dir := writeTree(t, map[string]string{
		"en-US/release_notes.txt": "Faster startup\r\nFewer bugs\n",
		"en-US/features.txt":      "Offline\n\nDark mode\n",
		"de-DE/release_notes.txt": "Schneller\n",
		"fr-FR/title.txt":         "Contoso FR", "fr-FR/description.txt": "Une liseuse",
	})
	writePNG(t, filepath.Join(dir, "en-US/images/Screenshot/01.png"), 1920, 1080, "en")
	writePNG(t, filepath.Join(dir, "en-US/images/StoreLogoSquare.png"), 1080, 1080, "logo")
	writePNG(t, filepath.Join(dir, "fr-FR/images/Screenshot/01.png"), 1920, 1080, "fr")
	args := MicrosoftSyncListingArgs{AppID: testAppID, Dir: dir, Images: true, AddLocales: true}

	res := preview(f, runMicrosoftSyncListing, args)
	if !strings.Contains(res.Preview, "fr-fr: new listing") {
		t.Errorf("preview:\n%s", res.Preview)
	}
	f.mustConfirm(res.ConfirmToken)
	if strings.Count(strings.Join(f.calls, ","), "commit") != 1 {
		t.Errorf("calls = %v, want one submission for every locale", f.calls)
	}
	if got := jsonText(f.draft.baseListing("en-us")["releaseNotes"]); got != "Faster startup\nFewer bugs" {
		t.Errorf("release notes = %q", got)
	}
	if got := fieldText(f.draft.baseListing("en-us")["features"]); got != "Offline | Dark mode" {
		t.Errorf("features = %q", got)
	}
	// The directory's screenshot comes first and published ones stay; the logo
	// has one slot, so the file takes it over.
	if got := f.names("en-us", "Screenshot"); !strings.HasSuffix(got, ",home.png,settings.png") {
		t.Errorf("screenshots = %s", got)
	}
	if got := f.names("en-us", "StoreLogoSquare"); strings.Contains(got, "logo.png") {
		t.Errorf("logo = %s", got)
	}
	if jsonText(f.draft.baseListing("de-de")["description"]) != "Ein E-Reader" || f.names("de-de", "Screenshot") != "start.png" {
		t.Error("de-de lost content the directory does not mention")
	}

	// Once published, the same directory is a no-op: uploaded images are
	// recognized by the hash in their name.
	f.published, f.draft = f.draft, nil
	f.published["id"] = "100"
	again, err := runMicrosoftSyncListing(t.Context(), f.client, args)
	if err != nil || again.ConfirmToken != "" {
		t.Errorf("second sync = %+v, %v", again, err)
	}
	// Removing the rest takes the flag.
	f.calls = nil
	args.DeleteMissing, args.Locales = true, []string{"en-us"}
	if res = preview(f, runMicrosoftSyncListing, args); !strings.Contains(res.Preview, "REMOVE home.png") {
		t.Errorf("preview:\n%s", res.Preview)
	}
}

func TestMicrosoftSyncRules(t *testing.T) {
	f := newSubmissionFake(t)
	tests := []struct {
		name  string
		files map[string]string
		args  MicrosoftSyncListingArgs
		want  string
	}{
		{"misspelled field", map[string]string{"en-us/relase_notes.txt": "x"}, MicrosoftSyncListingArgs{}, "unknown listing field"},
		{"Partner Center field", map[string]string{"en-us/privacy_policy.txt": "x"}, MicrosoftSyncListingArgs{}, "only be changed in Partner Center"},
		{"stray file", map[string]string{"en-us/readme.md": "x"}, MicrosoftSyncListingArgs{}, "neither a listing field"},
		{"unknown image type", map[string]string{"en-us/images/banner.png": "x"}, MicrosoftSyncListingArgs{}, "unknown image type"},
		{"new locale without the flag", map[string]string{"fr-fr/title.txt": "x"}, MicrosoftSyncListingArgs{}, "pass --add-locales"},
		{"new locale without a screenshot", map[string]string{"fr-fr/title.txt": "x", "fr-fr/description.txt": "y"}, MicrosoftSyncListingArgs{AddLocales: true, Images: true}, "at least one screenshot"},
		{"locale not in the directory", map[string]string{"en-us/title.txt": "x"}, MicrosoftSyncListingArgs{Locales: []string{"de-de"}}, "no directory for de-de"},
		{"cleared description", map[string]string{"en-us/description.txt": ""}, MicrosoftSyncListingArgs{}, "cannot be cleared"},
		{"delete without images", map[string]string{"en-us/title.txt": "x"}, MicrosoftSyncListingArgs{DeleteMissing: true}, "pass --images"},
		{"delete every screenshot", map[string]string{"en-us/title.txt": "x"}, MicrosoftSyncListingArgs{DeleteMissing: true, Images: true}, "without screenshots"},
		{"broken image", map[string]string{"de-de/images/Screenshot/1.png": "x"}, MicrosoftSyncListingArgs{Images: true}, "de-de Screenshot"},
		{"empty directory", nil, MicrosoftSyncListingArgs{}, "no locale directories"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.args.AppID, tc.args.Dir = testAppID, writeTree(t, tc.files)
			if _, err := runMicrosoftSyncListing(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// --- reads ---

func TestMicrosoftReadsShowThePublishedVersion(t *testing.T) {
	f := newSubmissionFake(t)
	f.draft = f.copyOf(f.published)
	f.draft["id"], f.draft["status"] = "200", microsoftCommitStarted
	f.draft.baseListing("en-us")["title"] = "Draft title"
	f.statuses = []string{"CertificationFailed"}

	listing, err := runMicrosoftListing(t.Context(), f.client, MicrosoftListingArgs{AppID: testAppID, Locale: "EN-us"})
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Listings) != 1 || listing.Listings[0].Title != "Contoso" || listing.Listings[0].Images != 3 || listing.Listings[0].Keywords[0] != "epub" {
		t.Errorf("listing = %+v", listing.Listings)
	}
	if listing.Pending == nil || listing.Pending.Stage != "rejected" || !strings.Contains(listing.completeness(), "200 is CertificationFailed") {
		t.Errorf("pending = %+v", listing.Pending)
	}
	images, err := runMicrosoftImages(t.Context(), f.client, MicrosoftImagesArgs{AppID: testAppID, Locale: "en-us", Type: "screenshot"})
	if err != nil || len(images.Images) != 2 || images.Images[1].FileName != "settings.png" || images.Images[1].Position != 2 {
		t.Errorf("images = %+v, %v", images.Images, err)
	}
	trailers, err := runMicrosoftTrailers(t.Context(), f.client, MicrosoftTrailersArgs{AppID: testAppID})
	if err != nil || len(trailers.Trailers) != 1 || trailers.Trailers[0].Locales[0].ThumbnailFile != "intro-de.png" {
		t.Errorf("trailers = %+v, %v", trailers.Trailers, err)
	}
	details, err := runMicrosoftDetails(t.Context(), f.client, MicrosoftDetailsArgs{AppID: testAppID})
	if err != nil || details.ExcludedMarkets[0] != "CN" || details.MarketsWithPrice[0] != "US" || !details.GameDVR {
		t.Errorf("details = %+v, %v", details, err)
	}
	if len(f.calls) != 0 {
		t.Errorf("reading wrote: %v", f.calls)
	}

	f.published, f.draft = nil, nil
	listing, err = runMicrosoftListing(t.Context(), f.client, MicrosoftListingArgs{AppID: testAppID, Locale: "en-us"})
	if err != nil || listing.Message == "" || len(listing.Listings) != 0 {
		t.Errorf("unpublished app = %+v, %v", listing, err)
	}
}

func TestMicrosoftReadsRenderAsRows(t *testing.T) {
	f := newSubmissionFake(t)
	app := MicrosoftSubmissionStatusArgs{AppID: testAppID}
	listing, err1 := runMicrosoftListing(t.Context(), f.client, MicrosoftListingArgs{AppID: testAppID})
	images, err2 := runMicrosoftImages(t.Context(), f.client, MicrosoftImagesArgs{AppID: testAppID})
	trailers, err3 := runMicrosoftTrailers(t.Context(), f.client, MicrosoftTrailersArgs{AppID: testAppID})
	details, err4 := runMicrosoftDetails(t.Context(), f.client, MicrosoftDetailsArgs{AppID: testAppID})
	status, err5 := runMicrosoftSubmissionStatus(t.Context(), f.client, app)
	if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
		t.Fatal(err)
	}
	for want, res := range map[string]any{
		"de-de,Contoso DE,,,1":                                listing,
		"en-us,Screenshot,2,settings.png,Settings":            images,
		"1,intro.mp4,en-us,Intro,intro.png":                   trailers,
		"Contoso,BooksAndReference_EReader,Public,Immediate,": details,
		"9NBLGGH4R315,Contoso,100,Published,published":        status,
	} {
		var out bytes.Buffer
		if err := printResult(&out, "csv", res); err != nil || !strings.Contains(out.String(), want) {
			t.Errorf("csv lacks %q: %v\n%s", want, err, out.String())
		}
	}
}

func TestMicrosoftPublicationEffects(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ sub, want string }{
		{`{"visibility":"Hidden","targetPublishMode":"Manual"}`, "Markets: every market\nVisibility: Hidden\nPublication: waits after certification"},
		{`{"targetPublishMode":"SpecificDate","targetPublishDate":"2026-07-01T00:00:00Z"}`, "goes live at 2026-07-01T00:00:00Z or after certification"},
		{`{"targetPublishMode":"SpecificDate","targetPublishDate":"2026-05-01T00:00:00Z"}`, "its publication date has passed"},
		{`{"targetPublishMode":"New"}`, `publish mode "New"`},
		{`{"pricing":{"priceId":"NotAvailable","marketSpecificPricings":{"US":"Tier2"}}}`, "Markets: only US"},
		{`{"pricing":{"priceId":"NotAvailable"}}`, "no market by default"},
		{`{"pricing":{"priceId":"Free","marketSpecificPricings":{"US":"Base","CN":"NotAvailable","BR":"NotAvailable"}}}`, "every market except BR, CN"},
	} {
		if got := decodeSubmission(t, tc.sub).describeEffects(now); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q does not say %q", tc.sub, got, tc.want)
		}
	}
}

func TestMicrosoftSubmissionStatus(t *testing.T) {
	f := newSubmissionFake(t)
	args := MicrosoftSubmissionStatusArgs{AppID: testAppID}
	got, err := runMicrosoftSubmissionStatus(t.Context(), f.client, args)
	if err != nil || got.SubmissionID != "100" || got.Stage != "published" || got.Message == "" {
		t.Errorf("status = %+v, %v", got, err)
	}
	f.draft = microsoftSubmission{"id": "200", "status": "x"}
	for status, stage := range map[string]string{
		"CommitStarted": "pending_certification", "Certification": "pending_certification", "CommitFailed": "rejected",
		"CertificationFailed": "rejected", "PendingPublication": "awaiting_publication", "Release": "publishing",
		"PublishFailed": "publication_failed", "SomethingNew": "unknown",
	} {
		f.statuses = []string{status}
		got, err := runMicrosoftSubmissionStatus(t.Context(), f.client, args)
		if err != nil || got.SubmissionID != "200" || got.PublishedSubmissionID != "100" || got.Status != status || got.Stage != stage || got.Errors[0].Code != "InvalidArchive" {
			t.Errorf("%s: %+v, %v", status, got, err)
		}
	}
	args.SubmissionID = "999"
	if _, err := runMicrosoftSubmissionStatus(t.Context(), f.client, args); err == nil || !strings.Contains(err.Error(), "no submission 999") {
		t.Errorf("error = %v", err)
	}
}

// --- CLI ---

// TestMicrosoftWriteFromTheCLI goes through the flags and `rollout confirm`,
// which has to find its way back to this platform by token alone.
func TestMicrosoftWriteFromTheCLI(t *testing.T) {
	f := newSubmissionFake(t)
	t.Setenv("MICROSOFT_API_BASE_URL", f.store.URL)
	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		rootCmd.SetArgs(append(args, "--config", configPath))
		rootCmd.SetOut(&out)
		rootCmd.SetErr(io.Discard)
		t.Cleanup(func() { rootCmd.SetArgs(nil); rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
		err := rootCmd.ExecuteContext(t.Context())
		return out.String(), err
	}

	if _, err := run("microsoft", "listing", "set", "--app", testAppID, "--locale", "en-us", "--title", ""); err == nil || !strings.Contains(err.Error(), "--title is empty") {
		t.Errorf("an empty flag = %v", err)
	}
	out, err := run("microsoft", "details", "set", "--app", testAppID, "--game-dvr=false")
	if err != nil {
		t.Fatal(err)
	}
	var staged WriteResult
	if err := json.Unmarshal([]byte(out), &staged); err != nil || staged.ConfirmToken == "" {
		t.Fatalf("output = %s", out)
	}
	if out, err = run("confirm", staged.ConfirmToken); err != nil || !strings.Contains(out, `"applied": true`) {
		t.Fatalf("confirm = %s, %v", out, err)
	}
	if diff := submissionDifferences(f.published, f.draft); !slices.Equal(diff, []string{"isGameDvrEnabled"}) {
		t.Errorf("the submission differs in %v", diff)
	}
}

// A version of rollout that does not know one of the staged changes must not
// apply the others.
func TestMicrosoftWriteFromANewerVersion(t *testing.T) {
	f := newSubmissionFake(t)
	for dispatch, payload := range map[string]string{
		dispatchMicrosoftSubmission: `{"app_id":"` + testAppID + `","base_submission_id":"100","edits":{"discounts":{"base":"Free"}}}`,
		dispatchExeSubmit:           `{"app_id":"` + testAppID + `","discounts":true}`,
	} {
		_, err := f.client.applyMutation(t.Context(), &PendingMutation{Dispatch: dispatch, Payload: json.RawMessage(payload)})
		if err == nil || !strings.Contains(err.Error(), `"discounts"`) || !strings.Contains(err.Error(), "another version") {
			t.Errorf("%s: error = %v", dispatch, err)
		}
	}
	if len(f.calls) != 0 {
		t.Errorf("calls = %v", f.calls)
	}
}
