package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBasePlanReferences(t *testing.T) {
	const transition = `{"transitionTargetConfig":{"productId":"standard","basePlanId":"monthly"}}`
	const legacy = `{"autoRenewingBasePlanType":{"legacyCompatible":true,"legacyCompatibleSubscriptionOfferId":"trial"}}`
	const offer = `{"packageName":"com.example.app","productId":"premium","basePlanId":"monthly","offerId":"trial","state":"ACTIVE"}`
	parent := strings.Replace(pricedSubscription, `"IN"`, `"FR"`, 1)
	target := strings.Replace(parent, "premium", "standard", 1)
	for _, tc := range []struct {
		name, input, first, latest string
		invalid                    bool
	}{
		{"transition", transition, target, target, false},
		{"target price drift", transition, target, strings.Replace(target, "149", "199", 1), false},
		{"period mismatch", transition, strings.Replace(target, "P1M", "P3M", 1), "", true},
		{"missing market", transition, strings.Replace(target, "FR", "MX", 1), "", true},
		{"legacy offer", legacy, offer, offer, false},
		{"legacy drift", legacy, offer, strings.Replace(offer, "ACTIVE", "INACTIVE", 1), false},
		{"wrong offer", legacy, strings.Replace(offer, "trial", "other", 1), "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			var reads, writes atomic.Int32
			ref := strings.Replace(pricedSubscriptionPath, "premium", "standard", 1)
			if tc.input == legacy {
				ref = pricedSubscriptionPath + "/basePlans/monthly/offers/trial"
			}
			api := newFakePlayAPI(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.RequestURI == pricedSubscriptionPath:
					writeJSON(w, 200, parent)
				case r.Method == "GET" && r.RequestURI == ref:
					if reads.Add(1) == 1 {
						writeJSON(w, 200, tc.first)
					} else {
						writeJSON(w, 200, tc.latest)
					}
				case r.Method == "PATCH" && r.URL.Path == pricedSubscriptionPath:
					if tc.input == transition {
						for _, id := range []string{"premium", "standard"} {
							lock, err := playResourceLock("subscription", "com.example.app", id)
							if err != nil {
								t.Error(err)
								continue
							}
							defer lock.Close()
							if ok, err := lock.TryLock(); err != nil || ok {
								t.Errorf("%s unlocked during PATCH: acquired=%t err=%v", id, ok, err)
							}
						}
					}
					writes.Add(1)
					b, _ := io.ReadAll(r.Body)
					writeJSON(w, 200, string(b))
				default:
					t.Errorf("unexpected %s %s", r.Method, r.RequestURI)
					w.WriteHeader(400)
				}
			})
			c := newTestClient(t, api)
			args := planEditArgs(t, "monthly", tc.input)
			args.RegionsVersion = "2026/01"
			preview, err := runUpdateBasePlan(t.Context(), c, args)
			if tc.invalid {
				if err == nil || preview.ConfirmToken != "" || writes.Load() != 0 {
					t.Fatal(preview, err)
				}
				return
			}
			if err != nil || preview.ConfirmToken == "" || writes.Load() != 0 {
				t.Fatal(preview, err)
			}
			if tc.name == "transition" {
				lock, err := acquirePriceLock(t.Context(), "subscription", "com.example.app", "standard")
				if err != nil {
					t.Fatal(err)
				}
				before := len(api.calls())
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				_, err = runConfirm(ctx, c, preview.ConfirmToken)
				cancel()
				lock.Close()
				if !errors.Is(err, context.DeadlineExceeded) || len(api.calls()) != before {
					t.Fatalf("expected target lock wait before reread: %v, %v", err, api.calls())
				}
				preview, err = runUpdateBasePlan(t.Context(), c, args)
				if err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			res, err := runConfirm(ctx, c, preview.ConfirmToken)
			success := tc.first == tc.latest
			if success != (err == nil) || success != res.Applied || success != (writes.Load() == 1) {
				t.Fatalf("%v %v %v", res, err, api.calls())
			}
		})
	}
}

func TestBasePlanTransitionValidation(t *testing.T) {
	for _, id := range []string{"monthly", "yearly", "missing"} {
		isolateState(t)
		api := regionEditFake{parent: strings.Replace(pricedSubscription, `"IN"`, `"FR"`, 1)}.server(t)
		args := planEditArgs(t, "monthly", fmt.Sprintf(`{"transitionTargetConfig":{"productId":"premium","basePlanId":%q}}`, id))
		if res, err := runUpdateBasePlan(t.Context(), newTestClient(t, api), args); err == nil || res.ConfirmToken != "" {
			t.Fatal(res, err)
		}
	}
}
