package netappsd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"reflect"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// netappCredentialGVR is the GroupVersionResource of the NetappCredential CRD
// managed by the netapp-credential-rotator operator.
var netappCredentialGVR = schema.GroupVersionResource{
	Group:    "security.cloud.sap",
	Version:  "v1alpha1",
	Resource: "netappcredentials",
}

const (
	managedByLabel       = "app.kubernetes.io/managed-by"
	managedByValue       = "netappsd"
	credentialNamePrefix = "netapp-exporter-"

	specHashAnnotation = "netappsd.cloud.sap/spec-hash"
	harvestConfigPath  = "/opt/harvest/harvest.yml.tpl"
	credentialsPath    = "/opt/harvest/credentials.yaml"
	startPollerPath    = "/opt/harvest/start-poller.sh"
	pollerMetricsPort  = 13000
)

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// terminalFilerStatuses is the set of NetBox statuses indicating a filer is
// permanently retired. Only these trigger deletion of per-filer resources.
// Transient statuses (offline, failed) and absent-from-round filers are kept.
var terminalFilerStatuses = map[string]struct{}{
	"decommissioning": {},
	"retired":         {},
}

func credentialName(filer string) string {
	return credentialNamePrefix + filer
}

func ownerRefFor(cr *unstructured.Unstructured) []metav1.OwnerReference {
	isController := true
	return []metav1.OwnerReference{{
		APIVersion: "security.cloud.sap/v1alpha1",
		Kind:       "NetappCredential",
		Name:       cr.GetName(),
		UID:        cr.GetUID(),
		Controller: &isController,
	}}
}

// ReconcilePerFilerResources reconciles CR+Deployment for all active filers
// and deletes resources for filers in a terminal NetBox status.
// It is a no-op until the first successful NetBox discovery.
// Bookkeeping (filerKnownStatus) ensures deletion only on explicit terminal
// status — never on transient probe failures or a filer absent from one round.
func (n *NetAppSD) ReconcilePerFilerResources(ctx context.Context) error {
	appUser := n.NetAppUsername
	if appUser == "" {
		return fmt.Errorf("netapp username (spec.appUser) is not configured")
	}

	// Snapshot filer bookkeeping under the lock, then release before any
	// remote API call so we never hold n.mu across network I/O.
	n.mu.Lock()
	active := make(map[string]Filer, len(n.filerList))
	for name, filer := range n.filerList {
		active[name] = filer
	}
	knownStatus := make(map[string]string, len(n.filerKnownStatus))
	for name, status := range n.filerKnownStatus {
		knownStatus[name] = status
	}
	n.mu.Unlock()

	// Guard against wiping all resources before the first successful discovery
	// has populated any bookkeeping.
	if len(knownStatus) == 0 {
		return nil
	}

	// Reconcile CR and Deployment for each active filer.
	for _, filer := range active {
		if err := n.reconcileNetappCredentialCR(ctx, filer, appUser); err != nil {
			slog.Warn("reconcile cr failed", "filer", filer.Name, "error", err)
		}
		if err := n.reconcilePerFilerDeployment(ctx, filer); err != nil {
			slog.Warn("reconcile deployment failed", "filer", filer.Name, "error", err)
		}
	}

	// Delete resources only when NetBox explicitly reports a terminal status.
	for filerName, status := range knownStatus {
		if _, terminal := terminalFilerStatuses[status]; !terminal {
			continue
		}
		if _, isActive := active[filerName]; isActive {
			continue // still in active filer list, don't delete
		}
		filer := Filer{Name: filerName}
		if err := n.deletePerFilerResources(ctx, filer); err != nil {
			slog.Warn("delete per-filer resources failed", "filer", filerName, "error", err)
		}
	}

	return nil
}

// reconcileNetappCredentialCR creates or updates the NetappCredential CR for a
// filer. Creating sets spec.appUser; updating switches it when the master's
// netapp username has changed. Only spec.appUser is ever written on updates so
// a no-op reconcile does not churn the CR. The rotator watches these CRs and
// manages Vault + ONTAP password, then maintains the per-filer Secret.
func (n *NetAppSD) reconcileNetappCredentialCR(ctx context.Context, filer Filer, appUser string) error {
	name := credentialName(filer.Name)
	cli := n.dynClient.Resource(netappCredentialGVR).Namespace(n.Namespace)

	existing, err := cli.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if !errors.IsNotFound(err) {
			return fmt.Errorf("get netappcredential %s: %w", name, err)
		}
		// Create a new CR.
		cr := &unstructured.Unstructured{
			Object: map[string]interface{}{
				"apiVersion": "security.cloud.sap/v1alpha1",
				"kind":       "NetappCredential",
				"metadata": map[string]interface{}{
					"name":      name,
					"namespace": n.Namespace,
					"labels": map[string]interface{}{
						managedByLabel: managedByValue,
					},
				},
				"spec": map[string]interface{}{
					"appNamespace":      n.Namespace,
					"appRegion":         n.Region,
					"appSecretName":     name,
					"appUser":           appUser,
					"netappFiler":       filer.Name,
					"netappHost":        filer.Host,
					"vaultPathTemplate": "{{ .appRegion }}/netapp/{{ .netappFiler }}/{{ .appUser }}",
				},
			},
		}
		_, err = cli.Create(ctx, cr, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create netappcredential %s: %w", name, err)
		}
		slog.Info("created netappcredential", "filer", filer.Name, "appUser", appUser)
		return nil
	}

	// Update spec.appUser if it has drifted (i.e. master was redeployed with a
	// new netapp username). No other fields are written here.
	curUser, _, _ := unstructured.NestedString(existing.Object, "spec", "appUser")
	if curUser == appUser {
		return nil
	}
	if err := unstructured.SetNestedField(existing.Object, appUser, "spec", "appUser"); err != nil {
		return err
	}
	_, err = cli.Update(ctx, existing, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update netappcredential %s: %w", name, err)
	}
	slog.Info("updated netappcredential appUser",
		"filer", filer.Name, "from", curUser, "to", appUser)
	return nil
}

// collectorTemplates maps the chart ConfigMap keys to the mount paths Harvest
// expects. These align with the volumeMounts in deployment_worker.yaml:54-73.
// The per-app rest.limited.yaml.<tag> key is mounted dynamically by
// reconcilePerFilerDeployment using n.FilerTag.
var collectorTemplates = map[string]string{
	"rest.snapmirror_endpoint.yaml": "/opt/harvest/conf/rest/9.12.0/snapmirror_endpoint.yaml",
	"rest.custom_snapmirror.yaml":   "/opt/harvest/conf/rest/9.12.0/custom_snapmirror.yaml",
	"rest.custom_snapshot.yaml":     "/opt/harvest/conf/rest/9.12.0/custom_snapshot.yaml",
	"rest.custom_volume.yaml":       "/opt/harvest/conf/rest/9.12.0/custom_volume.yaml",
	"rest.iscsi_session.yaml":       "/opt/harvest/conf/rest/9.6.0/iscsi_session.yaml",
	"restperf.limited.yaml":         "/opt/harvest/conf/restperf/limited.yaml",
}

// reconcilePerFilerDeployment creates or updates the poller-only Deployment for
// a filer. The Deployment mounts the helm-provided shared ConfigMap (PollerConfigMap)
// for harvest.yaml template and collector configs, and the rotator-managed Secret
// (credentials.yaml). Filer identity is injected via FILER_* environment variables
// for the start-poller.sh script to render harvest.yaml at startup.
// A Stakater Reloader annotation on the Secret causes the Deployment to roll
// when the rotator updates credentials. An ownerReference to the NetappCredential
// CR enables cascade deletion.
func (n *NetAppSD) reconcilePerFilerDeployment(ctx context.Context, filer Filer) error {
	deployName := "netapp-poller-" + filer.Name
	secretName := credentialName(filer.Name) // rotator writes "netapp-exporter-<filer>"
	crName := credentialName(filer.Name)

	// Retrieve the CR to build an ownerReference (we need its UID).
	crObj, err := n.dynClient.Resource(netappCredentialGVR).Namespace(n.Namespace).
		Get(ctx, crName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get cr for deployment ownerref %s: %w", crName, err)
	}

	ownerRefs := ownerRefFor(crObj)

	// FILER_ADDR prefers IP; falls back to hostname.
	addr := filer.Ip
	if addr == "" {
		addr = filer.Host
	}
	envVars := []corev1.EnvVar{
		{Name: "FILER_NAME", Value: filer.Name},
		{Name: "FILER_ADDR", Value: addr},
		{Name: "FILER_AZ", Value: filer.AvailabilityZone},
		{Name: "FILER_HOST", Value: filer.Host},
	}

	mounts := []corev1.VolumeMount{
		// start-poller.sh renders the harvest.yaml template at startup.
		{Name: "harvest-config", MountPath: startPollerPath, SubPath: "start-poller.sh"},
		// harvest.yaml template: start-poller.sh reads HARVEST_TPL=harvestConfigPath.
		{Name: "harvest-config", MountPath: harvestConfigPath, SubPath: "harvest.yml.tpl"},
		// per-app limited collector config: key is rest.limited.yaml.<tag>.
		{Name: "collectors", MountPath: "/opt/harvest/conf/rest/limited.yaml", SubPath: "rest.limited.yaml." + n.FilerTag},
		// rotator secret: username + password keys mounted under /opt/harvest/creds/
		// start-poller.sh assembles them into /opt/harvest/credentials.yaml at startup.
		{Name: "credentials", MountPath: "/opt/harvest/creds"},
	}
	for _, key := range sortedKeys(collectorTemplates) {
		mounts = append(mounts, corev1.VolumeMount{
			Name: "collectors", MountPath: collectorTemplates[key], SubPath: key,
		})
	}

	replicas := int32(1)
	selectorLabels := map[string]string{
		"app.kubernetes.io/name":     "netapp-harvest-exporter",
		"app.kubernetes.io/instance": filer.Name,
	}
	desired := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:            deployName,
			Namespace:       n.Namespace,
			OwnerReferences: ownerRefs,
			Labels: map[string]string{
				managedByLabel:               managedByValue,
				"app.kubernetes.io/name":     "netapp-harvest-exporter",
				"app.kubernetes.io/instance": filer.Name,
			},
			Annotations: map[string]string{
				// Stakater Reloader: restart this Deployment when the rotator
				// updates the per-filer Secret.
				"secret.reloader.stakater.com/reload": secretName,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: selectorLabels,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: selectorLabels,
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:            "harvest-poller",
							Image:           n.PollerImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							// start-poller.sh uses envsubst to render harvestConfigPath
							// into /opt/harvest/harvest.yml, then execs the poller.
							Command: []string{"sh", startPollerPath},
							Env:             envVars,
							Ports: []corev1.ContainerPort{
								{Name: "metrics", ContainerPort: pollerMetricsPort},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("100m"),
									corev1.ResourceMemory: resource.MustParse("100Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("500m"),
									corev1.ResourceMemory: resource.MustParse("500Mi"),
								},
							},
							VolumeMounts: mounts,
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "collectors",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: n.PollerConfigMap,
									},
								},
							},
						},
						{
							// harvest-config mounts harvest.yaml from the helm-provided
							// shared ConfigMap; a start-poller.sh script uses FILER_*
							// env vars to render it at container startup.
							Name: "harvest-config",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{
										Name: n.PollerConfigMap,
									},
								},
							},
						},
						{
							Name: "credentials",
							VolumeSource: corev1.VolumeSource{
								Secret: &corev1.SecretVolumeSource{
									SecretName: secretName,
								},
							},
						},
					},
				},
			},
		},
	}

	specJSON, err := json.Marshal(desired.Spec)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(specJSON)
	desired.Annotations[specHashAnnotation] = hex.EncodeToString(sum[:])

	existing, err := n.kubeClientset.AppsV1().Deployments(n.Namespace).Get(ctx, deployName, metav1.GetOptions{})
	if err != nil {
		if !errors.IsNotFound(err) {
			return fmt.Errorf("get deployment %s: %w", deployName, err)
		}
		_, err = n.kubeClientset.AppsV1().Deployments(n.Namespace).Create(ctx, desired, metav1.CreateOptions{})
		if err != nil {
			return fmt.Errorf("create deployment %s: %w", deployName, err)
		}
		slog.Info("created per-filer deployment", "filer", filer.Name, "deployment", deployName)
		return nil
	}

	// The spec hash avoids rewriting the Deployment on every cycle: the API
	// server defaults fields, so comparing specs directly never matches.
	// Exception: if the Deployment is unhealthy (no available replicas), force
	// an update to recover from stale pods with wrong mounts or image.
	unhealthy := existing.Status.AvailableReplicas == 0
	if !unhealthy &&
		existing.Annotations[specHashAnnotation] == desired.Annotations[specHashAnnotation] &&
		reflect.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) {
		return nil
	}
	if unhealthy {
		slog.Info("per-filer deployment unhealthy, forcing update", "filer", filer.Name, "deployment", deployName)
	}
	existing.Spec = desired.Spec
	existing.Labels = desired.Labels
	existing.Annotations = desired.Annotations
	existing.OwnerReferences = desired.OwnerReferences
	_, err = n.kubeClientset.AppsV1().Deployments(n.Namespace).Update(ctx, existing, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update deployment %s: %w", deployName, err)
	}
	return nil
}

// deletePerFilerResources deletes the NetappCredential CR and the per-filer
// Deployment for a filer. The shared helm-provided ConfigMap is not touched.
// Because the Deployment carries an ownerReference pointing to the CR, the
// Kubernetes garbage collector cascade-deletes it when the CR is deleted;
// the explicit Deployment delete here handles races where GC has not yet acted.
// Only CRs labelled app.kubernetes.io/managed-by=netappsd are touched, so
// CRs created by other controllers (e.g. manila) are never deleted.
func (n *NetAppSD) deletePerFilerResources(ctx context.Context, filer Filer) error {
	crName := credentialName(filer.Name)
	cli := n.dynClient.Resource(netappCredentialGVR).Namespace(n.Namespace)

	cr, err := cli.Get(ctx, crName, metav1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("get netappcredential %s: %w", crName, err)
	}

	// Safety: only delete CRs that netappsd itself created.
	if cr.GetLabels()[managedByLabel] != managedByValue {
		slog.Warn("skip delete: cr not managed by netappsd",
			"name", crName, "labels", cr.GetLabels())
		return nil
	}

	// Explicitly delete the Deployment; cascade deletion via ownerRef will also
	// clean it up, but being explicit avoids relying on GC timing.
	deployName := "netapp-poller-" + filer.Name
	delErr := n.kubeClientset.AppsV1().Deployments(n.Namespace).Delete(ctx, deployName, metav1.DeleteOptions{})
	if delErr != nil && !errors.IsNotFound(delErr) {
		return fmt.Errorf("delete deployment %s: %w", deployName, delErr)
	}

	if err := cli.Delete(ctx, crName, metav1.DeleteOptions{}); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete netappcredential %s: %w", crName, err)
	}
	slog.Info("deleted per-filer resources", "filer", filer.Name, "cr", crName, "deployment", deployName)
	return nil
}
