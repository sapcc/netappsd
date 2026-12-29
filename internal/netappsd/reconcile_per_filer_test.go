package netappsd

import (
	"context"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
)

const testNS = "netapp-exporters"

func newTestSD(filers map[string]Filer, status map[string]string) (*NetAppSD, *kubefake.Clientset, *dynamicfake.FakeDynamicClient) {
	kube := kubefake.NewSimpleClientset()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{netappCredentialGVR: "NetappCredentialList"})
	return &NetAppSD{
		Namespace:        testNS,
		Region:           "qa-de-1",
		NetAppUsername:   "ro-user",
		PollerImage:      "harvest:test",
		PollerConfigMap:  "netappsd-harvest",
		filerList:        filers,
		filerKnownStatus: status,
		kubeClientset:    kube,
		dynClient:        dyn,
	}, kube, dyn
}

var testFiler = Filer{Name: "stnpca1-ma01", Host: "stnpca1-ma01.example", Ip: "10.0.0.1", AvailabilityZone: "qa-de-1a"}

func getCR(t *testing.T, dyn *dynamicfake.FakeDynamicClient, name string) *unstructured.Unstructured {
	t.Helper()
	cr, err := dyn.Resource(netappCredentialGVR).Namespace(testNS).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get cr %s: %v", name, err)
	}
	return cr
}

func TestReconcileCreatesPerFilerResources(t *testing.T) {
	n, kube, dyn := newTestSD(map[string]Filer{testFiler.Name: testFiler}, map[string]string{testFiler.Name: "active"})
	ctx := context.Background()
	if err := n.ReconcilePerFilerResources(ctx); err != nil {
		t.Fatal(err)
	}

	// CR must be created with the correct appUser and managed-by label.
	cr := getCR(t, dyn, "netapp-exporter-"+testFiler.Name)
	if u, _, _ := unstructured.NestedString(cr.Object, "spec", "appUser"); u != "ro-user" {
		t.Errorf("appUser = %q, want ro-user", u)
	}
	if cr.GetLabels()[managedByLabel] != managedByValue {
		t.Errorf("cr missing managed-by label: %v", cr.GetLabels())
	}

	// No per-filer ConfigMap should be created; netappsd no longer manages ConfigMaps.
	_, err := kube.CoreV1().ConfigMaps(testNS).Get(ctx, "harvest-"+testFiler.Name, metav1.GetOptions{})
	if err == nil {
		t.Error("expected no per-filer ConfigMap to exist, but found one")
	}

	// Deployment must exist with the correct container.
	dep, err := kube.AppsV1().Deployments(testNS).Get(ctx, "netapp-poller-"+testFiler.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	containers := dep.Spec.Template.Spec.Containers
	if len(containers) != 1 || containers[0].Name != "harvest-poller" || containers[0].Image != "harvest:test" {
		t.Fatalf("want a single harvest-poller container, got %+v", containers)
	}

	// Reloader annotation must reference the per-filer Secret.
	if got := dep.Annotations["secret.reloader.stakater.com/reload"]; got != "netapp-exporter-"+testFiler.Name {
		t.Errorf("reloader annotation = %q", got)
	}

	// Both harvest-config and collectors volumes must reference the shared ConfigMap.
	vols := map[string]string{}
	for _, v := range dep.Spec.Template.Spec.Volumes {
		switch {
		case v.ConfigMap != nil:
			vols[v.Name] = v.ConfigMap.Name
		case v.Secret != nil:
			vols[v.Name] = v.Secret.SecretName
		}
	}
	want := map[string]string{
		"harvest-config": "netappsd-harvest",              // shared ConfigMap from helm
		"credentials":    "netapp-exporter-" + testFiler.Name,
		"collectors":     "netappsd-harvest",
	}
	for k, v := range want {
		if vols[k] != v {
			t.Errorf("volume %s = %q, want %q", k, vols[k], v)
		}
	}

	// Container must have the FILER_* env vars set correctly.
	envMap := map[string]string{}
	for _, e := range containers[0].Env {
		envMap[e.Name] = e.Value
	}
	wantEnv := map[string]string{
		"FILER_NAME": testFiler.Name,
		"FILER_ADDR": testFiler.Ip, // IP preferred over Host
		"FILER_AZ":   testFiler.AvailabilityZone,
		"FILER_HOST": testFiler.Host,
	}
	for k, v := range wantEnv {
		if envMap[k] != v {
			t.Errorf("env %s = %q, want %q", k, envMap[k], v)
		}
	}

	// Config and credentials paths must be mounted.
	mounts := map[string]bool{}
	for _, m := range containers[0].VolumeMounts {
		mounts[m.MountPath] = true
	}
	if !mounts[harvestConfigPath] || !mounts[credentialsPath] {
		t.Errorf("missing config/credentials mounts: %v", mounts)
	}

	// Deployment ownerReference must point to the CR.
	if refs := dep.OwnerReferences; len(refs) != 1 || refs[0].Kind != "NetappCredential" || refs[0].Name != cr.GetName() || refs[0].UID != cr.GetUID() {
		t.Errorf("bad deployment ownerReferences: %+v", refs)
	}
}

// TestReconcileFILER_ADDRFallsBackToHost verifies that FILER_ADDR uses Host
// when IP is not set.
func TestReconcileFILER_ADDRFallsBackToHost(t *testing.T) {
	noIPFiler := Filer{Name: "st-noip", Host: "st-noip.example", Ip: "", AvailabilityZone: "qa-de-1a"}
	n, kube, _ := newTestSD(map[string]Filer{noIPFiler.Name: noIPFiler}, map[string]string{noIPFiler.Name: "active"})
	if err := n.ReconcilePerFilerResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	dep, err := kube.AppsV1().Deployments(testNS).Get(context.Background(), "netapp-poller-"+noIPFiler.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{}
	for _, e := range dep.Spec.Template.Spec.Containers[0].Env {
		envMap[e.Name] = e.Value
	}
	if envMap["FILER_ADDR"] != noIPFiler.Host {
		t.Errorf("FILER_ADDR = %q, want %q (host fallback)", envMap["FILER_ADDR"], noIPFiler.Host)
	}
}

func TestReconcileUpdatesAppUserAndIsIdempotent(t *testing.T) {
	n, kube, dyn := newTestSD(map[string]Filer{testFiler.Name: testFiler}, map[string]string{testFiler.Name: "active"})
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := n.ReconcilePerFilerResources(ctx); err != nil {
			t.Fatal(err)
		}
	}
	kube.ClearActions()
	dyn.ClearActions()
	if err := n.ReconcilePerFilerResources(ctx); err != nil {
		t.Fatal(err)
	}
	for _, a := range append(kube.Actions(), dyn.Actions()...) {
		if v := a.GetVerb(); v != "get" {
			t.Errorf("no-op reconcile issued %s %s", v, a.GetResource().Resource)
		}
	}

	n.NetAppUsername = "new-user"
	if err := n.ReconcilePerFilerResources(ctx); err != nil {
		t.Fatal(err)
	}
	cr := getCR(t, dyn, "netapp-exporter-"+testFiler.Name)
	if u, _, _ := unstructured.NestedString(cr.Object, "spec", "appUser"); u != "new-user" {
		t.Errorf("appUser = %q, want new-user", u)
	}
}

func TestReconcileDeletesOnlyOnTerminalStatus(t *testing.T) {
	cases := map[string]bool{
		"decommissioning": true,
		"retired":         true,
		"offline":         false,
		"failed":          false,
		"active":          false,
	}
	for status, wantDeleted := range cases {
		t.Run(status, func(t *testing.T) {
			n, _, dyn := newTestSD(map[string]Filer{testFiler.Name: testFiler}, map[string]string{testFiler.Name: "active"})
			if err := n.ReconcilePerFilerResources(context.Background()); err != nil {
				t.Fatal(err)
			}
			// the filer left the active list and NetBox now reports status
			n.filerList = map[string]Filer{}
			n.filerKnownStatus[testFiler.Name] = status
			if err := n.ReconcilePerFilerResources(context.Background()); err != nil {
				t.Fatal(err)
			}
			_, err := dyn.Resource(netappCredentialGVR).Namespace(testNS).
				Get(context.Background(), "netapp-exporter-"+testFiler.Name, metav1.GetOptions{})
			if deleted := err != nil; deleted != wantDeleted {
				t.Errorf("deleted = %v, want %v (err=%v)", deleted, wantDeleted, err)
			}
		})
	}
}

func TestDeleteSkipsForeignCredential(t *testing.T) {
	n, _, dyn := newTestSD(nil, map[string]string{testFiler.Name: "retired"})
	foreign := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "security.cloud.sap/v1alpha1",
		"kind":       "NetappCredential",
		"metadata":   map[string]interface{}{"name": "netapp-exporter-" + testFiler.Name, "namespace": testNS},
	}}
	if _, err := dyn.Resource(netappCredentialGVR).Namespace(testNS).Create(context.Background(), foreign, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := n.ReconcilePerFilerResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	getCR(t, dyn, "netapp-exporter-"+testFiler.Name)
}

func TestReconcileNoopBeforeFirstDiscovery(t *testing.T) {
	n, _, dyn := newTestSD(map[string]Filer{}, map[string]string{})
	if err := n.ReconcilePerFilerResources(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(dyn.Actions()) != 0 {
		t.Errorf("unexpected actions: %v", dyn.Actions())
	}
}
