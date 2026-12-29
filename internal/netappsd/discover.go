package netappsd

import (
	"context"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/sapcc/netappsd/internal/pkg/netbox"
	"github.com/sapcc/netappsd/internal/pkg/utils"
)

type Filer netbox.Filer

type NetAppSD struct {
	NetboxHost  string
	NetboxToken string
	Namespace   string
	Region      string
	FilerTag    string

	// NetAppUsername is the active NetApp RO user written to each
	// NetappCredential CR's spec.appUser. Changing it (and redeploying)
	// switches every CR to the new user, which drives the rotator to rotate.
	NetAppUsername string

	// PollerImage is the Harvest image used by the per-filer poller Deployments.
	PollerImage string
	// PollerConfigMap is the ConfigMap holding the Harvest collector templates
	// that are mounted into every poller.
	PollerConfigMap string

	// filerList holds the filers that are active in NetBox and were reachable
	// in the last discovery round.
	filerList map[string]Filer
	// filerKnownStatus records, per filer short-name, the most recent status
	// NetBox explicitly returned for it (e.g. "active", "decommissioning").
	// Updated only on a successful NetBox query. A filer absent from a discovery
	// round keeps its last known status, so its CR is never deleted on a blip.
	filerKnownStatus map[string]string

	netboxClient  *netbox.Client
	kubeClientset kubernetes.Interface
	dynClient     dynamic.Interface
	mu            sync.Mutex
}

// Run starts the netappsd service discovery. It runs a goroutine to discover
// the filers every 5 minutes and another one that reconciles the per-filer
// resources every 30 seconds and after each successful discovery.
func (n *NetAppSD) Run(ctx context.Context) error {
	if netboxClient, err := netbox.NewClient(n.NetboxHost, n.NetboxToken); err != nil {
		return err
	} else {
		n.netboxClient = &netboxClient
	}
	if clientset, err := utils.NewKubeClient(); err != nil {
		return err
	} else {
		n.kubeClientset = clientset
	}
	if dynClient, err := utils.NewDynamicClient(); err != nil {
		return err
	} else {
		n.dynClient = dynClient
	}

	n.filerList = make(map[string]Filer)
	n.filerKnownStatus = make(map[string]string)
	discoveryDone := make(chan struct{})

	go func() {
		tick := new(utils.TickTick)
		for {
			select {
			case <-tick.Every(5 * time.Minute):
			case <-ctx.Done():
				return
			}
			success, failed, err := n.discoverFilers(ctx)
			if err != nil {
				slog.Warn("filer discovery failed", "error", err)
				continue
			}
			slog.Info("filer discovery done", "success", success, "failed", failed)
			select {
			case discoveryDone <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}()

	go func() {
		for {
			select {
			case <-discoveryDone: // reconcile after filer discovery
			case <-time.After(30 * time.Second): // reconcile every 30 seconds
			case <-ctx.Done():
				return
			}
			if err := n.ReconcilePerFilerResources(ctx); err != nil {
				slog.Error("reconcile per-filer resources failed", "error", err)
			}
		}
	}()

	return nil
}

func (n *NetAppSD) IsReady() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.filerList) > 0
}

// discoverFilers queries netbox for filers and probes the active ones.
func (n *NetAppSD) discoverFilers(ctx context.Context) (int, int, error) {
	filers, err := n.netboxClient.GetFilers(ctx, n.Region, n.FilerTag)
	if err != nil {
		return 0, 0, err
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	wg := sync.WaitGroup{}
	successCounter := atomic.Int32{}
	failedCounter := atomic.Int32{}
	discoveredFiler.Reset()
	var reachableMu sync.Mutex
	reachable := make(map[string]Filer)

	for _, f := range filers {
		// Record the status NetBox explicitly returned for this filer this
		// round. This is the source of truth for CR deletion — a filer absent
		// from this list keeps its last known status untouched.
		n.filerKnownStatus[f.Name] = f.Status

		if f.Status != "active" {
			delete(n.filerList, f.Name)
			slog.Info("filer's status is not active in Netbox", "filer", f.Name, "status", f.Status)
			continue
		}

		wg.Add(1)
		go func(filer Filer) {
			ctx, fn := context.WithTimeout(ctx, 60*time.Second)
			defer fn()
			defer wg.Done()

			if err := n.probeFiler(ctx, filer); err != nil {
				failedCounter.Add(1)
				probeFilerErrors.WithLabelValues(filer.Name, filer.Host, filer.Ip).Inc()
				slog.Warn("filer probe failed", "filer", filer.Name, "error", err, "timeout", 60)
				return
			}

			successCounter.Add(1)
			reachableMu.Lock()
			reachable[filer.Name] = filer
			reachableMu.Unlock()
			discoveredFiler.WithLabelValues(filer.Name, filer.Host, filer.Ip).Set(1)
		}(Filer(f))
	}
	wg.Wait()

	// A filer that failed to probe keeps its previous entry (if any); a
	// reachable one is refreshed so IP/host changes propagate.
	for name, filer := range reachable {
		n.filerList[name] = filer
	}
	return int(successCounter.Load()), int(failedCounter.Load()), nil
}

// probeFiler performs a TCP connectivity check to port 443 of the filer.
// No authentication is performed. IP is preferred over Host.
func (n *NetAppSD) probeFiler(ctx context.Context, filer Filer) error {
	filerAddress := filer.Ip
	if filer.Ip == "" {
		filerAddress = filer.Host
	}
	slog.Debug("probing filer", "filer", filer.Name, "addr", filerAddress)
	d := net.Dialer{Timeout: 10 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(filerAddress, "443"))
	if err != nil {
		return err
	}
	return conn.Close()
}
