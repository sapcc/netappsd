package main

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/sapcc/netappsd/cmd/master"
	"github.com/sapcc/netappsd/internal/pkg/utils"
)

var rootCmd = &cobra.Command{
	Use:   "netappsd",
	Short: "NetApp filer discovery and exporter initiator",
	Long: `
Netappsd discovers NetApp filers from netbox and manages a NetappCredential,
ConfigMap and poller Deployment for each of them.`,
}

func main() {
	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func init() {
	cobra.OnInitialize(initConfig)

	rootCmd.PersistentFlags().BoolP("debug", "d", false, "Enable debug logging")
	viper.BindPFlag("debug", rootCmd.PersistentFlags().Lookup("debug"))

	rootCmd.AddCommand(master.Cmd)

	logLvl := new(slog.LevelVar)
	addSource := false

	if viper.GetBool("debug") {
		logLvl.Set(slog.LevelDebug)
		addSource = true
	}

	handler := utils.NewHandler(logLvl, addSource)
	slog.SetDefault(slog.New(handler))
}

func initConfig() {
	viper.AutomaticEnv()
}
