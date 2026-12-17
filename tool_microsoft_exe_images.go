package main

import (
	"context"
	"encoding/json"

	"github.com/spf13/cobra"
)

// Screenshots and logos of MSI and EXE apps, in the draft.

// ExeImagesArgs lists the images in the draft.
type ExeImagesArgs struct {
	AppID  string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Locale string `json:"locale,omitempty" jsonschema:"only this locale; omit for all of them"`
	Type   string `json:"type,omitempty" jsonschema:"only this image type: Screenshot, StoreLogoSquare or StoreLogo9x16"`
}

// ExeImage is one image in the draft.
type ExeImage struct {
	Locale string `json:"locale"`
	Type   string `json:"type"`
	// Position counts from 1 within the locale and type.
	Position int    `json:"position"`
	ID       string `json:"id"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	// URL is the address without its signature, so it may not open.
	URL string `json:"url,omitempty"`
}

// ExeImagesResult lists the images in the draft.
type ExeImagesResult struct {
	ExeDraftState
	Images []ExeImage `json:"images"`
}

func (r ExeImagesResult) tableRows() ([]json.RawMessage, []string) {
	return jsonRows(r.Images), []string{"locale", "type", "position", "id", "width", "height"}
}

func runExeImages(ctx context.Context, c *MicrosoftClient, args ExeImagesArgs) (ExeImagesResult, error) {
	if args.Type != "" {
		rule, err := exeSchema.imageRule(args.Type)
		if err != nil {
			return ExeImagesResult{}, err
		}
		args.Type = rule.kind
	}
	state, draft, err := c.readExe(ctx, args.AppID)
	if err != nil {
		return ExeImagesResult{}, toolError("exe_images", err)
	}
	locales, err := selectLocales(draft.content, args.Locale)
	if err != nil {
		return ExeImagesResult{}, err
	}
	out := ExeImagesResult{ExeDraftState: state, Images: []ExeImage{}}
	for _, locale := range locales {
		for _, image := range draft.content.listingImages(locale) {
			if args.Type != "" && image.Type != args.Type {
				continue
			}
			asset := draft.assets[image.ID]
			out.Images = append(out.Images, ExeImage{
				Locale: locale, Type: image.Type, Position: image.Position, ID: image.ID,
				Width: asset.Size.Width, Height: asset.Size.Height, URL: withoutQuery(asset.URL),
			})
		}
	}
	return out, nil
}

// ExeUploadImagesArgs adds images to the draft, or swaps some out.
type ExeUploadImagesArgs struct {
	AppID      string   `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Locale     string   `json:"locale" jsonschema:"the locale whose images change, such as en-us"`
	Type       string   `json:"type" jsonschema:"the image type: Screenshot, StoreLogoSquare or StoreLogo9x16"`
	Files      []string `json:"files" jsonschema:"local PNG files, in the order they should appear"`
	Replace    []int    `json:"replace,omitempty" jsonschema:"positions the files take over, one per file; omit to add the files at the end"`
	ReplaceAll bool     `json:"replace_all,omitempty" jsonschema:"make the files the complete set, removing every image of this type that is there now"`
	Confirm    string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runExeUploadImages(ctx context.Context, c *MicrosoftClient, args ExeUploadImagesArgs) (WriteResult, error) {
	const tool = "upload_exe_images"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return uploadImages(tool, exeSchema, MicrosoftUploadImagesArgs{
		Locale: args.Locale, Type: args.Type, Files: args.Files, Replace: args.Replace, ReplaceAll: args.ReplaceAll,
	}, c.exeTarget(ctx, tool, args.AppID))
}

// ExeReorderImagesArgs changes the order of images in the draft.
type ExeReorderImagesArgs struct {
	AppID   string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Locale  string `json:"locale" jsonschema:"the locale whose images change, such as en-us"`
	Type    string `json:"type" jsonschema:"the image type, such as Screenshot"`
	Order   []int  `json:"order" jsonschema:"every current position, in the new order: [3,1,2] puts the third image first"`
	Confirm string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runExeReorderImages(ctx context.Context, c *MicrosoftClient, args ExeReorderImagesArgs) (WriteResult, error) {
	const tool = "reorder_exe_images"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return reorderImages(tool, exeSchema, MicrosoftReorderImagesArgs(args), c.exeTarget(ctx, tool, args.AppID))
}

// ExeDeleteImagesArgs removes images from the draft.
type ExeDeleteImagesArgs struct {
	AppID     string `json:"app_id" jsonschema:"the product ID of the MSI or EXE app, a GUID from its address in Partner Center"`
	Locale    string `json:"locale" jsonschema:"the locale whose images change, such as en-us"`
	Type      string `json:"type" jsonschema:"the image type, such as Screenshot"`
	Positions []int  `json:"positions" jsonschema:"the positions to remove, counted from 1, as the exe_images tool lists them"`
	Confirm   string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runExeDeleteImages(ctx context.Context, c *MicrosoftClient, args ExeDeleteImagesArgs) (WriteResult, error) {
	const tool = "delete_exe_images"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	return deleteImages(tool, exeSchema, MicrosoftDeleteImagesArgs(args), c.exeTarget(ctx, tool, args.AppID))
}

// --- CLI front-end ---

var (
	exeImagesArgs        ExeImagesArgs
	exeImagesFormat      string
	exeUploadImagesArgs  ExeUploadImagesArgs
	exeReorderImagesArgs ExeReorderImagesArgs
	exeDeleteImagesArgs  ExeDeleteImagesArgs
)

var exeImagesCmd = &cobra.Command{
	Use:         "images",
	Short:       "List the screenshots and logos in the draft",
	Annotations: mcpTool("exe_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, exeImagesArgs, exeImagesFormat, runExeImages)
	},
}

var exeUploadImagesCmd = &cobra.Command{
	Use:   "upload",
	Short: "Add or replace images in the draft (previews first; --confirm to apply)",
	Long: `Preview adding PNG files to one locale and image type.

Files go after the images already there. --replace 2 puts a file in place of the
second one, and --replace-all makes the files the complete set.`,
	Example: `  rollout microsoft exe images upload --app 12345678-1234-1234-1234-123456789012 \
    --locale en-us --type Screenshot --file 01.png --file 02.png`,
	Annotations: mcpTool("upload_exe_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, exeUploadImagesArgs, runExeUploadImages)
	},
}

var exeReorderImagesCmd = &cobra.Command{
	Use:         "reorder",
	Short:       "Change the order of images in the draft (previews first; --confirm to apply)",
	Example:     "  rollout microsoft exe images reorder --app 12345678-1234-1234-1234-123456789012 --locale en-us --type Screenshot --order 3,1,2",
	Annotations: mcpTool("reorder_exe_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, exeReorderImagesArgs, runExeReorderImages)
	},
}

var exeDeleteImagesCmd = &cobra.Command{
	Use:         "delete",
	Short:       "Remove images from the draft by position (previews first; --confirm to apply)",
	Example:     "  rollout microsoft exe images delete --app 12345678-1234-1234-1234-123456789012 --locale en-us --type Screenshot --position 4,5",
	Annotations: mcpTool("delete_exe_images"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, exeDeleteImagesArgs, runExeDeleteImages)
	},
}

func init() {
	setFlags := func(cmd *cobra.Command, app, locale, kind *string) {
		addExeAppFlag(cmd, app)
		cmd.Flags().StringVar(locale, "locale", "", "the locale, such as en-us")
		cmd.Flags().StringVar(kind, "type", "", "the image type: Screenshot, StoreLogoSquare or StoreLogo9x16")
	}
	setFlags(exeImagesCmd, &exeImagesArgs.AppID, &exeImagesArgs.Locale, &exeImagesArgs.Type)
	addFormatFlag(exeImagesCmd, &exeImagesFormat)

	up := &exeUploadImagesArgs
	setFlags(exeUploadImagesCmd, &up.AppID, &up.Locale, &up.Type)
	exeUploadImagesCmd.Flags().StringArrayVar(&up.Files, "file", nil, "a PNG file; repeat for several, in order")
	exeUploadImagesCmd.Flags().IntSliceVar(&up.Replace, "replace", nil, "positions to replace, one per --file")
	exeUploadImagesCmd.Flags().BoolVar(&up.ReplaceAll, "replace-all", false, "remove every current image of this type")
	addConfirmFlag(exeUploadImagesCmd, &up.Confirm)

	re := &exeReorderImagesArgs
	setFlags(exeReorderImagesCmd, &re.AppID, &re.Locale, &re.Type)
	exeReorderImagesCmd.Flags().IntSliceVar(&re.Order, "order", nil, "every current position, in the new order")
	addConfirmFlag(exeReorderImagesCmd, &re.Confirm)

	del := &exeDeleteImagesArgs
	setFlags(exeDeleteImagesCmd, &del.AppID, &del.Locale, &del.Type)
	exeDeleteImagesCmd.Flags().IntSliceVar(&del.Positions, "position", nil, "positions to remove, counted from 1")
	addConfirmFlag(exeDeleteImagesCmd, &del.Confirm)

	exeImagesCmd.AddCommand(exeUploadImagesCmd, exeReorderImagesCmd, exeDeleteImagesCmd)
}
