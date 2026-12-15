package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

type SetPurchaseOptionStateArgs struct {
	PackageName      string `json:"package_name,omitempty" jsonschema:"Android package name, defaults to the configured app"`
	ProductID        string `json:"product_id,omitempty" jsonschema:"required for preview: one-time product ID"`
	PurchaseOptionID string `json:"purchase_option_id,omitempty" jsonschema:"required for preview: buy or rent option ID"`
	State            string `json:"state,omitempty" jsonschema:"required for preview: active or inactive"`
	Confirm          string `json:"confirm,omitempty" jsonschema:"single-use token, deactivation requires two confirmations"`
}

type purchaseOptionStateIntent struct {
	ProductID, PurchaseOptionID, State string
	Digest                             [sha256.Size]byte
}

type purchaseOptionSnapshot struct {
	Kind, State string
	Legacy      bool
	Offers      []ProductOffer
	Digest      [sha256.Size]byte
}

func (i purchaseOptionStateIntent) target(pkg string) ProductOffersArgs {
	return ProductOffersArgs{PackageName: pkg, ProductID: i.ProductID, PurchaseOptionID: i.PurchaseOptionID, IncludeRaw: true}
}

func optionKindAndLegacy(opt map[string]any) (string, bool, error) {
	if buy, ok := opt["buyOption"].(map[string]any); ok {
		if v, ok := buy["legacyCompatible"]; ok {
			legacy, ok := v.(bool)
			if !ok {
				return "", false, fmt.Errorf("invalid legacyCompatible flag — check Play Console")
			}
			return "buy", legacy, nil
		}
		return "buy", false, nil
	}
	if _, ok := opt["rentOption"].(map[string]any); ok {
		return "rent", false, nil
	}
	return "", false, fmt.Errorf("invalid purchase option type — check Play Console")
}

func (i purchaseOptionStateIntent) snapshot(ctx context.Context, c *Client, pkg string) (purchaseOptionSnapshot, error) {
	var s purchaseOptionSnapshot
	target, err := i.target(pkg).resolve(c)
	if err != nil {
		return s, err
	}
	product, err := runGetProduct(ctx, c, GetProductArgs{PackageName: pkg, ProductID: i.ProductID, IncludeRaw: true})
	if err != nil {
		return s, err
	}
	opt, version, err := selectedPurchaseOption(product.Raw, pkg, i.ProductID, i.PurchaseOptionID)
	if err != nil {
		return s, err
	}
	s.Kind, s.Legacy, err = optionKindAndLegacy(opt)
	if err != nil {
		return s, err
	}
	s.State, _ = opt["state"].(string)
	switch s.State {
	case "DRAFT", "INACTIVE", "INACTIVE_PUBLISHED":
		if i.State != stateActive {
			return s, fmt.Errorf("only activation is possible from %s — check rollout play product get", s.State)
		}
	case "ACTIVE":
		if i.State != stateInactive {
			return s, fmt.Errorf("purchase option is already ACTIVE — nothing to do")
		}
	default:
		return s, fmt.Errorf("unsupported purchase option state %q — check Play Console", s.State)
	}
	if err := s.loadInventory(ctx, c, target, opt, version); err != nil {
		return s, err
	}
	for _, o := range s.Offers {
		if o.Kind == "pre_order" && o.State == "ACTIVE" && i.State == stateInactive {
			return s, fmt.Errorf("active pre-order %s blocks deactivation — review product offer cancel separately only if you intend to cancel pending orders", o.OfferID)
		}
		validState := o.State == "DRAFT" || o.State == "ACTIVE" || (o.Kind == "pre_order" && o.State == "CANCELLED") || (o.Kind != "pre_order" && o.State == "INACTIVE")
		if o.Kind == "unknown" || !validState {
			return s, fmt.Errorf("cannot determine impact on %s offer %s in state %q — check Play Console", o.Kind, o.OfferID, o.State)
		}
	}
	return s, nil
}

// Pin the full option, regions version and every dependent offer. Unrelated
// product listings and sibling option changes cannot affect this operation.
func (s *purchaseOptionSnapshot) loadInventory(ctx context.Context, c *Client, target ProductOffersArgs, opt map[string]any, version any) error {
	target.IncludeRaw = true
	list, err := c.readOfferPages(ctx, productOfferPageArgs{ProductOffersArgs: target, inventory: true}, false)
	if err != nil {
		return err
	}
	if list.Truncated {
		return fmt.Errorf("incomplete offer inventory — check the full list in Play Console")
	}
	s.Offers = list.Offers
	// A different page order alone does not change the impact of the write.
	sort.Slice(s.Offers, func(a, b int) bool { return s.Offers[a].OfferID < s.Offers[b].OfferID })
	offers := make([]any, len(s.Offers))
	for n, o := range s.Offers {
		offers[n], _ = decodeRow(o.Raw)
	}
	data, err := json.Marshal([]any{opt, version, offers})
	if err != nil {
		return err
	}
	s.Digest = sha256.Sum256(data)
	return nil
}

func (s purchaseOptionSnapshot) preview(path, state string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s purchase option %s\nState: %s → %s.\n", verbFor(state), s.Kind, path, s.State, apiStateFor(state))
	if state == stateActive && s.State == "DRAFT" && s.Kind == "buy" &&
		!slices.ContainsFunc(s.Offers, func(o ProductOffer) bool { return o.Kind == "pre_order" }) {
		b.WriteString("Warning: activating without a pre-order permanently prevents adding one to this option, even after deactivation. Configure the pre-order first if you plan to offer one. Otherwise, a future pre-order requires a new one-time product and purchase option.\n")
	}
	if s.State == "INACTIVE_PUBLISHED" {
		b.WriteString("This migrated option is still exposed by Play Billing for backwards compatibility, but cannot currently be purchased. Reactivation makes it purchasable again where available.\n")
	}
	if s.Kind == "buy" {
		fmt.Fprintf(&b, "Legacy billing compatibility (legacyCompatible): %t. ", s.Legacy)
		if s.Legacy {
			b.WriteString("This also affects purchases through older billing clients. ")
		}
	}
	if state == stateActive {
		b.WriteString("Enable new purchases subject to regional availability. Only active offers meeting schedule and eligibility conditions can be used.")
	} else {
		b.WriteString("Stop new purchases through this option and its offers. Existing purchases remain unchanged. Two confirmations required.")
	}
	fmt.Fprintf(&b, "\nAffected offers (%d), no separate offer changes requested:", len(s.Offers))
	for _, o := range s.Offers {
		fmt.Fprintf(&b, "\n%s: %s %s", o.OfferID, o.Kind, o.State)
	}
	return b.String()
}

func runSetPurchaseOptionState(ctx context.Context, c *Client, args SetPurchaseOptionStateArgs) (WriteResult, error) {
	const tool = "set_purchase_option_state"
	if args.Confirm != "" {
		return applyConfirmed(ctx, c, tool, args.Confirm)
	}
	pkg, err := c.resolvePackage(args.PackageName)
	if err != nil {
		return WriteResult{}, err
	}
	state, err := normalizeSubscriptionState(args.State)
	if err != nil {
		return WriteResult{}, err
	}
	i := purchaseOptionStateIntent{ProductID: args.ProductID, PurchaseOptionID: args.PurchaseOptionID, State: state}
	snap, err := i.snapshot(ctx, c, pkg)
	path := i.target(pkg).optionPath()
	if err != nil {
		return WriteResult{}, toolError(tool, fmt.Errorf("preview %s: %w", path, err))
	}
	i.Digest = snap.Digest
	return previewPlayWrite(stagePlayWriteRequest{Tool: tool, PackageName: pkg, Dispatch: dispatchPurchaseOptionState, Summary: snap.preview(path, state), RequiresDouble: state == stateInactive, Payload: i})
}

func (c *Client) applyPurchaseOptionState(ctx context.Context, p *PendingMutation) (*applyOutcome, error) {
	var i purchaseOptionStateIntent
	if err := json.Unmarshal(p.Payload, &i); err != nil {
		return nil, fmt.Errorf("decode purchase option state: %w", err)
	}
	if p.Tool != "set_purchase_option_state" || !(i.State == stateActive || i.State == stateInactive && p.DoubleConfirmed) {
		return nil, fmt.Errorf("invalid purchase option confirmation — run a fresh preview")
	}
	lock, err := acquirePriceLock(ctx, "product", p.PackageName, i.ProductID)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	path := i.target(p.PackageName).optionPath()
	snap, err := i.snapshot(ctx, c, p.PackageName)
	if err != nil {
		return nil, fmt.Errorf("recheck %s — run a fresh preview: %w", path, err)
	}
	if snap.Digest != i.Digest {
		return nil, fmt.Errorf("purchase option or affected offers changed for %s — run a fresh preview", path)
	}
	action := verbPathFor(i.State) + "PurchaseOptionRequest"
	identity := map[string]string{"packageName": p.PackageName, "productId": i.ProductID, "purchaseOptionId": i.PurchaseOptionID}
	body := map[string]any{"requests": []map[string]any{{action: identity}}}
	endpoint := fmt.Sprintf("applications/%s/oneTimeProducts/%s/purchaseOptions:batchUpdateStates", p.PackageName, i.ProductID)
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	data, err := c.fetch(ctx, c.cfg.BaseURL+"/"+publisherAPIPath+"/"+endpoint, http.MethodPost, nil, body, fetchOptions{client: &client, accept: "application/json", policy: retryNever, requireOK: true})
	if err != nil {
		return nil, fmt.Errorf("%s %s — verify outcome and permissions in Play Console before retrying: %w", verbPathFor(i.State), path, err)
	}
	want := apiStateFor(i.State)
	if !i.confirmed(data, p.PackageName, snap) {
		return nil, fmt.Errorf("response did not confirm %s for %s — check Play Console before retrying", want, path)
	}
	return &applyOutcome{Detail: fmt.Sprintf("Play returned %s for %s. Changes can take a few hours to propagate.", want, path)}, nil
}

func (i purchaseOptionStateIntent) confirmed(data []byte, pkg string, s purchaseOptionSnapshot) bool {
	var envelope map[string]json.RawMessage
	var products []json.RawMessage
	if json.Unmarshal(data, &envelope) != nil || len(envelope) != 1 || json.Unmarshal(envelope["oneTimeProducts"], &products) != nil || len(products) != 1 {
		return false
	}
	opt, _, err := selectedPurchaseOption(products[0], pkg, i.ProductID, i.PurchaseOptionID)
	if err != nil || opt["state"] != apiStateFor(i.State) {
		return false
	}
	kind, legacy, err := optionKindAndLegacy(opt)
	return err == nil && kind == s.Kind && legacy == s.Legacy
}

var purchaseOptionCmd = &cobra.Command{Use: "purchase-option", Short: "Manage one-time product purchase options"}

func init() {
	var args SetPurchaseOptionStateArgs
	cmd := &cobra.Command{
		Use: "set-state", Short: "Activate or deactivate one buy or rent option",
		Args: cobra.NoArgs, Annotations: mcpTool("set_purchase_option_state"),
		RunE: func(cmd *cobra.Command, _ []string) error { return runPlayWrite(cmd, args, runSetPurchaseOptionState) },
	}
	addPackageFlag(cmd, &args.PackageName)
	cmd.Flags().StringVar(&args.ProductID, "id", "", "one-time product ID")
	cmd.Flags().StringVar(&args.PurchaseOptionID, "purchase-option", "", "buy or rent option ID")
	cmd.Flags().StringVar(&args.State, "state", "", "active or inactive")
	addConfirmFlag(cmd, &args.Confirm)
	purchaseOptionCmd.AddCommand(cmd)
	productCmd.AddCommand(purchaseOptionCmd)
}
