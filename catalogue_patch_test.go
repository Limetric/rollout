package main

import (
	"strings"
	"testing"
)

func TestCataloguePatchOmittedClear(t *testing.T) {
	const partial = `{"packageName":"com.example.app","productId":"premium","regionsVersion":{"version":"2026/01"}}`
	const clearCountries = `{"restrictedPaymentCountries":{"regionCodes":[]}}`
	const clearTags = `{"offerTags":[]}`
	withoutCountries := strings.Replace(editableOneTimeProduct, `"restrictedPaymentCountries":{"regionCodes":["US","CA"]},`, "", 1)
	withoutTags := strings.Replace(editableOneTimeProduct, `"offerTags":[{"tag":"vip"},{"tag":"special"}],`, "", 1)
	for _, tc := range []struct {
		name, input, reply string
		success            bool
	}{
		{"countries missing", clearCountries, partial, false},
		{"tags missing", clearTags, partial, false},
		{"missing options", clearTags, strings.Replace(partial, `"packageName"`, `"listings":[{"languageCode":"en-US","title":"A","description":"B"}],"packageName"`, 1), false},
		{"empty partial restrictions", clearCountries, strings.Replace(partial, `"packageName"`, `"restrictedPaymentCountries":{},"packageName"`, 1), false},
		{"missing version", clearTags, strings.Replace(withoutTags, `"regionsVersion":{"version":"2026/01"},`, "", 1), false},
		{"missing locale", clearTags, strings.Replace(withoutTags, `{"languageCode":"fr-FR","title":"Achat","description":"Accès complet"}`, `{"languageCode":"it-IT","title":"A","description":"B"}`, 1), false},
		{"missing purchase option", clearTags, strings.Replace(withoutTags, "buy-now", "other", 1), false},
		{"full product without restrictions", clearCountries, withoutCountries, true},
		{"full product without tags", clearTags, withoutTags, true},
		{"clear not applied", clearTags, editableOneTimeProduct, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateState(t)
			api := oneTimeProductUpdateFake{patchBody: tc.reply}.server(t)
			c := newTestClient(t, api)
			token := stageOneTimeProductUpdate(t, c, oneTimeProductUpdateArgs(t, tc.input))
			res, err := runConfirm(t.Context(), c, token)
			if (err == nil) != tc.success || res.Applied != tc.success {
				t.Fatalf("confirmation %+v, error %v", res, err)
			}
			checkOneTimeProductUpdateAudit(t, c, token, tc.success)
			if seen := api.seen(); len(seen) != 3 || seen[2].Method != "PATCH" {
				t.Fatal(api.calls())
			}
		})
	}
	t.Run("subscription missing restrictions", func(t *testing.T) {
		isolateState(t)
		api := subscriptionUpdateFake{patchBody: `{"packageName":"com.example.app","productId":"premium","archived":false}`}.server(t)
		c := newTestClient(t, api)
		token := stageSubscriptionUpdate(t, c, subscriptionUpdateArgs(t, clearCountries))
		res, err := runConfirm(t.Context(), c, token)
		if err == nil || res.Applied {
			t.Fatalf("confirmation %+v, error %v", res, err)
		}
		checkSubscriptionUpdateAudit(t, c, token, false)
		if seen := api.seen(); len(seen) != 5 || seen[4].Method != "PATCH" {
			t.Fatal(api.calls())
		}
	})
}
