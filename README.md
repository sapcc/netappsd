## NetAppSD

NetAppSD discovers NetApp filers from Netbox and, for each active filer,
manages:

- a `NetappCredential` CR (`netapp-exporter-<filer>`), reconciled by the
  netapp-credential-rotator, which maintains the filer's credentials Secret;
- a ConfigMap `harvest-<filer>` with the Harvest config;
- a poller Deployment `netapp-poller-<filer>`, rolled by Stakater Reloader when
  the Secret changes.

The ConfigMap and Deployment are owned by the CR. Everything is deleted by
deleting the CR once Netbox reports the filer as `decommissioning` or `retired`.

## Usage

### Master

The NetApp user written to `spec.appUser` is provided via `--netapp-user` flag.
To rotate credentials, change the flag value and redeploy; master updates all CR `spec.appUser` fields in the next reconcile cycle.

```
Usage:
  netappsd master [flags]

Flags:
      --netapp-user string         The NetApp user written to spec.appUser of each NetappCredential CR
  -h, --help                       help for master
  -l, --listen-addr string         The address to listen on (default ":8080")
      --netbox-host string         The netbox host to query (default "netbox.staging.cloud.sap")
      --netbox-token string        The token to authenticate against netbox
  -r, --region string              The region to filter netbox devices
  -t, --tag string                 The tag to filter netbox devices
      --poller-config-map string   The ConfigMap with the Harvest collector templates (default "netappsd-harvest")
      --poller-image string        The Harvest image of the pollers

Global Flags:
  -d, --debug   Enable debug logging
```
