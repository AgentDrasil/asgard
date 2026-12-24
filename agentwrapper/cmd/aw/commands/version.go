package commands

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/AgentDrasil/asgard/pkg/version"
)

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the aw build version",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), version.Get())
		return err
	},
}
