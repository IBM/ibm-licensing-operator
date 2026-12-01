//
// Copyright 2023 IBM Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package controllers

import (
	"context"
	"fmt"
	"os"
	"reflect"
	goruntime "runtime"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	routev1 "github.com/openshift/api/route/v1"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apieq "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metaErrors "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	rhmp "github.com/IBM/ibm-licensing-operator/pkg/rhmp/v1beta1"

	operatorv1alpha1 "github.com/IBM/ibm-licensing-operator/api/v1alpha1"
	res "github.com/IBM/ibm-licensing-operator/controllers/resources"
	"github.com/IBM/ibm-licensing-operator/controllers/resources/service"
)

type reconcileLSFunctionType = func(*operatorv1alpha1.IBMLicensing) (reconcile.Result, error)

const (
	// UmsExcludeNamespaceConfigMapName is the name of the ConfigMap that UMS instances create
	// to publish their excludeNamespace value to the licensing operator
	UmsExcludeNamespaceConfigMapName = "ibm-licensing-external-config"

	// key in the UMS ConfigMap that holds the excludeNamespace value
	umsExcludeNamespaceDataKey = "excludeNamespace"

	/* appsDomainDiscoveryRequeueDelay is the interval between requeues while waiting
	for OpenShift admission to assign a host to the probe Route used for apps-domain discovery. */
	appsDomainDiscoveryRequeueDelay = 3 * time.Second
)

func (r *IBMLicensingReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := res.UpdateCacheClusterExtensions(mgr.GetAPIReader(), r.Log); err != nil {
		r.Log.Error(err, "Error during checking K8s API")
	}

	if cap(r.NamespaceScopeSemaphore) != 1 {
		panic("NamespaceScopeSemaphore must have capacity 1!")
	}

	watcher := ctrl.NewControllerManagedBy(mgr).
		For(&operatorv1alpha1.IBMLicensing{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Watches(
			&corev1.ConfigMap{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAllIBMLicensing),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetName() == UmsExcludeNamespaceConfigMapName
			})),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueAllIBMLicensing),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetNamespace() == r.OperatorNamespace &&
					obj.GetName() == service.LicenseServiceInternalCertName
			})),
		)

	if res.IsGatewayAPI {
		watcher = watcher.
			Owns(&gatewayv1.Gateway{}).
			Owns(&gatewayv1.HTTPRoute{})
	}

	if res.IsBackendTLSPolicyAPI {
		watcher = watcher.
			Owns(&gatewayv1.BackendTLSPolicy{})
	}

	return watcher.Complete(r)
}

/*
returns reconcile requests for all IBMLicensing instances
used as a Watch handler so that any change to a watched resource (e.g. UMS exclude-namespace ConfigMap,
or Service CA internal cert Secret) triggers a reconcile of every IBMLicensing CR on the cluster
*/
func (r *IBMLicensingReconciler) enqueueAllIBMLicensing(_ context.Context, _ client.Object) []reconcile.Request {
	ibmLicensingList := &operatorv1alpha1.IBMLicensingList{}
	if err := r.Client.List(context.TODO(), ibmLicensingList); err != nil {
		r.Log.Error(err, "Failed to list IBMLicensing instances for reconcile trigger")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(ibmLicensingList.Items))
	for _, item := range ibmLicensingList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: item.Name, Namespace: item.Namespace},
		})
	}
	return requests
}

func (r *IBMLicensingReconciler) createDefaultInstanceAfterCheck() error {
	reqLogger := r.Log.WithValues("action", "Default IBMLicensing instance creation")
	ibmLicensing := service.GetDefaultIBMLicensing(r.OperatorNamespace)
	err := r.Client.Create(context.TODO(), &ibmLicensing)
	if err != nil && !apierrors.IsAlreadyExists(err) {
		reqLogger.Error(err, "Failure.")
		return err
	}
	reqLogger.Info("Success.")
	return nil
}

func (r *IBMLicensingReconciler) CreateDefaultInstance(checkIfInstancesExist bool) error {
	reqLogger := r.Log.WithValues("action", "Default IBMLicensing instance existence check")
	// need to check if any instance already exists
	if checkIfInstancesExist {
		// Fetch all IBMLicensing instances
		// Check if there are already IBMLicensing instances created
		ibmLicensingList := &operatorv1alpha1.IBMLicensingList{}
		if err := r.Reader.List(context.TODO(), ibmLicensingList); err != nil {
			// no need to check IsNotFound error as the list will always return but items can be empty
			reqLogger.Error(err, "Failure.")
			return err
		}
		if len(ibmLicensingList.Items) > 0 {
			reqLogger.Info("There are instances present in cluster.")
			return nil
		}
	}
	return r.createDefaultInstanceAfterCheck()
}

// blank assignment to verify that IBMLicensingReconciler implements reconcile.Reconciler
var _ reconcile.Reconciler = &IBMLicensingReconciler{}

// IBMLicensingReconciler reconciles a IBMLicensing object
type IBMLicensingReconciler struct {
	// This client, initialized using mgr.Client() above, is a split client
	// that reads objects from the cache and writes to the apiserver
	client.Client
	client.Reader
	Log                     logr.Logger
	Scheme                  *runtime.Scheme
	Recorder                record.EventRecorder
	OperatorNamespace       string
	NamespaceScopeSemaphore chan bool
	OperandRequestsEnabled  bool
}

// //kubebuilder:rbac:namespace=ibm-licensing,groups=,resources=pod,verbs=get;list;watch;create;update;patch;delete

// Reconcile reads that state of the cluster for a IBMLicensing object and makes changes based on the state read
// and what is in the IBMLicensing.Spec
// Note:
// The Controller will requeue the Request to be processed again if the returned error is non-nil or
// Result.Requeue is true, otherwise upon completion it will remove the work from the queue.

// +kubebuilder:rbac:namespace=ibm-licensing,groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=ibm-licensing,groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;create;watch;list;delete;update
// +kubebuilder:rbac:namespace=ibm-licensing,groups=route.openshift.io,resources=routes;routes/custom-host,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=ibm-licensing,groups=marketplace.redhat.com,resources=meterdefinitions,verbs=get;list;create;update;watch
// +kubebuilder:rbac:namespace=ibm-licensing,groups=gateway.networking.k8s.io,resources=gateways;httproutes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=ibm-licensing,groups=gateway.networking.k8s.io,resources=backendtlspolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=ibm-licensing,groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=ibm-licensing,groups="",resources=services;services/finalizers;events;configmaps;secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:namespace=ibm-licensing,groups="",resources=pods,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:namespace=ibm-licensing,groups="",resources=namespaces;serviceaccounts,verbs=get;list;watch
// +kubebuilder:rbac:groups=operator.openshift.io,resources=servicecas,verbs=list
// +kubebuilder:rbac:groups=operator.ibm.com,resources=ibmlicensings;ibmlicensings/status;ibmlicensings/finalizers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=ibm-licensing-external-config,verbs=get;list;watch

func (r *IBMLicensingReconciler) Reconcile(_ context.Context, req reconcile.Request) (reconcile.Result, error) {

	reqLogger := r.Log.WithValues("ibmlicensing", req.NamespacedName)
	reqLogger.Info("Reconciling IBMLicensing")
	goruntime.GC()

	if err := res.UpdateCacheClusterExtensions(r.Reader, reqLogger); err != nil {
		reqLogger.Error(err, "Error during checking K8s API")
	}

	// Fetch all IBMLicensing instances
	ibmLicensingList := &operatorv1alpha1.IBMLicensingList{}
	if err := r.Client.List(context.TODO(), ibmLicensingList); err != nil {
		// Error when looking for IMBLicensing objects - requeue
		reqLogger.Error(err, "Couldn't retrieve IBMLicensing objects. Retrying.")
		return reconcile.Result{}, err
	}

	// found instance will be empty if no LS instance was found and creating default one
	var foundInstance *operatorv1alpha1.IBMLicensing

	if len(ibmLicensingList.Items) == 0 {
		reqLogger.Info("The instance seems to have been deleted, creating default one to try to assure compliance.")
		err := r.CreateDefaultInstance(false)
		return reconcile.Result{}, err
	}
	for _, item := range ibmLicensingList.Items {
		if item.Name == req.Name {
			// golang way to have iterated value stored in pointer
			item := item
			foundInstance = &item
		}
	}

	if foundInstance == nil {
		reqLogger.Info("Did not find request name in instances, probably it was deleted.")
		if !hasIBMLicensingListActiveInstance(ibmLicensingList) {
			return reconcile.Result{}, r.findAndMarkActiveIBMLicensing(ibmLicensingList)
		}
		return reconcile.Result{}, nil
	}

	// Check if there are any active CR or if they are properly marked (field .State)
	if !hasIBMLicensingListActiveInstance(ibmLicensingList) || foundInstance.Status.State == "" {
		err := r.findAndMarkActiveIBMLicensing(ibmLicensingList)
		if err != nil {
			reqLogger.Error(err, "Failed to update IBMLicensing CR status.")
			return reconcile.Result{}, err
		}
		return reconcile.Result{Requeue: true}, nil
	}

	// Ignore reconciliation if CR is 'inactive'
	if foundInstance.Status.State == service.InactiveCRState {
		reqLogger.Info("Ignoring reconciliation because its status is " + foundInstance.Status.State)
		return reconcile.Result{}, nil
	}

	instance := foundInstance.DeepCopy()

	// OperandRequest support is wired at operator startup, so a change to the features.operandRequestsEnabled flag can only take effect after a restart.
	// Restart the operator when the desired setting no longer matches the one the process started with
	if desiredOperandRequests := instance.Spec.IsOperandRequestsEnabled(); desiredOperandRequests != r.OperandRequestsEnabled {
		reqLogger.Info("OperandRequest support setting changed; restarting operator to re-evaluate startup wiring",
			"running", r.OperandRequestsEnabled, "desired", desiredOperandRequests)
		os.Exit(0)
	}

	err := service.UpdateVersion(r.Client, instance)
	if err != nil {
		reqLogger.Error(err, "Can not update version in CR")
	}

	err = instance.Spec.FillDefaultValues(reqLogger, res.IsServiceCAAPI, res.IsRouteAPI, res.RHMPEnabled,
		res.IsAlertingEnabledByDefault, r.OperatorNamespace)
	if err != nil {
		return reconcile.Result{}, err
	}

	if instance.Spec.GatewayOptions == nil {
		instance.Spec.GatewayOptions = &operatorv1alpha1.IBMLicensingGatewayOptions{}
		isOCPCluster := res.IsRouteAPI || res.IsServiceCAAPI
		instance.Spec.GatewayOptions.EnableGatewayAPIOpenshift = isOCPCluster
	} else {
		isOCPCluster := res.IsRouteAPI || res.IsServiceCAAPI
		if !isOCPCluster && instance.Spec.GatewayOptions.EnableGatewayAPIOpenshift {
			reqLogger.Info("Warning: enableGatewayAPIOpenshift is set to true on non-OpenShift cluster. This flag is ignored on Kubernetes clusters where Gateway API logging is always enabled.")
		}
	}

	// Validate Software Central configuration
	if instance.Spec.IsSoftwareCentralEnabled() && instance.Spec.SoftwareCentral.EntitlementKeySecret == "" {
		return reconcile.Result{}, fmt.Errorf("spec.softwareCentral.entitlementKeySecret must be set when Software Central integration is enabled")
	}

	r.controllerStatus(instance)

	reqLogger.Info("got IBM License Service application, version=" + instance.Spec.Version)

	if err = r.mergeExcludeNamespacesFromUmsConfigMaps(instance, reqLogger); err != nil {
		reqLogger.Error(err, "Failed to read UMS exclude-namespace ConfigMaps, proceeding with existing excludeNamespace value")
	}

	var recResult reconcile.Result

	recResult, err = r.attachSpecLabelsAndAnnotations(instance, instance, &reqLogger)
	if err != nil || recResult.Requeue {
		return recResult, err
	}

	reconcileFunctions := []interface{}{
		r.reconcileAPISecretToken,
		r.reconcileUploadToken,
		r.reconcileDefaultReaderToken,
		r.reconcileServiceAccountToken,
		r.reconcileServices,
		r.reconcileRouteWithoutCertificates,
		r.reconcileCertificateSecrets,
		r.reconcileRouteWithCertificates,
		r.reconcileConfigMaps,
		r.reconcileDeployment,
		r.reconcileNetworkPolicy,
		r.reconcileExposure,
		r.reconcileRHMPServiceMonitor,
		r.reconcileAlertingServiceMonitor,
		r.reconcileMeterDefinition,
	}

	recResult, err = r.runReconcileFunctions(instance, reconcileFunctions)
	if err != nil || recResult.Requeue {
		return recResult, err
	}

	// Using 1-size channel
	// Tries sending data to the channel. If it fails, attempts to clear the channel
	select {
	case r.NamespaceScopeSemaphore <- foundInstance.Spec.IsNamespaceScopeEnabled():
	default:
		// This select prevents race condition, should the channel be cleared in the meantime
		select {
		case <-r.NamespaceScopeSemaphore:
		default:
		}
		// Sends current data. At this point channel will contain only the newest data, without race conditions
		r.NamespaceScopeSemaphore <- foundInstance.Spec.IsNamespaceScopeEnabled()
	}

	// Update status logic, using foundInstance, because we do not want to add filled default values to yaml
	return r.updateStatus(foundInstance, reqLogger)
}

// runReconcileFunctions runs the steps in order and stops at the first error or requeue.
// A failed step is also reported as a Warning event on the CR, so the cause is visible with kubectl describe
// or in Argo CD, not only in the operator log.
func (r *IBMLicensingReconciler) runReconcileFunctions(instance *operatorv1alpha1.IBMLicensing,
	reconcileFunctions []interface{}) (reconcile.Result, error) {
	for _, reconcileFunction := range reconcileFunctions {
		recResult, err := reconcileFunction.(reconcileLSFunctionType)(instance)
		if err != nil && !apierrors.IsConflict(err) {
			r.Recorder.Event(instance, corev1.EventTypeWarning, "ReconcileFailed", err.Error())
		}
		if err != nil || recResult.Requeue {
			return recResult, err
		}
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) findAndMarkActiveIBMLicensing(ibmlicensingList *operatorv1alpha1.IBMLicensingList) error {
	if len(ibmlicensingList.Items) == 0 {
		return nil
	}

	// Sort by creation timestamp
	sort.SliceStable(ibmlicensingList.Items, func(i, j int) bool {
		return ibmlicensingList.Items[i].ObjectMeta.CreationTimestamp.Time.Before(ibmlicensingList.Items[j].ObjectMeta.CreationTimestamp.Time)
	})

	// First element is oldest one and should only be active
	initialInstance := ibmlicensingList.Items[0]

	var cr operatorv1alpha1.IBMLicensing
	// Mark all CRs states depending on their creation time
	for _, cr = range ibmlicensingList.Items {
		// Only firstly created instance is marked as 'active' and will be reconciled
		if cr.UID == initialInstance.UID {
			r.Log.Info("Due to having first creation timestamp the active IBMLicensing instance CR is named: " + cr.Name)
			cr.Status.State = service.ActiveCRState
		} else {
			// CR should be marked as 'inactive' and ignored during next reconciliation
			r.Log.Error(nil, fmt.Sprintf(
				`There's more than one IBMLicensing Custom Resource created.
				IBM License Service configuration is stored in the %s Custom Resource, other Custom Resources are ignored.
				You can safely go to the Custom Resource Definitions view, select IBMLicensings, backup the YAML definitions of ignored Custom Resources,
				and delete them from the cluster to prevent this error to appear again.
				These ignored Custom Resources have no effect on the IBM License Service operation.
				%s will be ignored and set as inactive.`, initialInstance.Name, cr.Name))
			if cr.Status.State != service.InactiveCRState {
				cr.Status.State = service.InactiveCRState
			}
		}
		err := r.Client.Status().Update(context.TODO(), &cr)
		if err != nil {
			return err
		}
	}

	return nil
}

func hasIBMLicensingListActiveInstance(ibmlicensingList *operatorv1alpha1.IBMLicensingList) bool {
	// Iterate over the ibmlicensingList items and check if there is any active CR
	for _, s := range ibmlicensingList.Items {
		if s.Status.State == service.ActiveCRState {
			return true
		}
	}
	return false
}

func (r *IBMLicensingReconciler) updateStatus(instance *operatorv1alpha1.IBMLicensing, reqLogger logr.Logger) (reconcile.Result, error) {
	podList := &corev1.PodList{}
	listOpts := []client.ListOption{
		client.InNamespace(instance.Spec.InstanceNamespace),
		client.MatchingLabels(service.LabelsForLicensingPod(instance)),
	}
	if err := r.Client.List(context.TODO(), podList, listOpts...); err != nil {
		reqLogger.Error(err, "Failed to list pods")
		return reconcile.Result{}, err
	}

	var podStatuses []corev1.PodStatus
	for _, pod := range podList.Items {
		if pod.Status.Conditions != nil {
			i := 0
			for _, podCondition := range pod.Status.Conditions {
				if (podCondition.LastProbeTime == metav1.Time{Time: time.Time{}}) {
					// Time{} is treated as null and causes error at status update so value need to be changed to some other default empty value
					pod.Status.Conditions[i].LastProbeTime = metav1.Time{
						Time: time.Unix(0, 1),
					}
				}
				i++
			}
		}
		podStatuses = append(podStatuses, pod.Status)

		pod := pod // Avoid implicit memory aliasing in for loop
		result, err := r.attachSpecLabelsAndAnnotations(instance, &pod, &reqLogger)
		if err != nil || result.Requeue {
			return result, err
		}
	}

	var featuresStatuses operatorv1alpha1.IBMLicensingFeaturesStatus

	var rhmpEnabled bool
	if instance.Spec.RHMPEnabled == nil {
		rhmpEnabled = res.RHMPEnabled
	} else {
		rhmpEnabled = *instance.Spec.RHMPEnabled
	}

	featuresStatuses.RHMPEnabled = &rhmpEnabled

	if !apieq.Semantic.DeepEqual(podStatuses, instance.Status.LicensingPods) || !apieq.Semantic.DeepEqual(featuresStatuses, instance.Status.Features) {
		reqLogger.Info("Updating IBMLicensing status")
		instance.Status.LicensingPods = podStatuses
		instance.Status.Features = featuresStatuses
		err := r.Client.Status().Update(context.TODO(), instance)
		if err != nil {
			reqLogger.Info("Failed to update pod status, this does not affect License Service")
		}
	}

	reqLogger.Info("reconcile all done")
	return reconcile.Result{}, nil
}

/*
Attach labels from .spec.labels YAML path of the IBMLicensing resource to the given (found) resource object.

Should be called either before any `Get` calls, such as the resource existence checks. Requires a found resource
(which would have been fetched via `Get`) and will preserve existing labels.

In its current state, may be somewhat costly in terms of performance. Copy and `UpdateResources` calls can be replaced
with an `Update` call on the resource if needed.
*/
func (r *IBMLicensingReconciler) attachSpecLabelsAndAnnotations(
	instance *operatorv1alpha1.IBMLicensing,
	resource res.ResourceObject,
	reqLogger *logr.Logger,
) (reconcile.Result, error) {
	expectedResource := resource
	shouldAttachLabels := false
	shouldAttachAnnotations := false

	if instance.Spec.Labels != nil {
		// Include or override all spec keys with spec labels (on a variable, to override resource labels later)
		resourceLabels := resource.GetLabels()
		if resourceLabels == nil {
			resourceLabels = instance.Spec.Labels
			shouldAttachLabels = true
		} else {
			// Set flag only in case of a mismatch between spec and resource labels
			for key, value := range instance.Spec.Labels {
				if resourceLabels[key] != value {
					resourceLabels[key] = value
					shouldAttachLabels = true
				}
			}
		}

		if shouldAttachLabels {
			expectedResource.SetLabels(resourceLabels)
		}
	}

	if instance.Spec.Annotations != nil {
		// Include or override all spec keys with annotations (on a variable, to override resource annotations later)
		resourceAnnotations := resource.GetAnnotations()
		if resourceAnnotations == nil {
			resourceAnnotations = instance.Spec.Annotations
			shouldAttachAnnotations = true
		} else {
			// Set flag only in case of a mismatch between spec and resource annotations
			for key, value := range instance.Spec.Annotations {
				if resourceAnnotations[key] != value {
					resourceAnnotations[key] = value
					shouldAttachAnnotations = true
				}
			}
		}

		if shouldAttachAnnotations {
			expectedResource.SetAnnotations(resourceAnnotations)
		}
	}

	// Need to copy resource for the `UpdateResource` call
	if shouldAttachLabels || shouldAttachAnnotations {
		return res.UpdateResource(reqLogger, r.Client, expectedResource, resource)
	}

	return reconcile.Result{}, nil
}

/*
Attach labels from .spec.labels YAML path of the IBMLicensing resource to the given (expected) resource object.

Should be called before any `UpdateResources` function calls, in which case the labels are simply copied into
the given resource. Requires an expected resource (which will be used in `UpdateResources`) and will not preserve
existing labels.

The reasoning is that `UpdateResources` always overrides the found resource with the expected one, so there is no need
for any extra operations preserving the current state of (found) labels.
*/
func (r *IBMLicensingReconciler) attachSpecLabelsAndAnnotationsPrecedingUpdate(
	instance *operatorv1alpha1.IBMLicensing,
	resource res.ResourceObject,
) {
	// Include or override all spec keys with spec labels (directly on the reference)
	if instance.Spec.Labels != nil {
		resourceLabels := resource.GetLabels()
		if resourceLabels == nil {
			resource.SetLabels(instance.Spec.Labels)
		} else {
			for key, value := range instance.Spec.Labels {
				resourceLabels[key] = value
			}
		}
	}

	// Include or override all spec keys with spec annotations (directly on the reference)
	if instance.Spec.Annotations != nil {
		resourceAnnotations := resource.GetAnnotations()
		if resourceAnnotations == nil {
			resource.SetAnnotations(instance.Spec.Annotations)
		} else {
			for key, value := range instance.Spec.Annotations {
				resourceAnnotations[key] = value
			}
		}
	}
}

func (r *IBMLicensingReconciler) reconcileAPISecretToken(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileAPISecretToken", "Entry", "instance.GetName()", instance.GetName())
	expectedSecret, err := service.GetAPISecretToken(instance)
	if err != nil {
		reqLogger.Info("Failed to get expected secret")
		return reconcile.Result{
			Requeue:      true,
			RequeueAfter: time.Minute,
		}, err
	}
	foundSecret := &corev1.Secret{}

	result, err := r.reconcileResourceNamespacedExistence(instance, expectedSecret, foundSecret)
	if err != nil || result.Requeue {
		return result, err
	}

	return r.attachSpecLabelsAndAnnotations(instance, foundSecret, &reqLogger)
}

// default reader token is not created by default since kubernetes 1.24, we need to ensure it is always generated
// having two default reader tokens for previous k8s is not a problem, you can use either one, and both will be cleaned
func (r *IBMLicensingReconciler) reconcileDefaultReaderToken(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileDefaultReaderToken", "Entry", "instance.GetName()", instance.GetName())
	expectedSecret, err := service.GetDefaultReaderToken(instance)
	if err != nil {
		reqLogger.Info("Failed to get expected secret")
		return reconcile.Result{
			Requeue:      true,
			RequeueAfter: time.Minute,
		}, err
	}

	foundSecret := &corev1.Secret{}
	// When Kube RBAC auth is disabled the reader token serves no purpose.
	// Delete it if it exists so the cluster is left clean.
	if !instance.Spec.IsKubeRBACAuthEnabled() {
		return r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedSecret, foundSecret)
	}
	result, err := r.reconcileResourceNamespacedExistence(instance, expectedSecret, foundSecret)
	if err != nil || result.Requeue {
		return result, err
	}
	if expectedSecret.Annotations[service.ServiceAccountSecretAnnotationKey] !=
		foundSecret.Annotations[service.ServiceAccountSecretAnnotationKey] {
		err = r.Client.Delete(context.TODO(), foundSecret)
		if err != nil {
			reqLogger.Error(err, "Failed to delete ServiceAccount secret due to wrong annotations.")
			return reconcile.Result{}, err
		}
		return reconcile.Result{
			Requeue:      true,
			RequeueAfter: time.Minute,
		}, err
	}

	return r.attachSpecLabelsAndAnnotations(instance, foundSecret, &reqLogger)
}

func (r *IBMLicensingReconciler) reconcileServiceAccountToken(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileServiceAccountToken", "Entry", "instance.GetName()", instance.GetName())
	expectedSecret, err := service.GetServiceAccountSecret(instance)
	if err != nil {
		reqLogger.Info("Failed to get expected secret")
		return reconcile.Result{
			Requeue:      true,
			RequeueAfter: time.Minute,
		}, err
	}

	foundSecret := &corev1.Secret{}
	// When alerting is disabled the service account token serves no purpose.
	// Delete it if it exists so the cluster is left clean.
	if !instance.Spec.IsAlertingEnabled() {
		return r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedSecret, foundSecret)
	}
	result, err := r.reconcileResourceNamespacedExistence(instance, expectedSecret, foundSecret)
	if err != nil || result.Requeue {
		return result, err
	}
	if expectedSecret.Annotations[service.ServiceAccountSecretAnnotationKey] !=
		foundSecret.Annotations[service.ServiceAccountSecretAnnotationKey] {
		err = r.Client.Delete(context.TODO(), foundSecret)
		if err != nil {
			reqLogger.Error(err, "Failed to delete ServiceAccount secret due to wrong annotations.")
			return reconcile.Result{}, err
		}
		return reconcile.Result{
			Requeue:      true,
			RequeueAfter: time.Minute,
		}, err
	}
	return r.attachSpecLabelsAndAnnotations(instance, foundSecret, &reqLogger)
}

func (r *IBMLicensingReconciler) reconcileUploadToken(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileUploadToken", "Entry", "instance.GetName()", instance.GetName())
	expectedSecret, err := service.GetUploadToken(instance)
	if err != nil {
		reqLogger.Info("Failed to get expected secret")
		return reconcile.Result{
			Requeue:      true,
			RequeueAfter: time.Minute,
		}, err
	}
	foundSecret := &corev1.Secret{}
	result, err := r.reconcileResourceNamespacedExistence(instance, expectedSecret, foundSecret)
	if err != nil || result.Requeue {
		return result, err
	}

	return r.attachSpecLabelsAndAnnotations(instance, foundSecret, &reqLogger)
}

func (r *IBMLicensingReconciler) reconcileConfigMaps(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileConfigMaps", "Entry", "instance.GetName()", instance.GetName())

	internalCertificate := &corev1.Secret{}
	certificateNamespacedName := types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: service.LicenseServiceInternalCertName}

	// Use Reader (bypasses label-filtered cache) because on OCP the internal cert is created by
	// ServiceCA and does not carry the "release=ibm-licensing-service" label required by ByObject cache.
	if err := r.Reader.Get(context.TODO(), certificateNamespacedName, internalCertificate); err != nil {
		// Generate certificate only when route/gateway is enabled
		if instance.Spec.IsRouteEnabled() || instance.Spec.IsGatewayEnabled() {
			r.Log.WithValues("cert name", certificateNamespacedName).Info("certificate secret not existing. Generating self signed certificate")
			return reconcile.Result{Requeue: true}, err
		}

		// Skip verification of certificates when route/gateway is disabled
		return reconcile.Result{}, nil
	}

	result, err := r.attachSpecLabelsAndAnnotations(instance, internalCertificate, &reqLogger)
	if err != nil || result.Requeue {
		return result, err
	}

	expectedCMs := []*corev1.ConfigMap{
		service.GetUploadConfigMap(instance, string(internalCertificate.Data["tls.crt"])),
		service.GetInfoConfigMap(instance),
	}
	for _, expectedCM := range expectedCMs {
		foundCM := &corev1.ConfigMap{}
		reconcileResult, err := r.reconcileResourceNamespacedExistence(instance, expectedCM, foundCM)
		if err != nil || reconcileResult.Requeue {
			return reconcileResult, err
		}
		if !res.CompareConfigMapData(foundCM, expectedCM) {
			r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, expectedCM)
			if updateReconcileResult, err := res.UpdateResource(&reqLogger, r.Client, expectedCM, foundCM); err != nil || updateReconcileResult.Requeue {
				return updateReconcileResult, err
			}
		} else {
			reconcileResult, err = r.attachSpecLabelsAndAnnotations(instance, foundCM, &reqLogger)
			if err != nil || reconcileResult.Requeue {
				return reconcileResult, err
			}
		}

	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileServices(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	var (
		result reconcile.Result
		err    error
	)
	reqLogger := r.Log.WithValues("reconcileServices", "Entry", "instance.GetName()", instance.GetName())
	expected, notExpected := service.GetServices(instance)
	found := &corev1.Service{}
	for _, es := range expected {
		result, err = r.reconcileResourceNamespacedExistence(instance, es, found)
		if err != nil || result.Requeue {
			return result, err
		}

		result, err = r.attachSpecLabelsAndAnnotations(instance, found, &reqLogger)
		if err != nil || result.Requeue {
			return result, err
		}

		r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, es) // In case below Update triggers
		result, err = res.UpdateServiceIfNeeded(&reqLogger, r.Client, es, found)
	}

	for _, ne := range notExpected {
		result, err = r.reconcileNamespacedResourceWhichShouldNotExist(instance, ne, found)
		if err != nil || result.Requeue {
			return result, err
		}
	}

	return result, err
}

func (r *IBMLicensingReconciler) reconcileRHMPServiceMonitor(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	expectedServiceMonitor := service.GetRHMPServiceMonitor(instance)
	shouldDelete := !instance.Spec.IsRHMPEnabled()
	return r.reconcileServiceMonitor(instance, expectedServiceMonitor, shouldDelete)
}

func (r *IBMLicensingReconciler) reconcileAlertingServiceMonitor(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	expectedServiceMonitor := service.GetAlertingServiceMonitor(instance)
	shouldDelete := !instance.Spec.IsAlertingEnabled()
	return r.reconcileServiceMonitor(instance, expectedServiceMonitor, shouldDelete)
}

func (r *IBMLicensingReconciler) reconcileServiceMonitor(instance *operatorv1alpha1.IBMLicensing,
	expectedServiceMonitor *monitoringv1.ServiceMonitor, shouldDelete bool) (reconcile.Result, error) {

	reqLogger := r.Log.WithValues("reconcileServiceMonitor", "Entry", "instance.GetName()", instance.GetName(),
		"expectedServiceMonitor.GetName()", expectedServiceMonitor.GetName())
	foundServiceMonitor := &monitoringv1.ServiceMonitor{}
	if shouldDelete {
		reconcileResult, err := r.reconcileNamespacedResourceWhichShouldNotExist(
			instance, expectedServiceMonitor, foundServiceMonitor)
		if err != nil || reconcileResult.Requeue {
			return reconcileResult, err
		}
		return reconcile.Result{}, nil
	}

	owner := service.GetPrometheusService(instance)
	result, err := res.UpdateOwner(&reqLogger, r.Client, owner)
	if err != nil || result.Requeue {
		return result, err
	}
	result, err = r.reconcileResourceNamespacedExistenceWithCustomController(instance, owner, expectedServiceMonitor, foundServiceMonitor)
	if err != nil || result.Requeue {
		return result, err
	}
	r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, expectedServiceMonitor)
	result, err = res.UpdateServiceMonitor(&reqLogger, r.Client, expectedServiceMonitor, foundServiceMonitor)

	return result, err
}

func (r *IBMLicensingReconciler) reconcileNetworkPolicy(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	if instance.Spec.IsPrometheusServiceNeeded() {
		reqLogger := r.Log.WithValues("reconcileNetworkPolicy", "Entry", "instance.GetName()", instance.GetName())
		expected := service.GetNetworkPolicy(instance)
		owner := service.GetPrometheusService(instance)
		result, err := res.UpdateOwner(&reqLogger, r.Client, owner)
		if err != nil || result.Requeue {
			return result, err
		}
		found := &networkingv1.NetworkPolicy{}
		result, err = r.reconcileResourceNamespacedExistenceWithCustomController(instance, owner, expected, found)
		if err != nil || result.Requeue {
			return result, err
		}

		r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, expected)
		result, err = res.UpdateResource(&reqLogger, r.Client, expected, found)

		return result, err
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileDeployment(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileDeployment", "Entry", "instance.GetName()", instance.GetName())
	expectedDeployment := service.GetLicensingDeployment(instance)

	foundDeployment := &appsv1.Deployment{}
	reconcileResult, err := r.reconcileResourceNamespacedExistence(instance, expectedDeployment, foundDeployment)
	if err != nil || reconcileResult.Requeue {
		return reconcileResult, err
	}

	replicasMismatch := foundDeployment.Spec.Replicas == nil ||
		expectedDeployment.Spec.Replicas == nil ||
		*foundDeployment.Spec.Replicas != *expectedDeployment.Spec.Replicas
	if replicasMismatch {
		reqLogger.Info("Deployment has wrong replica count",
			"found", foundDeployment.Spec.Replicas,
			"expected", expectedDeployment.Spec.Replicas)
	}

	shouldUpdate := replicasMismatch || res.ShouldUpdateDeployment(
		&reqLogger,
		&expectedDeployment.Spec.Template,
		&foundDeployment.Spec.Template,
	)
	if shouldUpdate {
		r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, expectedDeployment)
		return res.UpdateResource(&reqLogger, r.Client, expectedDeployment, foundDeployment)
	}

	// Note: At the moment, shouldUpdate should trigger for label changes anyway, so this code is just a check for later
	return r.attachSpecLabelsAndAnnotations(instance, foundDeployment, &reqLogger)
}

func (r *IBMLicensingReconciler) reconcileCertificateSecrets(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	var namespacedName types.NamespacedName
	var hostname []string
	var rolloutPods bool

	if res.IsRouteAPI && instance.Spec.IsRouteEnabled() {
		if len(instance.Spec.InstanceNamespace) > service.MaxNamespaceLengthForRouteProbe {
			r.Log.Info("Skipping external certificate reconciliation: namespace length exceeds maximum supported for Route creation",
				"namespace", instance.Spec.InstanceNamespace, "maxLength", service.MaxNamespaceLengthForRouteProbe)
			return reconcile.Result{}, nil
		}
		// for backward compatibility, we treat the "ocp" HTTPSCertsSource same as "self-signed"
		if instance.Spec.HTTPSCertsSource == "custom" {
			r.Log.Info("Skipping external certificate reconciliation - custom certificate set")
			return reconcile.Result{}, nil
		}

		r.Log.Info("Reconciling external certificate")

		routeNamespacedName := types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: service.GetResourceName(instance)}
		route := &routev1.Route{}
		if err := r.Client.Get(context.TODO(), routeNamespacedName, route); err != nil {
			r.Log.Error(err, "Cannot get route")
			return reconcile.Result{Requeue: true}, err
		}

		namespacedName = types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: service.LicenseServiceExternalCertName}
		hostname = []string{route.Spec.Host}
		rolloutPods = false
	} else {
		// skip certificate creation only for OCP environment if route is disabled
		if res.IsServiceCAAPI {
			r.Log.Info("Skipping certificate creation for OCP - route is disabled via configuration")
			return reconcile.Result{}, nil
		}
	}

	// Reconcile internal certificate only on non-OCP environments
	if !res.IsServiceCAAPI {
		r.Log.Info("Reconciling internal certificate")

		namespacedName = types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: service.LicenseServiceInternalCertName}

		hostname = make([]string, 2)
		hostname[0] = fmt.Sprintf("%s.%s.svc", service.GetResourceName(instance), instance.Spec.InstanceNamespace)
		hostname[1] = fmt.Sprintf("%s.%s.svc.cluster.local", service.GetResourceName(instance), instance.Spec.InstanceNamespace)

		rolloutPods = true
	}
	return r.reconcileSelfSignedCertificate(instance, namespacedName, hostname, rolloutPods)
}

func (r *IBMLicensingReconciler) reconcileRouteWithCertificates(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	if res.IsRouteAPI && instance.Spec.IsRouteEnabled() {
		if len(instance.Spec.InstanceNamespace) > service.MaxNamespaceLengthForRouteProbe {
			r.Log.Info("Skipping route reconciliation with certificates: namespace length exceeds maximum supported for Route creation",
				"namespace", instance.Spec.InstanceNamespace, "maxLength", service.MaxNamespaceLengthForRouteProbe)
			return reconcile.Result{}, nil
		}
		r.Log.Info("Reconciling route with certificate")
		externalCertSecret := corev1.Secret{}
		var externalCertName string
		if instance.Spec.HTTPSCertsSource == "custom" {
			externalCertName = service.LicenseServiceCustomExternalCertName
		} else {
			externalCertName = service.LicenseServiceExternalCertName
		}

		externalNamespacedName := types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: externalCertName}
		// Use Reader (bypasses label-filtered cache) because custom certs are user-provided and
		// do not carry the "release=ibm-licensing-service" label required by ByObject cache.
		if err := r.Reader.Get(context.TODO(), externalNamespacedName, &externalCertSecret); err != nil {
			r.Log.Error(err, "Cannot retrieve external certificate from secret")
			return reconcile.Result{Requeue: true}, nil
		}

		internalCertSecret := corev1.Secret{}
		internalNamespacedName := types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: service.LicenseServiceInternalCertName}
		// Use Reader (bypasses label-filtered cache) because on OCP the internal cert is created by
		// ServiceCA and does not carry the "release=ibm-licensing-service" label required by ByObject cache.
		if err := r.Reader.Get(context.TODO(), internalNamespacedName, &internalCertSecret); err != nil {
			r.Log.Error(err, "Cannot retrieve internal certificate from secret")
			return reconcile.Result{Requeue: true}, nil
		}

		cert, caCert, key, err := res.ProcessCerfiticateSecret(externalCertSecret)
		if err != nil {
			r.Log.Error(err, "Invalid certificate format in secret, retrying")
			return reconcile.Result{Requeue: true, RequeueAfter: 30 * time.Second}, err
		}
		_, destinationCaCert, _, err := res.ProcessCerfiticateSecret(internalCertSecret)
		if err != nil {
			r.Log.Error(err, "Invalid certificate format in secret, retrying")
			return reconcile.Result{Requeue: true, RequeueAfter: 30 * time.Second}, err
		}

		defaultRouteTLS := &routev1.TLSConfig{
			Termination:                   routev1.TLSTerminationReencrypt,
			InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
			Certificate:                   cert,
			CACertificate:                 caCert,
			Key:                           key,
			DestinationCACertificate:      destinationCaCert,
		}
		return r.reconcileRouteWithTLS(instance, defaultRouteTLS)
	}
	return reconcile.Result{}, nil
}

/*
extractAppsDomain parses the apps wildcard domain from a Route host string of the form
"<label>.<domain>" and returns the domain part. Returns an empty string if the host is
empty or does not contain a dot separator.
*/
func extractAppsDomain(host string) string {
	parts := strings.SplitN(host, ".", 2)
	if len(parts) == 2 && parts[1] != "" {
		return parts[1]
	}
	return ""
}

/*
discoverClusterAppsDomain resolves the cluster wildcard apps domain without requiring
cluster-scoped Ingress permissions. It first scans existing Routes in the namespace for
a populated host — avoiding a probe creation on most reconcile passes. If no host is
found, it creates an ultra-short temporary probe Route ("p"), waits for OpenShift
admission to populate its host, reads the domain, and deletes the probe.

The probe name "p" (1 character) ensures the first DNS label "p-<namespace>" fits
namespaces up to 61 characters within the 63-character RFC 1123 limit.

Returns the bare apps domain (e.g. "apps.example.com") and true when resolved,
or an empty string and false when discovery is not yet possible (caller should requeue).
*/
func (r *IBMLicensingReconciler) discoverClusterAppsDomain(
	instance *operatorv1alpha1.IBMLicensing,
) (string, bool) {
	namespace := instance.Spec.InstanceNamespace
	ctx := context.TODO()

	/*
		1. Try to read domain from any existing Route in the namespace.
		This avoids creating a probe Route on most reconcile passes.
	*/
	routeList := &routev1.RouteList{}
	if err := r.Client.List(ctx, routeList, client.InNamespace(namespace)); err == nil {
		for _, rt := range routeList.Items {
			if rt.Name == "p" {
				continue
			}
			host := rt.Spec.Host
			if host == "" && len(rt.Status.Ingress) > 0 {
				host = rt.Status.Ingress[0].Host
			}
			if domain := extractAppsDomain(host); domain != "" {
				return domain, true
			}
		}
	}

	/* 2. No existing Route with a host found — use the probe Route "p". */
	probeName := "p"
	probeNamespacedName := types.NamespacedName{Namespace: namespace, Name: probeName}
	probeRoute := &routev1.Route{}

	if err := r.Client.Get(ctx, probeNamespacedName, probeRoute); err != nil {
		if !apierrors.IsNotFound(err) {
			r.Log.Info("Failed to get probe Route for domain discovery", "error", err.Error())
			return "", false
		}
		/*
			Probe does not exist yet — create it and requeue so OpenShift admission
			has time to assign a host before we read it.
		*/
		probeRoute = &routev1.Route{
			ObjectMeta: metav1.ObjectMeta{
				Name:      probeName,
				Namespace: namespace,
			},
			Spec: routev1.RouteSpec{
				To: routev1.RouteTargetReference{
					Kind: "Service",
					Name: service.GetResourceName(instance),
				},
			},
		}
		if err := r.Client.Create(ctx, probeRoute); err != nil {
			r.Log.Info("Could not create probe Route for domain discovery", "error", err.Error())
			return "", false
		}
		/* Requeue — the host will not be populated until admission processes the Route. */
		return "", false
	}

	/*
		Probe Route exists — read the host assigned by OpenShift admission.
		On the first reconcile after probe creation, admission may not have assigned a host yet;
		host will be empty and we requeue below. This is expected and not an error.
	*/
	host := probeRoute.Spec.Host
	if host == "" && len(probeRoute.Status.Ingress) > 0 {
		host = probeRoute.Status.Ingress[0].Host
	}

	if domain := extractAppsDomain(host); domain != "" {
		/* Host is available — delete the probe and return the resolved domain. */
		if err := r.Client.Delete(ctx, probeRoute); err != nil && !apierrors.IsNotFound(err) {
			r.Log.Info("Failed to delete probe Route; will retry on next reconcile", "error", err.Error())
			return "", false
		}
		return domain, true
	}

	/* Host not yet assigned by admission — requeue to wait. */
	return "", false
}

/*
getClusterAppsDomain returns the cluster wildcard apps domain when the standard Route
hostname label (routeName+"-"+namespace) would exceed the 63-character RFC 1123 limit,
and domain discovery succeeds. Returns an empty string and false when discovery is not
needed or not yet complete (caller should requeue in the latter case).
*/
func (r *IBMLicensingReconciler) getClusterAppsDomain(
	instance *operatorv1alpha1.IBMLicensing,
) (string, bool) {
	routeName := service.GetResourceName(instance)
	namespace := instance.Spec.InstanceNamespace
	/* Domain discovery is only needed when the standard label would exceed 63 characters. */
	if len(routeName)+1+len(namespace) <= 63 {
		return "", true
	}
	return r.discoverClusterAppsDomain(instance)
}

func (r *IBMLicensingReconciler) reconcileRouteWithoutCertificates(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	defaultRouteTLS := &routev1.TLSConfig{
		Termination:                   routev1.TLSTerminationReencrypt,
		InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
	}

	route := &routev1.Route{}

	if res.IsRouteAPI && instance.Spec.IsRouteEnabled() {
		if len(instance.Spec.InstanceNamespace) > service.MaxNamespaceLengthForRouteProbe {
			r.Log.Info("Skipping route reconciliation: namespace length exceeds maximum supported for Route creation",
				"namespace", instance.Spec.InstanceNamespace, "maxLength", service.MaxNamespaceLengthForRouteProbe)
			return reconcile.Result{}, nil
		}
		routeNamespacedName := types.NamespacedName{Namespace: instance.Spec.InstanceNamespace, Name: service.GetResourceName(instance)}
		if err := r.Client.Get(context.TODO(), routeNamespacedName, route); err != nil {
			r.Log.Info("Route does not exist, reconciling route without certificates")

			defaultRouteTLS := &routev1.TLSConfig{
				Termination:                   routev1.TLSTerminationReencrypt,
				InsecureEdgeTerminationPolicy: routev1.InsecureEdgeTerminationPolicyNone,
			}
			return r.reconcileRouteWithTLS(instance, defaultRouteTLS)
		}
	} else {
		r.Log.Info("Route is disabled, deleting current route if exists")
		appsDomain, ready := r.getClusterAppsDomain(instance)
		if !ready {
			return reconcile.Result{RequeueAfter: appsDomainDiscoveryRequeueDelay}, nil
		}
		expectedRoute, err := service.GetLicensingRoute(instance, defaultRouteTLS, appsDomain)
		if err != nil {
			r.Log.Error(err, "Cannot build expected Route for deletion check")
			return reconcile.Result{}, err
		}
		reconcileResult, err := r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedRoute, route)
		if err != nil || reconcileResult.Requeue {
			return reconcileResult, err
		}
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileRouteWithTLS(instance *operatorv1alpha1.IBMLicensing, defaultRouteTLS *routev1.TLSConfig) (reconcile.Result, error) {
	if res.IsRouteAPI && instance.Spec.IsRouteEnabled() {
		if len(instance.Spec.InstanceNamespace) > service.MaxNamespaceLengthForRouteProbe {
			r.Log.Info("Skipping route reconciliation: namespace length exceeds maximum supported for Route creation",
				"namespace", instance.Spec.InstanceNamespace, "maxLength", service.MaxNamespaceLengthForRouteProbe)
			return reconcile.Result{}, nil
		}
		appsDomain, ready := r.getClusterAppsDomain(instance)
		if !ready {
			return reconcile.Result{RequeueAfter: appsDomainDiscoveryRequeueDelay}, nil
		}
		expectedRoute, err := service.GetLicensingRoute(instance, defaultRouteTLS, appsDomain)
		if err != nil {
			r.Log.Error(err, "Cannot build expected Route")
			return reconcile.Result{}, err
		}
		foundRoute := &routev1.Route{}
		reconcileResult, err := r.reconcileResourceNamespacedExistence(instance, expectedRoute, foundRoute)
		if err != nil || reconcileResult.Requeue {
			return reconcileResult, err
		}
		reqLogger := r.Log.WithValues("reconcileRoute", "Entry", "instance.GetName()", instance.GetName())

		if !res.CompareRoutes(reqLogger, expectedRoute, foundRoute) {
			//route tls cannot be updated, that is why we delete and create
			reconcileResult, err = res.DeleteResource(&reqLogger, r.Client, foundRoute)
			if err != nil {
				return reconcileResult, err
			}
			time.Sleep(time.Second * 10)
			foundRoute = &routev1.Route{}
			reconcileResult, err = r.reconcileResourceNamespacedExistence(instance, expectedRoute, foundRoute)
			if err != nil || reconcileResult.Requeue {
				return reconcileResult, err
			}
		}

		return r.attachSpecLabelsAndAnnotations(instance, foundRoute, &reqLogger)
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileExposure(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {

	if !instance.Spec.IsGatewayEnabled() {
		return r.cleanupGatewayResources(instance)
	}

	gatewayReconcilers := []reconcileLSFunctionType{
		r.reconcileGateway,
		r.reconcileHTTPRoute,
		r.reconcileGatewayConfigMap,
		r.reconcileTLSBackendPolicy,
	}
	for _, reconciler := range gatewayReconcilers {
		if result, err := reconciler(instance); err != nil || result.Requeue {
			return result, err
		}
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) cleanupGatewayResources(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	r.Log.Info("Gateway is disabled, cleaning up Gateway resources if they exist")

	expectedGateway := service.GetLicensingGateway(instance)
	foundGateway := &gatewayv1.Gateway{}
	if result, err := r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedGateway, foundGateway); err != nil || result.Requeue {
		return result, err
	}

	expectedHTTPRoute := service.GetLicensingHTTPRoute(instance)
	foundHTTPRoute := &gatewayv1.HTTPRoute{}
	if result, err := r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedHTTPRoute, foundHTTPRoute); err != nil || result.Requeue {
		return result, err
	}

	expectedPolicy := service.GetBackendTLSPolicy(instance)
	foundPolicy := &gatewayv1.BackendTLSPolicy{}
	if result, err := r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedPolicy, foundPolicy); err != nil || result.Requeue {
		return result, err
	}

	expectedConfigMap := service.GetGatewayConfigMap(instance, "")
	foundConfigMap := &corev1.ConfigMap{}
	if result, err := r.reconcileNamespacedResourceWhichShouldNotExist(instance, expectedConfigMap, foundConfigMap); err != nil || result.Requeue {
		return result, err
	}

	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileGateway(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	expectedGateway := service.GetLicensingGateway(instance)
	found := &gatewayv1.Gateway{}
	reqLogger := r.Log.WithValues("reconcileGateway", "Entry", "instance.GetName()", instance.GetName())
	result, err := r.reconcileExpectedGatewayResource(instance, expectedGateway, found)
	if err != nil || result.Requeue {
		return result, err
	}
	if found.GetName() != "" && !res.IsRouteAPI && !res.IsServiceCAAPI {
		if len(found.Status.Addresses) > 0 {
			for _, addr := range found.Status.Addresses {
				if addr.Type != nil && *addr.Type == gatewayv1.HostnameAddressType {
					reqLogger.Info("Gateway has assigned address", "hostname", addr.Value, "type", *addr.Type)

				}
			}
		} else {
			reqLogger.Info("Gateway exists but has not assigned address yet - GatewayClass controller may not be running, check documentation: ibm.biz/LS_gateway_API")
		}
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileHTTPRoute(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	expectedHTTPRoute := service.GetLicensingHTTPRoute(instance)
	found := &gatewayv1.HTTPRoute{}
	return r.reconcileExpectedGatewayResource(instance, expectedHTTPRoute, found)
}

func (r *IBMLicensingReconciler) reconcileGatewayConfigMap(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	sourceConfigMapName := "ibm-licensing-upload-config"
	sourceConfigMap := &corev1.ConfigMap{}
	if err := r.Client.Get(context.TODO(), types.NamespacedName{Name: sourceConfigMapName, Namespace: instance.Spec.InstanceNamespace}, sourceConfigMap); err != nil {
		r.Log.Error(err, "Cannot copy certificate from config map", "configmap", sourceConfigMapName)
		return reconcile.Result{Requeue: true, RequeueAfter: 15 * time.Second}, err
	}

	cert, exists := sourceConfigMap.Data["crt.pem"]
	if !exists {
		r.Log.Error(nil, "crt.pem not found in source ConfigMap", "configmap", sourceConfigMapName)
		return reconcile.Result{Requeue: true, RequeueAfter: 15 * time.Second}, fmt.Errorf("crt.pem not found in ConfigMap %s", sourceConfigMapName)
	}

	expectedConfigMap := service.GetGatewayConfigMap(instance, cert)
	foundConfigMap := &corev1.ConfigMap{}
	return r.reconcileExpectedGatewayResource(instance, expectedConfigMap, foundConfigMap)

}

func (r *IBMLicensingReconciler) reconcileTLSBackendPolicy(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	policy := service.GetBackendTLSPolicy(instance)
	foundPolicy := &gatewayv1.BackendTLSPolicy{}
	return r.reconcileExpectedGatewayResource(instance, policy, foundPolicy)
}

/*
isSystemAnnotation returns true for annotations managed by Kubernetes or
other infrastructure controllers (e.g. deployment.kubernetes.io/revision)
that should be preserved during resource updates.
*/
func isSystemAnnotation(key string) bool {
	return strings.Contains(key, "kubernetes.io/") || strings.Contains(key, "k8s.io/")
}

func isGatewayResource(resType reflect.Type) bool {
	return resType == reflect.TypeOf(&gatewayv1.Gateway{}) ||
		resType == reflect.TypeOf(&gatewayv1.HTTPRoute{}) ||
		resType == reflect.TypeOf(&gatewayv1.BackendTLSPolicy{}) ||
		resType == reflect.TypeOf(&corev1.ConfigMap{})
}

func shouldLogGatewayResourceStatus(instance *operatorv1alpha1.IBMLicensing, resType reflect.Type) bool {
	isOCPCluster := res.IsRouteAPI || res.IsServiceCAAPI
	isGatewayRes := isGatewayResource(resType)

	if !isGatewayRes {
		return true
	}

	if !isOCPCluster {
		return true
	}

	gatewayAPIEnabled := instance.Spec.GatewayOptions != nil &&
		instance.Spec.GatewayOptions.EnableGatewayAPIOpenshift

	return gatewayAPIEnabled
}

/*
operatorAnnotationsMatch checks whether the operator-managed annotations
(i.e. non-system annotations) on the found resource match the expected ones.
System annotations added by Kubernetes are ignored in the comparison.
*/
func operatorAnnotationsMatch(found, expected map[string]string) bool {
	// Check if values in expected annotations match values in found annotations
	for k, v := range expected {
		if found[k] != v {
			return false
		}
	}

	// Check if values in found annotations match values in expected annotations
	for k := range found {
		if isSystemAnnotation(k) {
			continue // Ignore system annotations
		}
		if _, ok := expected[k]; !ok {
			return false
		}
	}
	return true
}

func (r *IBMLicensingReconciler) reconcileExpectedGatewayResource(instance *operatorv1alpha1.IBMLicensing, expected client.Object, found client.Object) (reconcile.Result, error) {
	reqLogger := r.Log.WithValues("reconcileGateway", "Entry", "instance.GetName()", instance.GetName())
	result, err := r.reconcileResourceNamespacedExistence(instance, expected, found)
	if err != nil || result.Requeue {
		return result, err
	}
	// handling not installed CRD
	if found.GetName() == "" {
		isNonOCPCluster := !res.IsRouteAPI && !res.IsServiceCAAPI
		if isNonOCPCluster {
			reqLogger.Info("Resource not found (CRD likely not installed), skipping update check see documentation about needed cluster extensions ibm.biz/LS_gateway_API")
		}

		return reconcile.Result{}, nil
	}
	needsUpdate := false
	if !res.MapHasAllPairsFromOther(found.GetLabels(), expected.GetLabels()) || !operatorAnnotationsMatch(found.GetAnnotations(), expected.GetAnnotations()) {
		needsUpdate = true
	} else {
		switch e := expected.(type) {
		case *gatewayv1.Gateway:
			f := found.(*gatewayv1.Gateway)
			if !apieq.Semantic.DeepEqual(e.Spec, f.Spec) {
				needsUpdate = true
			}
		case *gatewayv1.HTTPRoute:
			f := found.(*gatewayv1.HTTPRoute)
			if !apieq.Semantic.DeepEqual(e.Spec, f.Spec) {
				needsUpdate = true
			}
		case *gatewayv1.BackendTLSPolicy:
			f := found.(*gatewayv1.BackendTLSPolicy)
			if !apieq.Semantic.DeepEqual(e.Spec, f.Spec) {
				needsUpdate = true
			}
		case *corev1.ConfigMap:
			f := found.(*corev1.ConfigMap)
			if !apieq.Semantic.DeepEqual(e.Data, f.Data) {
				needsUpdate = true
			}
		}
	}
	if needsUpdate {
		// Only preserve system annotations from the found resource so that attachExistingAnnotations (called by UpdateResource)
		// does not copy stale operator-managed annotations back into the expected resource.
		systemAnnotations := make(map[string]string)
		for k, v := range found.GetAnnotations() {
			if isSystemAnnotation(k) {
				systemAnnotations[k] = v
			}
		}
		found.SetAnnotations(systemAnnotations)
		return res.UpdateResource(&reqLogger, r.Client, expected, found)
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileMeterDefinition(instance *operatorv1alpha1.IBMLicensing) (reconcile.Result, error) {
	if !instance.Spec.IsRHMPEnabled() {
		return reconcile.Result{}, nil
	}
	reqLogger := r.Log.WithValues("reconcileMeterDefinition", "Entry", "instance.GetName()", instance.GetName())
	expectedMeterDefinitionList := service.GetMeterDefinitionList(instance)
	found := &rhmp.MeterDefinition{}
	owner := service.GetPrometheusService(instance)
	result, err := res.UpdateOwner(&r.Log, r.Client, owner)
	if err != nil || result.Requeue {
		return result, err
	}
	for _, expected := range expectedMeterDefinitionList {
		result, err := r.reconcileResourceNamespacedExistenceWithCustomController(instance, owner, expected, found)
		if err != nil || result.Requeue {
			return result, err
		}
		possibleUpdateNeeded := true
		foundMeters := found.Spec.Meters
		var foundMeter *rhmp.MeterWorkload
		if len(foundMeters) == 1 {
			foundMeter = &foundMeters[0]
		}
		if foundMeter != nil {
			expectedMeter := expected.Spec.Meters[0]
			// check basic parameters
			if found.ObjectMeta.Name != expected.ObjectMeta.Name {
				reqLogger.Info("Names not equal", "old", found.ObjectMeta.Name, "new", expected.ObjectMeta.Name)
			} else if found.Spec.Kind != expected.Spec.Kind {
				reqLogger.Info("Found wrong Kind")
			} else if foundMeter.Query != expectedMeter.Query {
				reqLogger.Info("Found MeterDefinition with wrong Query",
					"old", fmt.Sprintf("%v", foundMeter.Query),
					"new", fmt.Sprintf("%v", expectedMeter.Query))
			} else if foundMeter.Aggregation != expectedMeter.Aggregation {
				reqLogger.Info("Found MeterDefinition with wrong Aggregation",
					"old", fmt.Sprintf("%v", foundMeter.Aggregation),
					"new", fmt.Sprintf("%v", expectedMeter.Aggregation))
			} else if foundMeter.Name != expectedMeter.Name {
				reqLogger.Info("Found MeterDefinition with wrong Name",
					"old", fmt.Sprintf("%v", foundMeter.Name),
					"new", fmt.Sprintf("%v", expectedMeter.Name))
			} else if foundMeter.ValueLabelOverride != expectedMeter.ValueLabelOverride {
				reqLogger.Info("Found MeterDefinition with wrong ValueLabelOverride",
					"old", fmt.Sprintf("%v", foundMeter.ValueLabelOverride),
					"new", fmt.Sprintf("%v", expectedMeter.ValueLabelOverride))
			} else if foundMeter.Metric != expectedMeter.Metric {
				reqLogger.Info("Found MeterDefinition with wrong Metric",
					"old", fmt.Sprintf("%v", foundMeter.Metric),
					"new", fmt.Sprintf("%v", expectedMeter.Metric))
			} else if foundMeter.WorkloadType != expectedMeter.WorkloadType {
				reqLogger.Info("Found MeterDefinition with wrong WorkloadType",
					"old", fmt.Sprintf("%v", foundMeter.WorkloadType),
					"new", fmt.Sprintf("%v", expectedMeter.WorkloadType))
			} else if foundMeter.DateLabelOverride != expectedMeter.DateLabelOverride {
				reqLogger.Info("Found MeterDefinition with wrong DateLabelOverride",
					"old", fmt.Sprintf("%v", foundMeter.DateLabelOverride),
					"new", fmt.Sprintf("%v", expectedMeter.DateLabelOverride))
			} else {
				possibleUpdateNeeded = false
			}
			if !possibleUpdateNeeded {
				if !res.ListsEqualsLikeSets(expectedMeter.GroupBy, foundMeter.GroupBy) {
					reqLogger.Info("Found meter groupBy has wrong params",
						"old", fmt.Sprintf("%v", foundMeter.GroupBy),
						"new", fmt.Sprintf("%v", expectedMeter.GroupBy))
					possibleUpdateNeeded = true
				}
			}
		} else {
			reqLogger.Info("Found MeterDefinition without Meter")
		}
		if possibleUpdateNeeded {
			r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, expected)
			return res.UpdateResource(&reqLogger, r.Client, expected, found)
		}

		result, err = r.attachSpecLabelsAndAnnotations(instance, found, &reqLogger)
		if err != nil || result.Requeue {
			return result, err
		}
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileResourceNamespacedExistence(
	instance *operatorv1alpha1.IBMLicensing, expectedRes res.ResourceObject, foundRes client.Object) (reconcile.Result, error) {

	namespacedName := types.NamespacedName{Name: expectedRes.GetName(), Namespace: expectedRes.GetNamespace()}
	return r.reconcileResourceExistence(instance, instance, expectedRes, foundRes, namespacedName)
}

func (r *IBMLicensingReconciler) reconcileResourceNamespacedExistenceWithCustomController(
	instance *operatorv1alpha1.IBMLicensing, controller, expectedRes res.ResourceObject, foundRes client.Object) (reconcile.Result, error) {

	namespacedName := types.NamespacedName{Name: expectedRes.GetName(), Namespace: expectedRes.GetNamespace()}
	return r.reconcileResourceExistence(instance, controller, expectedRes, foundRes, namespacedName)
}

func (r *IBMLicensingReconciler) reconcileResourceExistence(
	instance *operatorv1alpha1.IBMLicensing,
	controller metav1.Object,
	expectedRes res.ResourceObject,
	foundRes client.Object,
	namespacedName types.NamespacedName) (reconcile.Result, error) {

	resType := reflect.TypeOf(expectedRes)
	reqLogger := r.Log.WithValues(resType.String(), "Entry", "instance.GetName()", instance.GetName(), "expectedRes.getName()", expectedRes.GetName())

	// expectedRes already set before and passed via parameter
	err := controllerutil.SetControllerReference(controller, expectedRes, r.Scheme)
	if err != nil {
		reqLogger.Error(err, "Failed to define expected resource")
		return reconcile.Result{}, err
	}

	// foundRes already initialized before and passed via parameter
	// Use Reader to bypass cache and read directly from API server to avoid cache inconsistencies
	err = r.Reader.Get(context.TODO(), namespacedName, foundRes)
	if err != nil {
		if apierrors.IsNotFound(err) {
			reqLogger.Info(resType.String()+" does not exist, trying creating new one", "Name", expectedRes.GetName(),
				"Namespace", expectedRes.GetNamespace())
			err = r.Client.Create(context.TODO(), expectedRes)
			if err != nil {
				if apierrors.IsAlreadyExists(err) {
					// Resource already exists, try to get it again to update cache
					reqLogger.Info(resType.String()+" already exists, fetching again", "Name", expectedRes.GetName(),
						"Namespace", expectedRes.GetNamespace())
					return reconcile.Result{Requeue: true, RequeueAfter: time.Second * 2}, nil
				}
				// Resource exists in the cluster but is missing from the label-filtered cache (upgrade migration).
				// Fetch it via Reader (bypasses cache) and patch the missing labels so it enters the cache.
				if readerErr := r.Reader.Get(context.TODO(), namespacedName, foundRes); readerErr == nil {
					existingLabels := foundRes.GetLabels()
					if existingLabels == nil {
						existingLabels = make(map[string]string)
					}
					changed := false
					for k, v := range expectedRes.GetLabels() {
						if existingLabels[k] != v {
							existingLabels[k] = v
							changed = true
						}
					}
					if changed {
						reqLogger.Info("Adding missing labels to existing "+resType.String()+" (upgrade migration)",
							"Name", expectedRes.GetName(), "Namespace", expectedRes.GetNamespace())
						foundRes.SetLabels(existingLabels)
						if updateErr := r.Client.Update(context.TODO(), foundRes); updateErr != nil {
							reqLogger.Error(updateErr, "Failed to add labels to existing "+resType.String())
						}
					}
				}
				reqLogger.Error(err, "Failed to create "+resType.String(), "Name", expectedRes.GetName(),
					"Namespace", expectedRes.GetNamespace())
				return reconcile.Result{}, err
			}
			// Created successfully - return and requeue to wait for token generation
			reqLogger.Info(resType.String()+" created successfully, waiting for token generation", "Name", expectedRes.GetName(),
				"Namespace", expectedRes.GetNamespace())
			return reconcile.Result{Requeue: true, RequeueAfter: time.Second * 5}, nil
		} else if metaErrors.IsNoMatchError(err) {
			if shouldLogGatewayResourceStatus(instance, resType) {
				reqLogger.Info("CRD for "+resType.String()+" not installed, skipping", "Name", expectedRes.GetName(),
					"Namespace", expectedRes.GetNamespace())
			}
			return reconcile.Result{}, nil
		}
		reqLogger.Error(err, "Failed to get "+resType.String(), "Name", expectedRes.GetName(),
			"Namespace", expectedRes.GetNamespace())
		return reconcile.Result{}, err
	}

	if shouldLogGatewayResourceStatus(instance, resType) {
		reqLogger.Info(resType.String() + " exists!")
	}
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) reconcileNamespacedResourceWhichShouldNotExist(
	instance *operatorv1alpha1.IBMLicensing, expectedRes res.ResourceObject, foundRes client.Object) (reconcile.Result, error) {

	namespacedName := types.NamespacedName{Name: expectedRes.GetName(), Namespace: expectedRes.GetNamespace()}
	return r.reconcileResourceWhichShouldNotExist(instance, expectedRes, foundRes, namespacedName)
}

func (r *IBMLicensingReconciler) reconcileResourceWhichShouldNotExist(
	instance *operatorv1alpha1.IBMLicensing,
	expectedRes res.ResourceObject,
	foundRes client.Object,
	namespacedName types.NamespacedName) (reconcile.Result, error) {

	resType := reflect.TypeOf(expectedRes)
	reqLogger := r.Log.WithValues(resType.String(), "Entry", "instance.GetName()", instance.GetName())

	err := r.Client.Get(context.TODO(), namespacedName, foundRes)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return reconcile.Result{}, nil
		} else if metaErrors.IsNoMatchError(err) {
			return reconcile.Result{}, nil
		}
		reqLogger.Error(err, "Failed to get "+resType.String(), "Name", expectedRes.GetName(),
			"Namespace", expectedRes.GetNamespace())
		return reconcile.Result{}, nil
	}
	return res.DeleteResource(&reqLogger, r.Client, expectedRes)
}

func (r *IBMLicensingReconciler) getSelfSignedCertWithOwnerReference(
	instance *operatorv1alpha1.IBMLicensing,
	namespacedName types.NamespacedName,
	dns []string) (*corev1.Secret, error) {

	secret, err := res.GenerateSelfSignedCertSecret(namespacedName, dns)
	if err != nil {
		r.Log.Error(err, "Error when generating self signed certificate")
	}
	err = controllerutil.SetControllerReference(instance, secret, r.Scheme)
	if err != nil {
		r.Log.Error(err, "Failed to set owner reference in secret")
		return nil, err
	}
	return secret, nil
}

func (r *IBMLicensingReconciler) controllerStatus(instance *operatorv1alpha1.IBMLicensing) {
	if instance.Spec.IsLicenseAccepted() {
		r.Log.Info("License has been accepted")
	} else {
		r.handleLicenseNotAccepted(instance)
	}
	if res.IsRouteAPI {
		r.Log.Info("Route feature is enabled")
	} else {
		r.Log.Info("Route feature is disabled")
	}
	if res.IsServiceCAAPI {
		r.Log.Info("ServiceCA feature is enabled")
	} else {
		r.Log.Info("ServiceCA feature is disabled")
	}
	if instance.Spec.IsRHMPEnabled() {
		r.Log.Info("RHMP is enabled")
	} else {
		r.Log.Info("RHMP is disabled")
	}
	if instance.Spec.IsAlertingEnabled() {
		r.Log.Info("Alerting is enabled")
	} else {
		r.Log.Info("Alerting is disabled")
	}
	if instance.Spec.IsNamespaceScopeEnabled() {
		r.Log.Info("Namespace scope restriction is enabled")
	}
}

func (r *IBMLicensingReconciler) reconcileSelfSignedCertificate(instance *operatorv1alpha1.IBMLicensing, secretNsName types.NamespacedName, hostname []string, rolloutPods bool) (reconcile.Result, error) {
	certSecret := &corev1.Secret{}

	// Use Reader (bypasses label-filtered cache) so that pre-existing cert secrets
	// without the "release=ibm-licensing-service" label are visible (e.g. after upgrade).
	if err := r.Reader.Get(context.TODO(), secretNsName, certSecret); err != nil {
		r.Log.WithValues("cert name", secretNsName).Info("certificate secret not existing. Generating self signed certificate")

		secret, err := r.getSelfSignedCertWithOwnerReference(instance, secretNsName, hostname)
		if err != nil {
			r.Log.Error(err, "Error generating self signed certificate")
			return reconcile.Result{Requeue: true}, err
		}

		if err := r.Client.Create(context.TODO(), secret); err != nil {
			r.Log.Error(err, "Error creating self signed certificate")
			return reconcile.Result{Requeue: true}, err
		}
		if rolloutPods {
			deploymentNsName := types.NamespacedName{
				Name:      service.GetResourceName(instance),
				Namespace: instance.Spec.InstanceNamespace,
			}

			if err := r.rolloutRestartDeployment(deploymentNsName); err != nil {
				r.Log.Info("Failed to roll update deployment")
				return reconcile.Result{Requeue: true}, err
			}
		}

		return reconcile.Result{}, nil
	}
	// checking certificate
	cert, err := res.ParseCertificate(certSecret.Data["tls.crt"])
	reqLogger := r.Log.WithValues("reconcileCertificate", "Entry", "instance.GetName()", instance.GetName())

	regenerateCertificate := false

	// if improper x509 certificate
	if err != nil {
		r.Log.Error(err, "Improper x509 certificate in secret")
		regenerateCertificate = true
	}
	// if certificate is expired
	if cert.NotAfter.Before(time.Now().AddDate(0, 0, 90)) {
		r.Log.Info("Self signed certificate is expiring in less than 90 days.")
		regenerateCertificate = true
	}
	// if certificate is not issued to the proper host
	if err := cert.VerifyHostname(hostname[0]); err != nil {
		r.Log.Info("Certificate not issued to a proper hostname.")
		regenerateCertificate = true
	}

	if regenerateCertificate {
		r.Log.Info("Regenerating certificate")
		secret, err := r.getSelfSignedCertWithOwnerReference(instance, secretNsName, hostname)
		if err != nil {
			r.Log.Error(err, "Error creating self signed certificate")
			return reconcile.Result{Requeue: true}, err

		}
		r.attachSpecLabelsAndAnnotationsPrecedingUpdate(instance, secret)
		result, err2 := res.UpdateResource(&reqLogger, r.Client, secret, certSecret)
		if err2 != nil {
			return result, err
		}

		if rolloutPods {
			deploymentNsName := types.NamespacedName{
				Name:      service.GetResourceName(instance),
				Namespace: instance.Spec.InstanceNamespace,
			}

			if err := r.rolloutRestartDeployment(deploymentNsName); err != nil {
				r.Log.Info("Failed to roll update deployment")
				return reconcile.Result{Requeue: true}, err
			}
		}

		return result, nil
	}

	// Ensure the release label is present so the secret is visible to the label-filtered cache.
	// Pre-upgrade secrets may be missing this label; patch it once without regenerating the cert.
	certLabels := certSecret.GetLabels()
	if certLabels == nil {
		certLabels = make(map[string]string)
	}
	if certLabels[res.LicensingReleaseLabelKey] != res.LicensingReleaseLabelValue {
		certLabels[res.LicensingReleaseLabelKey] = res.LicensingReleaseLabelValue
		certSecret.SetLabels(certLabels)
		if updateErr := r.Client.Update(context.TODO(), certSecret); updateErr != nil {
			reqLogger.Error(updateErr, "Failed to add release label to cert secret")
		}
	}

	result, err := r.attachSpecLabelsAndAnnotations(instance, certSecret, &reqLogger)
	if err != nil || result.Requeue {
		return result, err
	}

	r.Log.Info("*v1.Certificate exists!")
	return reconcile.Result{}, nil
}

func (r *IBMLicensingReconciler) rolloutRestartDeployment(deploymentNsName types.NamespacedName) error {
	r.Log.Info("Performing rolling restart of deployment")
	data := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{"kubectl.kubernetes.io/restartedAt":"%s"}}}}}`, time.Now().String())
	patch := []byte(data)

	r.Log.Info(data)

	return r.Client.Patch(context.TODO(), &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: deploymentNsName.Namespace,
			Name:      deploymentNsName.Name,
		},
	}, client.RawPatch(types.MergePatchType, patch))
}

func (r *IBMLicensingReconciler) handleLicenseNotAccepted(instance *operatorv1alpha1.IBMLicensing) {
	// Generate the current timestamp in the specified format
	timestamp := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	// Format the ERROR log message without stacktrace
	fmt.Printf("%s ERROR "+operatorv1alpha1.LicenseNotAcceptedMessage+"\n", timestamp)
	// Publish an event with error message
	r.Recorder.Event(instance, "Warning", "LicenseNotAccepted", operatorv1alpha1.LicenseNotAcceptedMessage)
}

// mergeExcludeNamespacesFromUmsConfigMaps collects excludeNamespace values from all UMS-created
// ibm-licensing-external-config ConfigMaps and merges them into instance.Spec.Features.ExcludeNamespace,
// prepending any value already set in the CR
func (r *IBMLicensingReconciler) mergeExcludeNamespacesFromUmsConfigMaps(instance *operatorv1alpha1.IBMLicensing, reqLogger logr.Logger) error {
	// in NSS mode the operand already receives WATCH_NAMESPACE and is restricted to those namespaces
	// EXCLUDE_NAMESPACE is not set for the operand in NSS mode, so there is nothing to merge
	if instance.Spec.IsNamespaceScopeEnabled() {
		return nil
	}

	// cluster-scope mode — collect excludeNamespace values from all UMS ConfigMaps across all namespaces.
	// The manager cache already limits the ConfigMap watch to only those named UmsExcludeNamespaceConfigMapName
	// (via FieldSelector in main.go ByObject), so a plain List over the cache is sufficient and correct.
	cmList := &corev1.ConfigMapList{}
	if err := r.Client.List(context.TODO(), cmList); err != nil {
		return err
	}

	// flatten: each CM value may itself be a comma-separated list; split and trim all entries.
	// Only literal namespace names (DNS-1123 labels) are accepted, so wildcards and regex patterns
	// (e.g. ".*") coming from these ConfigMaps are ignored
	var umsNamespaces []string
	for _, cm := range cmList.Items {
		if cm.Name == UmsExcludeNamespaceConfigMapName {
			if val, ok := cm.Data[umsExcludeNamespaceDataKey]; ok && val != "" {
				for ns := range strings.SplitSeq(val, ",") {
					trimmed := strings.TrimSpace(ns)
					if trimmed == "" {
						continue
					}
					// IsDNS1123Label returns validation errors; non-empty means the entry is not a valid
					// namespace name (lowercase alphanumerics and '-', max 63 chars), e.g. a wildcard or regex
					if len(validation.IsDNS1123Label(trimmed)) > 0 {
						reqLogger.Info(fmt.Sprintf("Ignoring %q entry %q from %s ConfigMap in namespace %s: not a valid namespace name",
							umsExcludeNamespaceDataKey, trimmed, UmsExcludeNamespaceConfigMapName, cm.Namespace))
						continue
					}
					umsNamespaces = append(umsNamespaces, trimmed)
				}
			}
		}
	}

	if len(umsNamespaces) == 0 {
		reqLogger.Info(fmt.Sprintf("No %q entries found across %s ConfigMaps, skipping excludeNamespace merge",
			umsExcludeNamespaceDataKey, UmsExcludeNamespaceConfigMapName))
		return nil
	}

	// sort UMS namespaces alphabetically to guarantee deterministic ordering across reconcile loops
	sort.Strings(umsNamespaces)

	reqLogger.Info(fmt.Sprintf("Collected namespaces to exclude from %s ConfigMaps: %v (duplicates will be dropped)",
		UmsExcludeNamespaceConfigMapName, umsNamespaces))

	// prepend the static CR value (if any) so it always comes first;
	// deduplication is performed downstream by GetSanitizedExcludeNamespace
	var collected []string
	if instance.Spec.Features != nil && instance.Spec.Features.ExcludeNamespace != "" {
		collected = append(collected, instance.Spec.Features.ExcludeNamespace)
	}
	collected = append(collected, umsNamespaces...)

	if instance.Spec.Features == nil {
		instance.Spec.Features = &operatorv1alpha1.Features{}
	}
	instance.Spec.Features.ExcludeNamespace = strings.Join(collected, ",")

	reqLogger.Info(fmt.Sprintf("Merged excludeNamespace from CR value and %s ConfigMaps; duplicates will be dropped",
		UmsExcludeNamespaceConfigMapName))
	return nil
}
