package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// Microsoft Store listing images: screenshots, logos and promotional art.

// MicrosoftImagesArgs lists the published images.
type MicrosoftImagesArgs struct {
	AppID  string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Locale string `json:"locale,omitempty" jsonschema:"only this locale; omit for all of them"`
	Type   string `json:"type,omitempty" jsonschema:"only this image type, such as Screenshot"`
}

// MicrosoftImagesResult lists the published images.
type MicrosoftImagesResult struct {
	MicrosoftAppState
	Images []MicrosoftImage `json:"images"`
}

func (r MicrosoftImagesResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Images), []string{"locale", "type", "position", "file_name", "caption"}
}

func runMicrosoftImages(ctx context.Context, c *MicrosoftClient, args MicrosoftImagesArgs) (MicrosoftImagesResult, error) {
	state, sub, err := c.readPublished(ctx, args.AppID, nil)
	if err != nil {
		return MicrosoftImagesResult{}, toolError("images", err)
	}
	locales, err := selectLocales(sub, args.Locale)
	if err != nil {
		return MicrosoftImagesResult{}, err
	}
	if args.Type != "" {
		rule, err := packagedSchema.imageRule(args.Type)
		if err != nil {
			return MicrosoftImagesResult{}, err
		}
		args.Type = rule.kind
	}
	out := MicrosoftImagesResult{MicrosoftAppState: state, Images: []MicrosoftImage{}}
	for _, locale := range locales {
		for _, image := range sub.listingImages(locale) {
			if args.Type == "" || image.Type == args.Type {
				out.Images = append(out.Images, image)
			}
		}
	}
	return out, nil
}

// microsoftImageSet is the image set a write is about to change.
type microsoftImageSet struct {
	*microsoftTarget
	locale  string
	rule    microsoftImageRule
	current []MicrosoftImage
}

// openImageSet resolves the locale and type a write names. Arguments are
// checked before the first request.
func openImageSet(schema *microsoftSchema, locale, kind string, open openTarget) (*microsoftImageSet, error) {
	rule, err := schema.imageRule(kind)
	if err != nil {
		return nil, err
	}
	target, err := open()
	if err != nil {
		return nil, err
	}
	key, err := target.sub.requireLocale(locale)
	if err != nil {
		return nil, err
	}
	return &microsoftImageSet{
		microsoftTarget: target, locale: key, rule: rule,
		current: imagesOfType(jsonList(target.sub.baseListing(key)["images"]), rule.kind),
	}, nil
}

// arrange stages the set's new sequence.
func (s *microsoftImageSet) arrange(tool, heading string, items []microsoftImageItem, scopedDelete bool) (WriteResult, error) {
	var edits microsoftEdits
	edits.listing(s.locale).Images = map[string][]microsoftImageItem{s.rule.kind: items}
	return s.preview(tool, heading, edits, nil, scopedDelete)
}

// keepAll is the current sequence, unchanged.
func (s *microsoftImageSet) keepAll() []microsoftImageItem {
	items := make([]microsoftImageItem, len(s.current))
	for i := range items {
		items[i].Keep = i + 1
	}
	return items
}

// checkPositions validates 1-based positions into a list of n things.
func checkPositions(positions []int, n int, what string) error {
	for i, position := range positions {
		if position < 1 || position > n {
			return fmt.Errorf("there is no %s at position %d — there are %d", what, position, n)
		}
		if slices.Contains(positions[:i], position) {
			return fmt.Errorf("position %d is named twice", position)
		}
	}
	return nil
}

// MicrosoftUploadImagesArgs adds images to a listing, or swaps some out.
type MicrosoftUploadImagesArgs struct {
	AppID      string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Locale     string   `json:"locale" jsonschema:"the locale whose images change, such as en-us"`
	Type       string   `json:"type" jsonschema:"the image type, such as Screenshot, StoreLogoSquare or PromotionalArt16x9"`
	Files      []string `json:"files" jsonschema:"local PNG files, in the order they should appear"`
	Captions   []string `json:"captions,omitempty" jsonschema:"a caption for each file, in the same order, at most 200 characters"`
	Replace    []int    `json:"replace,omitempty" jsonschema:"positions the files take over, one per file; omit to add the files at the end"`
	ReplaceAll bool     `json:"replace_all,omitempty" jsonschema:"make the files the complete set, removing every image of this type that is there now"`
	Confirm    string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftUploadImages(ctx context.Context, c *MicrosoftClient, args MicrosoftUploadImagesArgs) (WriteResult, error) {
	const tool = "upload_images"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return uploadImages(tool, packagedSchema, args, c.packagedTarget(ctx, tool, args.AppID))
}

// uploadImages previews adding files to a set, or swapping some out.
func uploadImages(tool string, schema *microsoftSchema, args MicrosoftUploadImagesArgs, open openTarget) (WriteResult, error) {
	switch {
	case len(args.Files) == 0:
		return WriteResult{}, fmt.Errorf("no files given — pass --file once per image")
	case args.ReplaceAll && len(args.Replace) > 0:
		return WriteResult{}, fmt.Errorf("pass either replace or replace_all, not both")
	case len(args.Replace) > 0 && len(args.Replace) != len(args.Files):
		return WriteResult{}, fmt.Errorf("%d files were given for %d positions to replace — pass one position per file", len(args.Files), len(args.Replace))
	case len(args.Captions) > 0 && len(args.Captions) != len(args.Files):
		return WriteResult{}, fmt.Errorf("%d captions were given for %d files — pass one per file, empty where there is none", len(args.Captions), len(args.Files))
	}
	set, err := openImageSet(schema, args.Locale, args.Type, open)
	if err != nil {
		return WriteResult{}, err
	}
	if err := checkPositions(args.Replace, len(set.current), set.locale+" "+set.rule.kind+" image"); err != nil {
		return WriteResult{}, err
	}

	items := set.keepAll()
	if args.ReplaceAll {
		items = nil
	}
	var staged []*microsoftFile
	for i, path := range args.Files {
		file, err := stageMicrosoftImage(path, set.locale, set.rule)
		if err != nil {
			return WriteResult{}, err
		}
		staged = append(staged, file)
		item := microsoftImageItem{File: file}
		if len(args.Captions) > 0 {
			item.Caption = args.Captions[i]
		}
		if err := checkCaption(item.Caption); err != nil {
			return WriteResult{}, fmt.Errorf("%s %s: %q: %w", set.locale, set.rule.kind, path, err)
		}
		if len(args.Replace) > 0 {
			at := args.Replace[i]
			if set.matches(set.current[at-1], file) {
				// Replacing an image with itself can only be about its caption.
				item = microsoftImageItem{Keep: at, SetCaption: len(args.Captions) > 0, Caption: item.Caption}
			}
			items[at-1] = item
		} else {
			items = append(items, item)
		}
	}
	for _, item := range items {
		if item.Keep == 0 || item.SetCaption {
			continue
		}
		for i, file := range staged {
			if set.matches(set.current[item.Keep-1], file) && !slices.Contains(args.Replace, item.Keep) {
				return WriteResult{}, fmt.Errorf("%s %s: %q is already there at position %d", set.locale, set.rule.kind, args.Files[i], item.Keep)
			}
		}
	}
	if err := checkDuplicates(staged); err != nil {
		return WriteResult{}, fmt.Errorf("%s %s: %w", set.locale, set.rule.kind, err)
	}
	if err := set.rule.checkCount(set.locale, len(items)); err != nil {
		return WriteResult{}, err
	}
	return set.arrange(tool, "Change the "+set.locale+" "+set.rule.kind+" images", items, false)
}

// checkDuplicates refuses the same content twice in one set, which would also
// give two entries the same file name.
func checkDuplicates(files []*microsoftFile) error {
	seen := map[string]string{}
	for _, file := range files {
		if other, ok := seen[file.SHA256]; ok {
			return fmt.Errorf("%q and %q are the same image", other, file.Path)
		}
		seen[file.SHA256] = file.Path
	}
	return nil
}

// MicrosoftReorderImagesArgs changes the order of a listing's images.
type MicrosoftReorderImagesArgs struct {
	AppID   string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Locale  string `json:"locale" jsonschema:"the locale whose images change, such as en-us"`
	Type    string `json:"type" jsonschema:"the image type, such as Screenshot"`
	Order   []int  `json:"order" jsonschema:"every current position, in the new order: [3,1,2] puts the third image first"`
	Confirm string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftReorderImages(ctx context.Context, c *MicrosoftClient, args MicrosoftReorderImagesArgs) (WriteResult, error) {
	const tool = "reorder_images"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return reorderImages(tool, packagedSchema, args, c.packagedTarget(ctx, tool, args.AppID))
}

// reorderImages previews a new order for a set.
func reorderImages(tool string, schema *microsoftSchema, args MicrosoftReorderImagesArgs, open openTarget) (WriteResult, error) {
	set, err := openImageSet(schema, args.Locale, args.Type, open)
	if err != nil {
		return WriteResult{}, err
	}
	if err := checkOrder(args.Order, len(set.current), set.locale+" "+set.rule.kind+" image"); err != nil {
		return WriteResult{}, err
	}
	items := make([]microsoftImageItem, 0, len(args.Order))
	for _, position := range args.Order {
		items = append(items, microsoftImageItem{Keep: position})
	}
	return set.arrange(tool, "Reorder the "+set.locale+" "+set.rule.kind+" images", items, false)
}

// checkOrder validates a reordering: every position, once. A shorter list would
// silently remove what it leaves out.
func checkOrder(order []int, n int, what string) error {
	if err := checkPositions(order, n, what); err != nil {
		return err
	}
	if len(order) != n {
		return fmt.Errorf("the order names %d of %d positions — name every one; removing is a separate command", len(order), n)
	}
	return nil
}

// MicrosoftDeleteImagesArgs removes images from a listing.
type MicrosoftDeleteImagesArgs struct {
	AppID     string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Locale    string `json:"locale" jsonschema:"the locale whose images change, such as en-us"`
	Type      string `json:"type" jsonschema:"the image type, such as Screenshot"`
	Positions []int  `json:"positions" jsonschema:"the positions to remove, counted from 1, as the images tool lists them"`
	Confirm   string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftDeleteImages(ctx context.Context, c *MicrosoftClient, args MicrosoftDeleteImagesArgs) (WriteResult, error) {
	const tool = "delete_images"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return deleteImages(tool, packagedSchema, args, c.packagedTarget(ctx, tool, args.AppID))
}

// deleteImages previews removing images from a set.
func deleteImages(tool string, schema *microsoftSchema, args MicrosoftDeleteImagesArgs, open openTarget) (WriteResult, error) {
	if len(args.Positions) == 0 {
		return WriteResult{}, fmt.Errorf("no positions given — pass --position with the ones to remove, as the images command lists them")
	}
	set, err := openImageSet(schema, args.Locale, args.Type, open)
	if err != nil {
		return WriteResult{}, err
	}
	if err := checkPositions(args.Positions, len(set.current), set.locale+" "+set.rule.kind+" image"); err != nil {
		return WriteResult{}, err
	}
	items := slices.DeleteFunc(set.keepAll(), func(item microsoftImageItem) bool {
		return slices.Contains(args.Positions, item.Keep)
	})
	if isScreenshotType(set.rule.kind) && len(items) == 0 && !hasOtherScreenshots(set) {
		return WriteResult{}, fmt.Errorf("that would leave the %s listing without screenshots, and the Store requires one — upload a replacement with --replace instead", set.locale)
	}
	if set.rule.required && len(items) == 0 {
		return WriteResult{}, fmt.Errorf("that would leave the %s listing without a %s, and the Store requires one — upload a replacement with --replace instead", set.locale, set.rule.kind)
	}
	// The images are named, so the tool name alone does not force a second
	// confirmation. Removing several does; see dropsMedia.
	return set.arrange(tool, "Remove "+set.locale+" "+set.rule.kind+" images", items, true)
}

func isScreenshotType(kind string) bool { return strings.HasSuffix(kind, "Screenshot") }

func hasOtherScreenshots(set *microsoftImageSet) bool {
	return slices.ContainsFunc(set.sub.listingImages(set.locale), func(image MicrosoftImage) bool {
		return isScreenshotType(image.Type) && image.Type != set.rule.kind
	})
}

// --- CLI front-end ---

var (
	microsoftImagesArgs        MicrosoftImagesArgs
	microsoftImagesFormat      string
	microsoftUploadImagesArgs  MicrosoftUploadImagesArgs
	microsoftReorderImagesArgs MicrosoftReorderImagesArgs
	microsoftDeleteImagesArgs  MicrosoftDeleteImagesArgs
)

var microsoftImagesCmd = &cobra.Command{
	Use:         "images",
	Short:       "List the published screenshots, logos and promotional images",
	Annotations: mcpTool("images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftImagesArgs, microsoftImagesFormat, runMicrosoftImages)
	},
}

var microsoftUploadImagesCmd = &cobra.Command{
	Use:   "upload",
	Short: "Add or replace images (previews first; --confirm to apply)",
	Long: `Preview adding PNG files to one locale and image type.

Files go after the images already there. --replace 2 puts a file in place of the
second one, and --replace-all makes the files the complete set.`,
	Example: `  rollout microsoft images upload --app 9NBLGGH4R315 --locale en-us --type Screenshot \
    --file 01.png --caption "Home" --file 02.png --caption "Settings"
  rollout microsoft images upload --app 9NBLGGH4R315 --locale en-us --type StoreLogoSquare \
    --file logo.png --replace 1`,
	Annotations: mcpTool("upload_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftUploadImagesArgs, runMicrosoftUploadImages)
	},
}

var microsoftReorderImagesCmd = &cobra.Command{
	Use:         "reorder",
	Short:       "Change the order of images (previews first; --confirm to apply)",
	Example:     "  rollout microsoft images reorder --app 9NBLGGH4R315 --locale en-us --type Screenshot --order 3,1,2",
	Annotations: mcpTool("reorder_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftReorderImagesArgs, runMicrosoftReorderImages)
	},
}

var microsoftDeleteImagesCmd = &cobra.Command{
	Use:         "delete",
	Short:       "Remove images by position (previews first; --confirm to apply)",
	Example:     "  rollout microsoft images delete --app 9NBLGGH4R315 --locale en-us --type Screenshot --position 4,5",
	Annotations: mcpTool("delete_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftDeleteImagesArgs, runMicrosoftDeleteImages)
	},
}

func init() {
	setFlags := func(cmd *cobra.Command, app, locale, kind *string) {
		addMicrosoftAppFlag(cmd, app)
		cmd.Flags().StringVar(locale, "locale", "", "the locale, such as en-us")
		cmd.Flags().StringVar(kind, "type", "", "the image type, such as Screenshot or StoreLogoSquare")
	}
	setFlags(microsoftImagesCmd, &microsoftImagesArgs.AppID, &microsoftImagesArgs.Locale, &microsoftImagesArgs.Type)
	addFormatFlag(microsoftImagesCmd, &microsoftImagesFormat)

	up := &microsoftUploadImagesArgs
	setFlags(microsoftUploadImagesCmd, &up.AppID, &up.Locale, &up.Type)
	microsoftUploadImagesCmd.Flags().StringArrayVar(&up.Files, "file", nil, "a PNG file; repeat for several, in order")
	microsoftUploadImagesCmd.Flags().StringArrayVar(&up.Captions, "caption", nil, "a caption; repeat once per --file")
	microsoftUploadImagesCmd.Flags().IntSliceVar(&up.Replace, "replace", nil, "positions to replace, one per --file")
	microsoftUploadImagesCmd.Flags().BoolVar(&up.ReplaceAll, "replace-all", false, "remove every current image of this type")
	addConfirmFlag(microsoftUploadImagesCmd, &up.Confirm)

	re := &microsoftReorderImagesArgs
	setFlags(microsoftReorderImagesCmd, &re.AppID, &re.Locale, &re.Type)
	microsoftReorderImagesCmd.Flags().IntSliceVar(&re.Order, "order", nil, "every current position, in the new order")
	addConfirmFlag(microsoftReorderImagesCmd, &re.Confirm)

	del := &microsoftDeleteImagesArgs
	setFlags(microsoftDeleteImagesCmd, &del.AppID, &del.Locale, &del.Type)
	microsoftDeleteImagesCmd.Flags().IntSliceVar(&del.Positions, "position", nil, "positions to remove, counted from 1")
	addConfirmFlag(microsoftDeleteImagesCmd, &del.Confirm)

	microsoftImagesCmd.AddCommand(microsoftUploadImagesCmd, microsoftReorderImagesCmd, microsoftDeleteImagesCmd)
}
