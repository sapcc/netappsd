package master

import (
	"context"
	"log/slog"
	"net/http"
	"os"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/sapcc/go-bits/httpapi"
	"github.com/sapcc/go-bits/httpext"
	"github.com/sapcc/go-bits/must"
	"github.com/sapcc/netappsd/internal/netappsd"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var Cmd = &cobra.Command{
	Use:   "master",
	Short: "Netappsd master: discover filers from netbox",
	Run: func(cmd *cobra.Command, _ []string) {
		ctx := httpext.ContextWithSIGINT(context.Background(), 0)

		// set debug log level for slog
		l := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
			Level: slog.LevelDebug,
		}))
		slog.SetDefault(l)

		netappsdMaster := new(NetappsdMaster)
		netappsdMaster.NetAppSD = &netappsd.NetAppSD{
			NetboxHost:      viper.GetString("netbox_host"),
			NetboxToken:     viper.GetString("netbox_token"),
			Namespace:       viper.GetString("pod_namespace"),
			Region:          viper.GetString("region"),
			FilerTag:        viper.GetString("tag"),
			NetAppUsername:  viper.GetString("netapp_username"),
			PollerImage:     viper.GetString("poller_image"),
			PollerConfigMap: viper.GetString("poller_config_map"),
		}

		slog.Info("starting netappsd master")
		slog.Info("netappsd master config", "region", netappsdMaster.Region, "tag", netappsdMaster.FilerTag)

		if err := netappsdMaster.Run(ctx); err != nil {
			slog.Error(err.Error())
			os.Exit(1)
		}

		mux := http.NewServeMux()
		mux.Handle("/", httpapi.Compose(netappsdMaster))
		mux.Handle("/metrics", promhttp.Handler())
		must.Succeed(httpext.ListenAndServeContext(ctx, viper.GetString("listen_addr"), mux))
	},
}

func init() {
	Cmd.Flags().StringP("listen-addr", "l", ":8080", "The address to listen on")
	Cmd.Flags().StringP("netbox-host", "", "netbox.staging.cloud.sap", "The netbox host to query")
	Cmd.Flags().StringP("netbox-token", "", "", "The token to authenticate against netbox")
	Cmd.Flags().StringP("region", "r", "", "The region to filter netbox devices")
	Cmd.Flags().StringP("tag", "t", "", "The tag to filter netbox devices")
	Cmd.Flags().String("poller-image", "keppel.eu-de-1.cloud.sap/ccloud-dockerhub-mirror/rahulguptajss/harvest:23.11.0-1", "The Harvest image of the pollers")
	Cmd.Flags().String("poller-config-map", "netappsd-harvest", "The ConfigMap with the Harvest collector templates")
	Cmd.Flags().String("netapp-user", "", "The NetApp user written to spec.appUser of each NetappCredential CR")

	viper.BindPFlag("listen_addr", Cmd.Flags().Lookup("listen-addr"))
	viper.BindPFlag("netbox_host", Cmd.Flags().Lookup("netbox-host"))
	viper.BindPFlag("netbox_token", Cmd.Flags().Lookup("netbox-token"))
	viper.BindPFlag("tag", Cmd.Flags().Lookup("tag"))
	viper.BindPFlag("region", Cmd.Flags().Lookup("region"))
	viper.BindPFlag("poller_image", Cmd.Flags().Lookup("poller-image"))
	viper.BindPFlag("poller_config_map", Cmd.Flags().Lookup("poller-config-map"))
	viper.BindPFlag("netapp_username", Cmd.Flags().Lookup("netapp-user"))
}
