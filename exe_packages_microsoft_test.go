package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	exeURL    = "https://cdn.contoso.com/1.2/setup.exe"
	msiURL    = "https://cdn.contoso.com/1.2/setup.msi"
	secretURL = "https://cdn.contoso.com/1.2/setup.exe?key=s3cret"
)

var exeBytes, msiBytes = testProgram(), testDatabase()

// testProgram is a program with one section of 512 bytes and a signature of 8,
// 1032 bytes in all.
func testProgram() string {
	b := make([]byte, 1032)
	copy(b, "MZ")
	b[0x3c] = 0x40
	copy(b[0x40:], "PE\x00\x00")
	const optional = 0x40 + 24
	put := func(at int, value uint32) { binary.LittleEndian.PutUint32(b[at:], value) }
	b[0x40+6], b[0x40+20], b[0x40+22] = 1, 240, 2
	binary.LittleEndian.PutUint16(b[optional:], 0x20b)
	put(optional+108, 16)
	put(optional+112+32, 1024)
	put(optional+112+36, 8)
	put(optional+240+16, 512)
	put(optional+240+20, 512)
	return string(b)
}

// testDatabase is a container with the directory in its first sector and the
// table of sectors in its second.
func testDatabase() string {
	b := make([]byte, 3*512)
	copy(b, "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")
	b[30] = 9
	for at := 68; at < 512; at++ {
		b[at] = 0xff
	}
	binary.LittleEndian.PutUint32(b[76:], 1)
	for i, word := range msiClass {
		binary.LittleEndian.PutUint32(b[512+80+4*i:], word)
	}
	for at := 1024 + 8; at < len(b); at++ {
		b[at] = 0xff // only the first two sectors are in use
	}
	return string(b)
}

func patched(file string, at int, with ...byte) []byte {
	b := []byte(file)
	copy(b[at:], with)
	return b
}

// newPackagesFake is an app with an EXE for X64 and an MSI for Arm64. The EXE
// has fields that rollout only passes on.
func newPackagesFake(t *testing.T) *exeFake {
	t.Helper()
	f := newExeFake(t)
	f.draft.Packages[0]["futureField"] = "keep"
	f.draft.Packages[0]["errorDetails"] = []any{map[string]any{"errorScenario": "rebootRequired",
		"errorScenarioDetails": []any{map[string]any{"errorValue": "3010", "errorUrl": "https://contoso.com/3010?t=s3cret"}}}}
	f.draft.Packages = append(f.draft.Packages, map[string]any{
		"packageId": "p2", "packageUrl": "https://contoso.com/setup.msi", "packageType": "MSI", "isSilentInstall": true,
		"installerParameters": nil, "languages": []any{"en-US", "de-DE"}, "architectures": []any{"Arm64"},
	})
	f.installers = map[string][]byte{exeURL: []byte(exeBytes), secretURL: []byte(exeBytes), msiURL: []byte(msiBytes)}
	return f
}

func (f *exeFake) serveInstaller(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.Header.Get("Referer") != "" {
		f.t.Errorf("installer asked for with %s and Referer %q", r.Method, r.Header.Get("Referer"))
	}
	if f.intercept != nil && f.intercept(w, r, "INSTALLER "+r.URL.String()) {
		return
	}
	data := f.installers[r.URL.String()]
	if data == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = w.Write(data)
}

// packageTexts is the draft's packages without their IDs, in order.
func (f *exeFake) packageTexts() []string {
	f.t.Helper()
	var out []string
	for _, pkg := range f.draft.Packages {
		pkg = maps.Clone(pkg)
		maps.DeleteFunc(pkg, func(key string, value any) bool { return key == "packageId" || value == nil })
		data, err := json.Marshal(pkg)
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, string(data))
	}
	return out
}

var (
	setPackage    = ExeUpdatePackageArgs{AppID: testExeID, PackageID: "p1", URL: exeURL}
	addPackage    = ExeAddPackageArgs{AppID: testExeID, URL: msiURL, Architecture: "x86", Languages: []string{"EN-us", "en-us"}, InstallerParameters: "/qn"}
	deletePackage = ExeDeletePackageArgs{AppID: testExeID, PackageID: "p2"}
)

func TestExePackagesRead(t *testing.T) {
	f := newPackagesFake(t)
	res, err := runExePackages(t.Context(), f.client, ExePackagesArgs{AppID: testExeID})
	if err != nil || len(res.Packages) != 2 || !res.ReadyToSubmit || !strings.Contains(res.Message, "draft") {
		t.Fatalf("packages = %+v, %v", res, err)
	}
	first, second := res.Packages[0], res.Packages[1]
	if first.PackageID != "p1" || first.Type != "exe" || first.Architecture != "X64" || first.Silent || !strings.HasPrefix(first.URL, "https://contoso.com/setup.exe (") ||
		!strings.HasPrefix(first.InstallerParameters, "/S CONFIGURL=") || len(first.ReturnCodes) != 1 || !strings.HasPrefix(first.ReturnCodes[0], "3010 = rebootRequired https://contoso.com/3010") {
		t.Errorf("first package = %+v", first)
	}
	if second.Type != "msi" || !second.Silent || second.URL != "https://contoso.com/setup.msi" || !slices.Equal(second.Languages, []string{"en-US", "de-DE"}) {
		t.Errorf("second package = %+v", second)
	}
	if data, _ := json.Marshal(res); strings.Contains(string(data), "s3cret") {
		t.Errorf("a secret is shown: %s", data)
	}
	f.wantCalls()
}

func TestExeSetPackage(t *testing.T) {
	f := newPackagesFake(t)
	other := f.packageTexts()[1]
	res := previewExe(f, runExeUpdatePackage, setPackage)
	for _, want := range []string{"Change package p1 (exe X64)", "→ " + exeURL, "EXE, 1032 bytes, SHA-256 ", "stops there"} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview misses %q:\n%s", want, res.Preview)
		}
	}
	if strings.Contains(res.Preview, "languages") || strings.Contains(res.Preview, "s3cret") {
		t.Errorf("preview shows too much:\n%s", res.Preview)
	}
	done := f.mustApply(res.ConfirmToken)
	f.wantCalls("PATCH /packages/p1", "POST /packages/commit")
	if body := f.bodies[0]; len(body) != 1 || body["packageUrl"] != exeURL {
		t.Errorf("sent %v, want only the address", body)
	}
	if !strings.Contains(done.Detail, "Nothing was submitted") || f.draft.Packages[0]["futureField"] != "keep" || f.packageTexts()[1] != other {
		t.Errorf("detail %q, packages %v", done.Detail, f.packageTexts())
	}
}

func TestExeSetPackageFields(t *testing.T) {
	yes, no := true, false
	tests := map[string]struct {
		args ExeUpdatePackageArgs
		want map[string]any // what is sent
		show string
	}{
		"everything": {
			ExeUpdatePackageArgs{PackageID: "p1", URL: msiURL, Architecture: "arm64", Languages: []string{"fr-FR"}, Silent: &yes, Clear: []string{"installer_parameters", "error_codes_url"}},
			map[string]any{"packageUrl": msiURL, "packageType": "msi", "architectures": []any{"Arm64"}, "languages": []any{"fr-fr"}, "isSilentInstall": true, "installerParameters": "", "genericDocUrl": ""},
			"type: exe → msi",
		},
		"the other package": {
			ExeUpdatePackageArgs{PackageID: "p2", Silent: &no, InstallerParameters: "/qn", ErrorCodesURL: "https://contoso.com/codes"},
			map[string]any{"isSilentInstall": false, "installerParameters": "/qn", "genericDocUrl": "https://contoso.com/codes"},
			"installer_parameters: (none) → /qn",
		},
		"only the query": {
			ExeUpdatePackageArgs{PackageID: "p1", InstallerParameters: "/S CONFIGURL=https://contoso.com/config?channel=0ther"},
			map[string]any{"installerParameters": "/S CONFIGURL=https://contoso.com/config?channel=0ther"},
			`it changes only in the part that is not shown`,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			tc.args.AppID = testExeID
			res := previewExe(f, runExeUpdatePackage, tc.args)
			if !strings.Contains(res.Preview, tc.show) || strings.Contains(res.Preview, "s3cret") || strings.Contains(res.Preview, "0ther") {
				t.Errorf("preview, want %q and no secret:\n%s", tc.show, res.Preview)
			}
			f.mustApply(res.ConfirmToken)
			got, _ := json.Marshal(f.bodies[0])
			want, _ := json.Marshal(tc.want)
			if string(got) != string(want) {
				t.Errorf("sent %s, want %s", got, want)
			}
		})
	}
}

// The API may spell a key with other capitals than its documentation.
func TestExeSetPackageKeepsTheSpelling(t *testing.T) {
	f := newPackagesFake(t)
	f.draft.Packages[0]["packageURL"] = f.draft.Packages[0]["packageUrl"]
	delete(f.draft.Packages[0], "packageUrl")
	f.mustApply(previewExe(f, runExeUpdatePackage, setPackage).ConfirmToken)
	if f.bodies[0]["packageURL"] != exeURL || len(f.bodies[0]) != 1 {
		t.Errorf("sent %v", f.bodies[0])
	}
}

func TestExeSetPackageWithoutAChange(t *testing.T) {
	f := newPackagesFake(t)
	res, err := runExeUpdatePackage(t.Context(), f.client, ExeUpdatePackageArgs{AppID: testExeID, PackageID: "p2", URL: "https://contoso.com/setup.msi", Languages: []string{"de-de", "en-us"}})
	if err != nil || res.ConfirmToken != "" || !strings.Contains(res.Detail, "nothing to do") {
		t.Errorf("update = %+v, %v", res, err)
	}
	f.draft.Packages = f.draft.Packages[1:]
	if res := previewExe(f, runExeUpdatePackage, ExeUpdatePackageArgs{AppID: testExeID, Architecture: "x64"}); !strings.Contains(res.Preview, "package p2") {
		t.Errorf("the only package was not picked:\n%s", res.Preview)
	}
}

func TestExeAddPackage(t *testing.T) {
	f := newPackagesFake(t)
	before := f.packageTexts()
	res := previewExe(f, runExeAddPackage, addPackage)
	for _, want := range []string{"Add a package", "url: " + msiURL, "type: msi", "architecture: x86", "languages: en-us\n", "installer_parameters: /qn"} {
		if !strings.Contains(res.Preview, want) {
			t.Errorf("preview misses %q:\n%s", want, res.Preview)
		}
	}
	done := f.mustApply(res.ConfirmToken)
	f.wantCalls("PUT /packages", "POST /packages/commit")
	after := f.packageTexts()
	if len(after) != 3 || !slices.Equal(after[:2], before) || f.draft.Packages[2]["packageType"] != "msi" || !strings.Contains(done.Detail, "new IDs") {
		t.Errorf("packages = %v, detail %q", after, done.Detail)
	}
}

func TestExeDeletePackage(t *testing.T) {
	f := newPackagesFake(t)
	before := f.packageTexts()
	res := previewExe(f, runExeDeletePackage, deletePackage)
	if !strings.Contains(res.Preview, "Remove package p2 (MSI Arm64)") {
		t.Errorf("preview:\n%s", res.Preview)
	}
	again := f.mustConfirm(res.ConfirmToken)
	if again.Applied || again.ConfirmToken == "" {
		t.Fatalf("one confirmation was enough: %+v", again)
	}
	f.wantCalls()
	f.mustApply(again.ConfirmToken)
	f.wantCalls("PUT /packages", "POST /packages/commit")
	if after := f.packageTexts(); !slices.Equal(after, before[:1]) {
		t.Errorf("packages = %v", after)
	}
}

func TestExePackageRefusals(t *testing.T) {
	set := func(change func(*ExeUpdatePackageArgs)) func(*exeFake) error {
		return func(f *exeFake) error {
			args := setPackage
			change(&args)
			_, err := runExeUpdatePackage(f.t.Context(), f.client, args)
			return err
		}
	}
	add := func(change func(*ExeAddPackageArgs)) func(*exeFake) error {
		return func(f *exeFake) error {
			args := addPackage
			change(&args)
			_, err := runExeAddPackage(f.t.Context(), f.client, args)
			return err
		}
	}
	remove := func(id string) func(*exeFake) error {
		return func(f *exeFake) error {
			_, err := runExeDeletePackage(f.t.Context(), f.client, ExeDeletePackageArgs{AppID: testExeID, PackageID: id})
			return err
		}
	}
	tests := map[string]struct {
		run  func(*exeFake) error
		want string
	}{
		"nothing to change": {set(func(a *ExeUpdatePackageArgs) { a.URL = "" }), "nothing to change"},
		"bad app ID":        {set(func(a *ExeUpdatePackageArgs) { a.AppID = testAppID }), "product ID"},
		"which package":     {set(func(a *ExeUpdatePackageArgs) { a.PackageID = "" }), "p1 (exe X64), p2 (MSI Arm64)"},
		"unknown package":   {set(func(a *ExeUpdatePackageArgs) { a.PackageID = "p9" }), `no package "p9"`},
		"no ID at all": {func(f *exeFake) error {
			f.draft.Packages = f.draft.Packages[:1]
			delete(f.draft.Packages[0], "packageId")
			return set(func(a *ExeUpdatePackageArgs) { a.PackageID = "" })(f)
		}, "without its ID"},
		"no package to change": {func(f *exeFake) error {
			f.draft.Packages = nil
			return set(func(*ExeUpdatePackageArgs) {})(f)
		}, "exe packages add"},
		"plain HTTP":               {set(func(a *ExeUpdatePackageArgs) { a.URL = "http://cdn.contoso.com/a.exe?key=s3cret" }), "has to start with https://"},
		"password":                 {set(func(a *ExeUpdatePackageArgs) { a.URL = "https://me:s3cret@cdn.contoso.com/a.exe" }), "password"},
		"space":                    {set(func(a *ExeUpdatePackageArgs) { a.URL = "https://cdn.contoso.com/a.exe?key=x s3cret" }), "percent-encoded"},
		"fragment":                 {set(func(a *ExeUpdatePackageArgs) { a.URL = exeURL + "#x" }), `"#"`},
		"architecture":             {set(func(a *ExeUpdatePackageArgs) { a.Architecture = "ia64" }), "use one of Neutral"},
		"language":                 {set(func(a *ExeUpdatePackageArgs) { a.Languages = []string{"English"} }), "not a language code"},
		"error page with a secret": {set(func(a *ExeUpdatePackageArgs) { a.ErrorCodesURL = "ftp://contoso.com/O'Brien?sig=s3cret" }), "not a web address"},
		"error page":               {set(func(a *ExeUpdatePackageArgs) { a.ErrorCodesURL = "codes" }), "not a web address"},
		"clear":                    {set(func(a *ExeUpdatePackageArgs) { a.Clear = []string{"url"} }), "cannot be cleared"},
		"set and cleared":          {set(func(a *ExeUpdatePackageArgs) { a.InstallerParameters, a.Clear = "/S", []string{"installer_parameters"} }), "both set and cleared"},
		"not silent":               {set(func(a *ExeUpdatePackageArgs) { a.Clear = []string{"installer_parameters"} }), "--silent"},
		"EXE without page":         {set(func(a *ExeUpdatePackageArgs) { a.PackageID = "p2" }), "--error-codes-url"},
		"missing installer":        {set(func(a *ExeUpdatePackageArgs) { a.URL = "https://cdn.contoso.com/none.exe?key=s3cret" }), "https://cdn.contoso.com/none.exe cannot be used: the server answered 404"},
		"web page": {func(f *exeFake) error {
			f.installers[exeURL] = []byte("<html>")
			return set(func(*ExeUpdatePackageArgs) {})(f)
		}, "neither an EXE nor an MSI"},
		"empty file": {func(f *exeFake) error { f.installers[exeURL] = []byte{}; return set(func(*ExeUpdatePackageArgs) {})(f) }, "neither an EXE nor an MSI"},
		"MSIX": {func(f *exeFake) error {
			f.installers[exeURL] = []byte("PK\x03\x04")
			return set(func(*ExeUpdatePackageArgs) {})(f)
		}, "ZIP or MSIX"},
		"no address":         {add(func(a *ExeAddPackageArgs) { a.URL = "" }), "--url"},
		"no architecture":    {add(func(a *ExeAddPackageArgs) { a.Architecture = "" }), "--architecture"},
		"no languages":       {add(func(a *ExeAddPackageArgs) { a.Languages = nil }), "--languages"},
		"no parameters":      {add(func(a *ExeAddPackageArgs) { a.InstallerParameters = "" }), "--installer-parameters"},
		"added without page": {add(func(a *ExeAddPackageArgs) { a.URL = exeURL }), "--error-codes-url"},
		"added twice":        {add(func(a *ExeAddPackageArgs) { a.URL, a.Architecture = "https://contoso.com/setup.msi", "ARM64" }), "already has this installer as package p2"},
		"delete nothing":     {remove(""), "--package"},
		"delete unknown":     {remove("p9"), `no package "p9"`},
		"delete the last": {func(f *exeFake) error {
			f.draft.Packages = f.draft.Packages[1:]
			return remove("p2")(f)
		}, "the only package"},
		"submission in progress": {func(f *exeFake) error {
			f.ongoing, f.submissions["77"] = "77", "INPROGRESS"
			return remove("p2")(f)
		}, "submission 77 is still in progress"},
		"listing incomplete": {func(f *exeFake) error {
			f.ready, f.problems = false, `[{"code":"x","message":"broken","target":"packages"},{"code":"x","message":"no age rating","target":"properties"}]`
			return remove("p2")(f)
		}, "no age rating"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			err := tc.run(f)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("error = %v, want %q", err, tc.want)
			}
			f.wantCalls()
		})
	}
}

func TestExeInstallerDownload(t *testing.T) {
	redirect := func(to string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { w.Header().Set("Location", to); w.WriteHeader(http.StatusFound) }
	}
	tests := map[string]struct {
		answer func(http.ResponseWriter)
		times  int // how often the answer is given before the file is served
		want   string
		err    bool
	}{
		"busy at first":           {func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, 2, "SHA-256", false},
		"always busy":             {func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) }, 99, "answered 503", true},
		"redirect":                {redirect("https://files.contoso.com/1.2/setup.exe?sig=s3cret"), 1, "redirects to files.contoso.com", false},
		"insecure redirect":       {redirect("http://files.contoso.com/1.2/setup.exe"), 1, "without https", true},
		"unreadable redirect":     {redirect("https://files.contoso.com/%zz?sig=s3cret"), 99, "failed to parse Location header", true},
		"relative and unreadable": {redirect("/%zz?sig=s3cret"), 99, "failed to parse Location header", true},
		"redirect loop":           {redirect(secretURL), 99, "redirects too often", true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			f.installers["https://files.contoso.com/1.2/setup.exe?sig=s3cret"] = []byte(exeBytes)
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if !strings.HasPrefix(call, "INSTALLER https://cdn.") || tc.times == 0 {
					return false
				}
				tc.times--
				tc.answer(w)
				return true
			}
			args := setPackage
			args.URL = secretURL
			res, err := runExeUpdatePackage(t.Context(), f.client, args)
			text := res.Preview
			if err != nil {
				text = err.Error()
			}
			if (err != nil) != tc.err || !strings.Contains(text, tc.want) || strings.Contains(text, "s3cret") {
				t.Errorf("update = %q, want %q", text, tc.want)
			}
		})
	}
}

func TestExePackageConfirmRefusesStalePreview(t *testing.T) {
	tests := map[string]struct {
		change func(f *exeFake)
		want   string
	}{
		"installer replaced":    {func(f *exeFake) { f.installers[exeURL] = patched(exeBytes, 600, 1) }, "changed since the preview"},
		"installer gone":        {func(f *exeFake) { delete(f.installers, exeURL) }, "answered 404 (Not Found) — nothing was changed"},
		"other package changed": {func(f *exeFake) { f.draft.Packages[1]["packageUrl"] = "https://contoso.com/new.msi" }, "the packages changed"},
		"unknown field changed": {func(f *exeFake) { f.draft.Packages[0]["futureField"] = "new" }, "the packages changed"},
		"return codes changed":  {func(f *exeFake) { f.draft.Packages[0]["errorDetails"] = nil }, "the packages changed"},
		"submission started":    {func(f *exeFake) { f.ongoing, f.submissions["77"] = "77", "INPROGRESS" }, "submission 77 is still in progress"},
		"another seller":        {func(f *exeFake) { f.client.cfg.SellerID = "1" }, "different Partner Center sign-in or seller ID"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			res := previewExe(f, runExeUpdatePackage, setPackage)
			tc.change(f)
			if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("confirm error = %v, want %q", err, tc.want)
			}
			f.wantCalls()
		})
	}
	// Text elsewhere in the draft is not what this change is about.
	f := newPackagesFake(t)
	res := previewExe(f, runExeUpdatePackage, setPackage)
	f.draft.Listings["de-de"]["description"] = "Anders"
	f.mustApply(res.ConfirmToken)
}

func TestExePackageFailures(t *testing.T) {
	const badFile = `[{"code":"packageuploaderror","message":"cannot download https://cdn.contoso.com/1.2/setup.exe?key=s3cret"}]`
	once := func(call string, do func(f *exeFake, w http.ResponseWriter)) func(*exeFake) {
		return func(f *exeFake) {
			done := false
			f.intercept = func(w http.ResponseWriter, _ *http.Request, got string) bool {
				if done || got != call {
					return false
				}
				done = true
				do(f, w)
				return true
			}
		}
	}
	lost := func(f *exeFake, w http.ResponseWriter) { w.WriteHeader(http.StatusBadGateway) }
	undo := []string{"PATCH /packages/p1", "POST /packages/commit", "PATCH /packages/p1", "POST /packages/commit"}
	tests := map[string]struct {
		setup func(*exeFake)
		want  string
		calls []string
		// changed is set when the former packages cannot come back.
		changed bool
	}{
		"change refused": {once("PATCH /packages/p1", func(_ *exeFake, w http.ResponseWriter) { refuseExe(w, "bad address") }),
			"bad address — the draft was not changed", undo[:1], false},
		"answer lost": {once("PATCH /packages/p1", func(f *exeFake, w http.ResponseWriter) {
			f.draft.Packages[0]["packageUrl"] = secretURL
			lost(f, w)
		}), "put back as they were", []string{undo[0], undo[2], undo[3]}, false},
		"answer lost and nothing done": {once("PATCH /packages/p1", lost), "are as they were, and the former values were sent again", []string{undo[0], undo[2]}, false},
		"answers keep getting lost": {func(f *exeFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "PATCH /packages/p1" {
					return false
				}
				lost(f, w)
				return true
			}
		}, "could not be sent again to be sure", []string{undo[0], undo[2]}, false},
		"answer lost and done later": {func(f *exeFake) {
			reads := 0
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "PATCH /packages/p1" && len(f.calls) == 1 {
					lost(f, w)
					return true
				}
				if call == "GET /packages" && len(f.calls) == 1 {
					if reads++; reads == 3 {
						f.draft.Packages[0]["packageUrl"] = secretURL
					}
				}
				return false
			}
		}, "put back as they were", []string{undo[0], undo[2], undo[3]}, false},
		"new IDs": {once("POST /packages/commit", func(f *exeFake, w http.ResponseWriter) {
			f.draft.Packages[0]["packageId"] = "p7"
			refuseExe(w, "not now")
		}), "got new IDs", undo[:2], true},
		"commit refused": {once("POST /packages/commit", func(_ *exeFake, w http.ResponseWriter) { refuseExe(w, "not now") }), "not now — the packages were put back", undo, false},
		"commit lost":    {once("POST /packages/commit", lost), "put back as they were", undo, false},
		"installer rejected": {func(f *exeFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /packages/commit" {
					f.ready, f.problems = !f.ready, badFile
				}
				return false
			}
		}, "refused: cannot download https://cdn.contoso.com/1.2/setup.exe — the packages were put back", undo, false},
		"former installer rejected too": {func(f *exeFake) {
			f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /packages/commit" {
					f.ready, f.problems = false, badFile
				}
				return false
			}
		}, "saved again, but Partner Center reports: cannot download https://cdn.contoso.com/1.2/setup.exe; check", undo, false},
		"undo still processing": {func(f *exeFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "POST /packages/commit" {
					return false
				}
				if f.ready {
					f.ready = false
					refuseExe(w, "not now")
					return true
				}
				return false
			}
		}, "still processing them; check", undo, false},
		"saved differently": {once("POST /packages/commit", func(f *exeFake, w http.ResponseWriter) {
			f.draft.Packages[0]["languages"] = []any{"fr-fr"}
			f.ok(w, nil)
		}), "left alone", undo[:2], true},
		"unknown field dropped": {once("POST /packages/commit", func(f *exeFake, w http.ResponseWriter) {
			delete(f.draft.Packages[0], "futureField")
			f.ok(w, nil)
		}), "left alone", undo[:2], true},
		"undo refused": {func(f *exeFake) {
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "POST /packages/commit" && (call != "PATCH /packages/p1" || len(f.calls) == 1) {
					return false
				}
				refuseExe(w, "not now")
				return true
			}
		}, "could not be put back (Partner Center refused this (badrequest): listings: not now); check them in Partner Center", undo[:3], true},
		"undone differently": {func(f *exeFake) {
			commits := 0
			f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
				if call != "POST /packages/commit" {
					return false
				}
				if commits++; commits == 1 {
					refuseExe(w, "not now")
					return true
				}
				f.draft.Packages[1]["languages"] = []any{"fr-fr"}
				return false
			}
		}, "could not be put back (they are not what they were)", undo, true},
		"submission started": {once("POST /packages/commit", func(f *exeFake, w http.ResponseWriter) {
			f.ongoing, f.submissions["77"] = "77", "INPROGRESS"
			f.ok(w, nil)
		}), "submission 77 was started in the meantime", undo[:3], true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			args := setPackage
			args.URL = secretURL
			res := previewExe(f, runExeUpdatePackage, args)
			before := f.packageTexts()
			tc.setup(f)
			_, err := f.confirm(res.ConfirmToken)
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("confirm error = %v, want %q", err, tc.want)
			}
			f.wantCalls(tc.calls...)
			if same := slices.Equal(before, f.packageTexts()); same == tc.changed {
				t.Errorf("packages = %v, were %v", f.packageTexts(), before)
			}
		})
	}
}

// A draft whose packages already had a problem can still get a new one.
func TestExePackageNewProblemInABrokenDraft(t *testing.T) {
	const old = `{"code":"packageuploaderror","message":"p2 cannot be downloaded"}`
	tests := map[string]struct {
		after    string // problems after the commit
		rejected bool
	}{
		"names the package":       {old + `,{"code":"packageuploaderror","message":"package P1 failed"}`, true},
		"names the address":       {`{"code":"packageuploaderror","message":"cannot download https://cdn.contoso.com/1.2/setup.exe?key=s3cret"}`, true},
		"only the old one":        {old, false},
		"names the other package": {`{"code":"packageuploaderror","message":"p2 timed out, like p10"}`, false},
		"names nothing":           {`{"code":"packageuploaderror","message":"upload failed"}`, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			f.ready, f.problems = false, "["+old+"]"
			args := setPackage
			args.URL = secretURL
			res := previewExe(f, runExeUpdatePackage, args)
			before := f.packageTexts()
			f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /packages/commit" {
					f.problems = "[" + tc.after + "]"
					if len(f.calls) > 2 {
						f.problems = "[" + old + "]"
					}
				}
				return false
			}
			done, err := f.confirm(res.ConfirmToken)
			if tc.rejected {
				if err == nil || !strings.Contains(err.Error(), "refused: ") || !strings.Contains(err.Error(), "put back as they were") || !slices.Equal(before, f.packageTexts()) {
					t.Errorf("confirm = %v, packages %v", err, f.packageTexts())
				}
			} else if err != nil || !strings.Contains(done.Detail, "cannot be submitted yet") {
				t.Errorf("confirm = %+v, %v", done, err)
			}
			if err != nil && strings.Contains(err.Error(), "s3cret") || strings.Contains(done.Detail, "s3cret") {
				t.Errorf("a secret is shown: %v %v", done, err)
			}
		})
	}
}

// The ID of an added package is only known once it was saved.
func TestExeAddPackageRejectedByItsNewID(t *testing.T) {
	for id, rejected := range map[string]bool{"new3": true, "new1": false} {
		t.Run(id, func(t *testing.T) {
			f := newPackagesFake(t)
			f.ready, f.problems = false, `[{"code":"packageuploaderror","message":"p1 cannot be downloaded"}]`
			before := f.packageTexts()
			res := previewExe(f, runExeAddPackage, addPackage)
			f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /packages/commit" {
					f.problems = `[{"code":"packageuploaderror","message":"` + id + ` cannot be downloaded"}]`
				}
				return false
			}
			_, err := f.confirm(res.ConfirmToken)
			if rejected != (err != nil && strings.Contains(err.Error(), "refused: new3 cannot")) || rejected != slices.Equal(before, f.packageTexts()) {
				t.Errorf("error = %v, packages %v", err, f.packageTexts())
			}
		})
	}
}

// Taking back an added or deleted package needs the whole list again.
func TestExeAddPackageIsTakenBack(t *testing.T) {
	f := newPackagesFake(t)
	before := f.packageTexts()
	res := previewExe(f, runExeAddPackage, addPackage)
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call != "POST /packages/commit" || len(f.calls) > 2 {
			return false
		}
		refuseExe(w, "not now")
		return true
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "put back as they were") {
		t.Errorf("error = %v", err)
	}
	f.wantCalls("PUT /packages", "POST /packages/commit", "PUT /packages", "POST /packages/commit")
	if after := f.packageTexts(); !slices.Equal(before, after) {
		t.Errorf("packages = %v", after)
	}
}

// Sending the whole list again would give every package a new ID for nothing.
func TestExeAddPackageWithALostAnswer(t *testing.T) {
	f := newPackagesFake(t)
	before := f.snapshot()
	res := previewExe(f, runExeAddPackage, addPackage)
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "PUT /packages" {
			w.WriteHeader(http.StatusBadGateway)
			return true
		}
		return false
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "are as they were; the change may still show up") {
		t.Errorf("error = %v", err)
	}
	f.wantCalls("PUT /packages")
	if f.snapshot() != before {
		t.Errorf("packages = %v", f.packageTexts())
	}
}

// Nothing says that a read shows what was saved but not committed.
func TestExePackageTakesBackWhatItCannotSee(t *testing.T) {
	f := newPackagesFake(t)
	res := previewExe(f, runExeUpdatePackage, setPackage)
	f.intercept = func(w http.ResponseWriter, _ *http.Request, call string) bool {
		switch {
		case call == "PATCH /packages/p1" && len(f.calls) == 1:
			f.ok(w, nil) // acknowledged, and not shown
			return true
		case call == "POST /packages/commit" && len(f.calls) == 2:
			refuseExe(w, "not now")
			return true
		}
		return false
	}
	if _, err := f.confirm(res.ConfirmToken); err == nil || !strings.Contains(err.Error(), "put back as they were") {
		t.Errorf("error = %v", err)
	}
	f.wantCalls("PATCH /packages/p1", "POST /packages/commit", "PATCH /packages/p1", "POST /packages/commit")
	if got := f.bodies[2]; len(got) != 1 || got["packageUrl"] != "https://contoso.com/setup.exe?token=s3cret" {
		t.Errorf("sent %v, want only the former address", got)
	}
}

func TestExeInstallerFormats(t *testing.T) {
	const pe, optional = 0x40, 0x40 + 24
	padded := func(file []byte) []byte { return append(file, make([]byte, installerHeadBytes)...) }
	// In the chained file the header names the list of tables, in sector 2, and
	// that names the only table. chain is where the list continues.
	chained := func(chain uint32, used int) []byte {
		b := append(patched(msiBytes, 76, 0xff, 0xff, 0xff, 0xff), bytes.Repeat([]byte{0xff}, 512)...)
		binary.LittleEndian.PutUint32(b[68:], 2)
		binary.LittleEndian.PutUint32(b[1536:], 1)
		binary.LittleEndian.PutUint32(b[1536+508:], chain)
		binary.LittleEndian.PutUint32(b[1024+4*used:], 0xfffffffe)
		return b
	}
	tests := map[string]struct {
		file []byte
		want string // empty means that the file is fine
	}{
		"chained tables":       {chained(0xfffffffe, 2), ""},
		"chained and cut":      {chained(0xfffffffe, 3), "its end is missing"},
		"chain in circles":     {chained(2, 2), "damaged"},
		"chain out of reach":   {chained(9, 2), "its end is missing"},
		"used sector missing":  {patched(msiBytes, 1024+8, 0xfe, 0xff, 0xff, 0xff), "its end is missing"},
		"table listed twice":   {patched(msiBytes, 80, 1, 0, 0, 0), "damaged"},
		"half a sector":        {[]byte(msiBytes + msiBytes[1024:1300])[:1024+300], "its end is missing"},
		"no table":             {patched(msiBytes, 76, 0xff, 0xff, 0xff, 0xff), "damaged"},
		"program":              {[]byte(exeBytes), ""},
		"database":             {[]byte(msiBytes), ""},
		"larger than its head": {padded([]byte(exeBytes)), ""},
		"unsigned":             {patched(exeBytes, optional+112+32, 0, 0, 0, 0, 0, 0, 0, 0)[:1024], ""},
		"only the first bytes": {[]byte("MZ"), "its end is missing"},
		"no PE header":         {[]byte(exeBytes[:pe]), "its end is missing"},
		"no sections":          {[]byte(exeBytes[:optional+100]), "its end is missing"},
		"half a section":       {[]byte(exeBytes[:700]), "its end is missing"},
		"no signature":         {[]byte(exeBytes[:1024]), "its end is missing"},
		"DOS program":          {patched(exeBytes, pe, 'N', 'E'), "not a Windows program"},
		"header out of reach":  {padded(patched(exeBytes, 0x3c, 0xff, 0xff, 0xff, 0x7f)), "not a Windows program"},
		"library":              {patched(exeBytes, pe+23, 0x20), "not a Windows program"},
		"unknown program":      {patched(exeBytes, optional, 0, 0), "not a Windows program"},
		"no data directories":  {patched(exeBytes, pe+20, 2, 0), "not a Windows program"},
		"half a header":        {[]byte(msiBytes[:100]), "its end is missing"},
		"half a directory":     {[]byte(msiBytes[:600]), "its end is missing"},
		"no sector list":       {[]byte(msiBytes[:1024]), "its end is missing"},
		"directory missing":    {patched(msiBytes, 48, 0xfe, 0xff, 0xff, 0xff), "its end is missing"},
		"odd sectors":          {patched(msiBytes, 30, 99), "damaged"},
		"Word document":        {patched(msiBytes, 512+80, 6, 9, 2), "holds something else"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			f.installers[exeURL] = tc.file
			found, err := f.client.fetchInstaller(t.Context(), exeURL)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("installer = %+v, %v; want %q", found, err, tc.want)
				}
				return
			}
			if sum := sha256.Sum256(tc.file); err != nil || found.Size != int64(len(tc.file)) || found.SHA256 != hex.EncodeToString(sum[:]) {
				t.Errorf("installer = %+v, %v", found, err)
			}
		})
	}
}

// A file that cannot be stored is still hashed, and the preview says what was
// not checked.
func TestExeInstallerThatCannotBeStored(t *testing.T) {
	tests := map[string]func(t *testing.T){
		"too large": func(t *testing.T) {
			original := maxScratchBytes
			maxScratchBytes = 1000
			t.Cleanup(func() { maxScratchBytes = original })
		},
		"no directory": func(t *testing.T) {
			gone := filepath.Join(t.TempDir(), "gone")
			t.Setenv("TMPDIR", gone)
			t.Setenv("TMP", gone)
		},
		"just fits": nil,
	}
	for name, setup := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			t.Setenv("TMP", dir)
			if setup != nil {
				setup(t)
			}
			res := previewExe(f, runExeAddPackage, addPackage)
			sum := sha256.Sum256([]byte(msiBytes))
			if !strings.Contains(res.Preview, "1536 bytes, SHA-256 "+hex.EncodeToString(sum[:])) || strings.Contains(res.Preview, "did not check") != (setup != nil) {
				t.Errorf("preview:\n%s", res.Preview)
			}
			f.mustApply(res.ConfirmToken)
			if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
				t.Errorf("left behind: %v, %v", left, err)
			}
		})
	}
}

func TestScratchFileGivesUpOnAFullDisk(t *testing.T) {
	s := newScratchFile()
	name := s.file.Name()
	_ = s.file.Close() // writing fails from here on
	if n, err := s.Write([]byte("data")); n != 4 || err != nil || s.file != nil {
		t.Errorf("write = %d, %v with file %v", n, err, s.file)
	}
	if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file is still there: %v", err)
	}
}

// An apostrophe is allowed in an address.
func TestExePackageHidesOddAddresses(t *testing.T) {
	const odd = "https://contoso.com/O'Brien/codes?sig=it's-s3cret"
	f := newPackagesFake(t)
	f.draft.Packages[0]["errorDetails"].([]any)[0].(map[string]any)["errorScenarioDetails"].([]any)[0].(map[string]any)["errorUrl"] = odd
	res := previewExe(f, runExeUpdatePackage, ExeUpdatePackageArgs{AppID: testExeID, PackageID: "p1", ErrorCodesURL: odd, InstallerParameters: "/S URL='" + odd + "'"})
	if strings.Contains(res.Preview, "s3cret") || !strings.Contains(res.Preview, "https://contoso.com/O'Brien/codes (") {
		t.Errorf("preview:\n%s", res.Preview)
	}
	if done := f.mustApply(res.ConfirmToken); strings.Contains(fmt.Sprint(done), "s3cret") {
		t.Errorf("confirm = %+v", done)
	}
	read, err := runExePackages(t.Context(), f.client, ExePackagesArgs{AppID: testExeID})
	submit := previewExe(f, runExeSubmit, ExeSubmitArgs{AppID: testExeID})
	if text := fmt.Sprint(read, submit); err != nil || strings.Contains(text, "s3cret") {
		t.Errorf("shown: %s, %v", text, err)
	}
}

func TestExePackageWriteOutlivesItsContext(t *testing.T) {
	f := newPackagesFake(t)
	res := previewExe(f, runExeUpdatePackage, setPackage)
	before := f.packageTexts()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.intercept = func(http.ResponseWriter, *http.Request, string) bool {
		if len(f.calls) > 0 && strings.HasPrefix(f.calls[len(f.calls)-1], "POST") {
			cancel()
		}
		return false
	}
	if _, err := runConfirm(ctx, f.client, res.ConfirmToken); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "put back as they were") {
		t.Errorf("error = %v", err)
	}
	if !slices.Equal(before, f.packageTexts()) {
		t.Errorf("packages = %v", f.packageTexts())
	}
}

// Partner Center downloads the installer by itself, and can take its time.
func TestExePackageStatusAfterwards(t *testing.T) {
	const broken = `[{"code":"packageuploaderror","message":"p1 cannot be downloaded"}]`
	tests := map[string]struct {
		problems string // of the draft before the change
		after    string // and after it was committed
		ready    bool
		busy     int
		want     string
		not      string
	}{
		"processed in time":  {"", "", true, 3, "Nothing was submitted", "still"},
		"still processing":   {"", "", true, exePollAttempts + 5, "still processing the packages", "reports"},
		"repaired":           {broken, "", true, 2, "Nothing was submitted", "still"},
		"not repaired":       {broken, broken, false, 0, "Center reports: p1 cannot be downloaded", "processing"},
		"another one broken": {broken, strings.ReplaceAll(broken, "p1", "p2"), false, 0, "Center reports: p2 cannot", "processing"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newPackagesFake(t)
			f.ready, f.problems = tc.problems == "", tc.problems
			res := previewExe(f, runExeUpdatePackage, setPackage)
			f.busy = tc.busy
			f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
				if call == "POST /packages/commit" {
					f.ready, f.problems = tc.ready, tc.after
				}
				return false
			}
			done := f.mustApply(res.ConfirmToken)
			if !strings.Contains(done.Detail, tc.want) || strings.Contains(done.Detail, tc.not) {
				t.Errorf("detail = %q, want %q without %q", done.Detail, tc.want, tc.not)
			}
			f.wantCalls("PATCH /packages/p1", "POST /packages/commit")
		})
	}
}

// The problem that a change repairs is reported until the change is processed.
func TestExePackageWaitsOutAnOldProblem(t *testing.T) {
	f := newPackagesFake(t)
	f.ready, f.problems = false, `[{"code":"packageuploaderror","message":"p1 cannot be downloaded"}]`
	res := previewExe(f, runExeUpdatePackage, setPackage)
	polls := 0
	f.intercept = func(_ http.ResponseWriter, _ *http.Request, call string) bool {
		if call == "GET /status" && len(f.calls) == 2 {
			if polls++; polls == 3 {
				f.ready, f.problems = true, ""
			}
		}
		return false
	}
	if done := f.mustApply(res.ConfirmToken); strings.Contains(done.Detail, "still") {
		t.Errorf("detail = %q", done.Detail)
	}
}

// A problem with the packages keeps other changes out, and says what helps.
func TestExePackageProblemNamesTheFix(t *testing.T) {
	f := newPackagesFake(t)
	f.ready, f.problems = false, `[{"code":"packageuploaderror","message":"p1 cannot be downloaded"}]`
	if _, err := runExeSubmit(t.Context(), f.client, ExeSubmitArgs{AppID: testExeID}); err == nil || !strings.Contains(err.Error(), "exe packages set") || !strings.Contains(err.Error(), "p1 cannot") {
		t.Errorf("submit error = %v", err)
	}
}

func TestExeSubmitShowsReturnCodes(t *testing.T) {
	f := newPackagesFake(t)
	res := previewExe(f, runExeSubmit, ExeSubmitArgs{AppID: testExeID})
	if !strings.Contains(res.Preview, "return codes: 3010 = rebootRequired https://contoso.com/3010") || strings.Contains(res.Preview, "s3cret") || strings.Contains(res.Preview, "packages.1.errorDetails") {
		t.Errorf("preview:\n%s", res.Preview)
	}
	f.draft.Packages[0]["errorDetails"] = nil
	again := f.mustConfirm(res.ConfirmToken)
	if _, err := f.confirm(again.ConfirmToken); err == nil || !strings.Contains(err.Error(), "the draft changed") {
		t.Errorf("confirm error = %v", err)
	}
}

func TestExePackageSecretsStayOutOfTheAudit(t *testing.T) {
	f := newPackagesFake(t)
	args := setPackage
	args.URL = strings.Replace(secretURL, "https", "HTTPS", 1)
	f.installers[secretURL] = []byte(exeBytes)
	f.mustApply(previewExe(f, runExeUpdatePackage, args).ConfirmToken)
	dir, err := stateDir()
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, pattern := range []string{filepath.Join(dir, "*"), filepath.Join(filepath.Dir(dir), "*")} {
		files, _ := filepath.Glob(pattern)
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				continue
			}
			if strings.Contains(string(data), "update_exe_package") {
				found++
			}
			if strings.Contains(string(data), "s3cret") {
				t.Errorf("%s holds the secret: %s", file, data)
			}
		}
	}
	if found == 0 {
		t.Error("the audit log was not found")
	}
}
