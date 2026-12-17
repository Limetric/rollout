package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// Reconciling a local metadata directory with the published listings. Every
// locale goes into one submission, so either all of them change or none do.

// MicrosoftSyncListingArgs reconciles a metadata directory with the Store.
type MicrosoftSyncListingArgs struct {
	AppID         string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Dir           string   `json:"dir" jsonschema:"the metadata directory: <locale>/description.txt, <locale>/images/Screenshot/*.png"`
	Locales       []string `json:"locales,omitempty" jsonschema:"only these locales; omit for every locale directory"`
	Images        bool     `json:"images,omitempty" jsonschema:"also sync images; text only by default"`
	DeleteMissing bool     `json:"delete_missing,omitempty" jsonschema:"remove published images that the directory does not contain; needs images"`
	AddLocales    bool     `json:"add_locales,omitempty" jsonschema:"create listings for directories whose locale is not published yet"`
	Confirm       string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

// microsoftLocaleDir is what the directory holds for one locale.
type microsoftLocaleDir struct {
	name string
	// fields holds a string or []string by field name. An empty file is an
	// empty value, which clears the field.
	fields map[string]any
	// images maps an image type to its files in order.
	images map[string][]string
}

// readDir reads the whole directory. Anything it does not recognize is
// an error: skipping a misspelled file would report success for text that never
// reached the Store.
func (s *microsoftSchema) readDir(dir string, locales []string) ([]microsoftLocaleDir, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read metadata directory %q: %w", dir, err)
	}
	found := map[string]bool{}
	var out []microsoftLocaleDir
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		if len(locales) > 0 && !slices.ContainsFunc(locales, func(l string) bool { return strings.EqualFold(l, name) }) {
			continue
		}
		if found[strings.ToLower(name)] {
			return nil, fmt.Errorf("%q has two directories for the locale %s", dir, strings.ToLower(name))
		}
		found[strings.ToLower(name)] = true
		locale, err := s.readLocaleDir(filepath.Join(dir, name), name)
		if err != nil {
			return nil, err
		}
		out = append(out, locale)
	}
	for _, locale := range locales {
		if !found[strings.ToLower(locale)] {
			return nil, fmt.Errorf("%q has no directory for %s", dir, locale)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no locale directories in %q — expected <locale>/description.txt and the like", dir)
	}
	return out, nil
}

func (s *microsoftSchema) readLocaleDir(dir, locale string) (microsoftLocaleDir, error) {
	out := microsoftLocaleDir{name: locale, fields: map[string]any{}, images: map[string][]string{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out, fmt.Errorf("read %s: %w", locale, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case strings.HasPrefix(name, "."):
		case entry.IsDir() && name == "images":
			if err := out.readImages(s, filepath.Join(dir, name)); err != nil {
				return out, fmt.Errorf("%s: %w", locale, err)
			}
		case !entry.IsDir() && filepath.Ext(name) == ".txt":
			field, err := s.field(strings.TrimSuffix(name, ".txt"))
			if err != nil {
				return out, fmt.Errorf("%s: %w", filepath.Join(locale, name), err)
			}
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return out, fmt.Errorf("read %s: %w", filepath.Join(locale, name), err)
			}
			text := strings.TrimRight(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
			if !field.List {
				out.fields[field.Name] = text
				continue
			}
			items := []string{}
			for _, line := range strings.Split(text, "\n") {
				if line = strings.TrimSpace(line); line != "" {
					items = append(items, line)
				}
			}
			out.fields[field.Name] = items
		default:
			return out, fmt.Errorf("%s is neither a listing field (<field>.txt) nor the images directory", filepath.Join(locale, name))
		}
	}
	return out, nil
}

// readImages reads `<type>.png` and `<type>/*.png`.
func (d *microsoftLocaleDir) readImages(schema *microsoftSchema, dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		kind := name
		if !entry.IsDir() {
			kind = strings.TrimSuffix(name, filepath.Ext(name))
		}
		rule, err := schema.imageRule(kind)
		if err != nil {
			return fmt.Errorf("images/%s: %w", name, err)
		}
		if !entry.IsDir() {
			d.images[rule.kind] = append(d.images[rule.kind], filepath.Join(dir, name))
			continue
		}
		// ReadDir sorts by name, which is how a directory expresses order.
		files, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil {
			return err
		}
		for _, file := range files {
			if strings.HasPrefix(file.Name(), ".") {
				continue
			}
			d.images[rule.kind] = append(d.images[rule.kind], filepath.Join(dir, name, file.Name()))
		}
	}
	return nil
}

func runMicrosoftSyncListing(ctx context.Context, c *MicrosoftClient, args MicrosoftSyncListingArgs) (WriteResult, error) {
	const tool = "sync_listing"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return syncListing(tool, packagedSchema, args, c.packagedTarget(ctx, tool, args.AppID))
}

// syncListing previews the differences between a directory and the listings.
func syncListing(tool string, schema *microsoftSchema, args MicrosoftSyncListingArgs, open openTarget) (WriteResult, error) {
	if args.Dir == "" {
		return WriteResult{}, fmt.Errorf("a directory is required — pass --dir metadata/microsoft")
	}
	if args.DeleteMissing && !args.Images {
		return WriteResult{}, fmt.Errorf("delete_missing is about images — pass --images with it")
	}
	dirs, err := schema.readDir(expandHome(args.Dir), args.Locales)
	if err != nil {
		return WriteResult{}, err
	}
	target, err := open()
	if err != nil {
		return WriteResult{}, err
	}
	var edits microsoftEdits
	var skipped []string
	for _, dir := range dirs {
		if len(dir.images) > 0 && !args.Images {
			skipped = append(skipped, dir.name)
		}
		if err := target.planLocale(&edits, dir, args); err != nil {
			return WriteResult{}, err
		}
	}
	var warnings []string
	if len(skipped) > 0 {
		warnings = append(warnings, fmt.Sprintf("images for %s are left alone; pass --images to sync them too", strings.Join(skipped, ", ")))
	}
	return target.preview(tool, "Sync the listings", edits, warnings, false)
}

// planLocale adds one directory's differences to the edits.
func (t *microsoftTarget) planLocale(edits *microsoftEdits, dir microsoftLocaleDir, args MicrosoftSyncListingArgs) error {
	sub := t.sub
	locale, published := sub.findLocale(dir.name)
	if !published {
		locale = strings.ToLower(dir.name)
		switch {
		case !args.AddLocales:
			return fmt.Errorf("this app has no %s listing — it has %s; pass --add-locales to create it", dir.name, strings.Join(sub.locales(), ", "))
		case !microsoftLocalePattern.MatchString(locale):
			return fmt.Errorf("%q is not a locale such as en-us", dir.name)
		case slices.ContainsFunc(t.schema.required, func(name string) bool { return dir.fields[name] == nil }):
			return fmt.Errorf("a new %s listing needs %s.txt", dir.name, strings.Join(t.schema.required, ".txt and "))
		case !args.Images || !slices.ContainsFunc(t.schema.images, func(r microsoftImageRule) bool {
			return isScreenshotType(r.kind) && len(dir.images[r.kind]) > 0
		}):
			return fmt.Errorf("a new %s listing needs at least one screenshot — add images/Screenshot/01.png and pass --images", dir.name)
		}
		for _, rule := range t.schema.images {
			if rule.required && len(dir.images[rule.kind]) == 0 {
				return fmt.Errorf("a new %s listing needs images/%s.png", dir.name, rule.kind)
			}
		}
		edits.listing(locale).Add = true
	}

	for _, field := range t.schema.fields {
		value, ok := dir.fields[field.Name]
		if !ok {
			continue
		}
		if err := edits.listing(locale).setField(locale, field, value); err != nil {
			return err
		}
	}
	if !args.Images {
		return nil
	}

	current := jsonList(sub.baseListing(locale)["images"])
	had, screenshots := 0, 0
	for _, rule := range t.schema.images {
		items, err := t.planImages(locale, rule, imagesOfType(current, rule.kind), dir.images[rule.kind], args.DeleteMissing)
		if err != nil {
			return err
		}
		if rule.required && len(items) == 0 && len(imagesOfType(current, rule.kind)) > 0 {
			return fmt.Errorf("that would leave the %s listing without a %s, and the Store requires one", locale, rule.kind)
		}
		if isScreenshotType(rule.kind) {
			had += len(imagesOfType(current, rule.kind))
			screenshots += len(items)
		}
		if sameSequence(items, len(imagesOfType(current, rule.kind))) {
			continue
		}
		listing := edits.listing(locale)
		if listing.Images == nil {
			listing.Images = map[string][]microsoftImageItem{}
		}
		listing.Images[rule.kind] = items
	}
	if had > 0 && screenshots == 0 {
		return fmt.Errorf("that would leave the %s listing without screenshots, and the Store requires one", locale)
	}
	return nil
}

// planImages works out one type's new sequence: the directory's files
// in order, then the published images it does not have, unless those are to go.
//
// An image that cannot be recognized as the file counts as different; see
// microsoftTarget.matches.
func (t *microsoftTarget) planImages(locale string, rule microsoftImageRule, current []MicrosoftImage, files []string, deleteMissing bool) ([]microsoftImageItem, error) {
	var items []microsoftImageItem
	var staged []*microsoftFile
	kept := map[int]bool{}
	for _, path := range files {
		file, err := stageMicrosoftImage(path, locale, rule)
		if err != nil {
			return nil, err
		}
		staged = append(staged, file)
		item := microsoftImageItem{File: file}
		for _, image := range current {
			if !kept[image.Position] && t.matches(image, file) {
				item = microsoftImageItem{Keep: image.Position}
				kept[image.Position] = true
				break
			}
		}
		items = append(items, item)
	}
	if err := checkDuplicates(staged); err != nil {
		return nil, fmt.Errorf("%s %s: %w", locale, rule.kind, err)
	}
	// A type that holds one image is a slot: a new file takes it over.
	if !deleteMissing && (rule.count > 1 || len(files) == 0) {
		for _, image := range current {
			if !kept[image.Position] {
				items = append(items, microsoftImageItem{Keep: image.Position})
			}
		}
	}
	if len(files) > 0 && len(items) > rule.count {
		return nil, fmt.Errorf("%s %s would hold %d images; the Store takes %d — remove files, or pass --delete-missing to drop published images the directory does not have", locale, rule.kind, len(items), rule.count)
	}
	return items, nil
}

// sameSequence reports whether the items are the n current images, untouched.
func sameSequence(items []microsoftImageItem, n int) bool {
	if len(items) != n {
		return false
	}
	for i, item := range items {
		if item.Keep != i+1 {
			return false
		}
	}
	return true
}

// --- CLI front-end ---

var microsoftSyncListingArgs MicrosoftSyncListingArgs

var microsoftSyncListingCmd = &cobra.Command{
	Use:   "sync",
	Short: "Reconcile a metadata directory with the listings (previews first; --confirm to apply)",
	Long: `Preview the changes from a metadata directory with one folder per locale:

metadata/microsoft/
└── en-us/
    ├── title.txt
    ├── description.txt
    ├── release_notes.txt
    ├── features.txt          one per line
    ├── keywords.txt          one per line
    └── images/
        ├── StoreLogoSquare.png
        └── Screenshot/
            ├── 01.png
            └── 02.png

Files you leave out change nothing, and an empty file clears its field. Image
files are ordered by name. All locales go into one submission.`,
	Example: `  rollout microsoft listing sync --app 9NBLGGH4R315 --dir metadata/microsoft --images
  rollout microsoft listing sync --app 9NBLGGH4R315 --dir metadata/microsoft --locale en-us,de-de`,
	Annotations: mcpTool("sync_listing"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftSyncListingArgs, runMicrosoftSyncListing)
	},
}

func init() {
	a := &microsoftSyncListingArgs
	addMicrosoftAppFlag(microsoftSyncListingCmd, &a.AppID)
	f := microsoftSyncListingCmd.Flags()
	f.StringVar(&a.Dir, "dir", "", "metadata directory with one folder per locale")
	f.StringSliceVar(&a.Locales, "locale", nil, "only these locales")
	f.BoolVar(&a.Images, "images", false, "also sync images")
	f.BoolVar(&a.DeleteMissing, "delete-missing", false, "with --images, remove published images the directory does not have")
	f.BoolVar(&a.AddLocales, "add-locales", false, "create listings for locales that are not published yet")
	addConfirmFlag(microsoftSyncListingCmd, &a.Confirm)
	microsoftListingCmd.AddCommand(microsoftSyncListingCmd)
}
