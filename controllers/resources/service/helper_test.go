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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	operatorv1alpha1 "github.com/IBM/ibm-licensing-operator/api/v1alpha1"
	"github.com/IBM/ibm-licensing-operator/controllers/resources"
)

// Required for failing deployment update call and recreating it
type failUpdateWrapper struct {
	client.Client
}

// Fail update call if the object is a deployment with the "fail-update" flag present
func (c *failUpdateWrapper) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if deployment, ok := obj.(*appsv1.Deployment); ok {
		if _, exists := deployment.ObjectMeta.Labels["fail-update"]; exists {
			return fmt.Errorf("failed to update the deployment because of the fail-update flag present")
		}
	}

	return c.Client.Update(ctx, obj, opts...)
}

func TestUpdateResourceDoesNotRemoveExistingLabelsAndAnnotations(t *testing.T) {
	deploymentName := "deployment"
	secretName := "secret"
	namespace := "test"
	opts := zap.Options{
		Development: true,
		TimeEncoder: zapcore.RFC3339TimeEncoder,
	}
	logger := zap.New(zap.UseFlagOptions(&opts))

	// Create a found resource with some custom metadata not present in the expected resource
	foundSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        secretName,
			Namespace:   namespace,
			Labels:      map[string]string{"existing-label": "existing-value"},
			Annotations: map[string]string{"existing-annotation": "existing-value"},
		},
	}

	// Also create a deployment to test different types of resources with this functionality
	foundDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        deploymentName,
			Namespace:   namespace,
			Labels:      map[string]string{"existing-label": "existing-value", "fail-update": "true"},
			Annotations: map[string]string{"existing-annotation": "existing-value", "fail-update": "true"},
		},
	}

	// Build the client with the found resource
	fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(foundSecret, foundDeployment).Build()
	wrappedClient := &failUpdateWrapper{fakeClient}

	// Create an expected resource with some expected metadata (different to the existing metadata)
	expectedSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:        secretName,
			Namespace:   namespace,
			Labels:      map[string]string{"expected-label": "expected-value"},
			Annotations: map[string]string{"expected-annotation": "expected-value"},
		},
	}

	// Update the resource with an expected one and fetch the updated state from the cluster
	_, err := resources.UpdateResource(&logger, wrappedClient, expectedSecret, foundSecret)
	assert.NoError(t, err)
	err = wrappedClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: secretName}, foundSecret)
	assert.NoError(t, err)

	// Check both metadata values present
	assert.Equal(t, "existing-value", foundSecret.GetLabels()["existing-label"])
	assert.Equal(t, "expected-value", foundSecret.GetLabels()["expected-label"])
	assert.Equal(t, "existing-value", foundSecret.GetAnnotations()["existing-annotation"])
	assert.Equal(t, "expected-value", foundSecret.GetAnnotations()["expected-annotation"])

	// Create another expected resource with some updated metadata
	expectedSecret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: namespace,
			Labels: map[string]string{
				"new-expected-label": "expected-value",
				"expected-label":     "expected-value-updated",
			},
			Annotations: map[string]string{
				"new-expected-annotation": "expected-value",
				"expected-annotation":     "expected-value-updated",
			},
		},
	}

	// Update the resource with the expected one and fetch the updated state from the cluster
	_, err = resources.UpdateResource(&logger, wrappedClient, expectedSecret, foundSecret)
	assert.NoError(t, err)
	err = wrappedClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: secretName}, foundSecret)
	assert.NoError(t, err)

	// Check all metadata present and with the correct values
	assert.Equal(t, "existing-value", foundSecret.GetLabels()["existing-label"])
	assert.Equal(t, "expected-value-updated", foundSecret.GetLabels()["expected-label"])
	assert.Equal(t, "expected-value", foundSecret.GetLabels()["new-expected-label"])
	assert.Equal(t, "existing-value", foundSecret.GetAnnotations()["existing-annotation"])
	assert.Equal(t, "expected-value-updated", foundSecret.GetAnnotations()["expected-annotation"])
	assert.Equal(t, "expected-value", foundSecret.GetAnnotations()["new-expected-annotation"])

	// Create another expected resource but of different type
	expectedDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:        deploymentName,
			Namespace:   namespace,
			Labels:      map[string]string{"expected-label": "expected-value"},
			Annotations: map[string]string{"expected-annotation": "expected-value"},
		},
	}

	// Update the resource with an expected one and fetch the updated state from the cluster
	_, err = resources.UpdateResource(&logger, wrappedClient, expectedDeployment, foundDeployment)
	assert.NoError(t, err)
	err = wrappedClient.Get(context.TODO(), types.NamespacedName{Namespace: namespace, Name: deploymentName}, foundDeployment)
	assert.NoError(t, err)

	// Check both metadata values present
	assert.Equal(t, "existing-value", foundDeployment.GetLabels()["existing-label"])
	assert.Equal(t, "expected-value", foundDeployment.GetLabels()["expected-label"])
	assert.Equal(t, "existing-value", foundDeployment.GetAnnotations()["existing-annotation"])
	assert.Equal(t, "expected-value", foundDeployment.GetAnnotations()["expected-annotation"])
}

// Simulates an API server that rejects the object on update and, like the real one, validates it on dry-run create.
// Non-dry-run creates are passed through and counted, so tests can assert that no real object was created.
type rejectingClient struct {
	client.Client
	rejected    bool
	realCreates int
}

func (c *rejectingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if c.rejected {
		return fmt.Errorf("update rejected")
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *rejectingClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	createOpts := &client.CreateOptions{}
	createOpts.ApplyOptions(opts)
	dryRun := len(createOpts.DryRun) == 1 && createOpts.DryRun[0] == metav1.DryRunAll

	if !dryRun {
		c.realCreates++
		return c.Client.Create(ctx, obj, opts...)
	}
	if c.rejected {
		return apierrors.NewInvalid(schema.GroupKind{Group: "apps", Kind: "Deployment"}, obj.GetName(), field.ErrorList{
			field.NotSupported(field.NewPath("spec", "template", "spec", "tolerations").Index(0).Child("operator"), "Foo", []string{"Exists", "Equal"}),
		})
	}
	return c.Client.Create(ctx, obj, opts...)
}

// Answers a dry-run create with the configured error and fails the update of deployments with the "fail-update" label
type dryRunErrorClient struct {
	failUpdateWrapper
	dryRunErr     error
	dryRunCreates int
}

func (c *dryRunErrorClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	createOpts := &client.CreateOptions{}
	createOpts.ApplyOptions(opts)
	if len(createOpts.DryRun) == 1 && createOpts.DryRun[0] == metav1.DryRunAll {
		c.dryRunCreates++
		return c.dryRunErr
	}
	return c.Client.Create(ctx, obj, opts...)
}

func TestUpdateResourceRecreatesResourceWhenDryRunFailsWithNonInvalidError(t *testing.T) {
	logger := zap.New(zap.UseFlagOptions(&zap.Options{Development: true, TimeEncoder: zapcore.RFC3339TimeEncoder}))
	key := types.NamespacedName{Namespace: "test", Name: "deployment"}
	groupResource := schema.GroupResource{Group: "apps", Resource: "deployments"}
	newDeployment := func() *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	}

	tests := map[string]error{
		// Expected for a valid resource, the API server validates the object before it checks for existence
		"already exists":             apierrors.NewAlreadyExists(groupResource, key.Name),
		"webhook denied the dry-run": apierrors.NewForbidden(groupResource, key.Name, fmt.Errorf("admission webhook does not support dry run")),
		"timeout":                    apierrors.NewTimeoutError("request timed out", 1),
		"plain error":                fmt.Errorf("connection refused"),
	}
	for name, dryRunErr := range tests {
		t.Run(name, func(t *testing.T) {
			fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(newDeployment()).Build()
			found := newDeployment()
			assert.NoError(t, fakeClient.Get(context.TODO(), key, found))
			expected := newDeployment()
			expected.Labels = map[string]string{"fail-update": "true"}
			wrapped := &dryRunErrorClient{failUpdateWrapper: failUpdateWrapper{fakeClient}, dryRunErr: dryRunErr}

			_, err := resources.UpdateResource(&logger, wrapped, expected, found)

			assert.NoError(t, err)
			assert.Equal(t, 1, wrapped.dryRunCreates, "validation must use a dry-run create")
			assert.NoError(t, fakeClient.Get(context.TODO(), key, &appsv1.Deployment{}), "deployment is recreated after the delete")
		})
	}
}

func TestUpdateResourceKeepsExistingResourceWhenExpectedOneIsInvalid(t *testing.T) {
	logger := zap.New(zap.UseFlagOptions(&zap.Options{Development: true, TimeEncoder: zapcore.RFC3339TimeEncoder}))
	key := types.NamespacedName{Namespace: "test", Name: "deployment"}

	newDeployment := func() *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
	}

	t.Run("invalid expected resource does not delete the existing one", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(newDeployment()).Build()
		wrapped := &rejectingClient{Client: fakeClient, rejected: true}
		found := newDeployment()
		assert.NoError(t, fakeClient.Get(context.TODO(), key, found))

		_, err := resources.UpdateResource(&logger, wrapped, newDeployment(), found)

		assert.ErrorContains(t, err, "existing one is left unchanged")
		assert.Zero(t, wrapped.realCreates, "validation must use a dry-run create, not a real one")
		assert.NoError(t, fakeClient.Get(context.TODO(), key, &appsv1.Deployment{}), "existing deployment must not be deleted")
	})

	t.Run("valid expected resource is still recreated when update fails", func(t *testing.T) {
		fakeClient := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(newDeployment()).Build()
		found := newDeployment()
		assert.NoError(t, fakeClient.Get(context.TODO(), key, found))
		expected := newDeployment()
		expected.Labels = map[string]string{"fail-update": "true"}

		_, err := resources.UpdateResource(&logger, &failUpdateWrapper{fakeClient}, expected, found)

		assert.NoError(t, err)
		err = fakeClient.Get(context.TODO(), key, &appsv1.Deployment{})
		assert.NoError(t, err, "deployment is recreated after the delete")
	})
}

func TestTolerationsForLicensingPod(t *testing.T) {
	ibmDefaults := []corev1.Toleration{
		{Key: "dedicated", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists},
	}
	userTolerations := []corev1.Toleration{
		{Key: "ils-only", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule},
		{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute},
	}

	tests := []struct {
		name    string
		operand *operatorv1alpha1.OperandPodConfig
		want    []corev1.Toleration
	}{
		{"operand config unset gives the IBM defaults", nil, ibmDefaults},
		{"nil user list gives the IBM defaults", &operatorv1alpha1.OperandPodConfig{}, ibmDefaults},
		{
			"empty user list gives the IBM defaults",
			&operatorv1alpha1.OperandPodConfig{Tolerations: []corev1.Toleration{}},
			ibmDefaults,
		},
		{
			"non-empty user list replaces the IBM defaults and keeps its order",
			&operatorv1alpha1.OperandPodConfig{Tolerations: userTolerations},
			userTolerations,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			instance := &operatorv1alpha1.IBMLicensing{Spec: operatorv1alpha1.IBMLicensingSpec{Operand: tt.operand}}
			assert.Equal(t, tt.want, TolerationsForLicensingPod(instance))
		})
	}
}
