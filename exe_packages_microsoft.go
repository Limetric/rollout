package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"regexp"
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

// returnCodes lists what the installer's return codes mean, with their addresses
// rendered by address.
func (p exePackage) returnCodes(address func(string) string) []string {
	var out []string
	for _, scenario := range p.Errors {
		for _, detail := range scenario.Details {
			out = append(out, strings.TrimSpace(fmt.Sprintf("%s = %s %s", detail.Value, scenario.Scenario, address(detail.URL))))
		}
	}
	slices.Sort(out)
	return out
}

// exePackageFields are the fields to show and compare, as the commands name
// them. Neither capitals nor the order of a list mean anything. address renders
// each address among the values: as it is to compare, and fit for display.
var exePackageFields = []struct {
	name string
	text func(p exePackage, address func(string) string) string
}{
	{"url", func(p exePackage, address func(string) string) string { return address(p.URL) }},
	{"type", func(p exePackage, _ func(string) string) string { return strings.ToLower(p.Type) }},
	{"architecture", func(p exePackage, _ func(string) string) string { return foldedList(p.Architectures) }},
	{"languages", func(p exePackage, _ func(string) string) string { return foldedList(p.Languages) }},
	{"silent", func(p exePackage, _ func(string) string) string { return fmt.Sprint(p.Silent) }},
	{"installer_parameters", func(p exePackage, _ func(string) string) string { return p.Parameters }},
	{"error_codes_url", func(p exePackage, address func(string) string) string { return address(p.ErrorsURL) }},
	{"return_codes", func(p exePackage, address func(string) string) string {
		return strings.Join(p.returnCodes(address), ", ")
	}},
}

func fullAddress(address string) string { return address }

const queryHidden = ` (the part of an address after "?" is not shown)`

// shownAddress is an address fit for display.
func shownAddress(address string) string {
	if shown := withoutQuery(address); shown != address {
		return shown + queryHidden
	}
	return address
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
		return shown + queryHidden
	}
	return text
}

func (p exePackage) describe() []string {
	var out []string
	for _, field := range exePackageFields {
		if text := field.text(p, shownAddress); text != "" {
			out = append(out, field.name+": "+withoutQueries(text))
		}
	}
	return out
}

// changesTo lists what is different in another version of the package.
func (p exePackage) changesTo(next exePackage) []string {
	var out []string
	for _, field := range exePackageFields {
		if field.text(p, fullAddress) == field.text(next, fullAddress) {
			continue
		}
		was, is := withoutQueries(field.text(p, shownAddress)), withoutQueries(field.text(next, shownAddress))
		if was == is {
			out = append(out, fmt.Sprintf("%s: %s — it changes only in the part that is not shown", field.name, is))
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s → %s", field.name, orNone(was), orNone(is)))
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

// revert holds the former values of what patch changes.
func (e *exePackageEdit) revert(former exePackage) map[string]any {
	out := map[string]any{}
	for key, value := range e.patch(former) {
		out[key] = orEmpty(former.raw[key], value)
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
	// Unchecked is set for an MSI file that could not be stored to check it.
	Unchecked bool `json:"unchecked,omitempty"`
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
	body := bufio.NewReaderSize(resp.Body, installerHeadBytes)
	head, err := body.Peek(installerHeadBytes)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, "", fmt.Errorf("the download failed: %w", err)
	}
	format, err := readInstallerHead(head)
	if err != nil {
		return nil, resp.StatusCode, "", err
	}
	found.Type = format.kind
	// Nothing is kept but the hash. An MSI file refers to any place of itself, so
	// it is stored for as long as it takes to look at it.
	sum := sha256.New()
	target := io.Writer(sum)
	var stored *scratchFile
	if format.kind == "msi" {
		stored = newScratchFile()
		defer stored.remove()
		target = io.MultiWriter(sum, stored)
	}
	if found.Size, err = io.Copy(target, body); err != nil {
		return nil, 0, "", fmt.Errorf("the download failed: %w", err)
	}
	switch {
	case stored != nil && stored.file == nil:
		found.Unchecked = true
	case stored != nil:
		err = checkDatabase(stored.file, found.Size)
	case found.Size < format.atLeast:
		err = errInstallerCut
	}
	if err != nil {
		return nil, resp.StatusCode, "", err
	}
	found.SHA256 = hex.EncodeToString(sum.Sum(nil))
	return found, resp.StatusCode, "", nil
}

// maxScratchBytes keeps a large file from filling the temporary directory.
var maxScratchBytes int64 = 256 << 20

// scratchFile is a temporary file that gives up, and frees its space, when the
// data gets too large or cannot be stored. Writing to it never fails, because
// the download that fills it is still worth finishing. file is nil then.
type scratchFile struct {
	file *os.File
	size int64
}

func newScratchFile() *scratchFile {
	file, err := os.CreateTemp("", "rollout-*.msi")
	if err != nil {
		return &scratchFile{}
	}
	return &scratchFile{file: file}
}

func (s *scratchFile) Write(data []byte) (int, error) {
	if s.file != nil {
		s.size += int64(len(data))
		if s.size > maxScratchBytes {
			s.remove()
		} else if _, err := s.file.Write(data); err != nil {
			s.remove()
		}
	}
	return len(data), nil
}

func (s *scratchFile) remove() {
	if s.file != nil {
		_ = errors.Join(s.file.Close(), os.Remove(s.file.Name()))
		s.file = nil
	}
}

// installerHeadBytes is enough for every header of an EXE file.
const installerHeadBytes = 64 << 10

var (
	errInstallerCut     = errors.New("the file is incomplete: its end is missing")
	errInstallerDamaged = errors.New("it starts like an EXE file but is not a Windows program")
	// msiClass is how an MSI file identifies itself in its first directory entry.
	msiClass = []uint32{0x000c1084, 0, 0xc0, 0x46000000}
)

// installerFormat is what the start of a file says about the rest.
type installerFormat struct {
	kind string
	// atLeast is the size that the headers of an EXE file tell.
	atLeast int64
}

func readInstallerHead(head []byte) (installerFormat, error) {
	switch {
	case bytes.HasPrefix(head, []byte("MZ")):
		return readProgramHead(head)
	case bytes.HasPrefix(head, []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1, 0x1a, 0xe1}):
		return installerFormat{kind: "msi"}, nil
	case bytes.HasPrefix(head, []byte("PK")):
		return installerFormat{}, errors.New("it is a ZIP or MSIX file, and only EXE and MSI files can be used here")
	}
	return installerFormat{}, errors.New("it is neither an EXE nor an MSI file; the address has to lead to the installer itself, not to a page")
}

// readProgramHead reads the PE header: https://learn.microsoft.com/en-us/windows/win32/debug/pe-format
func readProgramHead(head []byte) (installerFormat, error) {
	out := installerFormat{kind: "exe"}
	if len(head) < 64 {
		return out, errInstallerCut
	}
	u16 := func(at int) int { return int(binary.LittleEndian.Uint16(head[at:])) }
	u32 := func(at int) int64 { return int64(binary.LittleEndian.Uint32(head[at:])) }
	start := u32(0x3c)
	if start+24 > int64(len(head)) {
		if len(head) < installerHeadBytes {
			return out, errInstallerCut
		}
		return out, errInstallerDamaged
	}
	pe := int(start)
	const program, library = 0x0002, 0x2000
	if string(head[pe:pe+4]) != "PE\x00\x00" || u16(pe+22)&program == 0 || u16(pe+22)&library != 0 {
		return out, errInstallerDamaged
	}
	optional := pe + 24
	sections, count := optional+u16(pe+20), u16(pe+6)
	if sections+40*count > len(head) {
		if len(head) < installerHeadBytes {
			return out, errInstallerCut
		}
		return out, errInstallerDamaged
	}
	// The list of data directories starts after fields whose size depends on
	// whether this is a 32-bit or a 64-bit program.
	directories := 0
	if sections-optional >= 2 {
		directories = map[int]int{0x10b: optional + 96, 0x20b: optional + 112}[u16(optional)]
	}
	if directories == 0 || directories > sections || count == 0 {
		return out, errInstallerDamaged
	}
	for i := range count {
		section := sections + 40*i
		if size := u32(section + 16); size > 0 {
			out.atLeast = max(out.atLeast, u32(section+20)+size)
		}
	}
	// The signature comes last, so it tells whether an installer's payload,
	// which is no section, is there.
	if signature := directories + 4*8; u32(directories-4) > 4 && signature+8 <= sections {
		out.atLeast = max(out.atLeast, u32(signature)+u32(signature+4))
	}
	return out, nil
}

// checkDatabase tells whether a compound file, the container of MSI, is complete
// and holds an installer: https://learn.microsoft.com/en-us/openspecs/windows_protocols/ms-cfb
func checkDatabase(file io.ReaderAt, size int64) error {
	damaged := errors.New("it starts like an MSI file but is damaged")
	read := func(at, length int64) ([]uint32, error) {
		data := make([]byte, length)
		if _, err := file.ReadAt(data, at); errors.Is(err, io.EOF) {
			return nil, errInstallerCut
		} else if err != nil {
			return nil, fmt.Errorf("read it again: %w", err)
		}
		out := make([]uint32, length/4)
		for i := range out {
			out[i] = binary.LittleEndian.Uint32(data[4*i:])
		}
		return out, nil
	}
	header, err := read(0, 512)
	if err != nil {
		return err
	}
	shift := header[7] >> 16
	if shift != 9 && shift != 12 {
		return damaged
	}
	// Sectors are counted from after the header, which takes one itself.
	sector := int64(1) << shift
	offset := func(number uint32) int64 { return (int64(number) + 1) * sector }
	entry, err := read(offset(header[12]), 128)
	if err != nil {
		return err
	}
	if !slices.Equal(entry[20:24], msiClass) {
		return errors.New("it is in the format of an MSI file but holds something else, such as an Office document or a patch")
	}

	// The header lists the first sectors of the allocation table, and a chain of
	// sectors the others. The table has one number for each sector of the file.
	const lastSector, unused = 0xfffffffa, 0xffffffff
	last, tables := int64(-1), int64(0)
	// Each of these sectors has one use, so a second one means damage, and could
	// make the search endless.
	seen := map[uint32]bool{}
	visit := func(number uint32) ([]uint32, error) {
		if seen[number] {
			return nil, damaged
		}
		seen[number] = true
		return read(offset(number), sector)
	}
	scan := func(list []uint32) error {
		for _, number := range list {
			if number > lastSector {
				continue
			}
			table, err := visit(number)
			if err != nil {
				return err
			}
			for i, use := range table {
				if use != unused {
					last = tables*int64(len(table)) + int64(i)
				}
			}
			tables++
		}
		return nil
	}
	if err := scan(header[19:]); err != nil {
		return err
	}
	for next := header[17]; next <= lastSector; {
		list, err := visit(next)
		if err != nil {
			return err
		}
		if err := scan(list[:len(list)-1]); err != nil {
			return err
		}
		next = list[len(list)-1]
	}
	if last < 0 {
		return damaged
	}
	if size < (last+2)*sector {
		return errInstallerCut
	}
	return nil
}

func (i *exeInstaller) describe() []string {
	out := []string{fmt.Sprintf("installer: %s, %d bytes, SHA-256 %s", strings.ToUpper(i.Type), i.Size, i.SHA256)}
	if i.Unchecked {
		out = append(out, "warning: the file could not be stored in the temporary directory, or is too large for that, so rollout did not check that it is complete")
	}
	if i.Redirect != "" {
		out = append(out, "warning: the address redirects to "+i.Redirect+"; Microsoft asks for a direct link")
	}
	return out
}

// --- writing ---

// packagesWritable refuses a draft whose packages cannot change, and returns the
// problems it has. Those about packages are no obstacle: a change to them is how
// they get fixed.
func (c *MicrosoftClient) packagesWritable(ctx context.Context, appID string) (problems []ExeNote, err error) {
	status, err := c.awaitExeReady(ctx, appID)
	if err != nil {
		return nil, err
	}
	if !status.active && status.onlyPackageProblems() {
		return status.notes, nil
	}
	return nil, status.refusal()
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

	w := &exePackageWrite{client: c, appID: payload.AppID, edit: edit, before: before, after: after, earlier: earlier}
	if edit.Action == exePackageChange {
		// Only the new values are sent, and the other packages keep their IDs.
		err = w.patch(ctx, edit.ID, edit.patch(w.former()))
	} else {
		err = w.replaceAll(ctx, after)
	}
	if err != nil && !ambiguousMicrosoftError(err) {
		return nil, fmt.Errorf("save the packages: %w — the draft was not changed", err)
	}
	var status exeStatus
	if err == nil {
		w.saved = true
		status, err = w.commit(ctx)
	}
	if err != nil {
		return nil, w.takeBack(ctx, fmt.Errorf("save the packages: %w", err))
	}

	detail := exeSaved(payload.AppID)
	if problems := withoutSignatures(exeProblems(status.notes)); !status.IsReady && problems != "" {
		detail += " It cannot be submitted yet, because Partner Center reports: " + problems + "."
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
	edit   *exePackageEdit
	// before and after are the packages without and with the change.
	before, after []exePackage
	// saved is set once Partner Center acknowledged the change.
	saved bool
	// earlier holds the problems that the packages already had.
	earlier []ExeNote
}

// former is the package to change, as it was.
func (w *exePackageWrite) former() exePackage {
	return w.before[slices.IndexFunc(w.before, func(p exePackage) bool { return p.ID == w.edit.ID })]
}

// patch changes some values of one package.
func (w *exePackageWrite) patch(ctx context.Context, id string, values map[string]any) error {
	_, err := w.client.exeCall(ctx, http.MethodPatch, w.appID, "/packages/"+url.PathEscape(id), values, nil)
	return err
}

// rejected returns the problems that this change caused. Once the packages had
// problems before, only one that names this package counts: fixing one of two
// broken packages must not be undone because of the other.
func (w *exePackageWrite) rejected(status exeStatus, saved []exePackage) string {
	if status.IsReady {
		return ""
	}
	if exeProblems(w.earlier) == "" {
		return exeProblems(status.notes)
	}
	names := []string{w.edit.ID}
	if w.edit.Action == exePackageAdd {
		// Its ID was given out just now.
		added := w.after[len(w.after)-1:]
		if i := slices.IndexFunc(saved, func(p exePackage) bool { return sameExePackages(added, []exePackage{p}) }); i >= 0 {
			names = append(names, saved[i].ID)
		}
	}
	if w.edit.Installer != nil {
		names = append(names, withoutQuery(w.edit.Installer.URL))
	}
	return exeProblems(slices.DeleteFunc(slices.Clone(status.notes), func(note ExeNote) bool {
		named := slices.ContainsFunc(names, func(name string) bool { return mentions(note.Message+" "+note.Target, name) })
		return !named || slices.Contains(w.earlier, note)
	}))
}

// mentions tells whether a text holds a name that is not part of a longer one.
func mentions(text, name string) bool {
	return name != "" && regexp.MustCompile(`(?i)(^|[^a-z0-9-])`+regexp.QuoteMeta(name)+`($|[^a-z0-9-])`).MatchString(text)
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

// commit makes the saved packages count, and checks what came of it.
func (w *exePackageWrite) commit(ctx context.Context) (exeStatus, error) {
	if _, err := w.client.exeCall(ctx, http.MethodPost, w.appID, "/packages/commit", nil, nil); err != nil {
		return exeStatus{}, err
	}
	status, err := w.client.awaitExeChange(ctx, w.appID, exeProblems(w.earlier))
	if err != nil {
		return status, err
	}
	if status.active {
		return status, fmt.Errorf("submission %s was started in the meantime", status.SubmissionID)
	}
	saved, err := w.client.exePackages(ctx, w.appID)
	if err != nil {
		return status, err
	}
	if problems := w.rejected(status, saved); problems != "" {
		return status, fmt.Errorf("the change was refused: %s", withoutSignatures(problems))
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
	// A change whose answer was lost may still take effect, so a draft that looks
	// unchanged is looked at again. One that was acknowledged
	// is put back even so: it may only show once it is committed. The API takes no change while it is still
	// processing the last one.
	var now []exePackage
	var err error
	for attempt := 1; ; attempt++ {
		_, _ = w.client.awaitExeReady(ctx, w.appID)
		if now, err = w.client.exePackages(ctx, w.appID); err != nil {
			return fmt.Errorf("%w — what the packages in the draft are now is unknown (%v); %s", cause, err, check)
		}
		if w.saved || !sameExePackages(w.before, now) {
			break
		}
		if attempt >= microsoftPollAttempts || !sleepFor(ctx, microsoftPollInterval) {
			return w.takeBackUnseen(ctx, cause)
		}
	}
	if !sameExePackages(w.after, now) && !sameExePackages(w.before, now) {
		return fmt.Errorf("%w — the packages in the draft are neither what they were nor what was sent, so they were left alone; %s", cause, check)
	}
	if w.edit.Action == exePackageChange {
		// The other packages are not touched, as on the way in.
		if !slices.ContainsFunc(now, func(p exePackage) bool { return p.ID == w.edit.ID }) {
			return fmt.Errorf("%w — the packages got new IDs, so they were not put back; %s", cause, check)
		}
		err = w.patch(ctx, w.edit.ID, w.edit.revert(w.former()))
	} else {
		err = w.replaceAll(ctx, w.before)
	}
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
	if problems := withoutSignatures(exeProblems(status.notes)); !status.IsReady && problems != "" && len(w.earlier) == 0 {
		return fmt.Errorf("%w — the former packages were saved again, but Partner Center reports: %s; %s", cause, problems, check)
	}
	if !status.IsReady && len(w.earlier) == 0 {
		return fmt.Errorf("%w — the former packages were saved again, and Partner Center is still processing them; %s", cause, check)
	}
	return fmt.Errorf("%w — the packages were put back as they were", cause)
}

// takeBackUnseen ends a write whose answer was lost and that does not show. It
// may be saved and only show once the packages are committed. Sending the former
// values of one package makes sure of that one and needs no commit. Sending the
// whole list would give every package a new ID, so that is left to the user.
func (w *exePackageWrite) takeBackUnseen(ctx context.Context, cause error) error {
	cause = fmt.Errorf("%w — the packages in the draft are as they were", cause)
	if w.edit.Action == exePackageChange {
		err := w.patch(ctx, w.edit.ID, w.edit.revert(w.former()))
		if err == nil {
			return fmt.Errorf("%w, and the former values were sent again to be sure", cause)
		}
		cause = fmt.Errorf("%w, but the former values could not be sent again to be sure (%v)", cause, err)
	}
	return fmt.Errorf("%w; the change may still show up, so check them in Partner Center before you change or submit anything", cause)
}
