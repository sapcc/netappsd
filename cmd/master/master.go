package master

import (
	"net/http"

	"github.com/gorilla/mux"
	"github.com/sapcc/go-bits/respondwith"
	"github.com/sapcc/netappsd/internal/netappsd"
)

type NetappsdMaster struct {
	*netappsd.NetAppSD
}

// AddTo registers the /healthz endpoint used by the Kubernetes probes.
func (n *NetappsdMaster) AddTo(r *mux.Router) {
	// health check endpoint
	r.Methods("GET").
		Path("/healthz").
		HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !n.IsReady() {
				respondwith.JSON(w, http.StatusServiceUnavailable, "NOT READY")
			} else {
				respondwith.JSON(w, http.StatusOK, "OK")
			}
		})
}
