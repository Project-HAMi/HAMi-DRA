/*
Copyright 2026 The HAMi Authors.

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

package dra

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi-DRA/pkg/config"
	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDeleteRequest(t *testing.T, pod *corev1.Pod) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	return admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: pod.Namespace,
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: raw},
		},
	}
}

func podResourceClaim(name, rcName string) corev1.PodResourceClaim {
	return corev1.PodResourceClaim{Name: name, ResourceClaimName: &rcName}
}

func TestValidatingHandle_SkipsPodsWithoutDraLabel(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	existing := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "default-untouched-gpu", Namespace: "default"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(existing).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "untouched", Namespace: "default"},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{podResourceClaim("gpu", "default-untouched-gpu")},
		},
	}

	v := &ValidatingAdmission{Client: fakeClient, Reader: fakeClient}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))

	assert.True(t, resp.Allowed, "pods without the DRA label should always be allowed")

	err := fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: "default-untouched-gpu"},
		&resourceapi.ResourceClaim{})
	assert.NoError(t, err, "ResourceClaim should be left alone when the pod has no DRA label")
}

func TestValidatingHandle_DeletesResourceClaims(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	claimOne := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-multi-gpu-one",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	claimTwo := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-multi-gpu-two",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(claimOne, claimTwo).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "multi",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{
				podResourceClaim("gpu-one", "default-multi-gpu-one"),
				podResourceClaim("gpu-two", "default-multi-gpu-two"),
			},
		},
	}

	v := &ValidatingAdmission{Client: fakeClient, Reader: fakeClient}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))

	require.True(t, resp.Allowed, "pod deletion should always be allowed")

	for _, name := range []string{"default-multi-gpu-one", "default-multi-gpu-two"} {
		err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, &resourceapi.ResourceClaim{})
		assert.True(t, apierrors.IsNotFound(err), "ResourceClaim %s should have been deleted, got: %v", name, err)
	}
}

func TestValidatingHandle_MissingResourceClaimIsIgnored(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "already-gone",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{podResourceClaim("gpu", "default-already-gone-gpu")},
		},
	}

	v := &ValidatingAdmission{Client: fakeClient, Reader: fakeClient}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))

	assert.True(t, resp.Allowed, "a ResourceClaim that is already gone should not block pod deletion")
}

func TestValidatingHandle_MalformedOldObject(t *testing.T) {
	v := &ValidatingAdmission{}
	req := admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "default",
			Operation: admissionv1.Delete,
			OldObject: runtime.RawExtension{Raw: []byte("not-json")},
		},
	}

	resp := v.Handle(context.Background(), req)

	assert.False(t, resp.Allowed)
	assert.Equal(t, int32(400), resp.Result.Code)
}

func TestGetResourceClaimName(t *testing.T) {
	rcName := "default-pod-gpu"
	templateOnly := "default-pod-template"
	pod := &corev1.Pod{
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{
				{Name: "gpu", ResourceClaimName: &rcName},
				{Name: "templated", ResourceClaimTemplateName: &templateOnly},
				{Name: "empty"},
			},
		},
	}

	names := getResourceClaimName(pod)

	assert.Equal(t, []string{"default-pod-gpu"}, names, "only entries with a resolved ResourceClaimName should be returned")
	assert.Equal(t, []string{"default-pod-template"}, getResourceClaimTemplateName(pod),
		"only entries with a ResourceClaimTemplateName should be returned")
}

func TestValidatingHandle_DeletesOnlyOwnResourceClaimTemplates(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	own := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-trainer-worker-nvidia",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	userOwned := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-nic", Namespace: "default"},
	}
	userFalse := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-nic-false",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "false"},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(own, userOwned, userFalse).Build()

	ownName, userName, userFalseName, missingName := own.Name, userOwned.Name, userFalse.Name, "default-trainer-worker-hygon"
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trainer",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{
				{Name: ownName, ResourceClaimTemplateName: &ownName},
				{Name: "nic", ResourceClaimTemplateName: &userName},
				{Name: "nic-false", ResourceClaimTemplateName: &userFalseName},
				{Name: missingName, ResourceClaimTemplateName: &missingName},
			},
		},
	}

	v := &ValidatingAdmission{Client: fakeClient, Reader: fakeClient}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))
	require.True(t, resp.Allowed, "pod deletion should always be allowed")

	err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: ownName}, &resourceapi.ResourceClaimTemplate{})
	assert.True(t, apierrors.IsNotFound(err), "webhook-created template should have been deleted, got: %v", err)
	assert.NoError(t,
		fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: userName}, &resourceapi.ResourceClaimTemplate{}),
		"templates without the DRA label must not be deleted")
	assert.NoError(t,
		fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: userFalseName}, &resourceapi.ResourceClaimTemplate{}),
		"templates with hami.io/dra!=true must not be deleted")
}

func TestValidatingHandle_DryRunKeepsClaims(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	existing := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-p-gpu",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(existing).Build()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Labels: map[string]string{constants.DraLabel: "true"}},
		Spec:       corev1.PodSpec{ResourceClaims: []corev1.PodResourceClaim{podResourceClaim("gpu", "default-p-gpu")}},
	}
	req := newDeleteRequest(t, pod)
	dryRun := true
	req.DryRun = &dryRun

	resp := (&ValidatingAdmission{Client: fakeClient, Reader: fakeClient}).Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: "default-p-gpu"}, &resourceapi.ResourceClaim{}))
}

func TestValidatingHandle_DryRunKeepsTemplates(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	const name = "default-trainer-worker-nvidia"
	existing := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(existing).Build()
	templateName := name
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default", Labels: map[string]string{constants.DraLabel: "true"}},
		Spec: corev1.PodSpec{ResourceClaims: []corev1.PodResourceClaim{{
			Name:                      templateName,
			ResourceClaimTemplateName: &templateName,
		}}},
	}
	req := newDeleteRequest(t, pod)
	dryRun := true
	req.DryRun = &dryRun

	resp := (&ValidatingAdmission{Client: fakeClient, Reader: fakeClient}).Handle(context.Background(), req)
	assert.True(t, resp.Allowed)
	assert.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: name}, &resourceapi.ResourceClaimTemplate{}),
		"dry-run delete must not remove a webhook-created template")
}

func TestValidatingHandle_KeepsUserManagedResourceClaims(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	own := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-p-main",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	shared := &resourceapi.ResourceClaim{ObjectMeta: metav1.ObjectMeta{Name: "team-shared-gpu", Namespace: "default"}}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(own, shared).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Labels: map[string]string{constants.DraLabel: "true"}},
		Spec: corev1.PodSpec{ResourceClaims: []corev1.PodResourceClaim{
			podResourceClaim("gpu", "default-p-main"),
			podResourceClaim("shared", "team-shared-gpu"),
		}},
	}

	resp := (&ValidatingAdmission{Client: fakeClient, Reader: fakeClient}).Handle(context.Background(), newDeleteRequest(t, pod))
	require.True(t, resp.Allowed)

	err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "default-p-main"}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "webhook-generated claim should be deleted")
	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "team-shared-gpu"}, &resourceapi.ResourceClaim{})
	assert.NoError(t, err, "user-managed claim must survive pod deletion")
}

func TestValidatingHandle_DeletesControllerGeneratedResourceClaims(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	// Controller pod using generateName: at admission pod.Name was "", so claim got random name "default-a1b2c-cuda-container"
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-a1b2c-cuda-container",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	userClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-shared-gpu",
			Namespace: "default",
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(claim, userClaim).Build()

	// Pod has controller-generated name "gpu-test-7f89b-xxxx" upon deletion
	claimName := claim.Name
	userClaimName := userClaim.Name
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "gpu-test-7f89b-xxxx",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			ResourceClaims: []corev1.PodResourceClaim{
				{Name: "cuda-container", ResourceClaimName: &claimName},
				{Name: "shared", ResourceClaimName: &userClaimName},
			},
		},
	}

	v := &ValidatingAdmission{Client: fakeClient, Reader: fakeClient}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))
	require.True(t, resp.Allowed)

	err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: claimName}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "controller-generated claim with DRA label should be deleted")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: userClaimName}, &resourceapi.ResourceClaim{})
	assert.NoError(t, err, "user-managed claim without DRA label must not be deleted")
}

func TestValidatingHandle_KeepsUnlabelledResourceClaimWithLegacyPrefix(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	hamiClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-trainer-gpu",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
	}
	userClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-trainer-shared-gpu",
			Namespace: "default",
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(hamiClaim, userClaim).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trainer",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "trainer"}},
			ResourceClaims: []corev1.PodResourceClaim{
				podResourceClaim("gpu", hamiClaim.Name),
				podResourceClaim("shared", userClaim.Name),
			},
		},
	}

	v := &ValidatingAdmission{Client: fakeClient, Reader: fakeClient}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))
	require.True(t, resp.Allowed)

	err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: hamiClaim.Name}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "HAMi-generated claim with DRA label should be deleted")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: userClaim.Name}, &resourceapi.ResourceClaim{})
	assert.NoError(t, err, "user-managed claim without DRA label must not be deleted even when matching legacy prefix")
}

func TestValidatingHandle_DeletesPreUpgradeResourceClaims(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	// Pre-upgrade (v0.2.3) webhook claims: lack constants.DraLabel, but match exact generated name
	preUpgradeClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-legacy-pod-main",
			Namespace: "default",
		},
	}
	preUpgradeSuffixedClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default-legacy-pod-main-nvidia",
			Namespace: "default",
		},
	}
	userClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-team-gpu",
			Namespace: "default",
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(preUpgradeClaim, preUpgradeSuffixedClaim, userClaim).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "legacy-pod",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main"}},
			ResourceClaims: []corev1.PodResourceClaim{
				podResourceClaim("main", preUpgradeClaim.Name),
				podResourceClaim("main-nvidia", preUpgradeSuffixedClaim.Name),
				podResourceClaim("shared", userClaim.Name),
			},
		},
	}

	v := &ValidatingAdmission{
		Client:        fakeClient,
		Reader:        fakeClient,
		DeviceConfigs: []*config.DRADeviceConfig{{Vendor: "nvidia"}},
	}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))
	require.True(t, resp.Allowed)

	err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: preUpgradeClaim.Name}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "pre-upgrade webhook claim without DRA label should be deleted via exact generated name match")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: preUpgradeSuffixedClaim.Name}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "pre-upgrade suffixed webhook claim without DRA label should be deleted via exact generated name match")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: userClaim.Name}, &resourceapi.ResourceClaim{})
	assert.NoError(t, err, "user-managed claim without DRA label must not be deleted")
}

func TestValidatingHandle_DeletesReusedUnlabelledHashedClaim(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))

	unsuffixedHashedName := ClaimName("", "default", "trainer", "worker")
	suffixedHashedName := ClaimName("nvidia", "default", "trainer", "worker")
	unsuffixedHashedClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      unsuffixedHashedName,
			Namespace: "default",
		},
	}
	suffixedHashedClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      suffixedHashedName,
			Namespace: "default",
		},
	}
	optedOutHashedName := ClaimName("nvidia", "default", "trainer", "sidecar")
	optedOutHashedClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      optedOutHashedName,
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "false"},
		},
	}
	userClaim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "shared-team-gpu",
			Namespace: "default",
		},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(unsuffixedHashedClaim, suffixedHashedClaim, optedOutHashedClaim, userClaim).Build()

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trainer",
			Namespace: "default",
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker"}, {Name: "sidecar"}},
			ResourceClaims: []corev1.PodResourceClaim{
				podResourceClaim(unsuffixedHashedName, unsuffixedHashedName),
				podResourceClaim(suffixedHashedName, suffixedHashedName),
				podResourceClaim(optedOutHashedName, optedOutHashedName),
				podResourceClaim("shared", userClaim.Name),
			},
		},
	}

	v := &ValidatingAdmission{
		Client:        fakeClient,
		Reader:        fakeClient,
		DeviceConfigs: []*config.DRADeviceConfig{{Vendor: "nvidia"}},
	}
	resp := v.Handle(context.Background(), newDeleteRequest(t, pod))
	require.True(t, resp.Allowed)

	err := fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: unsuffixedHashedName}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "unlabelled reused unsuffixed hashed claim should be deleted via exact generated name match")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: suffixedHashedName}, &resourceapi.ResourceClaim{})
	assert.True(t, apierrors.IsNotFound(err), "unlabelled reused suffixed hashed claim should be deleted via exact generated name match")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: optedOutHashedName}, &resourceapi.ResourceClaim{})
	assert.NoError(t, err, "claim explicitly labelled hami.io/dra=false must not be deleted even at a generated name")

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: userClaim.Name}, &resourceapi.ResourceClaim{})
	assert.NoError(t, err, "user-managed claim without DRA label must not be deleted")
}
