package main

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// defaultMicrosoftBaseURL serves the Microsoft Store submission API. It is also
// the resource an access token has to be issued for.
const defaultMicrosoftBaseURL = "https://manage.devcenter.microsoft.com"

// microsoftConfigTable is the TOML table MicrosoftConfig occupies.
const microsoftConfigTable = "microsoft"

// The environment variables that carry the credential. They are named in error
// messages and by the sign-in, so each is spelled once.
const (
	microsoftTenantEnv = "MICROSOFT_TENANT_ID"
	microsoftClientEnv = "MICROSOFT_CLIENT_ID"
	microsoftSecretEnv = "MICROSOFT_CLIENT_SECRET"
)

var (
	guidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
	// tenantDomainPattern is a verified domain such as contoso.onmicrosoft.com.
	// It needs a dot, which also refuses `common` and `organizations`: an
	// application signs in to one specific tenant.
	tenantDomainPattern = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
)

// MicrosoftConfig holds everything needed to talk to Partner Center: a
// Microsoft Entra application, identified by tenant and client ID, and its
// secret.
type MicrosoftConfig struct {
	// TenantID is the Entra directory associated with the Partner Center
	// account.
	TenantID string `toml:"tenant_id"`
	// ClientID is the Entra application added to that account.
	ClientID string `toml:"client_id"`
	// BaseURL overrides the submission API endpoint. A loopback value puts the
	// config in test mode.
	BaseURL string `toml:"api_base_url"`
	// SecretInFile catches a client secret pasted into the TOML file. It is
	// never used: a secret in a config file is a secret that gets committed, so
	// its presence is reported instead of quietly honored.
	SecretInFile any `toml:"client_secret"`

	// clientSecret is resolved from the environment or the sign-in store.
	clientSecret string
	// secretSource says where clientSecret came from, or why there is none.
	secretSource string
	// secretErr is why a saved secret could not be used.
	secretErr error
	// sourcePath is the config file the values came from, empty when none was
	// found.
	sourcePath string
}

// loadMicrosoftConfig reads the `[microsoft]` table (if there is a config file)
// and overlays MICROSOFT_* on top.
func loadMicrosoftConfig(path string) (*MicrosoftConfig, error) {
	var file struct {
		Microsoft MicrosoftConfig `toml:"microsoft"`
	}
	resolved, err := decodeConfigFile(path, &file)
	if err != nil {
		return nil, err
	}
	cfg := file.Microsoft
	cfg.sourcePath = resolved
	cfg.finalize()
	return &cfg, nil
}

func (c *MicrosoftConfig) finalize() {
	overlayEnv(map[string]*string{
		microsoftTenantEnv:       &c.TenantID,
		microsoftClientEnv:       &c.ClientID,
		"MICROSOFT_API_BASE_URL": &c.BaseURL,
	})
	c.TenantID = strings.TrimSpace(c.TenantID)
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.BaseURL = normalizeBaseURL(c.BaseURL, defaultMicrosoftBaseURL)
	c.resolveSecret()
}

// resolveSecret picks the client secret: the environment first, then the one
// `rollout login microsoft` saved.
func (c *MicrosoftConfig) resolveSecret() {
	if v := strings.TrimSpace(os.Getenv(microsoftSecretEnv)); v != "" {
		c.clientSecret, c.secretSource = v, "set through "+microsoftSecretEnv
		return
	}
	c.secretSource = "(not set)"
	saved, err := readMicrosoftSecret()
	switch {
	case err != nil:
		c.secretErr = err
		c.secretSource = fmt.Sprintf("unreadable — %v", err)
	case saved == nil:
	case c.ClientID != "" && !strings.EqualFold(saved.ClientID, c.ClientID):
		// Entra would answer "invalid client secret", which sends the user to
		// rotate a key that is fine.
		c.secretErr = fmt.Errorf("the saved client secret belongs to application %s, but %s is configured — run `rollout login microsoft` to sign in with that application, or set %s", saved.ClientID, c.ClientID, microsoftSecretEnv)
		c.secretSource = "saved for application " + saved.ClientID + ", not the configured one"
	default:
		c.clientSecret = saved.ClientSecret
		c.secretSource = "saved " + humanizeAge(time.Since(saved.UpdatedAt)) + " via rollout login microsoft"
	}
}

// validate reports whether the config can be used for real API calls. Every
// failure here is a configuration problem, found without the network.
func (c *MicrosoftConfig) validate() error {
	if c.SecretInFile != nil {
		file := "the config file"
		if c.sourcePath != "" {
			file = fmt.Sprintf("%q", c.sourcePath)
		}
		return fmt.Errorf("[microsoft].client_secret is set in %s, where secrets are not read — delete it there and run `rollout login microsoft`, or set %s", file, microsoftSecretEnv)
	}
	if c.isTest() {
		return nil
	}
	// Every request carries a live access token.
	if u, err := url.Parse(c.BaseURL); err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("the Microsoft Store API address must start with https:// — correct or remove MICROSOFT_API_BASE_URL / [microsoft].api_base_url")
	}
	if c.TenantID == "" && c.ClientID == "" && c.clientSecret == "" && c.secretErr == nil {
		return fmt.Errorf("no Microsoft Store credentials — run `rollout login microsoft`, or set %s, %s and %s", microsoftTenantEnv, microsoftClientEnv, microsoftSecretEnv)
	}
	if c.TenantID == "" {
		return fmt.Errorf("no tenant ID — copy it from Partner Center → Account settings → Users → your Entra application, then set %s or run `rollout login microsoft`", microsoftTenantEnv)
	}
	if err := validateMicrosoftTenantID(c.TenantID); err != nil {
		return err
	}
	if c.ClientID == "" {
		return fmt.Errorf("no client ID — copy it from Partner Center → Account settings → Users → your Entra application, then set %s or run `rollout login microsoft`", microsoftClientEnv)
	}
	if err := validateMicrosoftClientID(c.ClientID); err != nil {
		return err
	}
	if c.secretErr != nil {
		return c.secretErr
	}
	if c.clientSecret == "" {
		return fmt.Errorf("no client secret — set %s, or run `rollout login microsoft` to save one", microsoftSecretEnv)
	}
	return nil
}

// Neither check repeats the value it refuses: a key pasted into the wrong field
// is exactly what lands here.
func validateMicrosoftTenantID(id string) error {
	if guidPattern.MatchString(id) || tenantDomainPattern.MatchString(id) {
		return nil
	}
	return errors.New("the tenant ID is neither a GUID nor a domain such as contoso.onmicrosoft.com — copy it from Partner Center → Account settings → Users → your Entra application")
}

func validateMicrosoftClientID(id string) error {
	if guidPattern.MatchString(id) {
		return nil
	}
	return errors.New("the client ID is not a GUID — copy it from Partner Center → Account settings → Users → your Entra application, and check that it was not swapped with the key")
}

// isTest reports whether the API endpoint is local, in which case there is
// nothing to authenticate to.
func (c *MicrosoftConfig) isTest() bool { return isLoopbackURL(c.BaseURL) }

// microsoftConfigured reports whether this configuration has started setting up
// the Microsoft Store, so a plain `rollout doctor` leaves it out for everyone
// else. A saved secret alone does not count: every --config profile shares the
// store, so it may belong to another one.
func microsoftConfigured() bool {
	cfg, err := loadMicrosoftConfig(configPath)
	if err != nil {
		return true // an unreadable config file is a finding, not a reason to skip
	}
	return cfg.TenantID != "" || cfg.ClientID != "" || cfg.SecretInFile != nil ||
		strings.TrimSpace(os.Getenv(microsoftSecretEnv)) != ""
}

// microsoftSettings is the credential summary `doctor` and `config show` share.
// The secret is described by where it came from, never by any part of its value.
func microsoftSettings(cfg *MicrosoftConfig) [][2]string {
	showID := func(id string, validate func(string) error) string {
		if id != "" && validate(id) != nil {
			return "(invalid — hidden in case it is a secret)"
		}
		return orNone(id)
	}
	var location string
	if path, err := tokenStorePath(microsoftPlatformName); err != nil {
		location = fmt.Sprintf("unavailable — %v", err)
	} else if err := requireWritableStore(microsoftPlatformName); err != nil {
		location = fmt.Sprintf("%s (NOT WRITABLE: %v)", path, err)
	} else {
		location = path
	}
	return [][2]string{
		{"tenant id:          ", showID(cfg.TenantID, validateMicrosoftTenantID)},
		{"client id:          ", showID(cfg.ClientID, validateMicrosoftClientID)},
		{"client secret:      ", cfg.secretSource},
		{"secret store:       ", location},
		{"api base url:       ", cfg.BaseURL},
	}
}

func printMicrosoftSettings(out io.Writer, cfg *MicrosoftConfig) {
	s := newStyles(out)
	for _, set := range microsoftSettings(cfg) {
		fmt.Fprintf(out, "%s %s\n", s.label(set[0]), s.value(set[1]))
	}
}

// microsoftShowConfig is the Platform.ShowConfig hook.
func microsoftShowConfig(out io.Writer) error {
	cfg, err := loadMicrosoftConfig(configPath)
	if err != nil {
		return err
	}
	printMicrosoftSettings(out, cfg)
	if cfg.SecretInFile != nil {
		fmt.Fprintln(out, newStyles(out).warning(cfg.validate().Error()))
	}
	return nil
}
