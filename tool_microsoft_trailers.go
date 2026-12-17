package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

// Microsoft Store trailers. Unlike images they belong to the submission, and
// each one carries a title and thumbnail per locale.

// MicrosoftTrailersArgs lists the published trailers.
type MicrosoftTrailersArgs struct {
	AppID string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
}

// MicrosoftTrailer is one trailer.
type MicrosoftTrailer struct {
	// Position counts from 1.
	Position  int    `json:"position"`
	ID        string `json:"id,omitempty"`
	VideoFile string `json:"video_file"`
	// Locales holds the title and thumbnail shown in each locale.
	Locales []MicrosoftTrailerLocale `json:"locales"`
}

// MicrosoftTrailerLocale is how a trailer is presented in one locale.
type MicrosoftTrailerLocale struct {
	Locale        string `json:"locale"`
	Title         string `json:"title"`
	ThumbnailFile string `json:"thumbnail_file,omitempty"`
}

func (t MicrosoftTrailer) label() string {
	return fmt.Sprintf("%s (position %d, %s)", t.VideoFile, t.Position, strings.Join(t.localeNames(), ", "))
}

func (t MicrosoftTrailer) localeNames() []string {
	names := make([]string, 0, len(t.Locales))
	for _, locale := range t.Locales {
		names = append(names, locale.Locale)
	}
	return names
}

func readTrailer(item any, position int) MicrosoftTrailer {
	raw := jsonObject(item)
	out := MicrosoftTrailer{
		Position: position, ID: jsonText(raw["id"]), VideoFile: jsonText(raw["videoFileName"]),
		Locales: []MicrosoftTrailerLocale{},
	}
	assets := jsonObject(raw["trailerAssets"])
	for _, locale := range slices.Sorted(maps.Keys(assets)) {
		asset := jsonObject(assets[locale])
		entry := MicrosoftTrailerLocale{Locale: locale, Title: jsonText(asset["title"])}
		if images := jsonList(asset["imageList"]); len(images) > 0 {
			entry.ThumbnailFile = jsonText(jsonObject(images[0])["fileName"])
		}
		out.Locales = append(out.Locales, entry)
	}
	return out
}

// MicrosoftTrailersResult lists the published trailers.
type MicrosoftTrailersResult struct {
	MicrosoftAppState
	Trailers []MicrosoftTrailer `json:"trailers"`
}

func (r MicrosoftTrailersResult) tableRows() ([]json.RawMessage, []string) {
	var rows []json.RawMessage
	for _, trailer := range r.Trailers {
		for _, locale := range trailer.Locales {
			rows = append(rows, jsonRow(map[string]any{
				"position": trailer.Position, "video_file": trailer.VideoFile,
				"locale": locale.Locale, "title": locale.Title, "thumbnail_file": locale.ThumbnailFile,
			}))
		}
	}
	return rows, []string{"position", "video_file", "locale", "title", "thumbnail_file"}
}

func runMicrosoftTrailers(ctx context.Context, c *MicrosoftClient, args MicrosoftTrailersArgs) (MicrosoftTrailersResult, error) {
	state, sub, err := c.readPublished(ctx, args.AppID)
	if err != nil {
		return MicrosoftTrailersResult{}, toolError("trailers", err)
	}
	out := MicrosoftTrailersResult{MicrosoftAppState: state, Trailers: []MicrosoftTrailer{}}
	for i, item := range jsonList(sub["trailers"]) {
		out.Trailers = append(out.Trailers, readTrailer(item, i+1))
	}
	return out, nil
}

// trailerBase loads the app for a trailer write.
func (c *MicrosoftClient) trailerBase(ctx context.Context, tool, appID string) (string, *microsoftBase, []microsoftTrailerItem, error) {
	appID, err := resolveMicrosoftAppID(appID)
	if err != nil {
		return "", nil, nil, err
	}
	base, err := c.writableBase(ctx, appID)
	if err != nil {
		return "", nil, nil, toolError(tool, err)
	}
	if !base.app.AdvancedListing {
		return "", nil, nil, errors.New("this app has no permission for trailers through the API (hasAdvancedListingPermission is false) — manage them in Partner Center")
	}
	items := make([]microsoftTrailerItem, len(jsonList(base.sub["trailers"])))
	for i := range items {
		items[i].Keep = i + 1
	}
	return appID, base, items, nil
}

// MicrosoftUploadTrailerArgs adds or replaces a trailer.
type MicrosoftUploadTrailerArgs struct {
	AppID     string   `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Video     string   `json:"video" jsonschema:"a local MP4 or MOV file, 1920x1080 and at most 2 GB"`
	Thumbnail string   `json:"thumbnail" jsonschema:"a local 1920x1080 PNG file"`
	Title     string   `json:"title" jsonschema:"the trailer title, at most 255 characters"`
	Locales   []string `json:"locales" jsonschema:"the listing locales that show the trailer, with this title and thumbnail"`
	Replace   int      `json:"replace,omitempty" jsonschema:"the position of the trailer this one takes over; omit to add it at the end"`
	Confirm   string   `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftUploadTrailer(ctx context.Context, c *MicrosoftClient, args MicrosoftUploadTrailerArgs) (WriteResult, error) {
	const tool = "upload_trailer"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	if args.Video == "" || args.Thumbnail == "" || strings.TrimSpace(args.Title) == "" || len(args.Locales) == 0 {
		return WriteResult{}, errors.New("a trailer needs --video, --thumbnail, --title and at least one --locale")
	}
	if n := utf8.RuneCountInString(args.Title); n > maxMicrosoftTrailerTitle {
		return WriteResult{}, fmt.Errorf("the trailer title is %d characters; the limit is %d", n, maxMicrosoftTrailerTitle)
	}
	appID, base, items, err := c.trailerBase(ctx, tool, args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	item := microsoftTrailerItem{Assets: map[string]microsoftTrailerAsset{}}
	if item.Video, err = stageMicrosoftVideo(args.Video); err != nil {
		return WriteResult{}, err
	}
	for _, name := range args.Locales {
		locale, err := base.sub.requireLocale(name)
		if err != nil {
			return WriteResult{}, err
		}
		thumbnail, err := stageMicrosoftImage(args.Thumbnail, locale, microsoftImageRule{kind: "TrailerThumbnail", sizes: [][2]int{{1920, 1080}}})
		if err != nil {
			return WriteResult{}, err
		}
		item.Assets[locale] = microsoftTrailerAsset{Title: args.Title, Thumbnail: thumbnail}
	}
	if args.Replace != 0 {
		if err := checkPositions([]int{args.Replace}, len(items), "trailer"); err != nil {
			return WriteResult{}, err
		}
		old := readTrailer(jsonList(base.sub["trailers"])[args.Replace-1], args.Replace)
		for _, name := range old.localeNames() {
			if locale, _ := base.sub.findLocale(name); item.Assets[locale].Thumbnail == nil {
				return WriteResult{}, fmt.Errorf("trailer %d is also shown in %s, which would lose it — pass --locale for each of %s", args.Replace, name, strings.Join(old.localeNames(), ", "))
			}
		}
		items[args.Replace-1] = item
	} else {
		items = append(items, item)
	}
	if len(items) > maxMicrosoftTrailers {
		return WriteResult{}, fmt.Errorf("the app would have %d trailers; the Store takes %d", len(items), maxMicrosoftTrailers)
	}
	for i, existing := range jsonList(base.sub["trailers"]) {
		// The same video may take over its own place, with a new title.
		if i+1 != args.Replace && jsonText(jsonObject(existing)["videoFileName"]) == item.Video.Name {
			return WriteResult{}, fmt.Errorf("%q is already one of the app's trailers", args.Video)
		}
	}
	return c.previewMicrosoftWrite(tool, appID, "Change the trailers", base, microsoftEdits{SetTrailers: true, Trailers: items}, nil, false)
}

// MicrosoftReorderTrailersArgs changes the order of the trailers.
type MicrosoftReorderTrailersArgs struct {
	AppID   string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Order   []int  `json:"order" jsonschema:"every current position, in the new order: [2,1] swaps two trailers"`
	Confirm string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftReorderTrailers(ctx context.Context, c *MicrosoftClient, args MicrosoftReorderTrailersArgs) (WriteResult, error) {
	const tool = "reorder_trailers"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	appID, base, items, err := c.trailerBase(ctx, tool, args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	if err := checkOrder(args.Order, len(items), "trailer"); err != nil {
		return WriteResult{}, err
	}
	for i, position := range args.Order {
		items[i].Keep = position
	}
	return c.previewMicrosoftWrite(tool, appID, "Reorder the trailers", base, microsoftEdits{SetTrailers: true, Trailers: items}, nil, false)
}

// MicrosoftDeleteTrailersArgs removes trailers.
type MicrosoftDeleteTrailersArgs struct {
	AppID     string `json:"app_id" jsonschema:"the Store ID of the app, such as 9NBLGGH4R315"`
	Positions []int  `json:"positions" jsonschema:"the positions to remove, counted from 1, as the trailers tool lists them"`
	Confirm   string `json:"confirm,omitempty" jsonschema:"a confirm token returned by a previous preview call; omit to preview"`
}

func runMicrosoftDeleteTrailers(ctx context.Context, c *MicrosoftClient, args MicrosoftDeleteTrailersArgs) (WriteResult, error) {
	const tool = "delete_trailers"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	if len(args.Positions) == 0 {
		return WriteResult{}, errors.New("no positions given — pass --position with the ones to remove, as `rollout microsoft trailers` lists them")
	}
	appID, base, items, err := c.trailerBase(ctx, tool, args.AppID)
	if err != nil {
		return WriteResult{}, err
	}
	if err := checkPositions(args.Positions, len(items), "trailer"); err != nil {
		return WriteResult{}, err
	}
	items = slices.DeleteFunc(items, func(item microsoftTrailerItem) bool {
		return slices.Contains(args.Positions, item.Keep)
	})
	return c.previewMicrosoftWrite(tool, appID, "Remove trailers", base, microsoftEdits{SetTrailers: true, Trailers: items}, nil, len(args.Positions) == 1)
}

// --- CLI front-end ---

var (
	microsoftTrailersArgs        MicrosoftTrailersArgs
	microsoftTrailersFormat      string
	microsoftUploadTrailerArgs   MicrosoftUploadTrailerArgs
	microsoftReorderTrailersArgs MicrosoftReorderTrailersArgs
	microsoftDeleteTrailersArgs  MicrosoftDeleteTrailersArgs
)

var microsoftTrailersCmd = &cobra.Command{
	Use:         "trailers",
	Short:       "List the published trailers with their titles and thumbnails",
	Annotations: mcpTool("trailers"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftRead(cmd, microsoftTrailersArgs, microsoftTrailersFormat, runMicrosoftTrailers)
	},
}

var microsoftUploadTrailerCmd = &cobra.Command{
	Use:   "upload",
	Short: "Add or replace a trailer (previews first; --confirm to apply)",
	Example: `  rollout microsoft trailers upload --app 9NBLGGH4R315 --video trailer.mp4 \
    --thumbnail thumb.png --title "Contoso in a minute" --locale en-us --locale de-de`,
	Annotations: mcpTool("upload_trailer"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftUploadTrailerArgs, runMicrosoftUploadTrailer)
	},
}

var microsoftReorderTrailersCmd = &cobra.Command{
	Use:         "reorder",
	Short:       "Change the order of the trailers (previews first; --confirm to apply)",
	Annotations: mcpTool("reorder_trailers"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftReorderTrailersArgs, runMicrosoftReorderTrailers)
	},
}

var microsoftDeleteTrailersCmd = &cobra.Command{
	Use:         "delete",
	Short:       "Remove trailers by position (previews first; --confirm to apply)",
	Annotations: mcpTool("delete_trailers"),
	Args:        cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runMicrosoftWrite(cmd, microsoftDeleteTrailersArgs, runMicrosoftDeleteTrailers)
	},
}

func init() {
	addMicrosoftAppFlag(microsoftTrailersCmd, &microsoftTrailersArgs.AppID)
	addFormatFlag(microsoftTrailersCmd, &microsoftTrailersFormat)

	up := &microsoftUploadTrailerArgs
	addMicrosoftAppFlag(microsoftUploadTrailerCmd, &up.AppID)
	f := microsoftUploadTrailerCmd.Flags()
	f.StringVar(&up.Video, "video", "", "MP4 or MOV file, 1920x1080 and at most 2 GB")
	f.StringVar(&up.Thumbnail, "thumbnail", "", "1920x1080 PNG file")
	f.StringVar(&up.Title, "title", "", "trailer title (at most 255 characters)")
	f.StringSliceVar(&up.Locales, "locale", nil, "a listing locale that shows the trailer; repeat for several")
	f.IntVar(&up.Replace, "replace", 0, "position of the trailer to replace")
	addConfirmFlag(microsoftUploadTrailerCmd, &up.Confirm)

	re := &microsoftReorderTrailersArgs
	addMicrosoftAppFlag(microsoftReorderTrailersCmd, &re.AppID)
	microsoftReorderTrailersCmd.Flags().IntSliceVar(&re.Order, "order", nil, "every current position, in the new order")
	addConfirmFlag(microsoftReorderTrailersCmd, &re.Confirm)

	del := &microsoftDeleteTrailersArgs
	addMicrosoftAppFlag(microsoftDeleteTrailersCmd, &del.AppID)
	microsoftDeleteTrailersCmd.Flags().IntSliceVar(&del.Positions, "position", nil, "positions to remove, counted from 1")
	addConfirmFlag(microsoftDeleteTrailersCmd, &del.Confirm)

	microsoftTrailersCmd.AddCommand(microsoftUploadTrailerCmd, microsoftReorderTrailersCmd, microsoftDeleteTrailersCmd)
}
