package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testExeID  = "12345678-1234-1234-1234-123456789012"
	testSeller = "4242"
)

// exeDraftJSON is a complete draft. The keys of two properties are spelled as
// Microsoft's own client has them, not as the documentation does, and one field
// is unknown to rollout.
const exeDraftJSON = `{
  "listings": {
    "en-us": {"language": "en-us", "description": "A tool", "whatsNew": "First release", "productFeatures": ["Fast"], "searchTerms": ["tool"],
      "additionalLicenseTerms": "MIT", "requirements": [{"minimumHardware": "Pentium4"}], "futureField": "keep"},
    "de-de": {"language": "de-de", "description": "Ein Werkzeug", "whatsNew": "Erste Version", "additionalLicenseTerms": "MIT"}
  },
  "properties": {"isPrivacyPolicyRequired": true, "privacyPolicyUrl": "https://contoso.com/privacy", "webSite": "https://contoso.com",
    "supportContactInfo": "help@contoso.com", "certificationNotes": "login: hunter2", "category": "DeveloperTools", "subCategory": "Database",
    "productDeclarations": {"dependsOnDriversOrNT": true, "accessibilitySupport": false, "penAndInkSupport": false},
    "isSystemFeatureRequired": [{"isRequired": true, "isRecommended": false, "hardwareItemType": "Touch"}, {"isRequired": false, "isRecommended": true, "hardwareItemType": "Mouse"}],
    "systemRequirementDetails": [{"minimumRequirement": "1GB", "recommendedRequirement": "4GB", "hardwareItemType": "Memory"}]},
  "availability": {"markets": ["US", "DE", "BR"], "discoverability": "DISCOVERABLE", "enableInFutureMarkets": true, "pricing": "PAID", "freeTrial": "NO_FREE_TRIAL"},
  "assets": {
    "en-us": {"screenshots": [{"id": "s1", "w": 1920, "h": 1080}, {"id": "s2", "w": 1920, "h": 1080}, {"id": "s3", "w": 1366, "h": 768}], "storeLogos": [{"id": "l1", "w": 1080, "h": 1080}]},
    "de-de": {"screenshots": [{"id": "d1", "w": 1920, "h": 1080}], "storeLogos": [{"id": "l2", "w": 1080, "h": 1080}, {"id": "l3", "w": 720, "h": 1080}]}
  },
  "packages": [{"packageId": "p1", "packageUrl": "https://contoso.com/setup.exe?token=s3cret", "packageType": "exe", "isSilentInstall": false, "installerParameters": "/S CONFIGURL=https://contoso.com/config?channel=s3cret", "genericDocUrl": "https://contoso.com/errors", "languages": ["en-us"], "architectures": ["X64"]}]
}`

type exeFakeAsset struct {
	ID string `json:"id"`
	W  int    `json:"w"`
	H  int    `json:"h"`
}

type exeFakeDraft struct {
	Listings     map[string]map[string]any            `json:"listings"`
	Properties   map[string]any                       `json:"properties"`
	Availability map[string]any                       `json:"availability"`
	Assets       map[string]map[string][]exeFakeAsset `json:"assets"`
	Packages     []map[string]any                     `json:"packages"`
}

// exeFake is an account with one MSI or EXE app and its one draft.
type exeFake struct {
	t      *testing.T
	mu     sync.Mutex
	store  *fakeStore
	client *MicrosoftClient
	draft  exeFakeDraft
	ready  bool
	// problems are what the status endpoint reports, as JSON.
	problems string
	// ongoing is the submission the API names as in progress, and submissions
	// how each is doing.
	ongoing     string
	submissions map[string]string
	// calls records every write, such as "PATCH /metadata", and bodies what
	// each of them sent.
	calls  []string
	bodies []map[string]any
	// intercept runs before the default behavior and returns true to replace it.
	intercept func(w http.ResponseWriter, r *http.Request, call string) bool
	// blobs holds image contents by asset ID. created counts new assets.
	blobs map[string][]byte
	// removed remembers images taken out of the draft, unless forgets is set:
	// Microsoft does not say whether such an image can be put back.
	removed map[string]exeFakeAsset
	forgets bool
	// busy is how many status requests a write keeps the draft processing for,
	// and left how many of those are still to come.
	busy, left int
	slots      map[string]exeFakeAsset
	created    int
	// installers holds what each address outside Partner Center leads to.
	installers map[string][]byte
}

func newExeFake(t *testing.T) *exeFake {
	t.Helper()
	setMicrosoftEnv(t)
	t.Setenv(microsoftSellerEnv, testSeller)
	for _, v := range []*time.Duration{&retryBaseDelay, &microsoftPollInterval} {
		original := *v
		*v = time.Millisecond
		t.Cleanup(func() { *v = original })
	}
	f := &exeFake{t: t, ready: true, submissions: map[string]string{}, blobs: map[string][]byte{}, slots: map[string]exeFakeAsset{}, removed: map[string]exeFakeAsset{}}
	if err := json.Unmarshal([]byte(exeDraftJSON), &f.draft); err != nil {
		t.Fatal(err)
	}
	f.store = newFakeStore(t)
	f.store.exe = f.serve
	f.client = f.store.client(t, mustLoadMicrosoft(t))
	f.client.upload.Transport = handlerTransport(f.serveBlob)
	return f
}

func (f *exeFake) snapshot() string {
	f.t.Helper()
	data, err := json.Marshal(f.draft)
	if err != nil {
		f.t.Fatal(err)
	}
	return string(data)
}

func (f *exeFake) ok(w http.ResponseWriter, data any) {
	raw, err := json.Marshal(data)
	if err != nil {
		f.t.Error(err)
	}
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"isSuccess":true,"errors":[],"responseData":%s}`, raw))
}

// refuse answers the way the API does when a request is wrong: with HTTP 200.
func refuseExe(w http.ResponseWriter, message string) {
	raw, _ := json.Marshal(message)
	writeJSON(w, http.StatusOK, fmt.Sprintf(`{"isSuccess":false,"errors":[{"code":"badrequest","message":%s,"target":"listings"}]}`, raw))
}

func (f *exeFake) active() bool { return f.submissions[f.ongoing] == "INPROGRESS" }

func (f *exeFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := r.Header.Get("X-Seller-Account-Id"); got != testSeller {
		f.t.Errorf("seller ID sent as %q", got)
	}
	if got := r.Header.Get("Authorization"); got != "Bearer exe-token" {
		f.t.Errorf("authorization sent as %q", got)
	}
	path := strings.TrimPrefix(r.URL.Path, microsoftExePath+testExeID)
	call := r.Method + " " + path
	var body map[string]any
	if r.Method != http.MethodGet {
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.calls, f.bodies = append(f.calls, call), append(f.bodies, body)
	}
	if f.intercept != nil && f.intercept(w, r, call) {
		return
	}
	if r.Method != http.MethodGet {
		if f.active() {
			refuseExe(w, "a submission is active")
			return
		}
		if f.left > 0 {
			refuseExe(w, "the draft is still being processed")
			return
		}
		if !strings.HasSuffix(call, "/create") && (!strings.Contains(call, " /packages") || call == "POST /packages/commit") {
			f.left = f.busy
		}
	}
	switch {
	case call == "GET /status":
		if f.left > 0 {
			f.left--
			f.ok(w, map[string]any{"isReady": false})
			return
		}
		problems, ready := f.problems, f.ready
		if problems == "" {
			problems = "[]"
		}
		for locale := range f.draft.Listings {
			if len(f.draft.Assets[locale]["screenshots"]) == 0 {
				problems, ready = `[{"code":"incomplete","message":"a screenshot is missing","target":"listings"}]`, false
			}
		}
		writeJSON(w, http.StatusOK, fmt.Sprintf(`{"isSuccess":true,"errors":%s,"responseData":{"isReady":%t,"ongoingSubmissionId":%q}}`, problems, ready, f.ongoing))
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/submission/"):
		status := f.submissions[strings.Split(path, "/")[2]]
		if status == "" {
			writeJSON(w, http.StatusNotFound, `{"isSuccess":false,"errors":[{"code":"notfound","message":"no such submission"}]}`)
			return
		}
		f.ok(w, map[string]any{"publishingStatus": status, "hasFailed": status == "FAILED"})
	case call == "GET /metadata/listings":
		list := []any{}
		for _, locale := range slices.Sorted(maps.Keys(f.draft.Listings)) {
			list = append(list, f.draft.Listings[locale])
		}
		f.ok(w, map[string]any{"listings": list})
	case call == "GET /metadata/properties":
		f.ok(w, map[string]any{"properties": f.draft.Properties})
	case call == "GET /metadata/availability":
		f.ok(w, map[string]any{"availability": f.draft.Availability})
	case call == "GET /packages":
		f.ok(w, map[string]any{"packages": f.draft.Packages})
	case call == "PUT /packages":
		f.draft.Packages = nil
		for _, item := range jsonList(body["packages"]) {
			f.created++
			pkg := maps.Clone(jsonObject(item))
			if pkg["packageId"] != nil {
				f.t.Errorf("a package was sent with its ID: %v", pkg)
			}
			pkg["packageId"] = fmt.Sprintf("new%d", f.created)
			f.draft.Packages = append(f.draft.Packages, pkg)
		}
		f.ok(w, map[string]any{"ongoingSubmissionId": ""})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "/packages/"):
		i := slices.IndexFunc(f.draft.Packages, func(p map[string]any) bool { return "/packages/"+jsonText(p["packageId"]) == path })
		if i < 0 {
			writeJSON(w, http.StatusNotFound, `{"isSuccess":false,"errors":[{"code":"notfound","message":"no such package"}]}`)
			return
		}
		maps.Copy(f.draft.Packages[i], body)
		f.ok(w, map[string]any{"ongoingSubmissionId": ""})
	case call == "POST /packages/commit":
		f.ok(w, map[string]any{"pollingUrl": "/status"})
	case call == "GET /listings/assets":
		list := []any{}
		for _, locale := range slices.Sorted(maps.Keys(f.draft.Assets)) {
			set := map[string]any{"language": locale}
			for kind, assets := range f.draft.Assets[locale] {
				out := []any{}
				for _, asset := range assets {
					out = append(out, map[string]any{"id": asset.ID, "assetUrl": assetURL(asset.ID), "imageSize": map[string]any{"width": asset.W, "height": asset.H}})
				}
				set[kind] = out
			}
			list = append(list, set)
		}
		f.ok(w, map[string]any{"listingAssets": list})
	case call == "PATCH /metadata":
		f.patch(body)
		f.ok(w, map[string]any{"ongoingSubmissionId": ""})
	case call == "POST /listings/assets/create":
		f.ok(w, map[string]any{"listingAssets": f.createAssets(jsonObject(body["createAssetRequest"]))})
	case call == "PUT /listings/assets/commit":
		if problem := f.commitAssets(jsonObject(body["listingAssets"])); problem != "" {
			refuseExe(w, problem)
			return
		}
		f.ok(w, map[string]any{"ongoingSubmissionId": ""})
	case call == "POST /submit":
		f.ongoing = "900"
		f.submissions["900"] = "INPROGRESS"
		f.ok(w, map[string]any{"submissionId": "900", "ongoingSubmissionId": ""})
	default:
		f.t.Errorf("unexpected call %s", call)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func assetURL(id string) string { return "https://blobs.example/" + id + "?" + testSignature }

// patch merges the way the API documents: fields that are not sent stay, and
// what is sent replaces the whole value.
func (f *exeFake) patch(body map[string]any) {
	for _, item := range jsonList(body["listingsToAdd"]) {
		// A new listing comes with empty fields, also ones rollout has no name for.
		f.draft.Listings[jsonText(item)] = map[string]any{"language": item, "futureField": "", "futureFlag": false}
		f.draft.Assets[jsonText(item)] = map[string][]exeFakeAsset{}
	}
	if listing := jsonObject(body["listings"]); listing != nil {
		target := f.draft.Listings[jsonText(listing["language"])]
		if target == nil {
			f.t.Errorf("listing text was sent for %v, which does not exist", listing["language"])
			return
		}
		maps.Copy(target, listing)
	}
	for _, item := range jsonList(body["listingsToRemove"]) {
		delete(f.draft.Listings, jsonText(item))
		delete(f.draft.Assets, jsonText(item))
	}
	maps.Copy(f.draft.Properties, jsonObject(body["properties"]))
	maps.Copy(f.draft.Availability, jsonObject(body["availability"]))
}

func (f *exeFake) createAssets(counts map[string]any) map[string]any {
	out := map[string]any{"storeLogos": []any{}, "screenshots": []any{}}
	for kind, list := range map[string]string{"Logo": "storeLogos", "Screenshot": "screenshots"} {
		n, _ := counts[kind].(float64)
		for range int(n) {
			f.created++
			id := fmt.Sprintf("new%d", f.created)
			f.slots[id] = exeFakeAsset{ID: id}
			out[list] = append(jsonList(out[list]), map[string]any{
				"id": id, "httpMethod": "PUT",
				"primaryAssetUploadUrl":   "https://primary.example/" + id + "?" + testSignature,
				"secondaryAssetUploadUrl": "https://secondary.example/" + id + "?" + testSignature,
				"httpHeaders":             map[string]any{"x-ms-blob-type": "BlockBlob", "x-ms-tag": "from-the-api", "Content-Length": ""},
			})
		}
	}
	return out
}

func (f *exeFake) commitAssets(set map[string]any) string {
	locale := jsonText(set["language"])
	known := map[string]exeFakeAsset{}
	for _, assets := range f.draft.Assets[locale] {
		for _, asset := range assets {
			known[asset.ID] = asset
		}
	}
	current := maps.Clone(known)
	maps.Copy(known, f.slots)
	if !f.forgets {
		maps.Copy(known, f.removed)
	}
	next := map[string][]exeFakeAsset{}
	for _, kind := range []string{"storeLogos", "screenshots"} {
		for _, item := range jsonList(set[kind]) {
			ref := jsonObject(item)
			id, address := jsonText(ref["id"]), jsonText(ref["assetUrl"])
			asset, ok := known[id]
			if !ok || !strings.Contains(address, "/"+id+"?"+testSignature) {
				return fmt.Sprintf("asset %s at %s is not known", id, address)
			}
			if _, uploaded := f.slots[id]; uploaded && f.blobs[id] == nil {
				return "asset " + id + " was never uploaded"
			}
			next[kind] = append(next[kind], asset)
		}
	}
	f.draft.Assets[locale] = next
	maps.Copy(f.removed, current)
	return ""
}

// serveBlob stands in for the storage that images are kept in.
func (f *exeFake) serveBlob(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "" || r.Header.Get("X-Seller-Account-Id") != "" {
		f.t.Error("the storage service was sent Partner Center credentials")
	}
	if strings.HasSuffix(r.URL.Host, "contoso.com") {
		f.serveInstaller(w, r)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/")
	call := "BLOB " + r.Method + " " + r.URL.Host + "/" + id
	if f.intercept != nil && f.intercept(w, r, call) {
		return
	}
	if r.Method == http.MethodGet {
		if r.URL.Query().Get("sig") != "s3cret+signature" {
			f.t.Errorf("image read with query %q", r.URL.RawQuery)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if f.blobs[id] == nil {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(f.blobs[id])
		return
	}
	f.calls, f.bodies = append(f.calls, call), append(f.bodies, nil)
	if r.Header.Get("x-ms-blob-type") != "BlockBlob" || r.Header.Get("x-ms-tag") != "from-the-api" || r.URL.Query().Get("sig") != "s3cret+signature" {
		f.t.Errorf("upload with headers %v and query %q", r.Header, r.URL.RawQuery)
	}
	data, _ := io.ReadAll(r.Body)
	_, width, height, err := decodeImageHeader(data)
	if err != nil {
		f.t.Errorf("uploaded image: %v", err)
	}
	f.blobs[id], f.slots[id] = data, exeFakeAsset{ID: id, W: width, H: height}
	w.WriteHeader(http.StatusCreated)
}

// ids lists a locale's images of one API list.
func (f *exeFake) ids(locale, kind string) string {
	var out []string
	for _, asset := range f.draft.Assets[locale][kind] {
		out = append(out, asset.ID)
	}
	return strings.Join(out, " ")
}

func previewExe[A any](f *exeFake, run func(context.Context, *MicrosoftClient, A) (WriteResult, error), args A) WriteResult {
	f.t.Helper()
	before := f.snapshot()
	f.calls, f.bodies = nil, nil
	res, err := run(f.t.Context(), f.client, args)
	if err != nil {
		f.t.Fatalf("preview: %v", err)
	}
	if res.Applied || res.ConfirmToken == "" {
		f.t.Fatalf("preview = %+v, want a confirm token", res)
	}
	if len(f.calls) != 0 || f.snapshot() != before {
		f.t.Fatalf("the preview wrote: %v", f.calls)
	}
	return res
}

func (f *exeFake) confirm(token string) (ConfirmResult, error) {
	return runConfirm(f.t.Context(), f.client, token)
}

func (f *exeFake) mustConfirm(token string) ConfirmResult {
	f.t.Helper()
	res, err := f.confirm(token)
	if err != nil {
		f.t.Fatalf("confirm: %v", err)
	}
	return res
}

func (f *exeFake) mustApply(token string) ConfirmResult {
	f.t.Helper()
	res := f.mustConfirm(token)
	if !res.Applied {
		f.t.Fatalf("confirm = %+v, want it applied", res)
	}
	return res
}

func (f *exeFake) wantCalls(want ...string) {
	f.t.Helper()
	if !slices.Equal(f.calls, want) {
		f.t.Errorf("writes = %q, want %q", f.calls, want)
	}
}

var exeNotes = ExeUpdateListingArgs{AppID: testExeID, Locale: "en-US", ReleaseNotes: "Faster"}

// --- listing text ---

func TestExeUpdateSendsOnlyWhatChanged(t *testing.T) {
	f := newExeFake(t)
	res := previewExe(f, runExeUpdateListing, exeNotes)
	if !strings.Contains(res.Preview, `"First release" → "Faster"`) || !strings.Contains(res.Preview, "stops there") {
		t.Errorf("preview does not say what changes and that nothing is submitted:\n%s", res.Preview)
	}
	done := f.mustApply(res.ConfirmToken)
	f.wantCalls("PATCH /metadata")
	sent, _ := json.Marshal(f.bodies[0])
	if want := `{"listings":{"language":"en-us","whatsNew":"Faster"}}`; string(sent) != want {
		t.Errorf("sent %s, want %s", sent, want)
	}
	if !strings.Contains(done.Detail, "Nothing was submitted") {
		t.Errorf("detail = %q", done.Detail)
	}
}

func TestExeUnchangedInputIsANoOp(t *testing.T) {
	f := newExeFake(t)
	no := false
	for name, run := range map[string]func() (WriteResult, error){
		"text": func() (WriteResult, error) {
			return runExeUpdateListing(t.Context(), f.client, ExeUpdateListingArgs{AppID: testExeID, Locale: "en-us", ReleaseNotes: "First release", Features: []string{"Fast"}})
		},
		"properties": func() (WriteResult, error) {
			return runExeUpdateDetails(t.Context(), f.client, ExeUpdateDetailsArgs{
				AppID: testExeID, Website: "https://contoso.com", PenAndInk: &no,
				RequiredHardware: []string{"touch"}, IncludeMarkets: []string{"us"}, ExcludeMarkets: []string{"FR"},
			})
		},
		"order": func() (WriteResult, error) {
			return runExeReorderImages(t.Context(), f.client, ExeReorderImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Order: []int{1, 2, 3}})
		},
	} {
		res, err := run()
		if err != nil || res.ConfirmToken != "" || !strings.Contains(res.Detail, "nothing to do") {
			t.Errorf("%s: %+v, %v; want nothing to do", name, res, err)
		}
	}
	f.wantCalls()
}

func TestExeConfirmRefusesStalePreview(t *testing.T) {
	tests := map[string]struct {
		change func(f *exeFake)
		want   string
	}{
		"draft text changed":   {func(f *exeFake) { f.draft.Listings["de-de"]["description"] = "Anders" }, "the draft changed"},
		"draft images changed": {func(f *exeFake) { f.draft.Assets["de-de"]["screenshots"][0].ID = "other" }, "the draft changed"},
		"properties changed":   {func(f *exeFake) { f.draft.Properties["webSite"] = "https://other.example" }, "the draft changed"},
		"submission started":   {func(f *exeFake) { f.ongoing, f.submissions["77"] = "77", "INPROGRESS" }, "submission 77 is still in progress"},
		"another seller":       {func(f *exeFake) { f.client.cfg.SellerID = "1" }, "different Partner Center sign-in or seller ID"},
		"another application":  {func(f *exeFake) { f.client.cfg.ClientID = testTenantID }, "different Partner Center sign-in"},
		"draft became unusable": {func(f *exeFake) {
			f.ready, f.problems = false, `[{"code":"invalid","message":"no installer","target":"packages"}]`
		}, "packages: no installer"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			res := previewExe(f, runExeUpdateListing, exeNotes)
			tc.change(f)
			if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("confirm error = %v, want %q", err, tc.want)
			}
			f.wantCalls()
		})
	}
}

func TestExeRefusesADraftThatCannotChange(t *testing.T) {
	tests := map[string]struct {
		change func(f *exeFake)
		want   string // empty means the write goes ahead
	}{
		"in progress":         {func(f *exeFake) { f.ongoing, f.submissions["77"] = "77", "INPROGRESS" }, "submission 77 is still in progress"},
		"finished submission": {func(f *exeFake) { f.ongoing, f.submissions["77"] = "77", "PUBLISHED" }, ""},
		"failed submission":   {func(f *exeFake) { f.ongoing, f.submissions["77"] = "77", "FAILED" }, ""},
		"incomplete":          {func(f *exeFake) { f.ready, f.problems = false, `[{"code":"x","message":"no age rating"}]` }, "no age rating"},
		"never ready":         {func(f *exeFake) { f.ready = false }, "not ready"},
		"warning only":        {func(f *exeFake) { f.problems = `[{"code":"warning","message":"careful"}]` }, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			tc.change(f)
			_, err := runExeUpdateListing(t.Context(), f.client, exeNotes)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

// Partner Center takes a moment to process a change, and refuses the next one
// until it is done.
func TestExeWaitsUntilTheDraftIsReady(t *testing.T) {
	for name, breaks := range map[string]bool{"works": false, "taken back": true} {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			before := f.snapshot()
			dir := writeTree(t, map[string]string{
				"en-us/release_notes.txt": "Faster", "fr-fr/description.txt": "Un outil", "fr-fr/license_terms.txt": "MIT",
			})
			for _, locale := range []string{"en-us", "fr-fr"} {
				writePNG(t, filepath.Join(dir, locale, "images/Screenshot/01.png"), 1920, 1080, locale)
				writePNG(t, filepath.Join(dir, locale, "images/StoreLogoSquare.png"), 1080, 1080, locale)
			}
			res := previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: dir, Images: true, AddLocales: true})
			f.busy = 3
			if breaks {
				f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
					if strings.HasSuffix(call, "/commit") && f.draft.Listings["fr-fr"] != nil {
						refuseExe(w, "blurry")
						return true
					}
					return false
				}
			}
			_, err := f.confirm(res.ConfirmToken)
			if !breaks && err != nil || breaks && (err == nil || !strings.Contains(err.Error(), "put back as it was")) {
				t.Errorf("error = %v after %v", err, f.calls)
			}
			if f.snapshot() == before != breaks {
				t.Errorf("draft is %s", f.snapshot())
			}
		})
	}
}

// --- failures and putting the draft back ---

func exeSyncTree(t *testing.T) string {
	return writeTree(t, map[string]string{
		"de-de/release_notes.txt": "Schneller", "en-us/release_notes.txt": "Faster",
	})
}

func TestExeFailedWritePutsTheDraftBack(t *testing.T) {
	// Each case breaks the second of two locales, or something after both.
	failing := func(match string, skip int, respond http.HandlerFunc) func(f *exeFake) {
		return func(f *exeFake) {
			seen := 0
			f.intercept = func(w http.ResponseWriter, r *http.Request, call string) bool {
				if !strings.HasPrefix(call, match) {
					return false
				}
				if seen++; seen != skip+1 {
					return false
				}
				respond(w, r)
				return true
			}
		}
	}
	tests := map[string]struct {
		break_ func(f *exeFake)
		want   string
	}{
		"refused text":       {failing("PATCH /metadata", 1, func(w http.ResponseWriter, _ *http.Request) { refuseExe(w, "too long") }), "en-us: save the listing text: Partner Center refused this (badrequest): listings: too long"},
		"server error":       {failing("PATCH /metadata", 1, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 500, `oops`) }), "Partner Center 500"},
		"unreadable answer":  {failing("PATCH /metadata", 1, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, `<html>`) }), "not in the form Microsoft documents"},
		"saved but ignored":  {failing("PATCH /metadata", 1, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, `{"isSuccess":true}`) }), "it differs in listings.en-us.baseListing.whatsNew"},
		"refused afterwards": {func(f *exeFake) { f.intercept = exeProblemAfter(f, 2) }, "the change was refused: listings: offensive"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			before := f.snapshot()
			res := previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: exeSyncTree(t)})
			tc.break_(f)
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "put back as it was") {
				t.Errorf("error = %v, want %q and that the draft was put back", err, tc.want)
			}
			if after := f.snapshot(); after != before {
				t.Errorf("draft is\n%s\nwant\n%s", after, before)
			}
			if slices.Contains(f.calls, "POST /submit") {
				t.Error("a failed edit was submitted")
			}
		})
	}
}

// exeProblemAfter makes the status report a problem once n writes went through,
// until the next one.
func exeProblemAfter(f *exeFake, n int) func(http.ResponseWriter, *http.Request, string) bool {
	return func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "GET /status" || len(f.calls) != n {
			return false
		}
		writeJSON(w, http.StatusOK, `{"isSuccess":true,"errors":[{"code":"policy","message":"offensive","target":"listings"}],"responseData":{"isReady":false}}`)
		return true
	}
}

// Somebody can edit the same draft in Partner Center while a write is being
// made. Whatever they change has to survive, also when the write is taken back.
func TestExeEditsByOthersSurvive(t *testing.T) {
	image := func(t *testing.T) string { return writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "one") }
	upload := func(t *testing.T, f *exeFake) WriteResult {
		return previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{image(t)}})
	}
	sync := func(t *testing.T, f *exeFake) WriteResult {
		return previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: exeSyncTree(t)})
	}
	add := func(t *testing.T, f *exeFake) WriteResult {
		dir := writeTree(t, map[string]string{"fr-fr/description.txt": "Un outil", "fr-fr/license_terms.txt": "MIT"})
		writePNG(t, filepath.Join(dir, "fr-fr/images/Screenshot/01.png"), 1920, 1080, "fr")
		writePNG(t, filepath.Join(dir, "fr-fr/images/StoreLogoSquare.png"), 1080, 1080, "fr")
		return previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: dir, Images: true, AddLocales: true})
	}
	declare := func(t *testing.T, f *exeFake) WriteResult {
		yes := true
		return previewExe(f, runExeUpdateDetails, ExeUpdateDetailsArgs{AppID: testExeID, AccessibilityTested: &yes})
	}
	declarations := func(f *exeFake) map[string]any { return jsonObject(f.draft.Properties["productDeclarations"]) }
	logo := func(f *exeFake) {
		f.draft.Assets["en-us"]["storeLogos"][0] = exeFakeAsset{ID: "theirs", W: 1080, H: 1080}
	}
	tests := map[string]struct {
		preview func(*testing.T, *exeFake) WriteResult
		// at is the call after which they make their edit, counting the
		// earlier ones like it. fails makes the write fail after that.
		at    string
		skip  int
		edit  func(f *exeFake)
		fails bool
		kept  func(f *exeFake) bool
		calls string
		want  string
	}{
		"logo during an upload": {preview: upload, at: "BLOB PUT", edit: logo,
			kept: func(f *exeFake) bool {
				return f.ids("en-us", "storeLogos") == "theirs" && f.ids("en-us", "screenshots") == "s1 s2 s3"
			},
			calls: "POST /listings/assets/create, BLOB PUT primary.example/new1",
			want:  "somebody else changed the en-us images in the meantime — the draft was not changed"},
		"logo before a restore": {preview: upload, at: "PUT /listings/assets/commit", edit: logo, fails: true,
			kept:  func(f *exeFake) bool { return f.ids("en-us", "storeLogos") == "theirs" },
			calls: "POST /listings/assets/create, BLOB PUT primary.example/new1, PUT /listings/assets/commit",
			want:  "en-us images: no longer what was saved, so left alone"},
		"text still to be saved": {preview: sync, at: "PATCH /metadata",
			edit: func(f *exeFake) { f.draft.Listings["en-us"]["whatsNew"] = "Theirs" },
			kept: func(f *exeFake) bool {
				return f.draft.Listings["en-us"]["whatsNew"] == "Theirs" && f.draft.Listings["de-de"]["whatsNew"] == "Erste Version"
			},
			calls: "PATCH /metadata, PATCH /metadata", want: "somebody else changed the en-us listing text in the meantime"},
		"text saved earlier": {preview: sync, at: "PATCH /metadata", skip: 1, fails: true,
			edit: func(f *exeFake) { f.draft.Listings["de-de"]["whatsNew"] = "Theirs" },
			kept: func(f *exeFake) bool {
				return f.draft.Listings["de-de"]["whatsNew"] == "Theirs" && f.draft.Listings["en-us"]["whatsNew"] == "First release"
			},
			calls: "PATCH /metadata, PATCH /metadata, PATCH /metadata", want: "de-de listing text: no longer what was saved, so left alone"},
		"a listing that was added": {preview: add, at: "PUT /listings/assets/commit", fails: true,
			edit:  func(f *exeFake) { f.draft.Listings["fr-fr"]["whatsNew"] = "Theirs" },
			kept:  func(f *exeFake) bool { return f.draft.Listings["fr-fr"]["whatsNew"] == "Theirs" },
			calls: "PATCH /metadata, POST /listings/assets/create, BLOB PUT primary.example/new1, BLOB PUT primary.example/new2, PUT /listings/assets/commit",
			want:  "fr-fr listing text: no longer what was saved, so left alone"},
		"images, not the text, of a locale": {preview: func(t *testing.T, f *exeFake) WriteResult {
			dir := writeTree(t, map[string]string{"en-us/release_notes.txt": "Faster"})
			writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/01.png"), 1920, 1080, "new")
			return previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: dir, Images: true})
		}, at: "PUT /listings/assets/commit", edit: logo, fails: true,
			kept: func(f *exeFake) bool {
				return f.ids("en-us", "storeLogos") == "theirs" && f.draft.Listings["en-us"]["whatsNew"] == "First release"
			},
			calls: "PATCH /metadata, POST /listings/assets/create, BLOB PUT primary.example/new1, PUT /listings/assets/commit, PATCH /metadata",
			want:  "en-us images: no longer what was saved, so left alone"},
		"unknown field of a new listing": {preview: add, at: "PUT /listings/assets/commit", fails: true,
			edit: func(f *exeFake) {
				maps.Copy(f.draft.Listings["fr-fr"], map[string]any{"futureField": "theirs"})
			},
			kept:  func(f *exeFake) bool { return f.draft.Listings["fr-fr"]["futureField"] == "theirs" },
			calls: "PATCH /metadata, POST /listings/assets/create, BLOB PUT primary.example/new1, BLOB PUT primary.example/new2, PUT /listings/assets/commit",
			want:  "fr-fr listing text: no longer what was saved, so left alone"},
		"images added to a new listing": {preview: add, at: "BLOB PUT", skip: 1,
			edit: func(f *exeFake) {
				f.draft.Assets["fr-fr"]["screenshots"] = []exeFakeAsset{{ID: "theirs", W: 1920, H: 1080}}
			},
			kept:  func(f *exeFake) bool { return f.ids("fr-fr", "screenshots") == "theirs" },
			calls: "PATCH /metadata, POST /listings/assets/create, BLOB PUT primary.example/new1, BLOB PUT primary.example/new2",
			want:  "somebody else changed the fr-fr images in the meantime — the draft could not be put back completely (fr-fr listing text: no longer what was saved"},
		"images of a listing that was added": {preview: add, at: "PUT /listings/assets/commit", fails: true,
			edit: func(f *exeFake) {
				f.draft.Assets["fr-fr"]["storeLogos"][0] = exeFakeAsset{ID: "theirs", W: 1080, H: 1080}
			},
			kept:  func(f *exeFake) bool { return f.ids("fr-fr", "storeLogos") == "theirs" },
			calls: "PATCH /metadata, POST /listings/assets/create, BLOB PUT primary.example/new1, BLOB PUT primary.example/new2, PUT /listings/assets/commit",
			want:  "fr-fr images: no longer what was saved, so left alone"},
		"another declaration before": {preview: declare, at: "GET /metadata/properties",
			edit: func(f *exeFake) { declarations(f)["penAndInkSupport"] = true },
			kept: func(f *exeFake) bool {
				return declarations(f)["penAndInkSupport"] == true && declarations(f)["accessibilitySupport"] == false
			},
			calls: "", want: "somebody else changed the properties in the meantime — the draft was not changed"},
		"another declaration after": {preview: declare, at: "PATCH /metadata", fails: true,
			edit:  func(f *exeFake) { declarations(f)["penAndInkSupport"] = true },
			kept:  func(f *exeFake) bool { return declarations(f)["penAndInkSupport"] == true },
			calls: "PATCH /metadata", want: "properties: no longer what was saved, so left alone"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			res := tc.preview(t, f)
			// The call they follow has to be answered first, so their edit is
			// made when the next one comes in.
			seen, due, edited, failed := 0, false, false, false
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if due && !edited && (tc.at != "GET /metadata/properties" || call == "GET /status" || strings.HasPrefix(call, "GET /metadata/properties")) {
					tc.edit(f)
					edited = true
				}
				if strings.HasPrefix(call, tc.at) {
					due = due || seen == tc.skip
					seen++
				}
				if tc.fails && edited && !failed && call == "GET /status" {
					failed = true
					writeJSON(w, http.StatusOK, `{"isSuccess":true,"errors":[{"code":"policy","message":"offensive"}],"responseData":{"isReady":false}}`)
					return true
				}
				return false
			}
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if !tc.kept(f) {
				t.Errorf("draft is %s", f.snapshot())
			}
			// Uploads have no fixed order.
			got, want := slices.Clone(f.calls), strings.Split(tc.calls, ", ")
			slices.Sort(got)
			slices.Sort(want)
			if strings.Join(got, ", ") != strings.Join(want, ", ") {
				t.Errorf("writes = %v, want %v", got, want)
			}
		})
	}
}

// A write whose answer was lost may have happened, so it is taken back too.
func TestExeLostAnswerIsTakenBack(t *testing.T) {
	f := newExeFake(t)
	before := f.snapshot()
	res := previewExe(f, runExeUpdateListing, exeNotes)
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "PATCH /metadata" || len(f.calls) != 1 {
			return false
		}
		f.patch(f.bodies[0])
		w.WriteHeader(http.StatusBadGateway)
		return true
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "put back as it was") {
		t.Errorf("error = %v", err)
	}
	if f.snapshot() != before || len(f.calls) != 2 {
		t.Errorf("after %v the draft is %s", f.calls, f.snapshot())
	}
}

func TestExeRefusalChangesNothing(t *testing.T) {
	f := newExeFake(t)
	res := previewExe(f, runExeUpdateListing, exeNotes)
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "PATCH /metadata" {
			writeJSON(w, http.StatusBadRequest, `{"isSuccess":false,"errors":[{"code":"badrequest","message":"no"}]}`)
			return true
		}
		return false
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "the draft was not changed") {
		t.Errorf("error = %v", err)
	}
	f.wantCalls("PATCH /metadata")
}

func TestExeFailedRestoreSaysSo(t *testing.T) {
	f := newExeFake(t)
	res := previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: exeSyncTree(t)})
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "PATCH /metadata" && len(f.calls) > 1 {
			refuseExe(w, "not now")
			return true
		}
		return false
	}
	_, err := f.confirm(res.ConfirmToken)
	for _, want := range []string{"en-us: save the listing text", "could not be put back completely", "listings.de-de.baseListing.whatsNew", "before you submit it"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}

// Whether a removed image can be put back is up to Partner Center. When it
// cannot, the error has to say so.
func TestExeRestoreOfARemovedImage(t *testing.T) {
	for name, forgets := range map[string]bool{"kept": false, "gone": true} {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			f.forgets = forgets
			before := f.snapshot()
			res := previewExe(f, runExeDeleteImages, ExeDeleteImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Positions: []int{2}})
			f.intercept = exeProblemAfter(f, 1)
			_, err := f.confirm(res.ConfirmToken)
			want := "put back as it was"
			if forgets {
				want = "could not be put back completely"
			}
			if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error = %v, want %q", err, want)
			}
			if restored := f.snapshot() == before; restored == forgets {
				t.Errorf("draft is %s", f.snapshot())
			}
		})
	}
}

func TestExeRestoreSurvivesCancellation(t *testing.T) {
	f := newExeFake(t)
	before := f.snapshot()
	res := previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: exeSyncTree(t)})
	ctx, cancel := context.WithCancel(t.Context())
	f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "PATCH /metadata" && len(f.calls) == 1 {
			cancel()
		}
		return false
	}
	if _, err := runConfirm(ctx, f.client, res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "put back as it was") {
		t.Errorf("error = %v", err)
	}
	if f.snapshot() != before {
		t.Errorf("draft is %s", f.snapshot())
	}
}

// --- images ---

func TestExeUploadImages(t *testing.T) {
	dir := t.TempDir()
	one := writePNG(t, filepath.Join(dir, "1.png"), 1920, 1080, "one")
	two := writePNG(t, filepath.Join(dir, "2.png"), 1366, 768, "two")
	logo := writePNG(t, filepath.Join(dir, "logo.png"), 2160, 2160, "logo")
	poster := writePNG(t, filepath.Join(dir, "poster.png"), 720, 1080, "poster")

	tests := map[string]struct {
		args               ExeUploadImagesArgs
		screenshots, logos string
		twice              bool
	}{
		"append":       {ExeUploadImagesArgs{Type: "screenshot", Files: []string{one, two}}, "s1 s2 s3 new1 new2", "l1", false},
		"replace":      {ExeUploadImagesArgs{Type: "Screenshot", Files: []string{two}, Replace: []int{2}}, "s1 new1 s3", "l1", false},
		"replace all":  {ExeUploadImagesArgs{Type: "Screenshot", Files: []string{two}, ReplaceAll: true}, "new1", "l1", true},
		"swap logo":    {ExeUploadImagesArgs{Type: "StoreLogoSquare", Files: []string{logo}, Replace: []int{1}}, "s1 s2 s3", "new1", false},
		"add a poster": {ExeUploadImagesArgs{Type: "StoreLogo9x16", Files: []string{poster}}, "s1 s2 s3", "l1 new1", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			tc.args.AppID, tc.args.Locale = testExeID, "en-us"
			token := previewExe(f, runExeUploadImages, tc.args).ConfirmToken
			if tc.twice {
				first := f.mustConfirm(token)
				if first.Applied || len(f.calls) > 0 {
					t.Fatalf("one confirmation was enough: %+v", first)
				}
				token = first.ConfirmToken
			}
			f.mustApply(token)
			if got := f.ids("en-us", "screenshots"); got != tc.screenshots {
				t.Errorf("screenshots = %s, want %s", got, tc.screenshots)
			}
			if got := f.ids("en-us", "storeLogos"); got != tc.logos {
				t.Errorf("logos = %s, want %s", got, tc.logos)
			}
			if got := f.ids("de-de", "storeLogos"); got != "l2 l3" {
				t.Errorf("the other locale's logos became %s", got)
			}
			want, _ := os.ReadFile(tc.args.Files[0])
			if !bytes.Equal(f.blobs["new1"], want) {
				t.Error("the uploaded bytes differ from the file")
			}
		})
	}
}

func TestExeReorderAndDeleteImages(t *testing.T) {
	f := newExeFake(t)
	f.mustApply(previewExe(f, runExeReorderImages, ExeReorderImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Order: []int{3, 1, 2}}).ConfirmToken)
	f.wantCalls("PUT /listings/assets/commit")
	if got := f.ids("en-us", "screenshots"); got != "s3 s1 s2" {
		t.Errorf("after the reorder: %s", got)
	}
	f.mustApply(previewExe(f, runExeDeleteImages, ExeDeleteImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Positions: []int{1}}).ConfirmToken)
	if got := f.ids("en-us", "screenshots"); got != "s1 s2" {
		t.Errorf("after the removal: %s", got)
	}
	for kind, want := range map[string]string{"StoreLogoSquare": "without a StoreLogoSquare", "Screenshot": "without screenshots"} {
		positions := []int{1}
		if _, err := runExeDeleteImages(t.Context(), f.client, ExeDeleteImagesArgs{AppID: testExeID, Locale: "de-de", Type: kind, Positions: positions}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", kind, err, want)
		}
	}
}

func TestExeImageFailures(t *testing.T) {
	tests := map[string]struct {
		intercept func(f *exeFake) func(http.ResponseWriter, *http.Request, string) bool
		want      string
		// outcome is what became of the draft.
		outcome string
	}{
		"both addresses refuse": {func(*exeFake) func(http.ResponseWriter, *http.Request, string) bool {
			return func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if strings.HasPrefix(call, "BLOB PUT") {
					w.WriteHeader(http.StatusForbidden)
					return true
				}
				return false
			}
		}, "the storage service answered 403", "the draft was not changed"},
		"too few places": {func(f *exeFake) func(http.ResponseWriter, *http.Request, string) bool {
			return func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if strings.HasSuffix(call, "/create") {
					f.ok(w, map[string]any{"listingAssets": map[string]any{}})
					return true
				}
				return false
			}
		}, "too few places", "the draft was not changed"},
		"order ignored": {func(f *exeFake) func(http.ResponseWriter, *http.Request, string) bool {
			return func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if strings.HasSuffix(call, "/commit") && f.bodies[len(f.bodies)-1] != nil && len(f.calls) == 3 {
					f.commitAssets(jsonObject(f.bodies[len(f.bodies)-1]["listingAssets"]))
					slices.Reverse(f.draft.Assets["en-us"]["screenshots"])
					f.ok(w, nil)
					return true
				}
				return false
			}
		}, "not saved as sent", "en-us images: no longer what was saved, so left alone"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			before := f.snapshot()
			file := writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "one")
			res := previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{file}, Replace: []int{1}})
			f.intercept = tc.intercept(f)
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.outcome) {
				t.Errorf("error = %v, want %q and %q", err, tc.want, tc.outcome)
			}
			if name != "order ignored" && f.snapshot() != before {
				t.Errorf("draft is %s", f.snapshot())
			}
			if log := auditText(t); strings.Contains(log, "s3cret") || err != nil && strings.Contains(err.Error(), "s3cret") {
				t.Errorf("the signature leaked: %v\n%s", err, log)
			}
		})
	}
}

func TestExeSecondUploadAddress(t *testing.T) {
	f := newExeFake(t)
	file := writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "one")
	res := previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{file}})
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if strings.HasPrefix(call, "BLOB PUT primary") {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	f.mustApply(res.ConfirmToken)
	committed, _ := json.Marshal(f.bodies[len(f.bodies)-1])
	if !strings.Contains(string(committed), "https://secondary.example/new1?") {
		t.Errorf("the commit does not name the address that worked: %s", committed)
	}
}

// Nothing promises that an image keeps its ID, so a new ID for the same image
// is not a failure. Another picture in its place is, and one that cannot be
// read has to be reported.
func TestExeNewImageIDs(t *testing.T) {
	const saved, left, same, incomplete, unsure = "Saved in the draft", "left alone", "put back as it was", "could not be put back completely", "could not be checked"
	pictures := map[string][]byte{}
	for _, name := range []string{"one", "two", "three"} {
		pictures[name], _ = os.ReadFile(writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, name))
	}
	tests := map[string]struct {
		// renamed are the contents of s1, s2 and the upload after the commit,
		// when all of them have a new ID; "" is one that cannot be read.
		renamed []string
		width   int
		// undone are those of s1 and s2 after putting them back, which happens
		// because the status then reports a problem.
		undone []string
		want   []string
	}{
		"same images":     {renamed: []string{"one", "two", "three"}, want: []string{saved}},
		"another size":    {renamed: []string{"one", "two", "three"}, width: 1600, want: []string{"not saved as sent", left}},
		"swapped":         {renamed: []string{"two", "one", "three"}, want: []string{"not saved as sent", left}},
		"another picture": {renamed: []string{"one", "two", "two"}, want: []string{"not saved as sent", left}},
		"unreadable":      {renamed: []string{"one", "two", ""}, want: []string{saved, "could not check", "en-us Screenshot 4"}},
		"undone":          {renamed: []string{"one", "two", "three"}, undone: []string{"one", "two"}, want: []string{"offensive", same}},
		"undone, swapped": {renamed: []string{"one", "two", "three"}, undone: []string{"two", "one"}, want: []string{"offensive", incomplete}},
		"undone, unknown": {renamed: []string{"one", "two", "three"}, undone: []string{"one", ""}, want: []string{"offensive", unsure, "en-us Screenshot 2"}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			f.blobs["s1"], f.blobs["s2"] = pictures["one"], pictures["two"]
			file := writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "three")
			res := previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{file}})
			commits := 0
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "PUT /listings/assets/commit" {
					return false
				}
				commits++
				contents, places := tc.renamed, []int{0, 1, 3}
				if commits == 2 {
					contents = tc.undone
				}
				if problem := f.commitAssets(jsonObject(f.bodies[len(f.bodies)-1]["listingAssets"])); problem != "" {
					t.Error(problem)
				}
				for i, content := range contents {
					id := fmt.Sprintf("renamed%d-%d", commits, i)
					asset := exeFakeAsset{ID: id, W: 1920, H: 1080}
					if commits == 1 && tc.width != 0 {
						asset.W = tc.width
					}
					f.draft.Assets["en-us"]["screenshots"][places[i]], f.blobs[id] = asset, pictures[content]
				}
				f.ok(w, nil)
				return true
			}
			if tc.undone != nil {
				rename, problem := f.intercept, exeProblemAfter(f, 3)
				f.intercept = func(w http.ResponseWriter, r *http.Request, call string) bool {
					return problem(w, r, call) || rename(w, r, call)
				}
			}
			out, err := f.confirm(res.ConfirmToken)
			text := out.Detail
			if err != nil {
				text = err.Error()
			}
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("outcome = %q, want %q", text, want)
				}
			}
			if name == "same images" && strings.Contains(text, "could not check") || strings.Contains(text, "s3cret") {
				t.Errorf("outcome = %q", text)
			}
		})
	}
}

// Recognizing images under a new ID means downloading them. An edit made during
// that time counts too.
func TestExeEditDuringTheComparison(t *testing.T) {
	f := newExeFake(t)
	file := writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "one")
	res := previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{file}})
	problem := exeProblemAfter(f, 3)
	f.intercept = func(w http.ResponseWriter, r *http.Request, call string) bool {
		switch call {
		case "PUT /listings/assets/commit":
			f.commitAssets(jsonObject(f.bodies[len(f.bodies)-1]["listingAssets"]))
			f.draft.Assets["en-us"]["screenshots"][3].ID = "renamed"
			f.blobs["renamed"] = f.blobs["new1"]
			f.ok(w, nil)
			return true
		case "BLOB GET blobs.example/renamed":
			f.draft.Assets["en-us"]["storeLogos"][0] = exeFakeAsset{ID: "theirs", W: 1080, H: 1080}
		}
		return problem(w, r, call)
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "en-us images: no longer what was saved, so left alone") {
		t.Errorf("error = %v", err)
	}
	if got := f.ids("en-us", "storeLogos"); got != "theirs" {
		t.Errorf("their logo became %s", got)
	}
}

// A download that fails for a moment is tried again, and one that keeps failing
// is tried again when the write is taken back.
func TestExeImageDownloadsAreRetried(t *testing.T) {
	for name, failures := range map[string]int{"for a moment": 1, "for the whole comparison": retryMaxAttempts} {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			file := writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "one")
			res := previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{file}})
			commits, reads := 0, 0
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				switch call {
				case "PUT /listings/assets/commit":
					if commits++; commits > 1 {
						return false
					}
					f.commitAssets(jsonObject(f.bodies[len(f.bodies)-1]["listingAssets"]))
					f.draft.Assets["en-us"]["screenshots"][3].ID = "renamed"
					f.blobs["renamed"] = f.blobs["new1"]
					// Somebody's unrelated edit makes the comparison fail.
					f.draft.Properties["category"] = "Games"
					f.ok(w, nil)
					return true
				case "BLOB GET blobs.example/renamed":
					if reads++; reads <= failures {
						w.WriteHeader(http.StatusServiceUnavailable)
						return true
					}
				}
				return false
			}
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), "still differs in properties/category;") || strings.Contains(err.Error(), "left alone") {
				t.Errorf("error = %v", err)
			}
			if got := f.ids("en-us", "screenshots"); got != "s1 s2 s3" || reads != failures+1 {
				t.Errorf("screenshots = %s after %d reads", got, reads)
			}
		})
	}
}

func TestExeImageRules(t *testing.T) {
	f := newExeFake(t)
	dir := t.TempDir()
	png := func(name string, width, height int) string {
		return writePNG(t, filepath.Join(dir, name), width, height, name)
	}
	var many []string
	for i := range 8 {
		many = append(many, png(fmt.Sprintf("m%d.png", i), 1920, 1080))
	}
	tests := map[string]struct {
		args ExeUploadImagesArgs
		want string
	}{
		"unknown type":   {ExeUploadImagesArgs{Type: "Icon", Files: many[:1]}, "use one of Screenshot, StoreLogoSquare, StoreLogo9x16"},
		"logo shape":     {ExeUploadImagesArgs{Type: "StoreLogoSquare", Files: []string{png("wide.png", 1080, 720)}, Replace: []int{1}}, "proportions 1:1"},
		"poster shape":   {ExeUploadImagesArgs{Type: "StoreLogo9x16", Files: []string{png("sq.png", 1080, 1080)}}, "proportions 2:3"},
		"second logo":    {ExeUploadImagesArgs{Type: "StoreLogoSquare", Files: []string{png("sq2.png", 1080, 1080)}}, "pass --replace"},
		"too many":       {ExeUploadImagesArgs{Type: "Screenshot", Files: many}, "the Store takes 10"},
		"unknown locale": {ExeUploadImagesArgs{Locale: "fr-fr", Type: "Screenshot", Files: many[:1]}, "it has de-de, en-us"},
	}
	for name, tc := range tests {
		tc.args.AppID = testExeID
		if tc.args.Locale == "" {
			tc.args.Locale = "en-us"
		}
		if _, err := runExeUploadImages(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
	// A logo whose size the API does not report takes up one of the two places.
	f.draft.Assets["en-us"]["storeLogos"] = []exeFakeAsset{{ID: "l1", W: 1080, H: 1080}, {ID: "l9"}}
	if _, err := runExeUploadImages(t.Context(), f.client, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "StoreLogo9x16", Files: []string{png("poster.png", 720, 1080)}}); err == nil || !strings.Contains(err.Error(), "3 logos") {
		t.Errorf("a third logo: error = %v", err)
	}
	f.wantCalls()
}

func TestExeChangedFileIsRefused(t *testing.T) {
	f := newExeFake(t)
	path := writePNG(t, filepath.Join(t.TempDir(), "1.png"), 1920, 1080, "one")
	res := previewExe(f, runExeUploadImages, ExeUploadImagesArgs{AppID: testExeID, Locale: "en-us", Type: "Screenshot", Files: []string{path}})
	writePNG(t, path, 1920, 1080, "two")
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "changed since the preview") {
		t.Errorf("error = %v", err)
	}
	f.wantCalls()
}

// --- sync ---

func TestExeSyncIsRepeatable(t *testing.T) {
	f := newExeFake(t)
	dir := writeTree(t, map[string]string{"en-us/release_notes.txt": "Faster\n", "en-us/keywords.txt": "tool\n\nfast\n"})
	writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/01.png"), 1920, 1080, "one")
	writePNG(t, filepath.Join(dir, "en-us/images/Screenshot/02.png"), 1366, 768, "two")
	writePNG(t, filepath.Join(dir, "en-us/images/StoreLogoSquare.png"), 1080, 1080, "logo")
	// The draft already has the second screenshot, uploaded by someone else.
	f.blobs["s3"], _ = os.ReadFile(filepath.Join(dir, "en-us/images/Screenshot/02.png"))
	args := ExeSyncListingArgs{AppID: testExeID, Dir: dir, Images: true, DeleteMissing: true}

	res := previewExe(f, runExeSyncListing, args)
	if !strings.Contains(res.Preview, "keep s3") || !strings.Contains(res.Preview, "REMOVE s1") {
		t.Errorf("preview:\n%s", res.Preview)
	}
	f.mustApply(f.mustConfirm(res.ConfirmToken).ConfirmToken)
	if got := f.ids("en-us", "screenshots"); got != "new1 s3" && got != "new2 s3" {
		t.Errorf("screenshots = %s", got)
	}
	if again, err := runExeSyncListing(t.Context(), f.client, args); err != nil || !strings.Contains(again.Detail, "nothing to do") {
		t.Errorf("a second sync = %+v, %v; want nothing to do", again, err)
	}
}

func TestExeSyncAddsALocale(t *testing.T) {
	files := map[string]string{"fr-FR/description.txt": "Un outil", "fr-FR/license_terms.txt": "MIT"}
	tree := func(t *testing.T) string {
		dir := writeTree(t, files)
		writePNG(t, filepath.Join(dir, "fr-FR/images/Screenshot/01.png"), 1920, 1080, "one")
		writePNG(t, filepath.Join(dir, "fr-FR/images/StoreLogoSquare.png"), 1080, 1080, "logo")
		return dir
	}
	t.Run("added", func(t *testing.T) {
		f := newExeFake(t)
		f.mustApply(previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: tree(t), Images: true, AddLocales: true}).ConfirmToken)
		if f.draft.Listings["fr-fr"]["description"] != "Un outil" || f.ids("fr-fr", "screenshots") == "" || f.ids("fr-fr", "storeLogos") == "" {
			t.Errorf("draft is %s", f.snapshot())
		}
	})
	t.Run("taken back", func(t *testing.T) {
		f := newExeFake(t)
		before := f.snapshot()
		res := previewExe(f, runExeSyncListing, ExeSyncListingArgs{AppID: testExeID, Dir: tree(t), Images: true, AddLocales: true})
		f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
			if strings.HasSuffix(call, "/commit") {
				refuseExe(w, "blurry")
				return true
			}
			return false
		}
		if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "fr-fr: save the images") || !strings.Contains(err.Error(), "put back as it was") {
			t.Errorf("error = %v", err)
		}
		if f.snapshot() != before {
			t.Errorf("draft is %s", f.snapshot())
		}
	})
	for name, tc := range map[string]struct {
		drop string
		args ExeSyncListingArgs
		want string
	}{
		"not asked for": {"", ExeSyncListingArgs{Images: true}, "--add-locales"},
		"no license":    {"fr-FR/license_terms.txt", ExeSyncListingArgs{Images: true, AddLocales: true}, "needs description.txt and license_terms.txt"},
		"no logo":       {"fr-FR/images/StoreLogoSquare.png", ExeSyncListingArgs{Images: true, AddLocales: true}, "needs images/StoreLogoSquare.png"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			tc.args.AppID, tc.args.Dir = testExeID, tree(t)
			if tc.drop != "" {
				if err := os.Remove(filepath.Join(tc.args.Dir, tc.drop)); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := runExeSyncListing(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestExeListingRules(t *testing.T) {
	f := newExeFake(t)
	long := strings.Repeat("é", 1501)
	tests := map[string]struct {
		args ExeUpdateListingArgs
		want string
	}{
		"too long":          {ExeUpdateListingArgs{ReleaseNotes: long}, "en-us release_notes is 1501 characters; the limit is 1500"},
		"keyword length":    {ExeUpdateListingArgs{Keywords: []string{strings.Repeat("x", 31)}}, "keywords entry 1 is 31 characters"},
		"keyword count":     {ExeUpdateListingArgs{Keywords: strings.Split("a b c d e f g h", " ")}, "the limit is 7"},
		"keyword words":     {ExeUpdateListingArgs{Keywords: []string{"a b c d e f g h", "i j k l m n o p", "q r s t u v"}}, "22 different words"},
		"required":          {ExeUpdateListingArgs{Clear: []string{"license_terms"}}, "license_terms cannot be cleared"},
		"a title":           {ExeUpdateListingArgs{FromFile: writeListingFile(t, `{"title":"New"}`)}, "title can only be changed in Partner Center"},
		"property":          {ExeUpdateListingArgs{Clear: []string{"website"}}, "exe details set"},
		"unknown field":     {ExeUpdateListingArgs{Clear: []string{"voice_title"}}, "unknown listing field"},
		"nothing":           {ExeUpdateListingArgs{}, "nothing to change"},
		"missing locale":    {ExeUpdateListingArgs{Locale: " ", ReleaseNotes: "x"}, "a locale is required"},
		"locale not listed": {ExeUpdateListingArgs{Locale: "fr-fr", ReleaseNotes: "x"}, "no fr-fr listing"},
	}
	for name, tc := range tests {
		tc.args.AppID = testExeID
		if tc.args.Locale == "" {
			tc.args.Locale = "en-us"
		}
		if _, err := runExeUpdateListing(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
	f.wantCalls()

	f.mustApply(previewExe(f, runExeUpdateListing, ExeUpdateListingArgs{AppID: testExeID, Locale: "en-us", Clear: []string{"release_notes", "features"}}).ConfirmToken)
	sent, _ := json.Marshal(f.bodies[0])
	if want := `{"listings":{"language":"en-us","productFeatures":[],"whatsNew":""}}`; string(sent) != want {
		t.Errorf("clearing sent %s, want %s", sent, want)
	}
}

func writeListingFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// --- properties ---

func TestExeUpdateDetails(t *testing.T) {
	f := newExeFake(t)
	yes := true
	res := previewExe(f, runExeUpdateDetails, ExeUpdateDetailsArgs{
		AppID: testExeID, Website: "https://example.com", AccessibilityTested: &yes, CertificationNotes: "login: swordfish",
		Subcategory: "Networking", RecommendedHardware: []string{"camera"}, Discoverability: "deeplink_only",
		ExcludeMarkets: []string{"br"}, IncludeMarkets: []string{"FR", "US"},
	})
	for _, want := range []string{
		`website: "https://contoso.com" → "https://example.com"`, `accessibility_tested: "false" → "true"`, "(text not shown)",
		"recommended_hardware: Mouse → Camera", "stop offering the app in: BR", "start offering the app in: FR", "markets in total: 3",
	} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("the preview lacks %q:\n%s", want, res.Preview)
		}
	}
	if strings.Contains(res.Preview, "swordfish") || strings.Contains(res.Preview, "hunter2") || strings.Contains(res.Preview, "required_hardware: Touch") {
		t.Errorf("the preview shows certification notes or an unchanged field:\n%s", res.Preview)
	}
	f.mustApply(res.ConfirmToken)
	f.wantCalls("PATCH /metadata")

	properties, _ := json.Marshal(jsonObject(f.bodies[0]["properties"])["productDeclarations"])
	// The nested object is sent whole, and keys keep the API's own spelling.
	if want := `{"accessibilitySupport":true,"dependsOnDriversOrNT":true,"penAndInkSupport":false}`; string(properties) != want {
		t.Errorf("declarations = %s, want %s", properties, want)
	}
	if f.draft.Properties["webSite"] != "https://example.com" || f.draft.Properties["subCategory"] != "Networking" {
		t.Errorf("properties = %v", f.draft.Properties)
	}
	availability, _ := json.Marshal(f.bodies[0]["availability"])
	if want := `{"discoverability":"DEEPLINK_ONLY","markets":["DE","FR","US"]}`; string(availability) != want {
		t.Errorf("availability = %s, want %s", availability, want)
	}
	if log := auditText(t); strings.Contains(log, "swordfish") || strings.Contains(log, "hunter2") {
		t.Errorf("certification notes reached the audit log:\n%s", log)
	}
}

// A group of properties is sent whole, so what rollout does not know in it has
// to be sent along, and its loss has to be noticed.
func TestExeDetailsKeepUnknownFields(t *testing.T) {
	declarations := func(f *exeFake) map[string]any { return jsonObject(f.draft.Properties["productDeclarations"]) }
	setup := func(t *testing.T) (*exeFake, WriteResult) {
		f := newExeFake(t)
		declarations(f)["futureFlag"] = "keep"
		jsonObject(jsonList(f.draft.Properties["isSystemFeatureRequired"])[0])["futureNote"] = "keep"
		yes := true
		return f, previewExe(f, runExeUpdateDetails, ExeUpdateDetailsArgs{AppID: testExeID, AccessibilityTested: &yes, RecommendedHardware: []string{"Touch"}})
	}
	check := func(t *testing.T, f *exeFake, accessible bool) {
		t.Helper()
		if got := declarations(f); got["futureFlag"] != "keep" || got["accessibilitySupport"] != accessible {
			t.Errorf("declarations = %v", got)
		}
		kept := false
		for _, item := range jsonList(f.draft.Properties["isSystemFeatureRequired"]) {
			entry := jsonObject(item)
			kept = kept || entry["hardwareItemType"] == "Touch" && entry["futureNote"] == "keep" && entry["isRequired"] == true && entry["isRecommended"] == accessible
		}
		if !kept {
			t.Errorf("hardware = %v", f.draft.Properties["isSystemFeatureRequired"])
		}
	}
	t.Run("saved", func(t *testing.T) {
		f, res := setup(t)
		f.mustApply(res.ConfirmToken)
		check(t, f, true)
	})
	t.Run("restored", func(t *testing.T) {
		f, res := setup(t)
		f.intercept = exeProblemAfter(f, 1)
		if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "put back as it was") {
			t.Errorf("error = %v", err)
		}
		check(t, f, false)
	})
	t.Run("lost", func(t *testing.T) {
		f, res := setup(t)
		f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
			if call != "PATCH /metadata" {
				return false
			}
			f.patch(f.bodies[len(f.bodies)-1])
			delete(declarations(f), "futureFlag")
			f.ok(w, nil)
			return true
		}
		_, err := f.confirm(res.ConfirmToken)
		for _, want := range []string{"it differs in properties.productDeclarations.futureFlag", "properties: no longer what was saved, so left alone"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want %q", err, want)
			}
		}
	})
}

// A property that the draft has no value for yet can be set like any other.
func TestExeDetailsWithoutAValue(t *testing.T) {
	f := newExeFake(t)
	declarations := jsonObject(f.draft.Properties["productDeclarations"])
	delete(declarations, "accessibilitySupport")
	declarations["penAndInkSupport"] = nil
	for _, key := range []string{"isPrivacyPolicyRequired", "webSite", "isSystemFeatureRequired"} {
		delete(f.draft.Properties, key)
	}
	delete(f.draft.Availability, "enableInFutureMarkets")
	yes, no := true, false
	f.mustApply(previewExe(f, runExeUpdateDetails, ExeUpdateDetailsArgs{
		AppID: testExeID, Website: "https://example.com", AccessibilityTested: &yes, PenAndInk: &yes,
		PrivacyPolicyRequired: &no, FutureMarkets: &no, RequiredHardware: []string{"Touch"},
	}).ConfirmToken)
	f.wantCalls("PATCH /metadata")
}

func TestExeDetailsAreRestored(t *testing.T) {
	f := newExeFake(t)
	delete(f.draft.Properties, "supportContactInfo")
	res := previewExe(f, runExeUpdateDetails, ExeUpdateDetailsArgs{AppID: testExeID, SupportContact: "https://contoso.com/help", ExcludeMarkets: []string{"BR"}})
	f.intercept = exeProblemAfter(f, 1)
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "put back as it was") {
		t.Errorf("error = %v", err)
	}
	if len(jsonList(f.draft.Availability["markets"])) != 3 || f.draft.Properties["supportContactInfo"] != "" {
		t.Errorf("draft is %s", f.snapshot())
	}
}

func TestExeDetailsRules(t *testing.T) {
	f := newExeFake(t)
	no := false
	tests := map[string]struct {
		args ExeUpdateDetailsArgs
		want string
	}{
		"nothing":             {ExeUpdateDetailsArgs{}, "nothing to change"},
		"category alone":      {ExeUpdateDetailsArgs{Category: "Games"}, "--subcategory"},
		"category with space": {ExeUpdateDetailsArgs{Subcategory: "Data base"}, "has no spaces"},
		"website":             {ExeUpdateDetailsArgs{Website: "contoso"}, "is not a web address"},
		"support contact":     {ExeUpdateDetailsArgs{SupportContact: "call me"}, "neither a web address nor an email"},
		"notes":               {ExeUpdateDetailsArgs{CertificationNotes: strings.Repeat("x", 2001)}, "the limit is 2000"},
		"discoverability":     {ExeUpdateDetailsArgs{Discoverability: "hidden"}, "DISCOVERABLE, DEEPLINK_ONLY"},
		"hardware":            {ExeUpdateDetailsArgs{RequiredHardware: []string{"Printer"}}, "use one of Touch"},
		"clear":               {ExeUpdateDetailsArgs{Clear: []string{"category"}}, "cannot be cleared"},
		"set and cleared":     {ExeUpdateDetailsArgs{Website: "https://a.example", Clear: []string{"website"}}, "both set and cleared"},
		"hardware both":       {ExeUpdateDetailsArgs{RequiredHardware: []string{"Touch"}, Clear: []string{"required_hardware"}}, "both set and cleared"},
		"market code":         {ExeUpdateDetailsArgs{ExcludeMarkets: []string{"Brazil"}}, "two-letter"},
		"market twice":        {ExeUpdateDetailsArgs{ExcludeMarkets: []string{"BR"}, IncludeMarkets: []string{"br"}}, "both excluded and included"},
		"no market left":      {ExeUpdateDetailsArgs{ExcludeMarkets: []string{"US", "DE", "BR"}}, "no market at all"},
		"privacy policy":      {ExeUpdateDetailsArgs{Clear: []string{"privacy_policy_url"}}, "--privacy-policy-url"},
	}
	for name, tc := range tests {
		tc.args.AppID = testExeID
		if _, err := runExeUpdateDetails(t.Context(), f.client, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", name, err, tc.want)
		}
	}
	previewExe(f, runExeUpdateDetails, ExeUpdateDetailsArgs{AppID: testExeID, PrivacyPolicyRequired: &no, Clear: []string{"privacy_policy_url"}})
}

// --- submitting ---

func (f *exeFake) submitTwice() (ConfirmResult, error) {
	f.t.Helper()
	first := f.mustConfirm(previewExe(f, runExeSubmit, ExeSubmitArgs{AppID: testExeID}).ConfirmToken)
	if first.Applied || first.ConfirmToken == "" || len(f.calls) != 0 {
		f.t.Fatalf("first confirm = %+v after %v; want a second token and no write", first, f.calls)
	}
	return f.confirm(first.ConfirmToken)
}

func TestExeSubmitShowsTheWholeDraft(t *testing.T) {
	f := newExeFake(t)
	preview := previewExe(f, runExeSubmit, ExeSubmitArgs{AppID: testExeID}).Preview
	for _, want := range []string{
		"en-us:", "description: A tool", "release_notes: First release", "features: Fast", "keywords: tool", "license_terms: MIT", "requirements: 1 item",
		"Screenshot 1: s1 (1920×1080)", "StoreLogo9x16 1: l3 (720×1080)", "de-de:", "Ein Werkzeug",
		"category: DeveloperTools", "subcategory: Database", "website: https://contoso.com", "support_contact: help@contoso.com",
		"certification_notes: 14 characters (text not shown)", "depends_on_drivers: true", "required_hardware: Touch", "recommended_hardware: Mouse",
		"discoverability: DISCOVERABLE", "markets (3): BR, DE, US", "system requirement Memory: minimum 1GB, recommended 4GB",
		"pricing: PAID", "free_trial: NO_FREE_TRIAL", "package exe X64 for en-us: https://contoso.com/setup.exe", "(values not shown): listings.en-us.futureField\n", "installer arguments: /S CONFIGURL=https://contoso.com/config (NOT SHOWN", "for en-us: https://contoso.com/setup.exe (NOT SHOWN", "error codes explained at: https://contoso.com/errors\n", "nobody should edit the app in Partner Center while you confirm", "cannot show what is published",
	} {
		if !strings.Contains(preview, want) {
			t.Errorf("the preview lacks %q:\n%s", want, preview)
		}
	}
	if strings.Contains(preview, "s3cret") || strings.Contains(preview, "hunter2") {
		t.Errorf("the preview shows a secret:\n%s", preview)
	}
	f.draft.Listings["en-us"]["description"] = strings.Repeat("é", 400)
	if preview := previewExe(f, runExeSubmit, ExeSubmitArgs{AppID: testExeID}).Preview; !strings.Contains(preview, "é… (400 characters in total)") {
		t.Errorf("a long text is not shortened:\n%s", preview)
	}
}

func TestExeSubmit(t *testing.T) {
	f := newExeFake(t)
	before := f.snapshot()
	// A signed address is different on every read, which is not a change.
	reads := 0
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "GET /metadata/listings" {
			return false
		}
		reads++
		listing := maps.Clone(f.draft.Listings["en-us"])
		listing["futureField"] = fmt.Sprintf("https://blobs.example/a.mp4?sig=s3cret&read=%d", reads)
		f.ok(w, map[string]any{"listings": []any{listing, f.draft.Listings["de-de"]}})
		return true
	}
	res, err := f.submitTwice()
	if err != nil || !res.Applied || res.EditID != "900" || !strings.Contains(res.Detail, "--submission 900") {
		t.Fatalf("submit = %+v, %v", res, err)
	}
	f.wantCalls("POST /submit")
	if f.snapshot() != before {
		t.Error("submitting changed the draft")
	}
	if log := auditText(t); strings.Contains(log, "s3cret") || strings.Contains(log, "hunter2") {
		t.Errorf("a secret reached the audit log:\n%s", log)
	}
}

func TestExeSubmitRefusals(t *testing.T) {
	tests := map[string]struct {
		change func(f *exeFake)
		want   string
		calls  int
	}{
		"package changed":       {func(f *exeFake) { f.draft.Packages[0]["packageUrl"] = "https://contoso.com/other.exe" }, "the draft changed", 0},
		"unknown field changed": {func(f *exeFake) { f.draft.Listings["en-us"]["futureField"] = "other" }, "the draft changed", 0},
		"unknown field added":   {func(f *exeFake) { f.draft.Availability["futureDate"] = "2030-01-01" }, "the draft changed", 0},
		"unknown nested field": {func(f *exeFake) {
			jsonObject(f.draft.Properties["productDeclarations"])["futureFlag"] = true
		}, "the draft changed", 0},
		"unknown package field": {func(f *exeFake) { f.draft.Packages[0]["futureSize"] = 12 }, "the draft changed", 0},
		"text changed":          {func(f *exeFake) { f.draft.Listings["en-us"]["description"] = "Other" }, "the draft changed", 0},
		"not ready":             {func(f *exeFake) { f.ready = false }, "not ready", 0},
		"already active":        {func(f *exeFake) { f.ongoing, f.submissions["77"] = "77", "INPROGRESS" }, "still in progress", 0},
		"started while checking": {func(f *exeFake) {
			statuses := 0
			f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
				// The first look at the status is whether it may be submitted.
				if call == "GET /status" {
					if statuses++; statuses == 2 {
						f.ongoing, f.submissions["77"] = "77", "INPROGRESS"
					}
				}
				return false
			}
		}, "submission 77 was started in the meantime", 0},
		"refused": {func(f *exeFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /submit" {
					refuseExe(w, "not allowed")
				}
				return call == "POST /submit"
			}
		}, "nothing was submitted", 1},
		"failed at once": {func(f *exeFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /submit" {
					f.submissions["900"] = "FAILED"
					f.ok(w, map[string]any{"submissionId": "900"})
				}
				return call == "POST /submit"
			}
		}, "submission 900 was created but failed", 1},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			first := f.mustConfirm(previewExe(f, runExeSubmit, ExeSubmitArgs{AppID: testExeID}).ConfirmToken)
			tc.change(f)
			if _, err := f.confirm(first.ConfirmToken); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if len(f.calls) != tc.calls {
				t.Errorf("writes = %v, want %d", f.calls, tc.calls)
			}
		})
	}
}

// A lost answer is settled by asking what is in progress. It is never settled
// by submitting again.
func TestExeLostSubmitAnswer(t *testing.T) {
	tests := map[string]struct {
		happened bool
		answer   func(w http.ResponseWriter)
		// earlier is a finished submission the API still names.
		earlier string
		want    string // empty means success
	}{
		"went through":        {true, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, "", ""},
		"went through, no ID": {true, func(w http.ResponseWriter) { writeJSON(w, 200, `{"isSuccess":true,"responseData":{}}`) }, "800", ""},
		"did not":             {false, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, "", "unknown"},
		"did not, older one":  {false, func(w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }, "800", "unknown"},
		"answer names the older": {false, func(w http.ResponseWriter) {
			writeJSON(w, 200, `{"isSuccess":true,"responseData":{"ongoingSubmissionId":"800"}}`)
		}, "800", "unknown"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			if tc.earlier != "" {
				f.ongoing, f.submissions[tc.earlier] = tc.earlier, "PUBLISHED"
			}
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "POST /submit" {
					return false
				}
				if tc.happened {
					f.ongoing, f.submissions["900"] = "900", "INPROGRESS"
				}
				tc.answer(w)
				return true
			}
			res, err := f.submitTwice()
			if tc.want == "" && (err != nil || res.EditID != "900") || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("submit = %+v, %v; want %q", res, err, tc.want)
			}
			f.wantCalls("POST /submit")
		})
	}
}

func TestExeSubmissionStatus(t *testing.T) {
	tests := map[string]struct {
		ongoing, status, ask string
		want                 string // stage
		active               string
	}{
		"draft":         {"", "", "", "draft", ""},
		"in progress":   {"77", "INPROGRESS", "", "in_progress", "77"},
		"older by ID":   {"", "PUBLISHED", "77", "published", ""},
		"failed by ID":  {"", "FAILED", "77", "failed", ""},
		"unknown":       {"77", "UNKNOWN", "", "unknown", "77"},
		"finished shot": {"77", "PUBLISHED", "", "draft", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			f.ongoing = tc.ongoing
			if tc.status != "" {
				f.submissions["77"] = tc.status
			}
			res, err := runExeSubmissionStatus(t.Context(), f.client, ExeSubmissionStatusArgs{AppID: testExeID, SubmissionID: tc.ask})
			if err != nil || res.Stage != tc.want || res.ActiveSubmissionID != tc.active || !res.ReadyToSubmit {
				t.Errorf("status = %+v, %v; want stage %s", res, err, tc.want)
			}
		})
	}
	if stage := (exeSubmissionStatus{PublishingStatus: "FAILED"}).stage(); stage != "retrying" {
		t.Errorf("a failure that is retried is %s", stage)
	}
	f := newExeFake(t)
	f.ready, f.problems = false, `[{"code":"x","message":"see https://blobs.example/a?`+testSignature+`","target":"packages"}]`
	res, err := runExeSubmissionStatus(t.Context(), f.client, ExeSubmissionStatusArgs{AppID: testExeID})
	if err != nil || res.ReadyToSubmit || res.completeness() != "packages: see https://blobs.example/a" {
		t.Errorf("status = %+v, %v", res, err)
	}
	for _, id := range []string{"nope", "../x"} {
		if _, err := runExeSubmissionStatus(t.Context(), f.client, ExeSubmissionStatusArgs{AppID: testExeID, SubmissionID: id}); err == nil || strings.Contains(err.Error(), "no MSI or EXE app") {
			t.Errorf("submission %q: error = %v", id, err)
		}
	}
}

// --- reads ---

func TestExeReads(t *testing.T) {
	f := newExeFake(t)
	listing, err := runExeListing(t.Context(), f.client, ExeListingArgs{AppID: strings.ToUpper(testExeID), Locale: "EN-us"})
	if err != nil || len(listing.Listings) != 1 || listing.Listings[0].ReleaseNotes != "First release" || listing.Listings[0].Images != 4 || !strings.Contains(listing.Message, "draft") {
		t.Errorf("listing = %+v, %v", listing, err)
	}
	images, err := runExeImages(t.Context(), f.client, ExeImagesArgs{AppID: testExeID, Type: "storelogo9x16"})
	want := []ExeImage{{Locale: "de-de", Type: "StoreLogo9x16", Position: 1, ID: "l3", Width: 720, Height: 1080, URL: "https://blobs.example/l3"}}
	if err != nil || !slices.Equal(images.Images, want) {
		t.Errorf("images = %+v, %v; want %+v", images.Images, err, want)
	}
	f.ongoing, f.submissions["77"] = "77", "INPROGRESS"
	details, err := runExeDetails(t.Context(), f.client, ExeDetailsArgs{AppID: testExeID})
	if err != nil || details.Website != "https://contoso.com" || details.Subcategory != "Database" || !details.DependsOnDrivers ||
		!slices.Equal(details.Markets, []string{"BR", "DE", "US"}) || !slices.Equal(details.RequiredHardware, []string{"Touch"}) || details.ActiveSubmissionID != "77" {
		t.Errorf("details = %+v, %v", details, err)
	}
	f.wantCalls()
}

// --- setup, errors and IDs ---

func TestExeAppIDs(t *testing.T) {
	for id, want := range map[string]string{"": "is required", testAppID: "product ID", "../x": "product ID"} {
		if _, err := resolveExeAppID(id); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("exe app %q: error = %v, want %q", id, err, want)
		}
	}
	if _, err := resolveMicrosoftAppID(testExeID); err == nil || !strings.Contains(err.Error(), "rollout microsoft exe") {
		t.Errorf("packaged app with a product ID: error = %v", err)
	}
}

func TestExeSetup(t *testing.T) {
	tests := map[string]struct {
		env  map[string]string
		want string
	}{
		"no seller ID":      {map[string]string{microsoftSellerEnv: ""}, "set-seller-id"},
		"bad seller ID":     {map[string]string{microsoftSellerEnv: "Contoso"}, "seller ID is not a number"},
		"plain HTTP":        {map[string]string{"MICROSOFT_EXE_API_BASE_URL": "http://proxy.example.com"}, "must start with https://"},
		"no credentials":    {map[string]string{"MICROSOFT_API_BASE_URL": "http://127.0.0.1:1", microsoftTenantEnv: ""}, "no tenant ID"},
		"local test server": {map[string]string{"MICROSOFT_API_BASE_URL": "http://127.0.0.1:1", "MICROSOFT_EXE_API_BASE_URL": "http://127.0.0.1:1", microsoftTenantEnv: ""}, ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			setMicrosoftEnv(t)
			t.Setenv(microsoftSellerEnv, testSeller)
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			cfg := mustLoadMicrosoft(t)
			err := cfg.validateExe()
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("validateExe = %v, want %q", err, tc.want)
			}
			if err := cfg.validate(); err != nil {
				t.Errorf("packaged apps stopped working: %v", err)
			}
		})
	}
}

func TestExeTokenRequest(t *testing.T) {
	f := newExeFake(t)
	if _, err := runExeSubmissionStatus(t.Context(), f.client, ExeSubmissionStatusArgs{AppID: testExeID}); err != nil {
		t.Fatal(err)
	}
	if len(f.store.forms) != 1 {
		t.Fatalf("%d token requests, want 1", len(f.store.forms))
	}
	form := f.store.forms[0]
	if form.Get("scope") != "https://api.store.microsoft.com/.default" || form.Get("grant_type") != "client_credentials" || form.Has("resource") {
		t.Errorf("token request = %v", form)
	}
}

func TestExeErrors(t *testing.T) {
	tests := map[string]struct {
		status int
		body   string
		want   string
		not    string
	}{
		"unauthorized": {401, `{"message":"denied"}`, "check that the seller ID belongs", "mandatory updates"},
		"conflict":     {409, `{"isSuccess":false,"errors":[{"code":"conflict","message":"busy"}]}`, "Partner Center 409 (conflict): busy", "mandatory updates"},
		"missing app":  {404, `{}`, "no MSI or EXE app " + testExeID, ""},
		"signed URL":   {400, `{"isSuccess":false,"errors":[{"code":"bad","message":"cannot read https://blobs.example/a?` + testSignature + `&x=1."}]}`, "cannot read https://blobs.example/a", "s3cret"},
		"raw body":     {400, `bad https://blobs.example/a?` + testSignature, "bad https://blobs.example/a", "s3cret"},
		"only warned":  {200, `{"isSuccess":false,"errors":[{"code":"warning","message":"careful"}]}`, "careful", ""},
		"correlation":  {400, `{"isSuccess":false,"errors":[{"code":"bad","message":"x"}]}`, "[correlation ID abc]", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newExeFake(t)
			f.intercept = func(w http.ResponseWriter, _ *http.Request, _ string) bool {
				w.Header().Set("X-Correlation-ID", "abc")
				writeJSON(w, tc.status, tc.body)
				return true
			}
			_, err := runExeListing(t.Context(), f.client, ExeListingArgs{AppID: testExeID})
			if err == nil || !strings.Contains(err.Error(), tc.want) || tc.not != "" && strings.Contains(err.Error(), tc.not) {
				t.Errorf("error = %v, want %q without %q", err, tc.want, tc.not)
			}
		})
	}
}

func TestMicrosoftSetSellerID(t *testing.T) {
	setMicrosoftEnv(t)
	path := writeConfig(t, "[microsoft]\ntenant_id = \""+testTenantID+"\"\n")
	useConfig(t, path)
	var out bytes.Buffer
	microsoftSetSellerIDCmd.SetOut(&out)
	t.Cleanup(func() { microsoftSetSellerIDCmd.SetOut(nil) })
	if err := microsoftSetSellerIDCmd.RunE(microsoftSetSellerIDCmd, []string{"not a number"}); err == nil {
		t.Error("a seller ID that is no number was accepted")
	}
	if err := microsoftSetSellerIDCmd.RunE(microsoftSetSellerIDCmd, []string{" 4242 "}); err != nil {
		t.Fatal(err)
	}
	if cfg := mustLoadMicrosoft(t); cfg.SellerID != "4242" || cfg.TenantID != testTenantID {
		t.Errorf("config = %+v", cfg)
	}
}

func TestExeWriteFromTheCLI(t *testing.T) {
	f := newExeFake(t)
	t.Setenv("MICROSOFT_API_BASE_URL", f.store.URL)
	t.Setenv("MICROSOFT_EXE_API_BASE_URL", f.store.URL)
	f.store.exe = func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer exe-token") // test mode has a token of its own
		f.serve(w, r)
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		rootCmd.SetArgs(append([]string{"microsoft", "exe", "--config", configPath}, args...))
		rootCmd.SetOut(&out)
		rootCmd.SetErr(io.Discard)
		t.Cleanup(func() { rootCmd.SetArgs(nil); rootCmd.SetOut(nil); rootCmd.SetErr(nil) })
		// The shared root command keeps its context, so one that ends with this
		// test would break whichever runs next.
		err := rootCmd.ExecuteContext(context.Background())
		return out.String(), err
	}
	out, err := run("details", "set", "--app", testExeID, "--future-markets=false")
	if err != nil || !strings.Contains(out, "future_markets") || strings.Contains(out, "pen_and_ink") {
		t.Errorf("details set = %v\n%s", err, out)
	}
	for command, want := range map[string]string{
		"listing": "First release", "images": "StoreLogo9x16", "details": "DeveloperTools", "packages": "X64", "submission status": "draft",
	} {
		out, err = run(append(strings.Fields(command), "--app", testExeID, "--format", "table")...)
		if err != nil || !strings.Contains(out, want) {
			t.Errorf("%s = %v, want %q in\n%s", command, err, want, out)
		}
	}
	f.wantCalls()
}
