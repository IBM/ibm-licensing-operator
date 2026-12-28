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

package service

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	operatorv1alpha1 "github.com/IBM/ibm-licensing-operator/api/v1alpha1"
	res "github.com/IBM/ibm-licensing-operator/controllers/resources"
	"github.com/IBM/ibm-licensing-operator/version"
)

// maxDNSLabelLength is the maximum number of characters allowed in a single DNS label per RFC 1123.
const maxDNSLabelLength = 63

// MaxNamespaceLengthForRouteProbe is the maximum namespace character length (61) for which
// an ultra-short 1-character probe Route ("p") can have its first DNS label ("p-<namespace>")
// fit within the 63-character RFC 1123 limit (63 - 1 char probe name - 1 char hyphen).
// Namespaces longer than this cannot be used with probe Route domain discovery.
const MaxNamespaceLengthForRouteProbe = 61

const (
	LicensingResourceBase                = "ibm-licensing-service"
	LicensingComponentName               = "ibm-licensing-service-svc"
	LicensingReleaseName                 = "ibm-licensing-service"
	LicenseServiceInternalCertName       = "ibm-license-service-cert-internal"
	PrometheusServiceOCPCertName         = "ibm-licensing-service-prometheus-cert"
	LicenseServiceExternalCertName       = "ibm-license-service-cert"
	LicenseServiceCustomExternalCertName = "ibm-licensing-certs"
	LicensingServiceAccount              = "ibm-license-service"
	LicensingServiceAccountRestricted    = "ibm-license-service-restricted"
	PrometheusServiceName                = "ibm-licensing-service-prometheus"
	PrometheusRHMPServiceMonitor         = "ibm-licensing-service-service-monitor"
	PrometheusAlertingServiceMonitor     = "ibm-licensing-service-service-monitor-alerting"

	LicensingServiceAppLabel = "ibm-licensing-service-instance"

	//goland:noinspection GoNameStartsWithPackageName
	ServiceMonitorSelectorLabel = "marketplace.redhat.com/metering"
	ReleaseLabel                = "ibm-licensing-service-prometheus"

	NamespaceScopeLabelKey   = "intent"
	NamespaceScopeLabelValue = "projected"

	//goland:noinspection GoNameStartsWithPackageName
	ServiceAccountSecretName        = "ibm-licensing-service-account-token"
	DefaultReaderTokenName          = "ibm-licensing-default-reader-token"
	DefaultReaderServiceAccountName = "ibm-licensing-default-reader"

	LicensingToken        = "ibm-licensing-token"
	LicensingInfo         = "ibm-licensing-info"
	LicensingUploadToken  = "ibm-licensing-upload-token"
	LicensingUploadConfig = "ibm-licensing-upload-config"

	ActiveCRState   = "ACTIVE"
	InactiveCRState = "INACTIVE"

	SchemeHTTP  = "http"
	SchemeHTTPS = "https"
)

func GetResourceName(instance *operatorv1alpha1.IBMLicensing) string {
	return LicensingResourceBase + "-" + instance.GetName()
}

/*
TruncateForDNSLabel truncates namespace so that routeName+"-"+namespace does not exceed
maxDNSLabelLength (63 characters, per RFC 1123).
If the combined label already fits, namespace is returned unchanged.
Returns an error when routeName alone exceeds or fills the 63-character budget — this
indicates a user-supplied instance name that is too long to form any valid Route hostname.
*/
func TruncateForDNSLabel(routeName, namespace string) (string, error) {
	separator := "-"
	maxNamespaceLen := maxDNSLabelLength - len(routeName) - len(separator)
	if maxNamespaceLen <= 0 {
		return "", fmt.Errorf("instance name %q is too long: routeName %q fills the 63-character DNS label budget leaving no room for the namespace", routeName, routeName)
	}
	if len(namespace) <= maxNamespaceLen {
		return namespace, nil
	}
	return namespace[:maxNamespaceLen], nil
}

/*
GetLicensingRouteHostname returns the explicit spec.host value for the ILS Route.
It ensures the first DNS label (routeName+"-"+namespace) stays within the 63-character
RFC 1123 limit by truncating the namespace segment when necessary, then appends the
cluster apps domain. appsDomain must be the bare wildcard domain (e.g. "apps.example.com")
without a leading dot.
Only called when appsDomain is non-empty (caller guards this).
Returns an error when the instance name itself exhausts the DNS label budget.
*/
func GetLicensingRouteHostname(routeName, namespace, appsDomain string) (string, error) {
	truncatedNamespace, err := TruncateForDNSLabel(routeName, namespace)
	if err != nil {
		return "", err
	}
	return routeName + "-" + truncatedNamespace + "." + appsDomain, nil
}

func GetServiceURL(instance *operatorv1alpha1.IBMLicensing) string {
	var urlPrefix string
	if instance.Spec.HTTPSEnable {
		urlPrefix = "https://"
	} else {
		urlPrefix = "http://"
	}
	return urlPrefix + GetResourceName(instance) + "." + instance.Spec.InstanceNamespace + ".svc.cluster.local:" + licensingServicePort.String()
}

func GetServiceHostname(instance *operatorv1alpha1.IBMLicensing) string {
	return GetResourceName(instance) + "." + instance.Spec.InstanceNamespace + ".svc.cluster.local"
}

/*
MergeWithSpecLabels attaches spec labels to the provided map of predefined labels.

Helps cover some cases and optimize code (so that reconcile functions' `maybeAttachSpecLabels` only do the minimal
check) by pre-attaching the labels wherever `LabelsFor<Type>` functions are used (generally on resource creation).

In the future, labels addition in reconciliation should be gone and only present in this helper module (or similar).
However, this would require many changes to the general code flow and usage of update and create functionalities.
*/
func MergeWithSpecLabels(instance *operatorv1alpha1.IBMLicensing, labels map[string]string) map[string]string {
	if instance.Spec.Labels != nil {
		for key, value := range instance.Spec.Labels {
			labels[key] = value
		}
	}

	return labels
}

func LabelsForSelector(instance *operatorv1alpha1.IBMLicensing) map[string]string {
	return MergeWithSpecLabels(instance, map[string]string{
		"app":          GetResourceName(instance),
		"component":    LicensingComponentName,
		"licensing_cr": instance.GetName(),
	})
}

func LabelsForMeta(instance *operatorv1alpha1.IBMLicensing) map[string]string {
	return MergeWithSpecLabels(instance, map[string]string{
		"app.kubernetes.io/name":       GetResourceName(instance),
		"app.kubernetes.io/component":  LicensingComponentName,
		"app.kubernetes.io/managed-by": "operator",
		"app.kubernetes.io/instance":   LicensingReleaseName,
		res.LicensingReleaseLabelKey:   LicensingReleaseName,
	})
}

func LabelsForServiceMonitor(instance *operatorv1alpha1.IBMLicensing) map[string]string {
	return MergeWithSpecLabels(instance, map[string]string{ServiceMonitorSelectorLabel: envValueTrue})
}

func LabelsForLicensingPod(instance *operatorv1alpha1.IBMLicensing) map[string]string {
	podLabels := LabelsForMeta(instance)
	selectorLabels := LabelsForSelector(instance)
	for key, value := range selectorLabels {
		podLabels[key] = value
	}
	// Merge user-provided pod labels — IBM base labels always win
	for k, v := range instance.Spec.Operand.GetPodLabels() {
		if _, exists := podLabels[k]; !exists {
			podLabels[k] = v
		}
	}
	return podLabels
}

// AffinityForLicensingPod returns the affinity for the operand pod.
// IBM-required arch node affinity is always set; user-provided rules are merged on top,
// but user cannot override the IBM NodeAffinity block.
func AffinityForLicensingPod(instance *operatorv1alpha1.IBMLicensing) *corev1.Affinity {
	ibmNodeAffinity := &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{
					{
						MatchExpressions: []corev1.NodeSelectorRequirement{
							{
								Key:      "kubernetes.io/arch",
								Operator: corev1.NodeSelectorOpIn,
								Values:   []string{"amd64", "ppc64le", "s390x"},
							},
						},
					},
				},
			},
		},
	}
	if userAffinity := instance.Spec.Operand.GetAffinity(); userAffinity != nil {
		merged := userAffinity.DeepCopy()
		merged.NodeAffinity = ibmNodeAffinity.NodeAffinity
		return merged
	}
	return ibmNodeAffinity
}

/*
DefaultTolerationsForLicensingPod returns the IBM default tolerations of the operand pod.
They are used when the user does not set any tolerations.
*/
func DefaultTolerationsForLicensingPod() []corev1.Toleration {
	return []corev1.Toleration{
		{
			Key:      "dedicated",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
		{
			Key:      "CriticalAddonsOnly",
			Operator: corev1.TolerationOpExists,
		},
	}
}

/*
TolerationsForLicensingPod returns the tolerations for the operand pod.
A non-empty user list replaces the IBM default tolerations and is returned unchanged.
An unset or empty user list gives the IBM default tolerations.
*/
func TolerationsForLicensingPod(instance *operatorv1alpha1.IBMLicensing) []corev1.Toleration {
	if userTolerations := instance.Spec.Operand.GetTolerations(); len(userTolerations) > 0 {
		return userTolerations
	}
	return DefaultTolerationsForLicensingPod()
}

// AnnotationsForLicensingPod returns the annotations for the operand pod.
// IBM-required annotations always take precedence over user-provided ones.
func AnnotationsForLicensingPod(instance *operatorv1alpha1.IBMLicensing) map[string]string {
	podAnnotations := res.AnnotationsForPod(instance)
	for k, v := range instance.Spec.Operand.GetPodAnnotations() {
		if _, exists := podAnnotations[k]; !exists {
			podAnnotations[k] = v
		}
	}
	return podAnnotations
}

func UpdateVersion(client client.Client, instance *operatorv1alpha1.IBMLicensing) error {
	if instance.Spec.Version != version.Version {
		instance.Spec.Version = version.Version
		return client.Update(context.TODO(), instance)
	}
	return nil
}
