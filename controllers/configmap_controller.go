/*
Copyright 2021.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"strings"

	oconfig "github.com/openshift/api/config/v1"
	mcfgv1 "github.com/openshift/api/machineconfiguration/v1"
	core "k8s.io/api/core/v1"
	rbac "k8s.io/api/rbac/v1"
	k8sapierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeTypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openshift/windows-machine-config-operator/pkg/certificates"
	"github.com/openshift/windows-machine-config-operator/pkg/cluster"
	"github.com/openshift/windows-machine-config-operator/pkg/condition"
	"github.com/openshift/windows-machine-config-operator/pkg/crypto"
	"github.com/openshift/windows-machine-config-operator/pkg/ignition"
	"github.com/openshift/windows-machine-config-operator/pkg/instance"
	"github.com/openshift/windows-machine-config-operator/pkg/nodeconfig"
	"github.com/openshift/windows-machine-config-operator/pkg/patch"
	"github.com/openshift/windows-machine-config-operator/pkg/secrets"
	"github.com/openshift/windows-machine-config-operator/pkg/services"
	"github.com/openshift/windows-machine-config-operator/pkg/servicescm"
	"github.com/openshift/windows-machine-config-operator/pkg/signer"
	"github.com/openshift/windows-machine-config-operator/pkg/wiparser"
	"github.com/openshift/windows-machine-config-operator/version"
)

//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups="",resources=configmaps/status,verbs=get;update;patch
//+kubebuilder:rbac:groups="",resources=configmaps/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=nodes,verbs=delete;get;list;patch;update;watch
//+kubebuilder:rbac:groups="",resources=nodes/status,verbs=patch;update
//+kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
//+kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=rolebindings,verbs=get;create;delete
//+kubebuilder:rbac:groups="rbac.authorization.k8s.io",resources=clusterrolebindings,verbs=get;create;delete
// create on CSRs is never called directly here, however it is required so the RBAC
// escalation check permits granting that same permission to WICD's ClusterRole in EnsureWICDRBAC
//+kubebuilder:rbac:groups="certificates.k8s.io",resources=certificatesigningrequests,verbs=create
//+kubebuilder:rbac:groups="config.openshift.io",resources=infrastructures,verbs=get;list;watch

const (
	// BYOHLabel is a label that should be applied to all Windows nodes not associated with a Machine.
	BYOHLabel = "windowsmachineconfig.openshift.io/byoh"
	// UsernameAnnotation is a node annotation that contains the username used to log into the Windows instance
	UsernameAnnotation = "windowsmachineconfig.openshift.io/username"
	// ConfigMapController is the name of this controller in logs and other outputs.
	ConfigMapController = "configmap"
	// InjectionRequestLabel is used to allow CNO to inject the trusted CA bundle when the global Proxy resource changes
	InjectionRequestLabel = "config.openshift.io/inject-trusted-cabundle"
	// wicdRBACResourceName is the name used for WICD RBAC resources
	wicdRBACResourceName = "windows-instance-config-daemon"
)

// ConfigMapReconciler reconciles a ConfigMap object
type ConfigMapReconciler struct {
	instanceReconciler
	servicesManifest *servicescm.Data
	proxyEnabled     bool
	VXLANPort        string
}

// NewConfigMapReconciler returns a pointer to a ConfigMapReconciler
func NewConfigMapReconciler(ctx context.Context, mgr manager.Manager, clusterConfig cluster.Config, watchNamespace string,
	proxyEnabled bool) (*ConfigMapReconciler, error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, fmt.Errorf("error creating kubernetes clientset: %w", err)
	}

	directClient, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme()})
	if err != nil {
		return nil, err
	}
	svcData, err := generateServicesManifest(ctx, directClient, clusterConfig.Network().VXLANPort(), clusterConfig.Platform())
	if err != nil {
		return nil, err
	}

	return &ConfigMapReconciler{
		instanceReconciler: instanceReconciler{
			client:             mgr.GetClient(),
			k8sclientset:       clientset,
			clusterServiceCIDR: clusterConfig.Network().GetServiceCIDR(),
			log:                ctrl.Log.WithName("controllers").WithName(ConfigMapController),
			watchNamespace:     watchNamespace,
			recorder:           mgr.GetEventRecorderFor(ConfigMapController),
			platform:           clusterConfig.Platform(),
		},
		servicesManifest: svcData,
		proxyEnabled:     proxyEnabled,
		VXLANPort:        clusterConfig.Network().VXLANPort(),
	}, nil
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.7.2/pkg/reconcile
func (r *ConfigMapReconciler) Reconcile(ctx context.Context,
	req ctrl.Request) (result ctrl.Result, reconcileErr error) {
	_ = r.log.WithValues(ConfigMapController, req.NamespacedName)

	var err error
	// Prevent WMCO upgrades while BYOH nodes are being processed.
	if err := condition.MarkAsBusy(ctx, r.client, r.watchNamespace, r.recorder, ConfigMapController); err != nil {
		return ctrl.Result{}, err
	}
	defer func() {
		reconcileErr = markAsFreeOnSuccess(ctx, r.client, r.watchNamespace, r.recorder, ConfigMapController,
			result.Requeue, reconcileErr)
	}()

	// Create a new signer using the private key that the instances will be configured with
	r.signer, err = signer.Create(ctx, kubeTypes.NamespacedName{Namespace: r.watchNamespace,
		Name: secrets.PrivateKeySecret}, r.client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to create signer from private key secret: %w", err)
	}

	servicesManifest, err := generateServicesManifest(ctx, r.client, r.VXLANPort, r.platform)
	if err != nil {
		return ctrl.Result{}, err
	}
	r.servicesManifest = servicesManifest

	// Fetch the ConfigMap. The predicate will have filtered out any ConfigMaps that we should not reconcile
	// so it is safe to assume that all ConfigMaps being reconciled are one of:
	// 1. windows-instances, describing hosts that need to be present in the cluster.
	// 2. windows-services, describing expected configuration of WMCO-managed services on all Windows instances
	// 3. kube-apiserver-to-kubelet-client-ca, contains the CA for the kubelet to recognize the kube-apiserver client cert
	// 4. trusted-ca, where CNO will publish user-provided certs when there is an active cluster-wide proxy
	configMap := &core.ConfigMap{}
	if err := r.client.Get(ctx, req.NamespacedName, configMap); err != nil {
		if !k8sapierrors.IsNotFound(err) {
			// Error reading the object - requeue the request.
			return ctrl.Result{}, err
		}
		if req.NamespacedName.Name == servicescm.Name {
			// Create and retrieve the services ConfigMap as it is not present
			if configMap, err = r.createServicesConfigMap(ctx); err != nil {
				return ctrl.Result{}, err
			}
		}
		if req.NamespacedName.Name == certificates.ProxyCertsConfigMap {
			// Create the trusted CA ConfigMap as it is not present
			return ctrl.Result{}, r.createProxyCertsCM(ctx)
		}
	}

	r.log.V(1).Info("Reconciling", "ConfigMap", req.NamespacedName)
	// At this point configMap will be set properly
	switch req.NamespacedName.Name {
	case servicescm.Name:
		return ctrl.Result{}, r.reconcileServices(ctx, configMap)
	case wiparser.InstanceConfigMap:
		err := r.reconcileNodes(ctx, configMap)
		if err == nil {
			return ctrl.Result{}, nil
		}
		var upgradeErr *UpgradeLimitExceededError
		if !errors.As(err, &upgradeErr) {
			return ctrl.Result{}, err
		}
		// When errors.Join combines an UpgradeLimitExceededError with
		// other failures (e.g. SSH errors), errors.As matches the
		// upgrade-limit error but the other errors would be silently
		// swallowed. Extract non-upgrade-limit errors and return them
		// so the controller surfaces real failures.
		r.log.Info(upgradeErr.Error())
		var remainingErrs []error
		for _, e := range unwrapJoined(err) {
			var ule *UpgradeLimitExceededError
			if !errors.As(e, &ule) {
				remainingErrs = append(remainingErrs, e)
			}
		}
		if len(remainingErrs) > 0 {
			return ctrl.Result{Requeue: true}, errors.Join(remainingErrs...)
		}
		return ctrl.Result{Requeue: true}, nil
	case certificates.ProxyCertsConfigMap:
		return ctrl.Result{}, r.reconcileProxyCerts(ctx, configMap)
	default:
		// Unexpected configmap, log and return no error so we don't requeue
		r.log.Error(fmt.Errorf("unexpected resource triggered reconcile"), "ConfigMap", req.NamespacedName)
	}
	return ctrl.Result{}, nil
}

// reconcileServices uses the data within the services ConfigMap to ensure WMCO-managed Windows services on
// Windows Nodes have the expected configuration and are in the expected state
func (r *ConfigMapReconciler) reconcileServices(ctx context.Context, windowsServices *core.ConfigMap) error {
	if err := r.removeOutdatedServicesConfigMaps(ctx); err != nil {
		return err
	}

	// If a ConfigMap with invalid values is found, WMCO will delete and recreate it with proper values
	data, err := servicescm.Parse(windowsServices.Data)
	if err == nil {
		validateErr := data.ValidateExpectedContent(r.servicesManifest)
		if validateErr == nil {
			return nil
		}
		r.log.V(1).Info("Invalid content",
			"ConfigMap", kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: windowsServices.Name},
			"Error", validateErr)
	} else {
		r.log.V(1).Info("Parse error",
			"ConfigMap", kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: windowsServices.Name},
			"Error", err)
	}
	// Deleting will trigger an event for the configmap_controller, which will re-create a proper ConfigMap
	if err = r.client.Delete(ctx, windowsServices); err != nil {
		return err
	}
	r.log.Info("Deleted invalid resource", "ConfigMap",
		kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: windowsServices.Name})
	return nil
	// TODO: actually react to changes to the services ConfigMap
}

// removeOutdatedServicesConfigMaps deletes any outdated services ConfigMaps, if all nodes have moved past that version
func (r *ConfigMapReconciler) removeOutdatedServicesConfigMaps(ctx context.Context) error {
	nodes := &core.NodeList{}
	if err := r.client.List(ctx, nodes, client.MatchingLabels{core.LabelOSStable: "windows"}); err != nil {
		return err
	}
	versionAnnotations := getVersionAnnotations(nodes.Items)

	servicesConfigMaps, err := servicescm.List(r.client, ctx, r.watchNamespace)
	if err != nil {
		return fmt.Errorf("unable to retrieve list of services ConfigMaps: %w", err)
	}
	for _, cm := range servicesConfigMaps {
		cmVersion := strings.TrimPrefix(cm.Name, servicescm.NamePrefix)
		if isTiedToRelevantVersion(cmVersion, versionAnnotations) {
			continue
		}
		// Remove any services ConfigMap tied to a WMCO version that no Windows nodes are at anymore
		if err := r.client.Delete(ctx, &cm); err != nil {
			return fmt.Errorf("could not delete outdated services ConfigMap %s: %w", cm.Name, err)
		}
		r.log.Info("Deleted outdated resource", "ConfigMap",
			kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: cm.Name})
	}
	return nil
}

// isTiedToRelevantVersion checks if the given version is the current WMCO version or is in the given map of versions
func isTiedToRelevantVersion(v string, versions map[string]struct{}) bool {
	if v == version.Get() {
		// The current WMCO version is always considered relevant
		return true
	}
	for version := range versions {
		if v == version {
			return true
		}
	}
	return false
}

// reconcileNodes corrects the discrepancy between the "expected" instances, and the "actual" Node list
func (r *ConfigMapReconciler) reconcileNodes(ctx context.Context, windowsInstances *core.ConfigMap) error {
	// Get the current list of Windows BYOH Nodes
	nodes := &core.NodeList{}
	err := r.client.List(ctx, nodes, client.MatchingLabels{BYOHLabel: "true", core.LabelOSStable: "windows"})
	if err != nil {
		return fmt.Errorf("error listing nodes: %w", err)
	}

	// Get the list of instances that are expected to be Nodes
	instances, err := wiparser.Parse(windowsInstances.Data, nodes)
	if err != nil {
		return fmt.Errorf("unable to parse instances from ConfigMap: %w", err)
	}

	r.log.Info("processing", "instances in", wiparser.InstanceConfigMap)
	// For each instance, ensure that it is configured into a node.
	// Per-node failures are collected but do not prevent cleanup of removed instances.
	updateErr := r.ensureInstancesAreUpToDate(ctx, instances)
	if updateErr != nil {
		r.recorder.Eventf(windowsInstances, core.EventTypeWarning, "InstanceSetupFailure", "%s", updateErr.Error())
	}

	// Ensure that only instances currently specified by the ConfigMap are joined to the cluster as nodes.
	// This must run even when some instance updates failed, otherwise removed instances will never be
	// deconfigured if a peer node is unreachable.
	//
	// SAFETY: deconfigureInstances only removes nodes whose addresses are NOT in
	// the instances list (parsed from the ConfigMap). An instance that failed to
	// update but IS still in the ConfigMap will NOT be deconfigured — the
	// hasAssociatedInstance check is based on ConfigMap membership, not update success.
	if err = r.deconfigureInstances(ctx, instances, nodes); err != nil {
		return errors.Join(updateErr, fmt.Errorf("error removing undesired nodes from cluster: %w", err))
	}

	return updateErr
}

// ensureInstancesAreUpToDate configures all instances that require configuration.
// Per-node failures are logged and collected so that remaining instances are still
// processed. This prevents an unreachable node from blocking the rest of the
// reconcile loop and subsequent cleanup of removed instances.
func (r *ConfigMapReconciler) ensureInstancesAreUpToDate(ctx context.Context, instances []*instance.Info) error {
	// Get private key to encrypt instance usernames
	privateKeyBytes, err := secrets.GetPrivateKey(ctx, kubeTypes.NamespacedName{Namespace: r.watchNamespace,
		Name: secrets.PrivateKeySecret}, r.client)
	if err != nil {
		return err
	}
	windowsInstances := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: wiparser.InstanceConfigMap,
		Namespace: r.watchNamespace}}
	var errs []error
	for _, instanceInfo := range instances {
		// When platform type is none or Nutanix, kubelet will pick a random interface to use for the Node's IP. In that case we
		// should override that with the IP that the user is providing via the ConfigMap.
		instanceInfo.SetNodeIP = r.platform == oconfig.NonePlatformType || r.platform == oconfig.NutanixPlatformType
		encryptedUsername, err := crypto.EncryptToJSONString(instanceInfo.Username, privateKeyBytes)
		if err != nil {
			errs = append(errs, fmt.Errorf("unable to encrypt username for instance %s: %w", instanceInfo.Address, err))
			continue
		}
		err = r.ensureInstanceIsUpToDate(ctx, instanceInfo, map[string]string{BYOHLabel: "true", nodeconfig.WorkerLabel: ""},
			map[string]string{UsernameAnnotation: encryptedUsername})
		if err != nil {
			r.log.Error(err, "error configuring host, will continue with remaining instances",
				"address", instanceInfo.Address)
			errs = append(errs, fmt.Errorf("error configuring host with address %s: %w", instanceInfo.Address, err))
			continue
		}
		r.recorder.Eventf(windowsInstances, core.EventTypeNormal, "InstanceSetup",
			"Configured instance with address %s as a worker node", instanceInfo.Address)
	}
	return errors.Join(errs...)
}

// deconfigureInstances removes BYOH nodes whose addresses are NOT in the
// desired instances list (parsed from the windows-instances ConfigMap).
//
// SAFETY INVARIANT: An instance that failed to update but IS still listed in
// the ConfigMap is NOT deconfigured. The hasAssociatedInstance check is based
// solely on ConfigMap membership (address matching), not on whether the
// instance was successfully configured or updated. This ensures that a
// temporary failure (e.g. SSH timeout, unreachable node) does not cause a
// healthy node to be removed from the cluster.
//
// Only instances whose addresses have been removed from the ConfigMap by the
// administrator are deconfigured here. The nodes parameter should be a list
// of all Windows BYOH nodes.
func (r *ConfigMapReconciler) deconfigureInstances(ctx context.Context, instances []*instance.Info, nodes *core.NodeList) error {
	windowsInstances := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: wiparser.InstanceConfigMap,
		Namespace: r.watchNamespace}}
	var errs []error
	for _, node := range nodes.Items {
		// Check for instances associated with this node based on ConfigMap membership.
		// Nodes that are still in the ConfigMap are always preserved, regardless of
		// whether their most recent update succeeded or failed.
		if hasAssociatedInstance(node.Status.Addresses, instances) {
			continue
		}

		// No instance found in the ConfigMap for this node — the administrator
		// removed it, so deconfigure and delete the node from the cluster.
		if err := r.deconfigureInstance(ctx, &node); err != nil {
			r.log.Error(err, "error deconfiguring instance, will continue with remaining nodes",
				"node", node.GetName())
			errs = append(errs, fmt.Errorf("unable to deconfigure instance with node %s: %w", node.GetName(), err))
			continue
		}
		r.recorder.Eventf(windowsInstances, core.EventTypeNormal, "InstanceTeardown",
			"Deconfigured node with addresses %v", node.Status.Addresses)
	}
	return errors.Join(errs...)
}

// hasAssociatedInstance returns true if any of the given addresses is associated with any instance in the given slice.
// The instance's network address must be a valid IPv4 address or resolve to one.
func hasAssociatedInstance(nodeAddresses []core.NodeAddress, instances []*instance.Info) bool {
	for _, nodeAddress := range nodeAddresses {
		for _, instanceInfo := range instances {
			// Direct match node network address whether it is a DNS name or an IP address
			if nodeAddress.Address == instanceInfo.Address || nodeAddress.Address == instanceInfo.IPv4Address {
				return true
			}
		}
		// Reverse lookup on node IP trying to find a match to an instance specified by DNS entry
		if parseAddr := net.ParseIP(nodeAddress.Address); parseAddr != nil {
			dnsAddresses, err := net.LookupAddr(nodeAddress.Address)
			if err != nil {
				// skip node's address without reverse lookup records
				continue
			}
			for _, dns := range dnsAddresses {
				for _, instanceInfo := range instances {
					if dns == instanceInfo.Address {
						return true
					}
				}
			}
		}
	}
	return false
}

// mapToInstancesConfigMap fulfills the MapFn type, while always returning a request to the windows-instance ConfigMap
func (r *ConfigMapReconciler) mapToInstancesConfigMap(_ context.Context, _ client.Object) []reconcile.Request {
	return []reconcile.Request{{
		NamespacedName: kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: wiparser.InstanceConfigMap},
	}}
}

// mapToServicesConfigMap fulfills the MapFn type, while always returning a request to the windows-services ConfigMap
func (r *ConfigMapReconciler) mapToServicesConfigMap(_ context.Context, _ client.Object) []reconcile.Request {
	return []reconcile.Request{{
		NamespacedName: kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: servicescm.Name},
	}}
}

// EnsureWICDRBAC ensures the WICD RBAC resources exist as expected
func (r *ConfigMapReconciler) EnsureWICDRBAC(ctx context.Context) error {
	if err := r.ensureWICDRoleBinding(ctx); err != nil {
		return err
	}
	return r.ensureWICDClusterRoleBinding(ctx)
}

// ensureWICDRoleBinding ensures the WICD RoleBinding resource exists as expected.
// Creates it if it doesn't exist, deletes and re-creates it if it exists with improper spec.
func (r *ConfigMapReconciler) ensureWICDRoleBinding(ctx context.Context) error {
	existingRB, err := r.k8sclientset.RbacV1().RoleBindings(r.watchNamespace).Get(ctx, wicdRBACResourceName,
		meta.GetOptions{})
	if err != nil && !k8sapierrors.IsNotFound(err) {
		return fmt.Errorf("unable to get RoleBinding %s/%s: %w", r.watchNamespace, wicdRBACResourceName, err)
	}

	expectedRB := &rbac.RoleBinding{
		ObjectMeta: meta.ObjectMeta{
			Name: wicdRBACResourceName,
		},
		RoleRef: rbac.RoleRef{
			APIGroup: rbac.GroupName,
			Kind:     "Role",
			Name:     wicdRBACResourceName,
		},
		Subjects: []rbac.Subject{{
			Kind:      rbac.ServiceAccountKind,
			Name:      wicdRBACResourceName,
			Namespace: r.watchNamespace,
		}},
	}
	if err == nil {
		// check if existing RoleBinding's contents are as expected, delete it if not
		if existingRB.RoleRef.Name == expectedRB.RoleRef.Name &&
			reflect.DeepEqual(existingRB.Subjects, expectedRB.Subjects) {
			return nil
		}
		err = r.k8sclientset.RbacV1().RoleBindings(r.watchNamespace).Delete(ctx, wicdRBACResourceName,
			meta.DeleteOptions{})
		if err != nil {
			return fmt.Errorf("unable to delete RoleBinding %s/%s: %w", r.watchNamespace, wicdRBACResourceName, err)
		}
		r.log.Info("Deleted malformed resource", "RoleBinding",
			kubeTypes.NamespacedName{Namespace: existingRB.Namespace, Name: existingRB.Name},
			"RoleRef", existingRB.RoleRef.Name, "Subjects", existingRB.Subjects)
	}
	// create proper resource if it does not exist
	createdRB, err := r.k8sclientset.RbacV1().RoleBindings(r.watchNamespace).Create(ctx, expectedRB,
		meta.CreateOptions{})
	if err != nil {
		return fmt.Errorf("unable to create RoleBinding %s/%s: %w", r.watchNamespace, wicdRBACResourceName, err)
	}
	r.log.Info("Created resource", "RoleBinding",
		kubeTypes.NamespacedName{Namespace: createdRB.Namespace, Name: createdRB.Name},
		"RoleRef", createdRB.RoleRef.Name, "Subjects", createdRB.Subjects)

	return nil
}

// ensureWICDClusterRoleBinding ensures the WICD ClusterRoleBinding resource exists as expected.
// Creates it if it doesn't exist, deletes and re-creates it if it exists with improper spec.
func (r *ConfigMapReconciler) ensureWICDClusterRoleBinding(ctx context.Context) error {
	existingCRB, err := r.k8sclientset.RbacV1().ClusterRoleBindings().Get(ctx, wicdRBACResourceName,
		meta.GetOptions{})
	if err != nil && !k8sapierrors.IsNotFound(err) {
		return err
	}

	expectedCRB := &rbac.ClusterRoleBinding{
		ObjectMeta: meta.ObjectMeta{
			Name: wicdRBACResourceName,
		},
		RoleRef: rbac.RoleRef{
			APIGroup: rbac.GroupName,
			Kind:     "ClusterRole",
			Name:     wicdRBACResourceName,
		},
		Subjects: []rbac.Subject{{
			Kind:      rbac.ServiceAccountKind,
			Name:      wicdRBACResourceName,
			Namespace: r.watchNamespace,
		}},
	}
	if err == nil {
		// check if existing ClusterRoleBinding's contents are as expected, delete it if not
		if existingCRB.RoleRef.Name == expectedCRB.RoleRef.Name &&
			reflect.DeepEqual(existingCRB.Subjects, expectedCRB.Subjects) {
			return nil
		}
		err = r.k8sclientset.RbacV1().ClusterRoleBindings().Delete(ctx, wicdRBACResourceName,
			meta.DeleteOptions{})
		if err != nil {
			return err
		}
		r.log.Info("Deleted malformed resource", "ClusterRoleBinding", existingCRB.Name,
			"RoleRef", existingCRB.RoleRef.Name, "Subjects", existingCRB.Subjects)

		r.log.Info("Process will restart to reconcile resources")
		defer os.Exit(1)
	}
	// create proper resource if it does not exist
	createdCRB, err := r.k8sclientset.RbacV1().ClusterRoleBindings().Create(ctx, expectedCRB, meta.CreateOptions{})
	if err == nil {
		r.log.Info("Created resource", "ClusterRoleBinding", createdCRB.Name,
			"RoleRef", createdCRB.RoleRef.Name, "Subjects", createdCRB.Subjects)
	}
	return err
}

// SetupWithManager sets up the controller with the Manager.
func (r *ConfigMapReconciler) SetupWithManager(mgr ctrl.Manager) error {
	configMapPredicate := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return r.isValidConfigMap(e.Object)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return r.isValidConfigMap(e.ObjectNew)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return r.isValidConfigMap(e.Object)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return r.isValidConfigMap(e.Object)
		},
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&core.ConfigMap{}, builder.WithPredicates(configMapPredicate)).
		Watches(&core.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapToInstancesConfigMap),
			builder.WithPredicates(outdatedWindowsNodePredicate(true))).
		Watches(&core.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapToServicesConfigMap),
			builder.WithPredicates(windowsNodeVersionChangePredicate())).
		Watches(&mcfgv1.MachineConfig{}, handler.EnqueueRequestsFromMapFunc(r.mapToServicesConfigMap),
			builder.WithPredicates(machineConfigCreatedPredicate())).
		Complete(r)
}

func machineConfigCreatedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return strings.HasPrefix(e.Object.GetName(), ignition.RenderedWorkerPrefix)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			return false
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return false
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return false
		},
	}
}

// isValidConfigMap returns true if the ConfigMap object is the InstanceConfigMap or a WMCO-managed ConfigMap
func (r *ConfigMapReconciler) isValidConfigMap(o client.Object) bool {
	return o.GetNamespace() == r.watchNamespace &&
		(o.GetName() == wiparser.InstanceConfigMap || o.GetName() == servicescm.Name ||
			(r.proxyEnabled && o.GetName() == certificates.ProxyCertsConfigMap))
}

// createServicesConfigMap creates a valid ServicesConfigMap and returns it
func (r *ConfigMapReconciler) createServicesConfigMap(ctx context.Context) (*core.ConfigMap, error) {
	windowsServices, err := servicescm.Generate(servicescm.Name, r.watchNamespace, r.servicesManifest)
	if err != nil {
		return nil, err
	}

	if err = r.client.Create(ctx, windowsServices); err != nil {
		return nil, err
	}
	r.log.Info("Created", "ConfigMap", kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: servicescm.Name})
	return windowsServices, nil
}

// createServicesConfigMapOnBootup creates a valid ServicesConfigMap
// ConfigMapReconciler.createServicesConfigMap() cannot be used in its stead as the cache has not been
// populated yet, which is why the typed client is used here as it calls the API server directly.
func (r *ConfigMapReconciler) createServicesConfigMapOnBootup(ctx context.Context) error {
	windowsServices, err := servicescm.Generate(servicescm.Name, r.watchNamespace, r.servicesManifest)
	if err != nil {
		return err
	}
	cm, err := r.k8sclientset.CoreV1().ConfigMaps(r.watchNamespace).Create(ctx, windowsServices,
		meta.CreateOptions{})
	if err != nil {
		return err
	}
	r.log.Info("Created", "ConfigMap", kubeTypes.NamespacedName{Namespace: cm.Namespace, Name: cm.Name})
	return nil
}

// EnsureServicesConfigMapExists ensures that the ServicesConfigMap is present and valid on operator bootup
func (r *ConfigMapReconciler) EnsureServicesConfigMapExists(ctx context.Context) error {
	windowsServices, err := r.k8sclientset.CoreV1().ConfigMaps(r.watchNamespace).Get(ctx, servicescm.Name,
		meta.GetOptions{})
	if err != nil {
		if k8sapierrors.IsNotFound(err) {
			// If ConfigMap is not found, create it and return
			return r.createServicesConfigMapOnBootup(ctx)
		}
		return err
	}

	data, err := servicescm.Parse(windowsServices.Data)
	if err == nil && data.ValidateExpectedContent(r.servicesManifest) == nil {
		// data exists in expected state, do nothing
		return nil
	}

	// Delete and re-create the ConfigMap with the proper values
	if err = r.k8sclientset.CoreV1().ConfigMaps(r.watchNamespace).Delete(ctx, windowsServices.Name,
		meta.DeleteOptions{}); err != nil {
		return err
	}
	r.log.Info("Deleted invalid resource", "ConfigMap",
		kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: servicescm.Name})
	return r.createServicesConfigMapOnBootup(ctx)
}

// createProxyCertsCM creates the trusted CA ConfigMap with the expected spec
func (r *ConfigMapReconciler) createProxyCertsCM(ctx context.Context) error {
	trustedCA := &core.ConfigMap{ObjectMeta: meta.ObjectMeta{Name: certificates.ProxyCertsConfigMap,
		Namespace: r.watchNamespace, Labels: map[string]string{InjectionRequestLabel: "true"}}}
	_, err := r.k8sclientset.CoreV1().ConfigMaps(r.watchNamespace).Create(ctx, trustedCA, meta.CreateOptions{})
	if err != nil {
		return err
	}
	r.log.Info("Created", "ConfigMap", kubeTypes.NamespacedName{Namespace: trustedCA.Namespace, Name: trustedCA.Name})
	return nil
}

// reconcileProxyCerts ensures the resources that hold the CA are valid and available for import onto Windows instances
func (r *ConfigMapReconciler) reconcileProxyCerts(ctx context.Context, trustedCA *core.ConfigMap) error {
	if err := r.ensureProxyCertsCMIsValid(ctx, trustedCA.GetLabels()[InjectionRequestLabel]); err != nil {
		return err
	}
	return r.ensureTrustedCABundleInNodes(ctx)
}

// ensureTrustedCABundleInNodes copies over the trust CA bundle onto each Windows instance in the cluster
func (r *ConfigMapReconciler) ensureTrustedCABundleInNodes(ctx context.Context) error {
	winNodes := &core.NodeList{}
	if err := r.client.List(ctx, winNodes, client.MatchingLabels{core.LabelOSStable: "windows"}); err != nil {
		return fmt.Errorf("error listing nodes: %w", err)
	}
	for _, node := range winNodes.Items {
		if err := r.ensureTrustedCABundleInNode(ctx, node); err != nil {
			return fmt.Errorf("error ensuring trusted CA bundle is up-to-date on node %s: %w", node.Name, err)
		}
	}
	return nil
}

// ensureTrustedCABundleInNode places the trusted CA bundle data into a file on the given node
func (r *ConfigMapReconciler) ensureTrustedCABundleInNode(ctx context.Context, node core.Node) error {
	winInstance, err := r.instanceFromNode(ctx, &node)
	if err != nil {
		return err
	}
	nc, err := nodeconfig.NewNodeConfig(ctx, r.client, r.k8sclientset, r.clusterServiceCIDR, r.watchNamespace,
		winInstance, r.signer, nil, nil, r.platform)
	if err != nil {
		return fmt.Errorf("failed to create new nodeconfig: %w", err)
	}
	defer func() {
		err := nc.Close()
		if err != nil {
			r.log.Info("WARNING: error closing nodeconfig", "error", err.Error())
		}
	}()
	return nc.SyncTrustedCABundle(ctx)
}

// ensureProxyCertsCMIsValid ensures the trusted CA ConfigMap has the expected injection request. Patches the object if not.
func (r *ConfigMapReconciler) ensureProxyCertsCMIsValid(ctx context.Context, injectionRequestVal string) error {
	if injectionRequestVal == "true" {
		// ConfigMap exists as expected, nothing to do
		return nil
	}
	var labelPatch = []*patch.JSONPatch{
		patch.NewJSONPatch("add", "/metadata/labels", map[string]string{InjectionRequestLabel: "true"}),
	}
	patchData, err := json.Marshal(labelPatch)
	if err != nil {
		return fmt.Errorf("unable to generate patch request body for label %s: %w", InjectionRequestLabel, err)
	}

	if _, err = r.k8sclientset.CoreV1().ConfigMaps(r.watchNamespace).Patch(ctx,
		certificates.ProxyCertsConfigMap, kubeTypes.JSONPatchType, patchData, meta.PatchOptions{}); err != nil {
		return fmt.Errorf("unable to apply patch %s to resource %s/%s: %w", patchData, r.watchNamespace,
			certificates.ProxyCertsConfigMap, err)
	}
	r.log.Info("Patched", "ConfigMap", kubeTypes.NamespacedName{Namespace: r.watchNamespace, Name: certificates.ProxyCertsConfigMap})
	return nil
}

// EnsureTrustedCAConfigMapExists ensures the trusted CA ConfigMap exists as expected.
// Creates it if it doesn't exist, patches it if it exists with improper spec.
func (r *ConfigMapReconciler) EnsureTrustedCAConfigMapExists(ctx context.Context) error {
	trustedCA, err := r.k8sclientset.CoreV1().ConfigMaps(r.watchNamespace).Get(ctx,
		certificates.ProxyCertsConfigMap, meta.GetOptions{})
	if err != nil {
		if !k8sapierrors.IsNotFound(err) {
			return err
		}
		return r.createProxyCertsCM(ctx)
	}
	return r.ensureProxyCertsCMIsValid(ctx, trustedCA.GetLabels()[InjectionRequestLabel])
}

// generateServicesManifest generates and regenerates the services manifest.
// this gets called when the configmap reconciler is first created, to create the services manifest,
// and also when the rendered-worker configmap is changed, to regenerate it.
func generateServicesManifest(ctx context.Context, client client.Client, port string, platform oconfig.PlatformType) (*servicescm.Data, error) {
	// Fetch the infrastructure object to get the API server endpoint
	infra := &oconfig.Infrastructure{}
	if err := client.Get(ctx, kubeTypes.NamespacedName{Name: "cluster"}, infra); err != nil {
		return nil, fmt.Errorf("unable to get cluster infrastructure: %w", err)
	}

	apiServerEndpoint := infra.Status.APIServerInternalURL
	if apiServerEndpoint == "" {
		return nil, fmt.Errorf("APIServerInternalURL is not set in infrastructure")
	}

	ign, err := ignition.New(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("error creating ignition object: %w", err)
	}
	argsFromIgnition, err := ign.GetKubeletArgs()
	if err != nil {
		return nil, fmt.Errorf("Error getting kubelet args from ignition: %w", err)
	}
	svcData, err := services.GenerateManifest(argsFromIgnition, apiServerEndpoint, port, platform,
		ctrl.Log.V(1).Enabled())
	if err != nil {
		return nil, fmt.Errorf("error generating expected Windows service state: %w", err)
	}
	return svcData, nil
}

// unwrapJoined recursively extracts individual errors from a joined error
// (errors.Join). Nested joins are flattened so that every leaf error is
// returned, preventing errors.As from matching an UpgradeLimitExceededError
// buried inside an inner join and discarding sibling real failures.
func unwrapJoined(err error) []error {
	type joinedError interface {
		Unwrap() []error
	}
	je, ok := err.(joinedError)
	if !ok {
		return []error{err}
	}
	var result []error
	for _, inner := range je.Unwrap() {
		result = append(result, unwrapJoined(inner)...)
	}
	return result
}
