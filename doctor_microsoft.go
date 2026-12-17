package main

import (
	"context"
	"fmt"
	"io"
	"net/url"
)

// microsoftDoctor is the Platform.Doctor hook: it prints the resolved
// credential, then (unless offline) signs in and calls Partner Center.
func microsoftDoctor(ctx context.Context, out io.Writer, offline bool) (liveResult, error) {
	cfg, err := loadMicrosoftConfig(configPath)
	if err != nil {
		return liveUnconfigured, err
	}
	printMicrosoftSettings(out, cfg)
	client, err := newMicrosoftClientFor(ctx, cfg)
	if err != nil {
		return liveUnconfigured, err
	}
	if offline {
		return liveOffline, nil
	}
	fmt.Fprintln(out)
	return runMicrosoftDoctorLive(ctx, out, client)
}

// runMicrosoftDoctorLive checks the two halves of the setup separately, because
// they fail separately and are fixed in different places: Entra has to accept
// the credential, and Partner Center has to grant the application access.
func runMicrosoftDoctorLive(ctx context.Context, out io.Writer, client *MicrosoftClient) (liveResult, error) {
	s := newStyles(out)
	const signIn = "entra sign-in:      "
	const access = "partner center:     "

	if _, err := client.tokens.Token(); err != nil {
		return reportProbe(out, signIn, err), err
	}
	fmt.Fprintf(out, "%s %s access token issued\n", s.label(signIn), s.markOK())

	page, err := client.listApplications(ctx, url.Values{"top": {"1"}})
	if isMicrosoftNotFound(err) {
		// Documented as "no apps were found", which proves the application got
		// in without showing that it can see anything.
		fmt.Fprintf(out, "%s %s %s\n", s.label(access), s.markUnknown(), s.warning("no apps found — reserve an app name in Partner Center and complete its first submission there"))
		return liveUnverified, nil
	}
	if err != nil {
		return reportProbe(out, access, err), err
	}
	fmt.Fprintf(out, "%s %s %s registered\n", s.label(access), s.markOK(), s.accent(plural(max(page.TotalCount, len(page.Value)), "app")))
	return liveOK, nil
}
