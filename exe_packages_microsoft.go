package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// The packages of an MSI or EXE app are installers that the publisher hosts:
// the draft holds their addresses, and Partner Center downloads them once the
// packages are committed. Saving a change and committing it are two requests,
// and neither submits the draft.

// exePackage is an installer in the draft.
type exePackage struct {
	ID            string   `json:"packageId"`
	URL           string   `json:"packageUrl"`
	Type          string   `json:"packageType"`
	Languages     []string `json:"languages"`
	Architectures []string `json:"architectures"`
	// Silent is whether the installer runs silently by itself. One that does
	// not needs Parameters for it.
	Silent     bool   `json:"isSilentInstall"`
	Parameters string `json:"installerParameters"`
	// ErrorsURL explains the installer's error codes.
	ErrorsURL string `json:"genericDocUrl"`
	Errors    []struct {
		Scenario string `json:"errorScenario"`
		Details  []struct {
			Value string `json:"errorValue"`
			URL   string `json:"errorUrl"`
		} `json:"errorScenarioDetails"`
	} `json:"errorDetails"`

	// raw is the package as the API showed it, with what rollout does not know.
	raw map[string]any
}

var exePackageKeys = []string{
	"packageId", "packageUrl", "packageType", "languages", "architectures",
	"isSilentInstall", "installerParameters", "genericDocUrl", "errorDetails",
}

var exeArchitectures = []string{"Neutral", "X86", "X64", "Arm", "Arm64"}

func decodeExePackage(raw map[string]any) (exePackage, error) {
	var pkg exePackage
	data, err := json.Marshal(raw)
	if err == nil {
		err = json.Unmarshal(data, &pkg)
	}
	if err != nil {
		return pkg, fmt.Errorf("read the packages: %w", err)
	}
	pkg.raw = raw
	return pkg, nil
}

// exePackages reads the installers in the draft.
func (c *MicrosoftClient) exePackages(ctx context.Context, appID string) ([]exePackage, error) {
	var data struct {
		Packages []map[string]any `json:"packages"`
	}
	if _, err := c.exeCall(ctx, http.MethodGet, appID, "/packages", nil, &data); err != nil {
		return nil, fmt.Errorf("read the packages: %w", err)
	}
	packages := make([]exePackage, len(data.Packages))
	for i, raw := range data.Packages {
		var err error
		if packages[i], err = decodeExePackage(raw); err != nil {
			return nil, err
		}
	}
	return packages, nil
}

func noteUnknownInPackages(unknown map[string]string, packages []exePackage) error {
	for i, pkg := range packages {
		if err := noteUnknown(unknown, fmt.Sprintf("packages.%d", i+1), pkg.raw, exePackageKeys...); err != nil {
			return err
		}
	}
	return nil
}

func exePackagesDigest(packages []exePackage) (string, error) {
	unknown := map[string]string{}
	if err := noteUnknownInPackages(unknown, packages); err != nil {
		return "", err
	}
	return jsonDigest(map[string]any{"packages": packages, "unknown": unknown})
}

// name tells a package apart from the others in a message.
func (p exePackage) name() string {
	return fmt.Sprintf("%s (%s %s)", p.ID, p.Type, strings.Join(p.Architectures, "/"))
}

// returnCodes lists what the installer's return codes mean.
func (p exePackage) returnCodes() []string {
	var out []string
	for _, scenario := range p.Errors {
		for _, detail := range scenario.Details {
			out = append(out, strings.TrimSpace(fmt.Sprintf("%s = %s %s", detail.Value, scenario.Scenario, detail.URL)))
		}
	}
	slices.Sort(out)
	return out
}

// exePackageFields are the fields to show and compare, as the commands name
// them. Neither capitals nor the order of a list mean anything.
var exePackageFields = []struct {
	name string
	text func(exePackage) string
}{
	{"url", func(p exePackage) string { return p.URL }},
	{"type", func(p exePackage) string { return strings.ToLower(p.Type) }},
	{"architecture", func(p exePackage) string { return foldedList(p.Architectures) }},
	{"languages", func(p exePackage) string { return foldedList(p.Languages) }},
	{"silent", func(p exePackage) string { return fmt.Sprint(p.Silent) }},
	{"installer_parameters", func(p exePackage) string { return p.Parameters }},
	{"error_codes_url", func(p exePackage) string { return p.ErrorsURL }},
	{"return_codes", func(p exePackage) string { return strings.Join(p.returnCodes(), ", ") }},
}

func foldedList(items []string) string {
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = strings.ToLower(item)
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// withoutQueries is a text fit for display, which says when something is left
// out of it.
func withoutQueries(text string) string {
	if shown := withoutSignatures(text); shown != text {
		return shown + ` (the part of an address after "?" is not shown)`
	}
	return text
}

func (p exePackage) describe() []string {
	var out []string
	for _, field := range exePackageFields {
		if text := field.text(p); text != "" {
			out = append(out, field.name+": "+withoutQueries(text))
		}
	}
	return out
}

// changesTo lists what is different in another version of the package.
func (p exePackage) changesTo(next exePackage) []string {
	var out []string
	for _, field := range exePackageFields {
		was, is := field.text(p), field.text(next)
		if was == is {
			continue
		}
		if withoutQueries(was) == withoutQueries(is) {
			out = append(out, fmt.Sprintf(`%s: %s — it changes only after the "?"`, field.name, withoutSignatures(is)))
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s → %s", field.name, orNone(withoutQueries(was)), orNone(withoutQueries(is))))
	}
	return out
}

// sameExePackages tells whether the draft holds the wanted packages, whatever
// their order and IDs. Of the fields that rollout does not know, only one that
// is gone counts: Partner Center may keep track of its own work in them.
func sameExePackages(want, got []exePackage) bool {
	if len(want) != len(got) {
		return false
	}
	left := slices.Clone(got)
	for _, pkg := range want {
		i := slices.IndexFunc(left, func(other exePackage) bool { return len(pkg.changesTo(other)) == 0 && pkg.unknownKeptIn(other) })
		if i < 0 {
			return false
		}
		left = slices.Delete(left, i, i+1)
	}
	return true
}

func (p exePackage) unknownKeptIn(other exePackage) bool {
	for key, value := range p.raw {
		if hasFold(exePackageKeys, key) || isEmptyJSON(value) {
			continue
		}
		if _, now := lookupFold(other.raw, key); isEmptyJSON(now) {
			return false
		}
	}
	return true
}

func hasFold(list []string, item string) bool {
	return slices.ContainsFunc(list, func(other string) bool { return strings.EqualFold(other, item) })
}

func isEmptyJSON(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case bool:
		return !v
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// check refuses a package that the Store would not take.
func (p exePackage) check() error {
	switch {
	case len(p.Languages) == 0:
		return errors.New("a package needs at least one language — pass --languages")
	case len(p.Architectures) != 1:
		return fmt.Errorf("a package needs one architecture — pass --architecture with one of %s", strings.Join(exeArchitectures, ", "))
	case !p.Silent && strings.TrimSpace(p.Parameters) == "":
		return errors.New("the Store installs apps silently — pass --installer-parameters with the arguments that make this installer silent, or --silent when it is silent without any")
	case strings.EqualFold(p.Type, "exe") && p.ErrorsURL == "":
		return errors.New("an EXE installer needs a page that explains its error codes — pass --error-codes-url")
	}
	return nil
}

// --- the edit ---

const (
	exePackageAdd    = "add"
	exePackageChange = "change"
	exePackageDelete = "delete"
)

// exePackageEdit is a staged change to one package.
type exePackageEdit struct {
	Action string `json:"action"`
	// ID is the package to change or delete.
	ID string `json:"id,omitempty"`
	// Fields holds the new values, by their documented names.
	Fields map[string]any `json:"fields,omitempty"`
	// Installer is what the new address led to during the preview.
	Installer *exeInstaller `json:"installer,omitempty"`
}

// apply returns the packages as they are after the edit.
func (e *exePackageEdit) apply(packages []exePackage) ([]exePackage, error) {
	out := slices.Clone(packages)
	if e.Action == exePackageAdd {
		added, err := decodeExePackage(e.Fields)
		return append(out, added), err
	}
	i := slices.IndexFunc(out, func(p exePackage) bool { return p.ID == e.ID })
	if i < 0 {
		return nil, fmt.Errorf("package %s is not in the draft anymore", e.ID)
	}
	switch e.Action {
	case exePackageChange:
		raw := maps.Clone(out[i].raw)
		maps.Copy(raw, e.patch(out[i]))
		changed, err := decodeExePackage(raw)
		out[i] = changed
		return out, err
	case exePackageDelete:
		return slices.Delete(out, i, i+1), nil
	}
	return nil, fmt.Errorf("unknown change %q to the packages — it was staged by another version of rollout; run the command again", e.Action)
}

// patch holds the new values under the names the API itself used, whose capitals
// are not always the documented ones.
func (e *exePackageEdit) patch(current exePackage) map[string]any {
	out := map[string]any{}
	for key, value := range e.Fields {
		spelled, _ := lookupFold(current.raw, key)
		out[spelled] = value
	}
	return out
}

// --- the installer ---

// exeInstallerTimeout bounds the download of an installer, which can be large.
const exeInstallerTimeout = 30 * time.Minute

// exeInstaller is the file an address leads to.
type exeInstaller struct {
	URL    string `json:"url"`
	Type   string `json:"type"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	// Redirect is the host that the address led on to, if any.
	Redirect string `json:"redirect,omitempty"`
}

func checkInstallerURL(address string) error {
	u, err := url.Parse(address)
	switch {
	case err != nil || u.Scheme != "https" || u.Hostname() == "":
		return fmt.Errorf("the installer's address has to start with https://, like https://www.contoso.com/downloads/1.1/setup.exe — got %s", withoutQuery(address))
	case strings.ContainsAny(address, " \t\r\n\"'<>"):
		return fmt.Errorf("the installer's address %s holds a space or a quote — write it percent-encoded", withoutQuery(address))
	case u.User != nil:
		return errors.New("the installer's address holds a user name or password, and the Store has to download it without one")
	case u.Fragment != "":
		return errors.New(`the installer's address holds a "#" — leave out what follows it`)
	}
	return nil
}

// fetchInstaller downloads an installer to learn what it is, and keeps nothing
// but its hash. The request carries no Partner Center token, and no error names
// the query of an address.
func (c *MicrosoftClient) fetchInstaller(ctx context.Context, address string) (*exeInstaller, error) {
	ctx, cancel := context.WithTimeout(ctx, exeInstallerTimeout)
	defer cancel()
	for attempt := 1; ; attempt++ {
		found, status, retryAfter, err := c.fetchInstallerOnce(ctx, address)
		if err == nil {
			return found, nil
		}
		if !retryableStorageStatus(status) || attempt >= retryMaxAttempts || !sleepFor(ctx, backoffDelay(attempt, retryAfter)) {
			return nil, fmt.Errorf("the installer at %s cannot be used: %w", withoutQuery(address), err)
		}
	}
}

// fetchInstallerOnce makes one attempt. The status is 0 when no complete answer
// came.
func (c *MicrosoftClient) fetchInstallerOnce(ctx context.Context, address string) (found *exeInstaller, status int, retryAfter string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, http.StatusBadRequest, "", errors.New("the address is malformed")
	}
	req.Header.Set("Accept-Encoding", "identity")
	found = &exeInstaller{URL: address}
	var refused error
	client := &http.Client{Transport: c.upload.Transport, CheckRedirect: func(next *http.Request, via []*http.Request) error {
		next.Header.Del("Referer") // it would pass on the query of the address
		switch {
		case next.URL.Scheme != "https":
			refused = errors.New("it redirects to an address without https, which the Store does not take")
		case len(via) >= 10:
			refused = errors.New("it redirects too often")
		}
		found.Redirect = next.URL.Host
		return refused
	}}
	resp, err := client.Do(req)
	if refused != nil {
		return nil, http.StatusBadRequest, "", refused
	}
	if err != nil {
		// url.Error spells out the address it failed on; keep only the cause.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		// A redirect that cannot be read is quoted in it, with its query.
		if text, _, hidden := strings.Cut(err.Error(), "?"); hidden {
			err = errors.New(text + "…")
		}
		return nil, 0, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, resp.Header.Get("Retry-After"), fmt.Errorf("the server answered %d (%s)", resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	body := bufio.NewReader(resp.Body)
	start, err := body.Peek(8)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, "", fmt.Errorf("the download failed: %w", err)
	}
	if found.Type = installerType(start); found.Type == "" {
		hint := "it is neither an EXE nor an MSI file; the address has to lead to the installer itself, not to a page"
		if bytes.HasPrefix(start, []byte("PK")) {
			hint = "it is a ZIP or MSIX file, and only EXE and MSI files can be used here"
		}
		return nil, resp.StatusCode, "", errors.New(hint)
	}
	sum := sha256.New()
	if found.Size, err = io.Copy(sum, body); err != nil {
		return nil, 0, "", fmt.Errorf("the download failed: %w", err)
	}
	found.SHA256 = hex.EncodeToString(sum.Sum(nil))
	return found, resp.StatusCode, "", nil
}

// installerType recognizes a program and the container format that MSI files use.
func installerType(start []byte) string {
	switch {
	case bytes.HasPrefix(start, []byte("MZ")):
		return "exe"
	case bytes.HasPrefix(start, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}):
		return "msi"
	}
	return ""
}

func (i *exeInstaller) describe() []string {
	out := []string{fmt.Sprintf("installer: %s, %d bytes, SHA-256 %s", strings.ToUpper(i.Type), i.Size, i.SHA256)}
	if i.Redirect != "" {
		out = append(out, "warning: the address redirects to "+i.Redirect+"; Microsoft asks for a direct link")
	}
	return out
}

// --- writing ---

// packagesWritable refuses a draft whose packages cannot change, and returns the
// problems it has. Those about packages are no obstacle: a change to them is how
// they get fixed.
func (c *MicrosoftClient) packagesWritable(ctx context.Context, appID string) (problems string, err error) {
	status, err := c.awaitExeReady(ctx, appID)
	if err != nil {
		return "", err
	}
	if !status.active && status.onlyPackageProblems() {
		return exeProblems(status.notes), nil
	}
	return "", status.refusal()
}

// onlyPackageProblems tells whether the packages are all that is wrong.
func (status exeStatus) onlyPackageProblems() bool {
	about := func(n ExeNote) bool {
		return n.isWarning() || strings.EqualFold(n.Code, "packageuploaderror") || strings.EqualFold(n.Target, "packages")
	}
	return !status.IsReady && exeProblems(status.notes) != "" && !slices.ContainsFunc(status.notes, func(n ExeNote) bool { return !about(n) })
}

func (c *MicrosoftClient) previewExePackage(tool, appID, heading string, before []exePackage, edit *exePackageEdit, lines []string) (WriteResult, error) {
	digest, err := exePackagesDigest(before)
	if err != nil {
		return WriteResult{}, toolError(tool, err)
	}
	payload, err := c.exePayload(appID, digest, microsoftEdits{}, edit)
	if err != nil {
		return WriteResult{}, err
	}
	if edit.Installer != nil {
		lines = append(lines, edit.Installer.describe()...)
	}
	p, err := stageWrite(pendingWrite{
		Platform: microsoftPlatformName, Tool: tool, PackageName: appID,
		Summary:  heading + " in the draft:\n  " + strings.Join(lines, "\n  "),
		Dispatch: dispatchExePackage, Payload: payload, ApplyNote: exeDraftNote,
	})
	if err != nil {
		return WriteResult{}, err
	}
	return previewResult(p), nil
}

func (c *MicrosoftClient) applyExePackage(ctx context.Context, payload exePayload) (*applyOutcome, error) {
	if err := c.checkExeAccount(payload); err != nil {
		return nil, err
	}
	edit := payload.Package
	if edit == nil {
		return nil, errors.New("the staged change names no package" + exeStale)
	}
	// The download can take minutes, so the draft is looked at after it.
	if edit.Installer != nil {
		found, err := c.fetchInstaller(ctx, edit.Installer.URL)
		if err != nil {
			return nil, fmt.Errorf("%w — nothing was changed", err)
		}
		if found.SHA256 != edit.Installer.SHA256 {
			return nil, fmt.Errorf("the installer at %s changed since the preview%s", withoutQuery(edit.Installer.URL), exeStale)
		}
	}
	earlier, err := c.packagesWritable(ctx, payload.AppID)
	if err != nil {
		return nil, err
	}
	before, err := c.exePackages(ctx, payload.AppID)
	if err != nil {
		return nil, err
	}
	digest, err := exePackagesDigest(before)
	if err != nil {
		return nil, err
	}
	if digest != payload.Digest {
		return nil, errors.New("the packages changed since the preview" + exeStale)
	}
	after, err := edit.apply(before)
	if err != nil {
		return nil, err
	}

	w := &exePackageWrite{client: c, appID: payload.AppID, before: before, after: after, earlier: earlier}
	if edit.Action == exePackageChange {
		// Only the new values are sent, and the other packages keep their IDs.
		i := slices.IndexFunc(before, func(p exePackage) bool { return p.ID == edit.ID })
		_, err = c.exeCall(ctx, http.MethodPatch, payload.AppID, "/packages/"+url.PathEscape(edit.ID), edit.patch(before[i]), nil)
	} else {
		err = w.replaceAll(ctx, after)
	}
	if err != nil && !ambiguousMicrosoftError(err) {
		return nil, fmt.Errorf("save the packages: %w — the draft was not changed", err)
	}
	var status exeStatus
	if err == nil {
		status, err = w.commit(ctx)
	}
	if err != nil {
		return nil, w.takeBack(ctx, fmt.Errorf("save the packages: %w", err))
	}

	detail := exeSaved(payload.AppID)
	if problems := withoutSignatures(exeProblems(status.notes)); !status.IsReady && problems != "" {
		detail += " It cannot be submitted yet, because Partner Center still reports: " + problems + "."
	} else if !status.IsReady {
		detail += " Partner Center is still processing the packages, which can fail: look at `rollout microsoft exe submission status --app " + payload.AppID + "` before you submit."
	}
	if edit.Action != exePackageChange {
		detail += " The packages may have new IDs now."
	}
	return &applyOutcome{Detail: detail}, nil
}

// exePackageWrite is one confirmed change to the packages in progress.
type exePackageWrite struct {
	client *MicrosoftClient
	appID  string
	// before and after are the packages without and with the change.
	before, after []exePackage
	// earlier holds the problems that the packages already had.
	earlier string
}

// replaceAll saves a whole set of packages. The API gives them new IDs.
func (w *exePackageWrite) replaceAll(ctx context.Context, packages []exePackage) error {
	list := make([]map[string]any, 0, len(packages))
	for _, pkg := range packages {
		raw := map[string]any{}
		for key, value := range pkg.raw {
			if value != nil && !strings.EqualFold(key, "packageId") {
				raw[key] = value
			}
		}
		list = append(list, raw)
	}
	_, err := w.client.exeCall(ctx, http.MethodPut, w.appID, "/packages", map[string]any{"packages": list}, nil)
	return err
}

// commit makes the saved packages count, and checks what came of it. Problems
// that were there before do not make it fail, or a draft with two broken
// packages could never be repaired.
func (w *exePackageWrite) commit(ctx context.Context) (exeStatus, error) {
	if _, err := w.client.exeCall(ctx, http.MethodPost, w.appID, "/packages/commit", nil, nil); err != nil {
		return exeStatus{}, err
	}
	status, err := w.client.awaitExeChange(ctx, w.appID, w.earlier)
	if err != nil {
		return status, err
	}
	if status.active {
		return status, fmt.Errorf("submission %s was started in the meantime", status.SubmissionID)
	}
	if problems := exeProblems(status.notes); !status.IsReady && problems != "" && w.earlier == "" {
		return status, fmt.Errorf("the change was refused: %s", withoutSignatures(problems))
	}
	saved, err := w.client.exePackages(ctx, w.appID)
	if err != nil {
		return status, err
	}
	if !sameExePackages(w.after, saved) {
		return status, errors.New("the packages were not saved as sent, or somebody else changed them in the meantime")
	}
	return status, nil
}

// takeBack puts the former packages back after cause, unless the draft holds
// something that neither was there before nor was saved here: somebody else may
// have edited it. It runs even when the caller's context is what ended the write.
func (w *exePackageWrite) takeBack(ctx context.Context, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	const check = "check them in Partner Center before you submit the draft"
	// The API takes no change while it is still processing the last one.
	_, _ = w.client.awaitExeReady(ctx, w.appID)
	now, err := w.client.exePackages(ctx, w.appID)
	if err != nil {
		return fmt.Errorf("%w — what the packages in the draft are now is unknown (%v); %s", cause, err, check)
	}
	if !sameExePackages(w.before, now) && !sameExePackages(w.after, now) {
		return fmt.Errorf("%w — the packages in the draft are neither what they were nor what was sent, so they were left alone; %s", cause, check)
	}
	err = w.replaceAll(ctx, w.before)
	if err == nil {
		_, err = w.client.exeCall(ctx, http.MethodPost, w.appID, "/packages/commit", nil, nil)
	}
	var status exeStatus
	if err == nil {
		status, err = w.client.awaitExeReady(ctx, w.appID)
	}
	if err == nil {
		if now, err = w.client.exePackages(ctx, w.appID); err == nil && !sameExePackages(w.before, now) {
			err = errors.New("they are not what they were")
		}
	}
	if err != nil {
		return fmt.Errorf("%w — the packages could not be put back (%v); %s", cause, err, check)
	}
	// Problems that the packages had before are part of how they were.
	if problems := withoutSignatures(exeProblems(status.notes)); !status.IsReady && problems != "" && w.earlier == "" {
		return fmt.Errorf("%w — the former packages were saved again, but Partner Center reports: %s; %s", cause, problems, check)
	}
	if !status.IsReady && w.earlier == "" {
		return fmt.Errorf("%w — the former packages were saved again, and Partner Center is still processing them; %s", cause, check)
	}
	return fmt.Errorf("%w — the packages were put back as they were", cause)
}
