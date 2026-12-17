package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Packages of a packaged (MSIX) app: what a local file holds, and how a set of
// packages in a submission is changed. The files travel in the same archive as
// new media; see media_microsoft.go.

// maxMicrosoftPackageBytes is the Store's limit for one package or bundle.
const maxMicrosoftPackageBytes = 25 << 30

// microsoftPackagesKey is where an app submission keeps its packages.
const microsoftPackagesKey = "applicationPackages"

// microsoftPackageFile is a local package staged for upload, with what its
// manifest says.
type microsoftPackageFile struct {
	microsoftFile
	Version       string   `json:"version"`
	Architectures []string `json:"architectures"`
	// Targets are the device families the package runs on, with their lowest
	// version. A bundle does not say.
	Targets []string `json:"targets,omitempty"`
	// parts holds the architectures of each package or bundle in the file. Only
	// an upload file has more than one.
	parts [][]string
}

func (p *microsoftPackageFile) describe() string {
	text := fmt.Sprintf("%s (version %s, %s, %s)", filepath.Base(p.Path), p.Version, strings.Join(p.Architectures, "/"), humanBytes(p.Bytes))
	if len(p.Targets) > 0 {
		text += " for " + strings.Join(p.Targets, ", ")
	}
	return text + ", SHA-256 " + p.SHA256
}

// microsoftPackageItem is either a package the submission has, by its 1-based
// position, or a new file.
type microsoftPackageItem struct {
	Keep int                   `json:"keep,omitempty"`
	File *microsoftPackageFile `json:"file,omitempty"`
}

// microsoftPackagesEdit is the complete new set of packages.
type microsoftPackagesEdit struct {
	Items []microsoftPackageItem `json:"items"`
	// Percentage is the share of existing customers who get the new packages
	// first. Zero gives them to everybody.
	Percentage float64 `json:"percentage,omitempty"`
	// Spreads is whether customers get a package that they would not get today:
	// a new one, or one whose rollout was halted.
	Spreads bool `json:"spreads,omitempty"`
	// FlightID is set for the packages of a flight.
	FlightID string `json:"flight_id,omitempty"`
}

func (e *microsoftPackagesEdit) hasNew() bool {
	return slices.ContainsFunc(e.Items, func(item microsoftPackageItem) bool { return item.File != nil })
}

// reachesEveryone tells whether the packages go to every customer at once.
func (e *microsoftPackagesEdit) reachesEveryone() bool {
	return e != nil && e.Spreads && e.Percentage == 0 && e.FlightID == ""
}

// removes counts the packages of a submission that the edit leaves out.
func (e *microsoftPackagesEdit) removes(sub microsoftSubmission) int {
	if e == nil {
		return 0
	}
	kept := 0
	for _, item := range e.Items {
		if item.File == nil {
			kept++
		}
	}
	return len(sub.packages()) - kept
}

// brings reports whether one of the new files is a package that was published
// before. Only the content proves that: one of the same version and architecture
// can need a newer Windows.
func (e *microsoftPackagesEdit) brings(pkg MicrosoftPackage) bool {
	return slices.ContainsFunc(e.Items, func(item microsoftPackageItem) bool {
		return item.File != nil && pkg.holds(item.File)
	})
}

// withdraws counts the packages that go away without new ones in their place,
// including those that customers still get since a rollout was halted.
func (e *microsoftPackagesEdit) withdraws(base *microsoftBase) int {
	if e == nil || e.Spreads {
		return 0
	}
	return e.removes(base.sub) + len(base.replaced)
}

// fraction is the share of customers the edit reaches, for the guard rails, or
// nil when it spreads nothing.
func (e *microsoftPackagesEdit) fraction() *float64 {
	if e == nil || !e.Spreads {
		return nil
	}
	fraction := 1.0
	if e.Percentage > 0 {
		fraction = e.Percentage / 100
	}
	return &fraction
}

// MicrosoftPackage is one package of a submission.
type MicrosoftPackage struct {
	// Position counts from 1.
	Position     int      `json:"position"`
	ID           string   `json:"id,omitempty"`
	FileName     string   `json:"file_name"`
	Version      string   `json:"version,omitempty"`
	Architecture string   `json:"architecture,omitempty"`
	Targets      []string `json:"target_device_families,omitempty"`
	Languages    []string `json:"languages,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

func (p MicrosoftPackage) label() string {
	return p.describe("position " + strconv.Itoa(p.Position))
}

// describe names the package, with its version and architecture after details.
func (p MicrosoftPackage) describe(details ...string) string {
	if p.Version != "" {
		details = append(details, "version "+p.Version)
	}
	if p.Architecture != "" {
		details = append(details, p.Architecture)
	}
	if len(details) == 0 {
		return p.FileName
	}
	return fmt.Sprintf("%s (%s)", p.FileName, strings.Join(details, ", "))
}

// holds reports whether a published package is known to have the file's content.
func (p MicrosoftPackage) holds(file *microsoftPackageFile) bool {
	return strings.Contains(strings.ToLower(p.FileName), contentTag(file.SHA256))
}

// presentPackages lists the raw packages that are not on their way out.
func presentPackages(items []any) []any {
	var out []any
	for _, item := range items {
		if jsonObject(item)["fileStatus"] != "PendingDelete" {
			out = append(out, item)
		}
	}
	return out
}

// packages lists the packages of a submission.
func (s microsoftSubmission) packages() []MicrosoftPackage {
	texts := func(v any) []string {
		var out []string
		for _, item := range jsonList(v) {
			out = append(out, jsonText(item))
		}
		return out
	}
	out := []MicrosoftPackage{}
	for i, item := range presentPackages(jsonList(s[microsoftPackagesKey])) {
		raw := jsonObject(item)
		out = append(out, MicrosoftPackage{
			Position: i + 1, ID: jsonText(raw["id"]), FileName: jsonText(raw["fileName"]),
			Version: jsonText(raw["version"]), Architecture: jsonText(raw["architecture"]),
			Targets: texts(raw["targetDeviceFamilies"]), Languages: texts(raw["languages"]), Capabilities: texts(raw["capabilities"]),
		})
	}
	return out
}

// apply makes the submission hold exactly the packages of the edit. One that is
// left out stays in the list marked PendingDelete, which is how the API is told
// to remove it.
func (e *microsoftPackagesEdit) apply(sub microsoftSubmission) error {
	current := presentPackages(jsonList(sub[microsoftPackagesKey]))
	kept := map[int]bool{}
	var out []any
	for _, item := range e.Items {
		if item.File != nil {
			// The API requires the two minimums, and ignores them for anything
			// newer than Windows 8.
			out = append(out, map[string]any{
				"fileName": item.File.Name, "fileStatus": "PendingUpload",
				"minimumDirectXVersion": "None", "minimumSystemRam": "None",
			})
			continue
		}
		if item.Keep < 1 || item.Keep > len(current) || kept[item.Keep] {
			return fmt.Errorf("package %d is not there to keep", item.Keep)
		}
		kept[item.Keep] = true
		out = append(out, current[item.Keep-1])
	}
	for i, item := range current {
		if !kept[i+1] {
			gone := maps.Clone(jsonObject(item))
			gone["fileStatus"] = "PendingDelete"
			out = append(out, gone)
		}
	}
	sub[microsoftPackagesKey] = out
	return nil
}

// describe lists the new set of packages and who gets it.
func (e *microsoftPackagesEdit) describe(before microsoftSubmission) []string {
	scope := microsoftScope{FlightID: e.FlightID}
	current := before.packages()
	out := []string{"packages:"}
	kept := map[int]bool{}
	for _, item := range e.Items {
		if item.File != nil {
			out = append(out, "  upload "+item.File.describe())
			continue
		}
		kept[item.Keep] = true
		out = append(out, "  keep "+current[item.Keep-1].label())
	}
	for i, pkg := range current {
		if !kept[i+1] {
			out = append(out, "  REMOVE "+pkg.label())
		}
	}
	switch {
	case !e.Spreads:
	case e.Percentage > 0:
		out = append(out, fmt.Sprintf("who gets these packages: %s of %s, picked at random. The %s takes no other update until the rollout is finalized or halted", formatPercentage(e.Percentage), scope.people(), scope.noun()))
	default:
		out = append(out, "who gets these packages: "+scope.everybody()+", at once")
	}
	return out
}

func formatPercentage(percentage float64) string {
	return strconv.FormatFloat(percentage, 'g', -1, 64) + "%"
}

// canonicalPackages reduces packages to what can be compared. Partner Center
// fills in the details of one that is waiting for its upload, and may or may not
// still list one that is being removed.
func canonicalPackages(items []any) []any {
	var out []any
	for _, item := range presentPackages(items) {
		if raw := jsonObject(item); raw["fileStatus"] == "PendingUpload" {
			item = map[string]any{"fileName": raw["fileName"], "fileStatus": raw["fileStatus"]}
		}
		out = append(out, item)
	}
	return out
}

// --- rollout settings inside a submission ---

// microsoftRolloutPath is where a gradual rollout shows up in a comparison.
const microsoftRolloutPath = "packageDeliveryOptions.packageRollout"

func (s microsoftSubmission) rollout() microsoftRollout {
	var out microsoftRollout
	data, err := json.Marshal(jsonObject(s["packageDeliveryOptions"])["packageRollout"])
	if err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// setRollout says who gets the packages of a new submission. It is always set:
// a submission starts as a copy of the published one, and would otherwise also
// copy a rollout that is over.
func (s microsoftSubmission) setRollout(percentage float64) {
	if percentage == 0 && !s.rollout().Enabled {
		return
	}
	options := jsonObject(s["packageDeliveryOptions"])
	if options == nil {
		options = map[string]any{}
		s["packageDeliveryOptions"] = options
	}
	rollout := jsonObject(options["packageRollout"])
	if rollout == nil {
		rollout = map[string]any{}
		options["packageRollout"] = rollout
	}
	rollout["isPackageRollout"] = percentage > 0
	rollout["packageRolloutPercentage"] = percentage
}

// --- reading a package file ---

var microsoftPackageTypes = []string{".msix", ".appx", ".msixbundle", ".appxbundle", ".msixupload", ".appxupload"}

// microsoftIdentity is what a manifest says a package is.
type microsoftIdentity struct {
	Name, Publisher, Version string
	Architectures, Targets   []string
	// parts is as in microsoftPackageFile.
	parts [][]string
}

// stageMicrosoftPackage validates and stages one package file for an app.
func stageMicrosoftPackage(path string, app microsoftApplication) (*microsoftPackageFile, error) {
	ext := strings.ToLower(filepath.Ext(path))
	if !slices.Contains(microsoftPackageTypes, ext) {
		return nil, fmt.Errorf("%q is not a package the Store takes — it has to be one of %s; MSI and EXE installers belong to another kind of app", path, strings.Join(microsoftPackageTypes, ", "))
	}
	base := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	file, err := stageMicrosoftFile(path, plainFileName(base), maxMicrosoftPackageBytes)
	if err != nil {
		return nil, err
	}
	in, err := os.Open(file.Path)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	defer in.Close()
	identity, err := readPackageIdentity(in, file.Bytes, ext)
	if err != nil {
		return nil, fmt.Errorf("%q is not a readable package: %w", path, err)
	}
	if want := app.PackageIdentityName; want != "" && identity.Name != want {
		return nil, fmt.Errorf("%q is a package of %s, and this app is %s — check the app ID and the Identity in the package's manifest", path, identity.Name, want)
	}
	if want := app.PackageFamilyName; want != "" && !strings.EqualFold(identity.Name+"_"+publisherID(identity.Publisher), want) {
		return nil, fmt.Errorf("%q was built for the publisher %q, which is not this app's — copy the publisher from Partner Center → Product identity into the package's manifest", path, identity.Publisher)
	}
	return &microsoftPackageFile{microsoftFile: *file, Version: identity.Version, Architectures: identity.Architectures, Targets: identity.Targets, parts: identity.parts}, nil
}

// plainFileName keeps the characters of a name that are safe everywhere on the
// way to the Store, which asks for names without others.
func plainFileName(name string) string {
	out := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, name)
	return out[:min(len(out), 80)]
}

// publisherID is the last part of a package family name. Windows derives it from
// the publisher: the first 64 bits of a SHA-256 over its UTF-16 form.
func publisherID(publisher string) string {
	var data []byte
	for _, unit := range utf16.Encode([]rune(publisher)) {
		data = append(data, byte(unit), byte(unit>>8))
	}
	sum := sha256.Sum256(data)
	// 13 characters of 5 bits need one bit more than there is.
	return base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding).EncodeToString(sum[:8])
}

// readPackageIdentity reads the manifest of a package, a bundle, or the upload
// file that holds one.
func readPackageIdentity(in io.ReaderAt, size int64, ext string) (microsoftIdentity, error) {
	archive, err := zip.NewReader(in, size)
	if err != nil {
		return microsoftIdentity{}, err
	}
	if strings.HasSuffix(ext, "upload") {
		return readUploadIdentity(archive)
	}
	if strings.HasSuffix(ext, "bundle") {
		var manifest struct {
			Identity microsoftManifestIdentity
			Packages []struct {
				Type         string `xml:"Type,attr"`
				Architecture string `xml:"Architecture,attr"`
			} `xml:"Packages>Package"`
		}
		if err := readManifest(archive, "AppxMetadata/AppxBundleManifest.xml", &manifest); err != nil {
			return microsoftIdentity{}, err
		}
		var architectures []string
		for _, pkg := range manifest.Packages {
			// Windows treats a package without a type as a resource.
			if strings.EqualFold(pkg.Type, "application") {
				architectures = append(architectures, pkg.Architecture)
			}
		}
		return manifest.Identity.settle(architectures, nil)
	}
	var manifest struct {
		Identity microsoftManifestIdentity
		Families []struct {
			Name string `xml:"Name,attr"`
			Min  string `xml:"MinVersion,attr"`
		} `xml:"Dependencies>TargetDeviceFamily"`
	}
	if err := readManifest(archive, "AppxManifest.xml", &manifest); err != nil {
		return microsoftIdentity{}, err
	}
	var targets []string
	for _, family := range manifest.Families {
		targets = append(targets, family.Name+" "+family.Min+"+")
	}
	return manifest.Identity.settle([]string{manifest.Identity.Architecture}, targets)
}

type microsoftManifestIdentity struct {
	Name         string `xml:"Name,attr"`
	Publisher    string `xml:"Publisher,attr"`
	Version      string `xml:"Version,attr"`
	Architecture string `xml:"ProcessorArchitecture,attr"`
}

func (m microsoftManifestIdentity) settle(architectures, targets []string) (microsoftIdentity, error) {
	if m.Name == "" || m.Publisher == "" {
		return microsoftIdentity{}, errors.New("its manifest names no identity")
	}
	if _, err := parsePackageVersion(m.Version); err != nil {
		return microsoftIdentity{}, err
	}
	out := microsoftIdentity{Name: m.Name, Publisher: m.Publisher, Version: m.Version, Targets: targets}
	for _, architecture := range architectures {
		if architecture = strings.ToLower(architecture); architecture == "" {
			architecture = "neutral"
		}
		if !slices.Contains(out.Architectures, architecture) {
			out.Architectures = append(out.Architectures, architecture)
		}
	}
	slices.Sort(out.Architectures)
	if len(out.Architectures) == 0 {
		return microsoftIdentity{}, errors.New("the bundle holds no application package")
	}
	out.parts = [][]string{slices.Clone(out.Architectures)}
	return out, nil
}

// readUploadIdentity reads the packages inside an upload file. They have to
// agree on everything but the architecture.
func readUploadIdentity(archive *zip.Reader) (microsoftIdentity, error) {
	var out microsoftIdentity
	for _, entry := range archive.File {
		ext := strings.ToLower(filepath.Ext(entry.Name))
		if !slices.Contains(microsoftPackageTypes, ext) || strings.HasSuffix(ext, "upload") {
			continue
		}
		identity, err := readNestedIdentity(entry, ext)
		if err != nil {
			return out, fmt.Errorf("%s: %w", entry.Name, err)
		}
		if out.Name == "" {
			out = identity
			continue
		}
		if identity.Name != out.Name || identity.Publisher != out.Publisher || identity.Version != out.Version {
			return out, errors.New("it holds packages of different apps or versions")
		}
		if same := commonPackage(out.parts, identity.parts); same != nil {
			return out, fmt.Errorf("it holds two packages of version %s for %s", out.Version, strings.Join(same, "/"))
		}
		out.parts = append(out.parts, identity.parts...)
		for _, architecture := range identity.Architectures {
			if !slices.Contains(out.Architectures, architecture) {
				out.Architectures = append(out.Architectures, architecture)
			}
		}
		slices.Sort(out.Architectures)
	}
	if out.Name == "" {
		return out, errors.New("it holds no package")
	}
	return out, nil
}

// readNestedIdentity unpacks a package to a temporary file, since reading a ZIP
// takes random access.
func readNestedIdentity(entry *zip.File, ext string) (microsoftIdentity, error) {
	out, err := os.CreateTemp("", "rollout-package-*"+ext)
	if err != nil {
		return microsoftIdentity{}, err
	}
	defer os.Remove(out.Name())
	defer out.Close()
	in, err := entry.Open()
	if err != nil {
		return microsoftIdentity{}, err
	}
	defer in.Close()
	size, err := io.Copy(out, io.LimitReader(in, maxMicrosoftPackageBytes+1))
	if err != nil {
		return microsoftIdentity{}, err
	}
	if size > maxMicrosoftPackageBytes {
		return microsoftIdentity{}, fmt.Errorf("it is larger than %s", humanBytes(maxMicrosoftPackageBytes))
	}
	return readPackageIdentity(out, size, ext)
}

func readManifest(archive *zip.Reader, name string, into any) error {
	const most = 16 << 20
	for _, entry := range archive.File {
		if !strings.EqualFold(strings.ReplaceAll(entry.Name, `\`, "/"), name) {
			continue
		}
		in, err := entry.Open()
		if err != nil {
			return err
		}
		defer in.Close()
		data, err := io.ReadAll(io.LimitReader(in, most+1))
		if err != nil {
			return err
		}
		if len(data) > most {
			return fmt.Errorf("its %s is too large", name)
		}
		if err := xml.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), into); err != nil {
			return fmt.Errorf("read its %s: %w", name, err)
		}
		return nil
	}
	return fmt.Errorf("it has no %s", name)
}

// parsePackageVersion reads a version of four numbers.
func parsePackageVersion(version string) ([4]int, error) {
	var out [4]int
	parts := strings.Split(version, ".")
	if len(parts) != len(out) {
		return out, fmt.Errorf("its version %q is not made of four numbers", version)
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 16)
		if err != nil {
			return out, fmt.Errorf("its version %q is not made of four numbers from 0 to 65535", version)
		}
		out[i] = int(n)
	}
	return out, nil
}

// --- rules between packages ---

// commonPackage returns the architectures of a package that two files of the
// same version both hold, or nil.
func commonPackage(a, b [][]string) []string {
	for _, part := range a {
		if slices.ContainsFunc(b, func(other []string) bool { return slices.Equal(part, other) }) {
			return part
		}
	}
	return nil
}

// check looks at a set of packages as the Store will. It refuses two
// that it could not tell apart, and returns warnings about the rest.
func (e *microsoftPackagesEdit) check(base microsoftSubmission) ([]string, error) {
	type known struct {
		name, version string
		parts         [][]string
		fresh         bool
	}
	current := base.packages()
	var all []known
	for _, item := range e.Items {
		if item.File != nil {
			all = append(all, known{filepath.Base(item.File.Path), item.File.Version, item.File.parts, true})
			continue
		}
		pkg := current[item.Keep-1]
		all = append(all, known{pkg.FileName, pkg.Version, [][]string{{strings.ToLower(pkg.Architecture)}}, false})
	}
	var warnings []string
	for i, a := range all {
		version, err := parsePackageVersion(a.version)
		if a.fresh && version[3] != 0 {
			warnings = append(warnings, fmt.Sprintf("%s has version %s, and the Store reserves the last number — certification may refuse it unless it is 0", a.name, a.version))
		}
		for j, b := range all {
			if i >= j && b.fresh || !a.fresh {
				continue
			}
			other, otherErr := parsePackageVersion(b.version)
			if err != nil || otherErr != nil {
				continue
			}
			order, same := slices.Compare(version[:], other[:]), commonPackage(a.parts, b.parts)
			switch {
			case order == 0 && same != nil:
				return nil, fmt.Errorf("%s and %s both have version %s for %s, which the Store does not take — raise the version, or leave out the other one with --replace", a.name, b.name, a.version, strings.Join(same, "/"))
			case order < 0 && !b.fresh:
				warnings = append(warnings, fmt.Sprintf("%s (version %s) stays and is newer than %s (version %s): a device that can run both keeps getting the newer one", b.name, b.version, a.name, a.version))
			}
		}
	}
	return warnings, nil
}

// --- requests ---

// microsoftRollout is the state of a gradual rollout.
type microsoftRollout struct {
	Enabled    bool    `json:"isPackageRollout"`
	Percentage float64 `json:"packageRolloutPercentage"`
	Status     string  `json:"packageRolloutStatus"`
	Fallback   string  `json:"fallbackSubmissionId"`
}

const (
	microsoftRolloutInProgress = "PackageRolloutInProgress"
	microsoftRolloutComplete   = "PackageRolloutComplete"
	microsoftRolloutStopped    = "PackageRolloutStopped"
)

// stage names the state the way the other results do.
func (r microsoftRollout) stage() string {
	switch {
	case r.Status == microsoftRolloutInProgress:
		return "in_progress"
	case !r.Enabled:
		return "none"
	case r.Status == microsoftRolloutStopped:
		return "halted"
	case r.Status == microsoftRolloutComplete:
		return "finalized"
	case r.Status == "PackageRolloutNotStarted":
		return "not_started"
	}
	return "unknown"
}

func (c *MicrosoftClient) packageRollout(ctx context.Context, scope microsoftScope, submissionID string) (microsoftRollout, error) {
	var out microsoftRollout
	err := c.do(ctx, http.MethodGet, scope.submissionPath(submissionID)+"/packagerollout", nil, nil, &out)
	return out, err
}
