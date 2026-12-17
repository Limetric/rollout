package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	urlPartnerCenter        = "https://partner.microsoft.com/dashboard"
	urlMicrosoftStorePrereq = "https://learn.microsoft.com/en-us/windows/uwp/monetize/create-and-manage-submissions-using-windows-store-services#prerequisites"
)

var (
	microsoftLoginTenant      string
	microsoftLoginClient      string
	microsoftLoginSecretStdin bool
	microsoftLoginNoInput     bool
)

// There is deliberately no --client-secret flag: a secret on the command line
// ends up in the shell history and the process list.
var microsoftLoginCmd = &cobra.Command{
	Use:   "microsoft",
	Short: "Sign in to the Microsoft Store and save credentials",
	Long: "Set up access to Partner Center with a Microsoft Entra application.\n\n" +
		"The application has to be added to your Partner Center account with the\n" +
		"Manager role first. Its tenant ID, client ID and key are shown under\n" +
		"Account settings → Users → Microsoft Entra applications.\n\n" +
		"  rollout login microsoft\n" +
		"      Ask for the three values, then check them.\n\n" +
		"  rollout login microsoft --tenant-id … --client-id … --client-secret-stdin\n" +
		"      Read the client secret from standard input, for scripts.\n\n" +
		"The IDs are written to the config file and the secret to the token store.\n" +
		"Nothing is saved when Microsoft rejects the credentials. CI needs no sign-in:\n" +
		"set " + microsoftTenantEnv + ", " + microsoftClientEnv + " and " + microsoftSecretEnv + ".",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		out := cmd.OutOrStdout()
		cfg, err := loadMicrosoftLoginConfig(configPath)
		if err != nil {
			return err
		}
		if microsoftLoginTenant != "" {
			cfg.TenantID = strings.TrimSpace(microsoftLoginTenant)
		}
		if microsoftLoginClient != "" {
			cfg.ClientID = strings.TrimSpace(microsoftLoginClient)
			// The saved secret may belong to this application after all.
			cfg.clientSecret, cfg.secretErr = "", nil
			cfg.resolveSecret()
		}
		switch {
		case microsoftLoginSecretStdin:
			if err := readMicrosoftSecretFrom(cmd.InOrStdin(), cfg); err != nil {
				return err
			}
		case !microsoftLoginNoInput && term.IsTerminal(int(os.Stdin.Fd())):
			p := newTTYPrompter(cmd.InOrStdin(), out, int(os.Stdin.Fd()))
			if err := promptMicrosoftCredentials(out, p, cfg); err != nil {
				return err
			}
		}
		target, err := writableConfigPath(configPath)
		if err != nil {
			return err
		}
		return runMicrosoftLogin(cmd.Context(), out, cfg, target)
	},
}

// loadMicrosoftLoginConfig tolerates a --config path that does not exist yet:
// the sign-in is what creates it.
func loadMicrosoftLoginConfig(path string) (*MicrosoftConfig, error) {
	if path != "" {
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			cfg := &MicrosoftConfig{}
			cfg.finalize()
			return cfg, nil
		}
	}
	return loadMicrosoftConfig(path)
}

func readMicrosoftSecretFrom(in io.Reader, cfg *MicrosoftConfig) error {
	line, err := readLine(in)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read the client secret from standard input: %w", err)
	}
	secret := strings.TrimSpace(line)
	if secret == "" {
		return errors.New("no client secret on standard input — pipe the key's value into `rollout login microsoft --client-secret-stdin`")
	}
	cfg.clientSecret, cfg.secretErr = secret, nil
	return nil
}

// promptMicrosoftCredentials asks for the three values, offering what is
// already configured as the default.
func promptMicrosoftCredentials(out io.Writer, p prompter, cfg *MicrosoftConfig) error {
	s := newStyles(out)
	fmt.Fprintln(out, s.header("=== Microsoft Store sign-in ==="))
	fmt.Fprintln(out, s.muted("rollout signs in to Partner Center as a Microsoft Entra application."))
	fmt.Fprintf(out, "\n%s %s\n   %s\n", s.bullet(1), s.header("Associate an Entra tenant with your account and add an application with the Manager role."), s.arrow(urlMicrosoftStorePrereq))
	fmt.Fprintf(out, "%s %s\n   %s\n\n", s.bullet(2), s.header("Under Account settings → Users, open the application, copy its tenant ID and client ID, and add a key."), s.arrow(urlPartnerCenter))

	tenant, err := promptUntilValid(out, p, "Tenant ID", cfg.TenantID, validateMicrosoftTenantID)
	if err != nil {
		return err
	}
	client, err := promptUntilValid(out, p, "Client ID", cfg.ClientID, validateMicrosoftClientID)
	if err != nil {
		return err
	}
	if !strings.EqualFold(client, cfg.ClientID) {
		cfg.ClientID = client
		cfg.clientSecret, cfg.secretErr = "", nil
		cfg.resolveSecret()
	}
	cfg.TenantID = tenant

	prompt := "   Key (client secret): "
	if cfg.clientSecret != "" {
		prompt = "   Key (client secret, Enter to keep the current one): "
	}
	for {
		secret, err := p.secret(s.prompt(prompt))
		if err != nil {
			return err
		}
		if secret != "" {
			cfg.clientSecret, cfg.secretErr = secret, nil
		}
		if cfg.clientSecret != "" {
			return nil
		}
		fmt.Fprintf(out, "   %s\n", s.failure("A key is needed."))
	}
}

func promptUntilValid(out io.Writer, p prompter, label, current string, validate func(string) error) (string, error) {
	s := newStyles(out)
	if current != "" && validate(current) != nil {
		current = ""
	}
	prompt := "   " + label + ": "
	if current != "" {
		prompt = fmt.Sprintf("   %s [%s]: ", label, current)
	}
	for {
		value, err := p.line(s.prompt(prompt))
		if err != nil {
			return "", err
		}
		if value == "" {
			value = current
		}
		if err := validate(value); err != nil {
			fmt.Fprintf(out, "   %s\n", s.failure(err.Error()))
			continue
		}
		return value, nil
	}
}

// runMicrosoftLogin signs in, saves the credential, then checks access.
//
// The order matters. Entra's verdict comes first, so credentials it rejects
// never replace ones that work. Partner Center's comes after the save: a
// missing role is fixed there, not by entering the same values again.
func runMicrosoftLogin(ctx context.Context, out io.Writer, cfg *MicrosoftConfig, target string) error {
	client, err := newMicrosoftClientFor(ctx, cfg)
	if err != nil {
		return err
	}
	if _, err := client.tokens.Token(); err != nil {
		return fmt.Errorf("nothing was saved: %w", err)
	}
	if err := saveMicrosoftCredentials(target, cfg); err != nil {
		return err
	}
	s := newStyles(out)
	fmt.Fprintf(out, "%s Signed in. IDs written to %s, client secret to the token store\n", s.markOK(), s.accent(target))
	warnMicrosoftEnvOverrides(cfg)

	res, err := runMicrosoftDoctorLive(ctx, out, client)
	if err != nil {
		return fmt.Errorf("the credentials were saved, but the live check did not pass (run `rollout doctor microsoft` to repeat it): %w", err)
	}
	if res == liveOK {
		fmt.Fprintf(out, "\n%s — try `rollout microsoft apps`.\n", s.success("READY"))
	}
	return nil
}

// saveMicrosoftCredentials writes the IDs and the secret together or not at
// all: one half without the other is a broken sign-in in place of a working
// one.
func saveMicrosoftCredentials(path string, cfg *MicrosoftConfig) (err error) {
	if err := requireWritableStore(microsoftPlatformName); err != nil {
		return fmt.Errorf("the credentials work, but the client secret cannot be saved: %w — make that path writable, or set %s to a writable directory", err, tokenStoreEnv)
	}
	restore, err := snapshotFile(path)
	if err != nil {
		return fmt.Errorf("read config %q: %w", path, err)
	}
	defer func() {
		if err == nil {
			return
		}
		if rerr := restore(); rerr != nil {
			err = fmt.Errorf("%w (and %q could not be rolled back: %v)", err, path, rerr)
		}
	}()
	if err := upsertConfigKey(path, microsoftConfigTable, "tenant_id", cfg.TenantID); err != nil {
		return err
	}
	if err := upsertConfigKey(path, microsoftConfigTable, "client_id", cfg.ClientID); err != nil {
		return err
	}
	return writeMicrosoftSecret(microsoftSecret{
		ClientSecret: cfg.clientSecret,
		ClientID:     cfg.ClientID,
		UpdatedAt:    time.Now().UTC(),
	})
}

// warnMicrosoftEnvOverrides names the variables that will keep winning over
// what was just saved. Values are not printed; one of them is the secret.
func warnMicrosoftEnvOverrides(cfg *MicrosoftConfig) {
	for _, v := range []struct{ env, saved string }{
		{microsoftTenantEnv, cfg.TenantID},
		{microsoftClientEnv, cfg.ClientID},
		{microsoftSecretEnv, cfg.clientSecret},
	} {
		if set := strings.TrimSpace(os.Getenv(v.env)); set != "" && set != v.saved {
			warnOnce("%s is set to a different value and overrides the sign-in that was just saved — unset it to use the saved one.", v.env)
		}
	}
}

func init() {
	microsoftLoginCmd.Flags().StringVar(&microsoftLoginTenant, "tenant-id", "", "Microsoft Entra tenant ID")
	microsoftLoginCmd.Flags().StringVar(&microsoftLoginClient, "client-id", "", "client ID of the Entra application")
	microsoftLoginCmd.Flags().BoolVar(&microsoftLoginSecretStdin, "client-secret-stdin", false, "read the client secret from standard input")
	microsoftLoginCmd.Flags().BoolVar(&microsoftLoginNoInput, "no-input", false, "never prompt; fail if credentials are missing (for scripts/CI)")
}
