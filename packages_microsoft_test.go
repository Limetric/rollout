package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The identity of the test app. The family name ends in the ID that Windows
// derives from the publisher.
const (
	testIdentity  = "Contoso.Reader"
	testPublisher = "CN=Microsoft Corporation, O=Microsoft Corporation, L=Redmond, S=Washington, C=US"
)

// zipOf builds an archive from names and contents, in turn.
func zipOf(t *testing.T, entries ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	archive := zip.NewWriter(&out)
	for i := 0; i < len(entries); i += 2 {
		entry, err := archive.Create(entries[i])
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write([]byte(entries[i+1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func packageManifest(name, publisher, version, architecture string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<Package xmlns="http://schemas.microsoft.com/appx/manifest/foundation/windows10">
  <Identity Name=%q Publisher=%q Version=%q ProcessorArchitecture=%q/>
  <Dependencies><TargetDeviceFamily Name="Windows.Desktop" MinVersion="10.0.17763.0" MaxVersionTested="10.0.22621.0"/></Dependencies>
</Package>`, name, publisher, version, architecture)
}

func msix(t *testing.T, version, architecture string) []byte {
	return zipOf(t, "AppxManifest.xml", packageManifest(testIdentity, testPublisher, version, architecture), "app.exe", "code")
}

func bundle(t *testing.T, version string, architectures ...string) []byte {
	var packages strings.Builder
	for _, architecture := range architectures {
		fmt.Fprintf(&packages, `<Package Type="application" Version=%q Architecture=%q FileName="a.msix"/>`, version, architecture)
	}
	packages.WriteString(`<Package Type="resource" Version="1.0.0.0" FileName="de.msix"/>`)
	return zipOf(t, "AppxMetadata/AppxBundleManifest.xml", "\xef\xbb\xbf"+fmt.Sprintf(
		`<Bundle xmlns="http://schemas.microsoft.com/appx/2013/bundle"><Identity Name=%q Publisher=%q Version=%q/><Packages>%s</Packages></Bundle>`,
		testIdentity, testPublisher, version, packages.String()))
}

func writePackage(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// newPackageFake is an app with two published packages, for x64 and x86.
func newPackageFake(t *testing.T) *submissionFake {
	f := newSubmissionFake(t)
	f.identity = testIdentity
	f.published[microsoftPackagesKey] = decodeSubmission(t, `{"p": [
		{"fileName": "contoso.appx", "fileStatus": "Uploaded", "id": "7", "version": "1.0.0.0", "architecture": "x64", "targetDeviceFamilies": ["Windows.Desktop min version 10.0.17763.0"], "futureField": true},
		{"fileName": "contoso-x86.appx", "fileStatus": "Uploaded", "id": "8", "version": "1.0.0.0", "architecture": "x86"}]}`)["p"]
	return f
}

func (f *submissionFake) setRollout(enabled bool, percentage float64, status string) {
	jsonObject(f.published["packageDeliveryOptions"])["packageRollout"] = map[string]any{
		"isPackageRollout": enabled, "packageRolloutPercentage": percentage, "packageRolloutStatus": status, "fallbackSubmissionId": "99",
	}
}

// serveRollout answers the requests about the published submission's rollout.
func (f *submissionFake) serveRollout(w http.ResponseWriter, call, percentage string) {
	rollout := jsonObject(jsonObject(f.published["packageDeliveryOptions"])["packageRollout"])
	switch call {
	case "GET /submissions/100/packagerollout":
	case "POST /submissions/100/updatepackagerolloutpercentage":
		value, err := strconv.ParseFloat(percentage, 64)
		if err != nil {
			f.t.Errorf("percentage = %q", percentage)
		}
		rollout["packageRolloutPercentage"] = value
	case "POST /submissions/100/haltpackagerollout":
		rollout["packageRolloutStatus"], rollout["packageRolloutPercentage"] = microsoftRolloutStopped, 0.0
	case "POST /submissions/100/finalizepackagerollout":
		rollout["packageRolloutStatus"], rollout["packageRolloutPercentage"] = microsoftRolloutComplete, 100.0
	default:
		f.t.Errorf("unexpected call %s", call)
	}
	f.respond(w, rollout)
}

// draftPackages lists the draft's packages as "status name", with the hash in
// the name cut out.
func (f *submissionFake) draftPackages() string {
	var out []string
	for _, item := range jsonList(f.draft[microsoftPackagesKey]) {
		pkg := jsonObject(item)
		name := jsonText(pkg["fileName"])
		if stem, rest, ok := strings.Cut(name, "_"); ok {
			name = stem + filepath.Ext(rest)
		}
		out = append(out, jsonText(pkg["fileStatus"])+" "+name)
	}
	return strings.Join(out, ", ")
}

func TestMicrosoftUploadPackages(t *testing.T) {
	tests := []struct {
		name       string
		file       string
		data       func(t *testing.T) []byte
		args       MicrosoftUploadPackagesArgs
		want       string
		preview    []string
		rollout    microsoftRollout
		confirmTwo bool
	}{
		{name: "the published ones stay", file: "New App.msix", data: func(t *testing.T) []byte { return msix(t, "2.0.0.0", "x64") },
			want: "Uploaded contoso.appx, Uploaded contoso-x86.appx, PendingUpload new-app.msix", confirmTwo: true,
			preview: []string{"upload New App.msix (version 2.0.0.0, x64,", "for Windows.Desktop 10.0.17763.0+, SHA-256", "keep contoso.appx (position 1, version 1.0.0.0, x64)", "EVERY customer, at once"}},
		{name: "one is replaced", file: "a.msix", data: func(t *testing.T) []byte { return msix(t, "2.0.0.0", "x64") }, args: MicrosoftUploadPackagesArgs{Replace: []int{1}},
			want: "Uploaded contoso-x86.appx, PendingUpload a.msix, PendingDelete contoso.appx", confirmTwo: true, preview: []string{"REMOVE contoso.appx"}},
		{name: "a bundle replaces all, gradually", file: "a.msixbundle", data: func(t *testing.T) []byte { return bundle(t, "2.0.0.0", "x64", "ARM64") },
			args: MicrosoftUploadPackagesArgs{ReplaceAll: true, RolloutPercentage: 7},
			want: "PendingUpload a.msixbundle, PendingDelete contoso.appx, PendingDelete contoso-x86.appx", preview: []string{"version 2.0.0.0, arm64/x64", "who gets these packages: 7% of the customers"},
			rollout: microsoftRollout{Enabled: true, Percentage: 7}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPackageFake(t)
			data := tc.data(t)
			tc.args.AppID, tc.args.Files = testAppID, []string{writePackage(t, tc.file, data)}
			res := preview(f, runMicrosoftUploadPackages, tc.args)
			for _, want := range tc.preview {
				if !strings.Contains(res.Preview, want) {
					t.Errorf("preview lacks %q:\n%s", want, res.Preview)
				}
			}
			if tc.confirmTwo {
				f.mustConfirmTwice(res.ConfirmToken)
			} else {
				f.mustConfirm(res.ConfirmToken)
			}
			if got := f.draftPackages(); got != tc.want {
				t.Errorf("packages = %s\nwant       %s", got, tc.want)
			}
			if got := f.draft.rollout(); got.Enabled != tc.rollout.Enabled || got.Percentage != tc.rollout.Percentage {
				t.Errorf("rollout = %+v, want %+v", got, tc.rollout)
			}
			if len(f.archive) != 1 {
				t.Fatalf("the archive holds %d files", len(f.archive))
			}
			for name, sent := range f.archive {
				if !bytes.Equal(sent, data) || !slices.ContainsFunc(f.draft.packages(), func(p MicrosoftPackage) bool { return p.FileName == name }) {
					t.Errorf("the archive's %s is not the package of the submission", name)
				}
			}
			// Everything that is no package is as it was published.
			for _, key := range []string{"listings", "pricing", "trailers", "notesForCertification", "visibility"} {
				if diff := submissionDifferences(microsoftSubmission{key: f.published[key]}, microsoftSubmission{key: f.draft[key]}); len(diff) > 0 {
					t.Errorf("%s changed: %v", key, diff)
				}
			}
		})
	}
}

func TestMicrosoftPackageRules(t *testing.T) {
	good := func(t *testing.T) []byte { return msix(t, "2.0.0.0", "x64") }
	tests := []struct {
		name, file string
		data       func(t *testing.T) []byte
		args       MicrosoftUploadPackagesArgs
		want       string
	}{
		{"no files", "", nil, MicrosoftUploadPackagesArgs{}, "no files given"},
		{"both kinds of replacing", "a.msix", good, MicrosoftUploadPackagesArgs{Replace: []int{1}, ReplaceAll: true}, "not both"},
		{"no such position", "a.msix", good, MicrosoftUploadPackagesArgs{Replace: []int{3}}, "no package at position 3"},
		{"a fraction", "a.msix", good, MicrosoftUploadPackagesArgs{RolloutPercentage: 0.1}, "write 10 for 10%"},
		{"too many percent", "a.msix", good, MicrosoftUploadPackagesArgs{RolloutPercentage: 101}, "from 1 to 100"},
		{"an installer", "a.exe", good, MicrosoftUploadPackagesArgs{}, "another kind of app"},
		{"no ZIP", "a.msix", func(*testing.T) []byte { return []byte("hello") }, MicrosoftUploadPackagesArgs{}, "not a readable package"},
		{"no manifest", "a.msix", func(t *testing.T) []byte { return zipOf(t, "x", "y") }, MicrosoftUploadPackagesArgs{}, "no AppxManifest.xml"},
		{"another app", "a.msix", func(t *testing.T) []byte {
			return zipOf(t, "AppxManifest.xml", packageManifest("Contoso.Writer", testPublisher, "2.0.0.0", "x64"))
		}, MicrosoftUploadPackagesArgs{}, "a package of Contoso.Writer, and this app is Contoso.Reader"},
		{"another publisher", "a.msix", func(t *testing.T) []byte {
			return zipOf(t, "AppxManifest.xml", packageManifest(testIdentity, "CN=Dev", "2.0.0.0", "x64"))
		}, MicrosoftUploadPackagesArgs{}, `the publisher "CN=Dev"`},
		{"a broken version", "a.msix", func(t *testing.T) []byte { return msix(t, "2.0", "x64") }, MicrosoftUploadPackagesArgs{}, "four numbers"},
		{"a taken version", "a.msix", func(t *testing.T) []byte { return msix(t, "1.0.0.0", "x64") }, MicrosoftUploadPackagesArgs{}, "both have version 1.0.0.0 for x64"},
		{"an empty upload file", "a.msixupload", func(t *testing.T) []byte { return zipOf(t, "a.appxsym", "x") }, MicrosoftUploadPackagesArgs{}, "holds no package"},
		{"an upload file of two versions", "a.msixupload", func(t *testing.T) []byte {
			return zipOf(t, "a.msix", string(msix(t, "2.0.0.0", "x64")), "b.msix", string(msix(t, "3.0.0.0", "x86")))
		}, MicrosoftUploadPackagesArgs{}, "different apps or versions"},
		{"an upload file with the same package twice", "a.msixupload", func(t *testing.T) []byte {
			return zipOf(t, "a.msix", string(msix(t, "2.0.0.0", "x64")), "b.msix", string(msix(t, "2.0.0.0", "x64")))
		}, MicrosoftUploadPackagesArgs{}, "two packages of version 2.0.0.0 for x64"},
		{"an upload file with a published package", "a.msixupload", func(t *testing.T) []byte {
			return zipOf(t, "a.msix", string(msix(t, "1.0.0.0", "arm64")), "b.msix", string(msix(t, "1.0.0.0", "x86")))
		}, MicrosoftUploadPackagesArgs{}, "both have version 1.0.0.0 for x86"},
		{"a bundle without an app", "a.msixbundle", func(t *testing.T) []byte { return bundle(t, "2.0.0.0") }, MicrosoftUploadPackagesArgs{}, "no application package"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPackageFake(t)
			tc.args.AppID = testAppID
			if tc.file != "" {
				tc.args.Files = []string{writePackage(t, tc.file, tc.data(t))}
			}
			_, err := runMicrosoftUploadPackages(t.Context(), f.client, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
		})
	}
	t.Run("an upload file next to one of its packages", func(t *testing.T) {
		f := newPackageFake(t)
		upload := zipOf(t, "x64.msix", string(msix(t, "2.0.0.0", "x64")), "arm.msix", string(msix(t, "2.0.0.0", "arm64")))
		files := []string{writePackage(t, "a.msixupload", upload), writePackage(t, "b.msix", msix(t, "2.0.0.0", "x64"))}
		for range 2 {
			if _, err := runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: files}); err == nil || !strings.Contains(err.Error(), "both have version 2.0.0.0 for x64") {
				t.Errorf("error = %v", err)
			}
			slices.Reverse(files)
		}
		files[1] = writePackage(t, "b.msix", msix(t, "2.0.0.0", "x86"))
		preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: files})
	})
	t.Run("the same file twice", func(t *testing.T) {
		f := newPackageFake(t)
		data := good(t)
		_, err := runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{writePackage(t, "a.msix", data), writePackage(t, "b.msix", data)}})
		if err == nil || !strings.Contains(err.Error(), "the same package") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestMicrosoftUploadFileIdentity(t *testing.T) {
	path := writePackage(t, "a.appxupload", zipOf(t, "x64.msix", string(msix(t, "2.0.0.0", "x64")), "a.appxsym", "symbols", "arm.msix", string(msix(t, "2.0.0.0", "arm64"))))
	file, err := stageMicrosoftPackage(path, microsoftApplication{PackageIdentityName: testIdentity})
	if err != nil || file.Version != "2.0.0.0" || strings.Join(file.Architectures, " ") != "arm64 x64" {
		t.Errorf("file = %+v, %v", file, err)
	}
}

// TestMicrosoftPublisherID uses the publisher of Windows' own apps, whose ID is
// well known.
func TestMicrosoftPublisherID(t *testing.T) {
	if got := publisherID(testPublisher); got != "8wekyb3d8bbwe" {
		t.Errorf("publisher ID = %s", got)
	}
}

func TestMicrosoftPackageWarnings(t *testing.T) {
	f := newPackageFake(t)
	res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{writePackage(t, "a.msix", msix(t, "0.9.0.4", "x64"))}})
	for _, want := range []string{"reserves the last number", "contoso.appx (version 1.0.0.0) stays and is newer than a.msix"} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview lacks %q:\n%s", want, res.Preview)
		}
	}
}

// TestMicrosoftPublishedPackageIsNotSentAgain recognizes a file by the hash in
// its published name.
func TestMicrosoftPublishedPackageIsNotSentAgain(t *testing.T) {
	f := newPackageFake(t)
	path := writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))
	file, err := stageMicrosoftPackage(path, microsoftApplication{})
	if err != nil {
		t.Fatal(err)
	}
	jsonObject(jsonList(f.published[microsoftPackagesKey])[0])["fileName"] = file.Name
	res, err := runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{path}, RolloutPercentage: 10})
	if err != nil || res.ConfirmToken != "" || !strings.Contains(res.Detail, "nothing to do") {
		t.Errorf("result = %+v, %v", res, err)
	}
	staged := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{path}, ReplaceAll: true, RolloutPercentage: 10})
	f.mustConfirm(staged.ConfirmToken)
	if got := f.draftPackages(); got != "Uploaded a.msix, PendingDelete contoso-x86.appx" || f.draft.rollout().Enabled || f.archive != nil {
		t.Errorf("packages = %s, rollout = %+v, archive = %v", got, f.draft.rollout(), f.archive)
	}
}

func TestMicrosoftDeletePackages(t *testing.T) {
	f := newPackageFake(t)
	res := preview(f, runMicrosoftDeletePackages, MicrosoftDeletePackagesArgs{AppID: testAppID, Positions: []int{1}})
	if strings.Contains(res.Preview, "EVERY customer") {
		t.Errorf("removing a package is described as an update for everybody:\n%s", res.Preview)
	}
	f.mustConfirm(res.ConfirmToken)
	if got := f.draftPackages(); got != "Uploaded contoso-x86.appx, PendingDelete contoso.appx" {
		t.Errorf("packages = %s", got)
	}
	for _, positions := range [][]int{nil, {3}, {1, 2}} {
		f := newPackageFake(t)
		if _, err := runMicrosoftDeletePackages(t.Context(), f.client, MicrosoftDeletePackagesArgs{AppID: testAppID, Positions: positions}); err == nil {
			t.Errorf("removing %v was accepted", positions)
		}
	}
}

func TestMicrosoftRemovingSeveralPackagesTakesTwoConfirmations(t *testing.T) {
	f := newPackageFake(t)
	f.published[microsoftPackagesKey] = append(jsonList(f.published[microsoftPackagesKey]), map[string]any{"fileName": "arm.msix", "fileStatus": "Uploaded"})
	f.mustConfirmTwice(preview(f, runMicrosoftDeletePackages, MicrosoftDeletePackagesArgs{AppID: testAppID, Positions: []int{1, 2}}).ConfirmToken)
}

func TestMicrosoftChangedPackageIsRefused(t *testing.T) {
	f := newPackageFake(t)
	path := writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))
	res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{path}, RolloutPercentage: 10})
	if err := os.WriteFile(path, msix(t, "3.0.0.0", "x64"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "changed since the preview") || len(f.calls) != 0 {
		t.Errorf("error = %v after %v", err, f.calls)
	}
}

// TestMicrosoftLostPackageIsNoticed is Partner Center dropping a package from
// the update, or keeping one that was to go.
func TestMicrosoftLostPackageIsNoticed(t *testing.T) {
	for name, change := range map[string]func(items []any) []any{
		"a new one is missing":   func(items []any) []any { return items[1:] },
		"a removed one is there": func(items []any) []any { jsonObject(items[1])["fileStatus"] = "Uploaded"; return items },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackageFake(t)
			res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}, ReplaceAll: true, RolloutPercentage: 10})
			f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "GET /submissions/200" {
					f.draft[microsoftPackagesKey] = change(jsonList(f.draft[microsoftPackagesKey]))
				}
				return false
			}
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), "differs in applicationPackages") || f.draft != nil {
				t.Errorf("error = %v, draft = %v", err, f.draft)
			}
		})
	}
}

// --- rollouts ---

// TestMicrosoftFinishedRolloutIsNotRepeated edits an app whose last packages
// were rolled out gradually. The copy of the submission says so too.
func TestMicrosoftFinishedRolloutIsNotRepeated(t *testing.T) {
	f := newPackageFake(t)
	f.setRollout(true, 100, microsoftRolloutComplete)
	f.mustConfirm(preview(f, runMicrosoftUpdateListing, releaseNotesEdit).ConfirmToken)
	if f.draft.rollout().Enabled {
		t.Error("a change to the listing started another package rollout")
	}

	f = newPackageFake(t)
	f.setRollout(true, 100, microsoftRolloutComplete)
	res, err := runMicrosoftUpdateListing(t.Context(), f.client, MicrosoftUpdateListingArgs{AppID: testAppID, Locale: "en-us", ReleaseNotes: "First release"})
	if err != nil || res.ConfirmToken != "" {
		t.Errorf("an unchanged listing gave %+v, %v", res, err)
	}
}

func TestMicrosoftHaltedRollout(t *testing.T) {
	// The halted rollout brought the ARM and the x86 package. The x64 one is from
	// the submission before it.
	halted := func(t *testing.T) *submissionFake {
		f := newPackageFake(t)
		f.published[microsoftPackagesKey] = append(jsonList(f.published[microsoftPackagesKey]), map[string]any{"fileName": "arm.msix", "fileStatus": "Uploaded", "version": "1.0.0.0", "architecture": "arm64"})
		f.setRollout(true, 0, microsoftRolloutStopped)
		before := f.copyOf(f.published)
		before[microsoftPackagesKey] = jsonList(before[microsoftPackagesKey])[:1]
		f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
			if call != "GET /submissions/99" {
				return false
			}
			f.respond(w, before)
			return true
		}
		return f
	}
	remove := func(positions ...int) MicrosoftDeletePackagesArgs {
		return MicrosoftDeletePackagesArgs{AppID: testAppID, Positions: positions}
	}
	t.Run("other updates would hand the packages out", func(t *testing.T) {
		f := halted(t)
		if _, err := runMicrosoftUpdateListing(t.Context(), f.client, releaseNotesEdit); err == nil || !strings.Contains(err.Error(), "rollout was halted") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("new packages go out", func(t *testing.T) {
		f := halted(t)
		res := preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}, Replace: []int{3}, RolloutPercentage: 10})
		if !strings.Contains(res.Preview, "customers can get them again: contoso-x86.appx (position 2, version 1.0.0.0, x86)\n") {
			t.Errorf("the preview does not warn:\n%s", res.Preview)
		}
		f.mustConfirm(res.ConfirmToken)
		if got := f.draft.rollout(); !got.Enabled || got.Percentage != 10 {
			t.Errorf("rollout = %+v", got)
		}
	})
	t.Run("removing some of them hands out the rest", func(t *testing.T) {
		f := halted(t)
		res := preview(f, runMicrosoftDeletePackages, remove(2))
		if !strings.Contains(res.Preview, "EVERY customer") || !strings.Contains(res.Preview, "again: arm.msix") {
			t.Errorf("the preview does not warn:\n%s", res.Preview)
		}
		f.mustConfirmTwice(res.ConfirmToken)

		t.Setenv("PLAY_MAX_ROLLOUT_FRACTION", "0.2")
		f = halted(t)
		if _, err := runMicrosoftDeletePackages(t.Context(), f.client, remove(2)); err == nil || !strings.Contains(err.Error(), "exceeds the configured maximum") {
			t.Errorf("error = %v", err)
		}
		// What customers already get can stay, whatever the limit.
		if res := preview(f, runMicrosoftDeletePackages, remove(2, 3)); strings.Contains(res.Preview, "EVERY customer") || strings.Contains(res.Preview, "again") {
			t.Errorf("removing all of the halted packages is described as an update:\n%s", res.Preview)
		}
	})
	t.Run("what they were to replace is lost", func(t *testing.T) {
		// The rollout brought one package for x64, instead of one for x64 and one
		// for ARM64.
		armName := "arm.msix"
		replacing := func(t *testing.T) *submissionFake {
			f := halted(t)
			packages := jsonList(f.published[microsoftPackagesKey])
			before := f.copyOf(f.published)
			jsonObject(packages[2])["fileName"] = armName
			before[microsoftPackagesKey] = []any{packages[1], packages[2]}
			f.published[microsoftPackagesKey] = packages[:2]
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "GET /submissions/99" {
					return false
				}
				f.respond(w, before)
				return true
			}
			return f
		}
		const lost = "check that the new set covers the same devices and versions of Windows: "
		f := replacing(t)
		upload := MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}, Replace: []int{1}}
		if res := preview(f, runMicrosoftUploadPackages, upload); !strings.Contains(res.Preview, lost+"arm.msix (version 1.0.0.0, arm64)\n") {
			t.Errorf("the preview does not warn:\n%s", res.Preview)
		}
		// One that only looks like the package from before may not run on the same
		// devices. The package itself does.
		upload.Files = append(upload.Files, writePackage(t, "b.msix", msix(t, "1.0.0.0", "arm64")))
		if res := preview(f, runMicrosoftUploadPackages, upload); !strings.Contains(res.Preview, lost) {
			t.Errorf("the preview does not warn:\n%s", res.Preview)
		}
		file, err := stageMicrosoftPackage(upload.Files[1], microsoftApplication{})
		if err != nil {
			t.Fatal(err)
		}
		armName = file.Name
		f = replacing(t)
		if res := preview(f, runMicrosoftUploadPackages, upload); strings.Contains(res.Preview, "stops offering") {
			t.Errorf("the preview misses that the package stays:\n%s", res.Preview)
		}
		// One package leaves the submission, and another one the Store.
		f = replacing(t)
		res := preview(f, runMicrosoftDeletePackages, remove(1))
		if !strings.Contains(res.Preview, lost) {
			t.Errorf("the preview does not warn:\n%s", res.Preview)
		}
		f.mustConfirmTwice(res.ConfirmToken)

		// A rollout can also have brought nothing new.
		f = replacing(t)
		f.published[microsoftPackagesKey] = jsonList(f.published[microsoftPackagesKey])[1:]
		if _, err := runMicrosoftUpdateListing(t.Context(), f.client, releaseNotesEdit); err == nil || !strings.Contains(err.Error(), "would stop offering them") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("they do not go out unchanged", func(t *testing.T) {
		f := halted(t)
		path := writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))
		file, err := stageMicrosoftPackage(path, microsoftApplication{})
		if err != nil {
			t.Fatal(err)
		}
		jsonObject(jsonList(f.published[microsoftPackagesKey])[1])["fileName"] = file.Name
		if _, err := runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{path}}); err == nil || !strings.Contains(err.Error(), "higher number") {
			t.Errorf("error = %v", err)
		}
	})
	t.Run("without the earlier submission", func(t *testing.T) {
		f := halted(t)
		f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
			if call != "GET /submissions/99" {
				return false
			}
			writeJSON(w, http.StatusForbidden, `{"message":"no"}`)
			return true
		}
		if _, err := runMicrosoftDeletePackages(t.Context(), f.client, remove(2)); err == nil || !strings.Contains(err.Error(), "read submission 99") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestMicrosoftRolloutChanges(t *testing.T) {
	set := func(percentage float64) func(context.Context, *MicrosoftClient) (WriteResult, error) {
		return func(ctx context.Context, c *MicrosoftClient) (WriteResult, error) {
			return runMicrosoftUpdateRollout(ctx, c, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: percentage})
		}
	}
	halt := func(ctx context.Context, c *MicrosoftClient) (WriteResult, error) {
		return runMicrosoftHaltRollout(ctx, c, MicrosoftEndRolloutArgs{AppID: testAppID})
	}
	finalize := func(ctx context.Context, c *MicrosoftClient) (WriteResult, error) {
		return runMicrosoftFinalizeRollout(ctx, c, MicrosoftEndRolloutArgs{AppID: testAppID})
	}
	tests := []struct {
		name    string
		run     func(context.Context, *MicrosoftClient) (WriteResult, error)
		twice   bool
		preview string
		call    string
		want    microsoftRollout
	}{
		{"grow", set(50), false, "from 10% to 50%", "updatepackagerolloutpercentage", microsoftRollout{true, 50, microsoftRolloutInProgress, "99"}},
		{"shrink", set(5), false, "keeps them", "updatepackagerolloutpercentage", microsoftRollout{true, 5, microsoftRolloutInProgress, "99"}},
		{"everybody who can", set(100), false, "still has to be finalized", "updatepackagerolloutpercentage", microsoftRollout{true, 100, microsoftRolloutInProgress, "99"}},
		{"halt", halt, true, "KEEPS them", "haltpackagerollout", microsoftRollout{true, 0, microsoftRolloutStopped, "99"}},
		{"finalize", finalize, true, "cannot be undone", "finalizepackagerollout", microsoftRollout{true, 100, microsoftRolloutComplete, "99"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPackageFake(t)
			f.setRollout(true, 10, microsoftRolloutInProgress)
			res, err := tc.run(t.Context(), f.client)
			if err != nil || !strings.Contains(res.Preview, tc.preview) || len(f.calls) != 0 {
				t.Fatalf("preview = %+v, %v after %v", res, err, f.calls)
			}
			if tc.twice {
				f.mustConfirmTwice(res.ConfirmToken)
			} else {
				f.mustConfirm(res.ConfirmToken)
			}
			if got := f.published.rollout(); got != tc.want || len(f.calls) != 1 || f.calls[0] != "POST /submissions/100/"+tc.call {
				t.Errorf("rollout = %+v after %v", got, f.calls)
			}
		})
	}
}

func TestMicrosoftRolloutThatCannotChange(t *testing.T) {
	tests := []struct {
		enabled bool
		status  string
		want    string
	}{
		{false, "PackageRolloutNotStarted", "not being rolled out gradually"},
		{true, "PackageRolloutNotStarted", "only one in progress"},
		{true, microsoftRolloutStopped, "no way to resume"},
		{true, microsoftRolloutComplete, "is finalized"},
	}
	for _, tc := range tests {
		f := newPackageFake(t)
		f.setRollout(tc.enabled, 10, tc.status)
		if _, err := runMicrosoftFinalizeRollout(t.Context(), f.client, MicrosoftEndRolloutArgs{AppID: testAppID}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want %q", tc.status, err, tc.want)
		}
	}
	f := newPackageFake(t)
	f.setRollout(true, 10, microsoftRolloutInProgress)
	if res, err := runMicrosoftUpdateRollout(t.Context(), f.client, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: 10}); err != nil || res.ConfirmToken != "" {
		t.Errorf("setting the same percentage gave %+v, %v", res, err)
	}
	for _, percentage := range []float64{0, 0.5, -1, 101} {
		if _, err := runMicrosoftUpdateRollout(t.Context(), f.client, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: percentage}); err == nil {
			t.Errorf("%v%% was accepted", percentage)
		}
	}
	notStarted := newPackageFake(t)
	notStarted.setRollout(true, 10, "PackageRolloutNotStarted")
	if _, err := runMicrosoftUpdateListing(t.Context(), notStarted.client, releaseNotesEdit); err == nil || !strings.Contains(err.Error(), "would cut short") {
		t.Errorf("error = %v", err)
	}
	// An app takes no update before the rollout is over.
	if _, err := runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}}); err == nil || !strings.Contains(err.Error(), "rollout finalize --app "+testAppID) {
		t.Errorf("error = %v", err)
	}
}

func TestMicrosoftStaleRolloutIsRefused(t *testing.T) {
	for name, change := range map[string]func(f *submissionFake){
		"somebody else changed it": func(f *submissionFake) { f.setRollout(true, 20, microsoftRolloutInProgress) },
		"another account":          func(f *submissionFake) { f.client.cfg.ClientID = testTenantID },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPackageFake(t)
			f.setRollout(true, 10, microsoftRolloutInProgress)
			res := preview(f, runMicrosoftUpdateRollout, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: 50})
			change(f)
			if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "nothing was changed") || len(f.calls) != 0 {
				t.Errorf("error = %v after %v", err, f.calls)
			}
		})
	}
}

// TestMicrosoftRolloutAnswers covers a request that is refused, whose answer is
// lost, or that is accepted without effect.
func TestMicrosoftRolloutAnswers(t *testing.T) {
	tests := []struct {
		name   string
		status int
		took   bool
		want   string // empty means applied
	}{
		{"refused", http.StatusConflict, false, "nothing was changed"},
		{"lost, but it went through", http.StatusGatewayTimeout, true, ""},
		{"lost", http.StatusGatewayTimeout, false, "is unknown"},
		{"without effect", http.StatusOK, false, "still reports PackageRolloutInProgress at 10%"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newPackageFake(t)
			f.setRollout(true, 10, microsoftRolloutInProgress)
			res := preview(f, runMicrosoftUpdateRollout, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: 50})
			f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
				if r.Method != http.MethodPost {
					return false
				}
				if tc.took {
					f.setRollout(true, 50, microsoftRolloutInProgress)
				}
				writeJSON(w, tc.status, `{"message":"no"}`)
				return true
			}
			out, err := f.confirm(res.ConfirmToken)
			if tc.want == "" {
				if err != nil || !out.Applied {
					t.Errorf("confirm = %+v, %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			if len(f.calls) != 1 {
				t.Errorf("calls = %v, want one request", f.calls)
			}
		})
	}
}

// TestMicrosoftRolloutReadBackEnds is Partner Center going silent after a change.
func TestMicrosoftRolloutReadBackEnds(t *testing.T) {
	old := microsoftSettleTimeout
	microsoftSettleTimeout = 100 * time.Millisecond
	t.Cleanup(func() { microsoftSettleTimeout = old })
	f := newPackageFake(t)
	f.setRollout(true, 10, microsoftRolloutInProgress)
	res := preview(f, runMicrosoftUpdateRollout, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: 50})
	silent := false
	f.intercept = func(w http.ResponseWriter, r *http.Request, _ string) bool {
		if silent {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
				t.Error("the read-back has no deadline")
			}
			return true
		}
		if silent = r.Method == http.MethodPost; silent {
			writeJSON(w, http.StatusGatewayTimeout, `{"message":"no"}`)
		}
		return silent
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "is unknown") {
		t.Errorf("error = %v", err)
	}
}

// TestMicrosoftRolloutCap applies the shared limit on rollouts.
func TestMicrosoftRolloutCap(t *testing.T) {
	t.Setenv("PLAY_MAX_ROLLOUT_FRACTION", "0.2")
	f := newPackageFake(t)
	files := []string{writePackage(t, "a.msix", msix(t, "2.0.0.0", "x64"))}
	preview(f, runMicrosoftUploadPackages, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: files, RolloutPercentage: 20})
	running := newPackageFake(t)
	running.setRollout(true, 10, microsoftRolloutInProgress)
	for name, run := range map[string]func() (WriteResult, error){
		"21%": func() (WriteResult, error) {
			return runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: files, RolloutPercentage: 21})
		},
		"everybody": func() (WriteResult, error) {
			return runMicrosoftUploadPackages(t.Context(), f.client, MicrosoftUploadPackagesArgs{AppID: testAppID, Files: files})
		},
		"growing": func() (WriteResult, error) {
			return runMicrosoftUpdateRollout(t.Context(), running.client, MicrosoftUpdateRolloutArgs{AppID: testAppID, Percentage: 50})
		},
		"finalizing": func() (WriteResult, error) {
			return runMicrosoftFinalizeRollout(t.Context(), running.client, MicrosoftEndRolloutArgs{AppID: testAppID})
		},
	} {
		if _, err := run(); err == nil || !strings.Contains(err.Error(), "exceeds the configured maximum of 20%") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	if _, err := runMicrosoftHaltRollout(t.Context(), running.client, MicrosoftEndRolloutArgs{AppID: testAppID}); err != nil {
		t.Errorf("a halt was refused: %v", err)
	}
}

func TestMicrosoftPackageReads(t *testing.T) {
	f := newPackageFake(t)
	f.setRollout(true, 10, microsoftRolloutInProgress)
	packages, err := runMicrosoftPackages(t.Context(), f.client, MicrosoftPackagesArgs{AppID: testAppID})
	if err != nil || len(packages.Packages) != 2 || packages.Packages[0].Version != "1.0.0.0" || packages.Packages[0].Targets[0] != "Windows.Desktop min version 10.0.17763.0" {
		t.Errorf("packages = %+v, %v", packages, err)
	}
	if packages.Rollout == nil || packages.Rollout.Stage != "in_progress" || packages.Rollout.Percentage != 10 {
		t.Errorf("rollout = %+v", packages.Rollout)
	}
	rollout, err := runMicrosoftRollout(t.Context(), f.client, MicrosoftRolloutArgs{AppID: testAppID})
	if err != nil || rollout.Stage != "in_progress" || rollout.SubmissionID != "100" || rollout.FallbackSubmissionID != "99" {
		t.Errorf("rollout = %+v, %v", rollout, err)
	}
	if data, err := json.Marshal(rollout); err != nil || !strings.Contains(string(data), `"stage":"in_progress"`) {
		t.Errorf("JSON = %s, %v", data, err)
	}
	if len(f.calls) != 0 {
		t.Errorf("reading wrote: %v", f.calls)
	}

	f.published = nil
	rollout, err = runMicrosoftRollout(t.Context(), f.client, MicrosoftRolloutArgs{AppID: testAppID})
	if err != nil || rollout.Stage != "none" || !strings.Contains(rollout.Message, "no published version") {
		t.Errorf("rollout of an unpublished app = %+v, %v", rollout, err)
	}
}

func TestMicrosoftPackageVersion(t *testing.T) {
	for _, bad := range []string{"", "1.2.3", "1.2.3.4.5", "1.2.3.x", "1.2.3.65536", "1.2.3.-1"} {
		if _, err := parsePackageVersion(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	if got, err := parsePackageVersion("1.20.0.65535"); err != nil || got != [4]int{1, 20, 0, 65535} {
		t.Errorf("version = %v, %v", got, errors.Unwrap(err))
	}
}
