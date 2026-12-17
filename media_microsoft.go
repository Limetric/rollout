package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Store media: the rules for each kind, and the ZIP archive new files travel in.

// microsoftImageRule is what Microsoft documents for one image type:
// https://learn.microsoft.com/en-us/windows/apps/publish/publish-your-app/msix/screenshots-and-images
type microsoftImageRule struct {
	kind string
	// sizes are the exact sizes accepted. Empty means a range applies.
	sizes [][2]int
	// min and max bound the long and the short side, in either orientation.
	min, max [2]int
	// ratio is the width and height proportion, where Microsoft publishes
	// nothing more precise.
	ratio [2]int
	// required says the Store takes no listing without one.
	required bool
	// count is the most images of this type per locale.
	count int
}

var microsoftImageRules = []microsoftImageRule{
	{kind: "Screenshot", min: [2]int{1366, 768}, max: [2]int{3840, 2160}, count: 10},
	{kind: "MobileScreenshot", count: 8},
	{kind: "XboxScreenshot", min: [2]int{1920, 1080}, max: [2]int{3840, 2160}, count: 8},
	{kind: "SurfaceHubScreenshot", count: 8},
	{kind: "HoloLensScreenshot", min: [2]int{1268, 720}, max: [2]int{3840, 2160}, count: 8},
	{kind: "StoreLogo9x16", sizes: [][2]int{{720, 1080}, {1440, 2160}}, count: 1},
	{kind: "StoreLogoSquare", sizes: [][2]int{{1080, 1080}, {2160, 2160}}, count: 1},
	{kind: "Icon", sizes: [][2]int{{300, 300}}, count: 1},
	{kind: "PromotionalArt16x9", sizes: [][2]int{{1920, 1080}, {3840, 2160}}, count: 1},
	{kind: "PromotionalArtwork2400X1200", sizes: [][2]int{{2400, 1200}}, count: 1},
	{kind: "XboxBrandedKeyArt", sizes: [][2]int{{584, 800}}, count: 1},
	{kind: "XboxTitledHeroArt", sizes: [][2]int{{1920, 1080}}, count: 1},
	{kind: "XboxFeaturedPromotionalArt", sizes: [][2]int{{1080, 1080}}, count: 1},
	{kind: "SquareIcon358X358", sizes: [][2]int{{358, 358}}, count: 1},
	{kind: "BackgroundImage1000X800", sizes: [][2]int{{1000, 800}}, count: 1},
	{kind: "PromotionalArtwork414X180", sizes: [][2]int{{414, 180}}, count: 1},
}

const (
	maxMicrosoftImageBytes   = 50 << 20
	maxMicrosoftTrailerBytes = 2 << 30
	maxMicrosoftTrailers     = 15
	maxMicrosoftTrailerTitle = 255
	maxMicrosoftCaption      = 200
)

func (s *microsoftSchema) imageRule(kind string) (microsoftImageRule, error) {
	names := make([]string, 0, len(s.images))
	for _, rule := range s.images {
		if strings.EqualFold(rule.kind, strings.TrimSpace(kind)) {
			return rule, nil
		}
		names = append(names, rule.kind)
	}
	return microsoftImageRule{}, fmt.Errorf("unknown image type %q — use one of %s", kind, strings.Join(names, ", "))
}

// checkSize reports an image the Store would turn away for its dimensions.
func (r microsoftImageRule) checkSize(width, height int) error {
	if len(r.sizes) > 0 {
		if slices.Contains(r.sizes, [2]int{width, height}) {
			return nil
		}
		wanted := make([]string, 0, len(r.sizes))
		for _, size := range r.sizes {
			wanted = append(wanted, fmt.Sprintf("%d×%d", size[0], size[1]))
		}
		return fmt.Errorf("%s must be %s pixels; this is %d×%d", r.kind, strings.Join(wanted, " or "), width, height)
	}
	if r.ratio[0] > 0 && width*r.ratio[1] != height*r.ratio[0] {
		return fmt.Errorf("%s must have the proportions %d:%d; this is %d×%d", r.kind, r.ratio[0], r.ratio[1], width, height)
	}
	if r.min[0] == 0 {
		return nil
	}
	long, short := max(width, height), min(width, height)
	if long < r.min[0] || short < r.min[1] || long > r.max[0] || short > r.max[1] {
		return fmt.Errorf("%s must be between %d×%d and %d×%d pixels; this is %d×%d",
			r.kind, r.min[0], r.min[1], r.max[0], r.max[1], width, height)
	}
	return nil
}

// checkCount reports a set with more images than the Store shows.
func (r microsoftImageRule) checkCount(locale string, n int) error {
	if n <= r.count {
		return nil
	}
	if r.count == 1 {
		return fmt.Errorf("%s %s holds one image and this would make it %d — pass --replace with the position of the one to swap out", locale, r.kind, n)
	}
	return fmt.Errorf("%s %s would hold %d images; the Store takes %d", locale, r.kind, n, r.count)
}

// microsoftFile is a local file staged for upload. The hash is checked again
// when the write is applied: a token outlives the command that produced it.
type microsoftFile struct {
	Path string `json:"path"`
	// Name is the file's name in the archive and in the submission. It carries
	// part of the hash, which is how a later sync recognizes the file.
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
}

func (f *microsoftFile) describe() string {
	if f.Width > 0 {
		return fmt.Sprintf("%s (%d×%d, %s)", filepath.Base(f.Path), f.Width, f.Height, humanBytes(f.Bytes))
	}
	return fmt.Sprintf("%s (%s)", filepath.Base(f.Path), humanBytes(f.Bytes))
}

// contentTag is the part of a hash that goes into a file name.
func contentTag(sha string) string { return sha[:16] }

// stageMicrosoftFile hashes a file and names it. The path is made absolute
// because the write may be confirmed from another directory.
func stageMicrosoftFile(path, prefix string, limit int64) (*microsoftFile, error) {
	abs, err := filepath.Abs(expandHome(path))
	if err != nil {
		return nil, fmt.Errorf("resolve %q: %w", path, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("read %q: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	if info.Size() == 0 || info.Size() > limit {
		return nil, fmt.Errorf("%q is %s; it must be between 1 byte and %s", path, humanBytes(info.Size()), humanBytes(limit))
	}
	sum, err := fileSHA256(abs)
	if err != nil {
		return nil, err
	}
	return &microsoftFile{
		Path: abs, SHA256: sum, Bytes: info.Size(),
		Name: strings.ToLower(prefix) + "_" + contentTag(sum) + strings.ToLower(filepath.Ext(abs)),
	}, nil
}

// stageMicrosoftImage validates and stages one image file.
func stageMicrosoftImage(path, locale string, rule microsoftImageRule) (*microsoftFile, error) {
	file, err := stageMicrosoftFile(path, locale+"_"+rule.kind, maxMicrosoftImageBytes)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", locale, rule.kind, err)
	}
	head, err := readFileHead(file.Path, 1024)
	if err != nil {
		return nil, err
	}
	if !bytes.HasPrefix(head, pngMagic) || !strings.EqualFold(filepath.Ext(file.Path), ".png") {
		return nil, fmt.Errorf("%s %s: %q is not a PNG file, which is the only format the Store takes", locale, rule.kind, path)
	}
	_, file.Width, file.Height, err = decodeImageHeader(head)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %q is not a readable PNG: %w", locale, rule.kind, path, err)
	}
	if err := rule.checkSize(file.Width, file.Height); err != nil {
		return nil, fmt.Errorf("%s: %q: %w", locale, path, err)
	}
	return file, nil
}

// stageMicrosoftVideo stages a trailer's video. Its resolution and codecs are
// left to Partner Center; only what can be told without decoding is checked.
func stageMicrosoftVideo(path string) (*microsoftFile, error) {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4", ".mov":
	default:
		return nil, fmt.Errorf("%q is not an .mp4 or .mov file, the two formats a trailer can have", path)
	}
	return stageMicrosoftFile(path, "trailer", maxMicrosoftTrailerBytes)
}

func checkCaption(caption string) error {
	if n := utf8.RuneCountInString(caption); n > maxMicrosoftCaption {
		return fmt.Errorf("the caption is %d characters; the limit is %d", n, maxMicrosoftCaption)
	}
	return nil
}

// --- reading media ---

// MicrosoftImage is one image on a listing.
type MicrosoftImage struct {
	Locale string `json:"locale"`
	Type   string `json:"type"`
	// Position counts from 1 within the locale and type.
	Position int    `json:"position"`
	ID       string `json:"id,omitempty"`
	FileName string `json:"file_name"`
	Caption  string `json:"caption,omitempty"`
}

func (i MicrosoftImage) label() string {
	return fmt.Sprintf("%s (position %d)", i.FileName, i.Position)
}

// holds reports whether a published image is known to have the file's content.
func (i MicrosoftImage) holds(file *microsoftFile) bool {
	return strings.Contains(strings.ToLower(i.FileName), contentTag(file.SHA256))
}

// imagesOfType lists one type's images in order.
func imagesOfType(images []any, kind string) []MicrosoftImage {
	var out []MicrosoftImage
	for _, item := range images {
		image := jsonObject(item)
		if jsonText(image["imageType"]) != kind || image["fileStatus"] == "PendingDelete" {
			continue
		}
		out = append(out, MicrosoftImage{
			Type: kind, Position: len(out) + 1, ID: jsonText(image["id"]),
			FileName: jsonText(image["fileName"]), Caption: jsonText(image["description"]),
		})
	}
	return out
}

// listingImages lists every image of a locale, by type in the order the types
// first appear.
func (s microsoftSubmission) listingImages(locale string) []MicrosoftImage {
	images := jsonList(s.baseListing(locale)["images"])
	var out []MicrosoftImage
	seen := map[string]bool{}
	for _, item := range images {
		kind := jsonText(jsonObject(item)["imageType"])
		if seen[kind] {
			continue
		}
		seen[kind] = true
		for _, image := range imagesOfType(images, kind) {
			image.Locale = locale
			out = append(out, image)
		}
	}
	return out
}

// --- the archive ---

// packMicrosoftFiles writes the staged files into a temporary ZIP archive,
// refusing any whose content differs from what the preview hashed. Hashing the
// bytes on their way into the archive leaves no moment in between in which the
// file could change.
func packMicrosoftFiles(files []*microsoftFile) (path string, err error) {
	out, err := os.CreateTemp("", "rollout-microsoft-*.zip")
	if err != nil {
		return "", fmt.Errorf("create the upload archive: %w", err)
	}
	defer func() {
		if cerr := out.Close(); err == nil && cerr != nil {
			err = fmt.Errorf("write the upload archive: %w", cerr)
		}
		if err != nil {
			_ = os.Remove(out.Name())
			path = ""
		}
	}()
	archive := zip.NewWriter(out)
	for _, file := range files {
		if err := packMicrosoftFile(archive, file); err != nil {
			return "", err
		}
	}
	if err := archive.Close(); err != nil {
		return "", fmt.Errorf("write the upload archive: %w", err)
	}
	return out.Name(), nil
}

func packMicrosoftFile(archive *zip.Writer, file *microsoftFile) error {
	in, err := os.Open(file.Path)
	if err != nil {
		return fmt.Errorf("open %q: %w", file.Path, err)
	}
	defer in.Close()
	// Images and videos are already compressed.
	entry, err := archive.CreateHeader(&zip.FileHeader{Name: file.Name, Method: zip.Store})
	if err != nil {
		return fmt.Errorf("write the upload archive: %w", err)
	}
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(entry, hash), in); err != nil {
		return fmt.Errorf("add %q to the upload archive: %w", file.Path, err)
	}
	if hex.EncodeToString(hash.Sum(nil)) != file.SHA256 {
		return fmt.Errorf("%q changed since the preview — run the command again for a fresh one", file.Path)
	}
	return nil
}

// microsoftBlockSize is how much of the archive one request carries.
const microsoftBlockSize = 4 << 20

// uploadArchive sends the archive to the address Partner Center handed out.
//
// That address is a signed Azure Storage URL: whoever has it can write to the
// submission. It is never put in an error, and the request goes out on a client
// without the Partner Center token, which Azure has no business seeing.
func (c *MicrosoftClient) uploadArchive(ctx context.Context, signedURL, path string) error {
	target, err := parseSignedURL(signedURL)
	if err != nil {
		return err
	}
	signature := target.RawQuery

	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open the upload archive: %w", err)
	}
	defer file.Close()

	type blockList struct {
		XMLName xml.Name `xml:"BlockList"`
		Latest  []string `xml:"Latest"`
	}
	var blocks blockList
	buf := make([]byte, microsoftBlockSize)
	for {
		n, err := io.ReadFull(file, buf)
		if n > 0 {
			id := base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "%08d", len(blocks.Latest)))
			target.RawQuery = signature + "&comp=block&blockid=" + url.QueryEscape(id)
			if err := c.putBlob(ctx, target.String(), nil, buf[:n]); err != nil {
				return err
			}
			blocks.Latest = append(blocks.Latest, id)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read the upload archive: %w", err)
		}
	}
	body, err := xml.Marshal(blocks)
	if err != nil {
		return err
	}
	target.RawQuery = signature + "&comp=blocklist"
	return c.putBlob(ctx, target.String(), nil, body)
}

// parseSignedURL checks a storage address Partner Center handed out.
func parseSignedURL(signedURL string) (*url.URL, error) {
	target, err := url.Parse(signedURL)
	if err != nil || target.Host == "" || (target.Scheme != "https" && !isLoopbackURL(signedURL)) {
		return nil, errors.New("no usable address to upload files to came back from Partner Center")
	}
	// The signature can hold a bare +, which a query string reads as a space.
	target.RawQuery = strings.ReplaceAll(target.RawQuery, "+", "%2B")
	return target, nil
}

// retryableStorageStatus tells whether a storage request is worth repeating. The
// status is 0 when no answer came.
func retryableStorageStatus(status int) bool {
	return status == 0 || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
}

// putBlob sends one storage request. Every kind can be repeated safely: a whole
// file or a block is overwritten, and a block list names the same blocks every
// time.
func (c *MicrosoftClient) putBlob(ctx context.Context, signedURL string, headers map[string]string, body []byte) error {
	for attempt := 1; ; attempt++ {
		status, retryAfter, err := c.putBlobOnce(ctx, signedURL, headers, body)
		if err == nil {
			return nil
		}
		if !retryableStorageStatus(status) || attempt >= retryMaxAttempts || ctx.Err() != nil {
			return fmt.Errorf("upload the files to Partner Center's storage: %w", err)
		}
		select {
		case <-time.After(backoffDelay(attempt, retryAfter)):
		case <-ctx.Done():
			return fmt.Errorf("upload the files to Partner Center's storage: %w", ctx.Err())
		}
	}
}

func (c *MicrosoftClient) putBlobOnce(ctx context.Context, signedURL string, headers map[string]string, body []byte) (status int, retryAfter string, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, signedURL, bytes.NewReader(body))
	if err != nil {
		return 0, "", errors.New("the upload address is malformed")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := c.upload.Do(req)
	if err != nil {
		// url.Error spells out the address it failed on; keep only the cause.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, "", err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode/100 == 2 {
		return resp.StatusCode, "", nil
	}
	detail := resp.Header.Get("x-ms-error-code")
	if detail == "" {
		detail = http.StatusText(resp.StatusCode)
	}
	return resp.StatusCode, resp.Header.Get("Retry-After"), fmt.Errorf("the storage service answered %d (%s)", resp.StatusCode, detail)
}
