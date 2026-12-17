package main

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

// microsoftSetSellerIDCmd persists seller_id, which only the API for MSI and
// EXE apps asks for.
var microsoftSetSellerIDCmd = &cobra.Command{
	Use:   "set-seller-id <seller-id>",
	Short: "Persist the Partner Center seller ID, which MSI and EXE apps need",
	Long:  "Write [microsoft].seller_id to the rollout config file. It is the number shown as\nSeller ID in Partner Center under Account settings → Legal info, and is needed\nonly by the `rollout microsoft exe` commands. MICROSOFT_SELLER_ID overrides the\nfile value.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id := strings.TrimSpace(args[0])
		if err := validateMicrosoftSellerID(id); err != nil {
			return err
		}
		path, err := writableConfigPath(configPath)
		if err != nil {
			return err
		}
		if err := upsertConfigKey(path, microsoftConfigTable, "seller_id", id); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		s := newStyles(out)
		fmt.Fprintf(out, "%s seller ID set to %s in %s\n", s.markOK(), s.accent(id), s.muted(path))
		return nil
	},
}
