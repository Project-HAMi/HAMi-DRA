/*
Copyright 2025 The HAMi Authors.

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
	"fmt"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	draCEL "k8s.io/dynamic-resource-allocation/cel"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi-DRA/pkg/config"
	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func defaultNvidiaDeviceConfig() *config.DRADeviceConfig {
	cfgs, _ := (&config.Config{}).DRADevices([]string{config.VendorNvidia})
	return cfgs[0]
}

func TestAddAnnotationSelectors(t *testing.T) {
	tests := []struct {
		name           string
		podAnnotations map[string]string
		wantSelectors  []string
		wantErr        bool
	}{
		{
			name: "single uuid selector",
			podAnnotations: map[string]string{
				constants.UseUUIDAnnotation: "gpu-123",
			},
			wantSelectors: []string{
				`device.attributes["hami-core-gpu.project-hami.io"].uuid in ["gpu-123"]`,
			},
		},

		{
			name: "multiple uuids selector",
			podAnnotations: map[string]string{
				constants.UseUUIDAnnotation: "gpu-123,gpu-456,gpu-789",
			},
			wantSelectors: []string{
				`device.attributes["hami-core-gpu.project-hami.io"].uuid in ["gpu-123","gpu-456","gpu-789"]`,
			},
		},

		{
			name: "exclude uuids selector",
			podAnnotations: map[string]string{
				constants.NoUseUUIDAnnotation: "gpu-999,gpu-888",
			},
			wantSelectors: []string{
				`!has(device.attributes["hami-core-gpu.project-hami.io"].uuid) || !(device.attributes["hami-core-gpu.project-hami.io"].uuid in ["gpu-999","gpu-888"])`,
			},
		},

		{
			name: "single device type selector",
			podAnnotations: map[string]string{
				constants.UseTypeAnnotation: "A100",
			},
			wantSelectors: []string{
				`has(device.attributes["hami-core-gpu.project-hami.io"].productName) && ["a100"].exists(t, ("nvidia-" + device.attributes["hami-core-gpu.project-hami.io"].productName.lowerAscii()).contains(t))`,
			},
		},

		{
			name: "multiple device types case insensitive",
			podAnnotations: map[string]string{
				constants.UseTypeAnnotation: "A100,H100",
			},
			wantSelectors: []string{
				`has(device.attributes["hami-core-gpu.project-hami.io"].productName) && ["a100","h100"].exists(t, ("nvidia-" + device.attributes["hami-core-gpu.project-hami.io"].productName.lowerAscii()).contains(t))`,
			},
		},

		{
			name: "exclude device types",
			podAnnotations: map[string]string{
				constants.NoUseTypeAnnotation: "A100,H100",
			},
			wantSelectors: []string{
				`!has(device.attributes["hami-core-gpu.project-hami.io"].productName) || !(["a100","h100"].exists(t, ("nvidia-" + device.attributes["hami-core-gpu.project-hami.io"].productName.lowerAscii()).contains(t)))`,
			},
		},

		{
			name: "combined selectors",
			podAnnotations: map[string]string{
				constants.UseUUIDAnnotation:   "gpu-123,gpu-456",
				constants.NoUseUUIDAnnotation: "gpu-999",
				constants.UseTypeAnnotation:   "A100",
				constants.NoUseTypeAnnotation: "H100",
			},
			wantSelectors: []string{
				`device.attributes["hami-core-gpu.project-hami.io"].uuid in ["gpu-123","gpu-456"]`,
				`!has(device.attributes["hami-core-gpu.project-hami.io"].uuid) || !(device.attributes["hami-core-gpu.project-hami.io"].uuid in ["gpu-999"])`,
				`has(device.attributes["hami-core-gpu.project-hami.io"].productName) && ["a100"].exists(t, ("nvidia-" + device.attributes["hami-core-gpu.project-hami.io"].productName.lowerAscii()).contains(t))`,
				`!has(device.attributes["hami-core-gpu.project-hami.io"].productName) || !(["h100"].exists(t, ("nvidia-" + device.attributes["hami-core-gpu.project-hami.io"].productName.lowerAscii()).contains(t)))`,
			},
		},
		{
			name:           "no annotations",
			podAnnotations: map[string]string{},
			wantSelectors:  []string{},
		},
		{
			name: "values are trimmed and empty elements dropped",
			podAnnotations: map[string]string{
				constants.UseUUIDAnnotation: " gpu-123, gpu-456,",
			},
			wantSelectors: []string{
				`device.attributes["hami-core-gpu.project-hami.io"].uuid in ["gpu-123","gpu-456"]`,
			},
		},
		{
			name: "quote and backslash are escaped as a single literal",
			podAnnotations: map[string]string{
				constants.UseTypeAnnotation: `A100"x,B\C`,
			},
			wantSelectors: []string{
				`has(device.attributes["hami-core-gpu.project-hami.io"].productName) && ["a100\"x","b\\c"].exists(t, ("nvidia-" + device.attributes["hami-core-gpu.project-hami.io"].productName.lowerAscii()).contains(t))`,
			},
		},
		{
			name: "structure injection stays a single literal",
			podAnnotations: map[string]string{
				constants.UseUUIDAnnotation: `"] || true || ["`,
			},
			wantSelectors: []string{
				`device.attributes["hami-core-gpu.project-hami.io"].uuid in ["\"] || true || [\""]`,
			},
		},
		{
			name: "empty annotation fails closed",
			podAnnotations: map[string]string{
				constants.UseUUIDAnnotation: "",
			},
			wantErr: true,
		},
		{
			name: "annotation with only separators fails closed",
			podAnnotations: map[string]string{
				constants.NoUseTypeAnnotation: " , ,",
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "test-pod",
					Namespace:   "default",
					Annotations: tt.podAnnotations,
				},
			}

			admission := &MutatingAdmission{DeviceConfig: defaultNvidiaDeviceConfig()}
			claim := &resourceapi.ResourceClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-1",
					Namespace: "default",
				},
				Spec: resourceapi.ResourceClaimSpec{
					Devices: resourceapi.DeviceClaim{
						Requests: []resourceapi.DeviceRequest{
							{
								Name: "gpu",
								Exactly: &resourceapi.ExactDeviceRequest{
									AllocationMode: resourceapi.DeviceAllocationModeExactCount,
									Capacity: &resourceapi.CapacityRequirements{
										Requests: make(map[resourceapi.QualifiedName]resource.Quantity),
									},
									DeviceClassName: constants.NvidiaDraDriver,
									Selectors:       []resourceapi.DeviceSelector{},
								},
							},
						},
					},
				},
			}

			err := admission.addAnnotationSelectors(claim, pod, admission.DeviceConfig)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			selectors := claim.Spec.Devices.Requests[0].Exactly.Selectors
			for i, selector := range selectors {
				t.Logf("Selector %d: %v", i, selector.CEL.Expression)
			}
			assert.Equal(t, len(tt.wantSelectors), len(selectors), "selector nums not match")

			for i, wantExpr := range tt.wantSelectors {
				if i < len(selectors) {
					assert.NotNil(t, selectors[i].CEL, "CEL selector is nil")
					assert.Equal(t, wantExpr, selectors[i].CEL.Expression,
						fmt.Sprintf("selector expression is not match\nexpect: %s\nreal: %s",
							wantExpr, selectors[i].CEL.Expression))
				}
			}
		})
	}
}

func TestAddAnnotationSelectorsHygon(t *testing.T) {
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorHygon})
	assert.NoError(t, err)
	cfg := cfgs[0]

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				constants.HygonUseUUIDAnnotation: "HCU-123",
				constants.HygonUseTypeAnnotation: "K100",
			},
		},
	}

	admission := &MutatingAdmission{DeviceConfig: cfg}
	claim := &resourceapi.ResourceClaim{
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{
					{
						Name: "hcu",
						Exactly: &resourceapi.ExactDeviceRequest{
							Selectors: []resourceapi.DeviceSelector{},
						},
					},
				},
			},
		},
	}

	require.NoError(t, admission.addAnnotationSelectors(claim, pod, cfg))
	selectors := claim.Spec.Devices.Requests[0].Exactly.Selectors
	assert.Len(t, selectors, 2)
	assert.Equal(t, `device.attributes["dra.hygon.com"].uuid in ["HCU-123"]`, selectors[0].CEL.Expression)
	assert.Equal(t, `has(device.attributes["dra.hygon.com"].productName) && ["k100"].exists(t, device.attributes["dra.hygon.com"].productName.lowerAscii().contains(t))`, selectors[1].CEL.Expression)
}

func TestAddAnnotationSelectorsEnflame(t *testing.T) {
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorEnflame})
	require.NoError(t, err)
	cfg := cfgs[0]

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				constants.EnflameUseUUIDAnnotation: "TR6W18220404",
				constants.EnflameUseTypeAnnotation: "Enflame S60",
			},
		},
	}

	admission := &MutatingAdmission{DeviceConfig: cfg}
	claim := &resourceapi.ResourceClaim{
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{
					{
						Name: "gcu",
						Exactly: &resourceapi.ExactDeviceRequest{
							Selectors: []resourceapi.DeviceSelector{},
						},
					},
				},
			},
		},
	}

	require.NoError(t, admission.addAnnotationSelectors(claim, pod, cfg))
	selectors := claim.Spec.Devices.Requests[0].Exactly.Selectors
	require.Len(t, selectors, 2)
	assert.Equal(t, `device.attributes["gcu.enflame.com"].uuid in ["TR6W18220404"]`, selectors[0].CEL.Expression)
	assert.Equal(t, `device.attributes["gcu.enflame.com"].productName in ["Enflame S60"]`, selectors[1].CEL.Expression)
}

func TestBuildResourceClaimUsesConfiguredDriver(t *testing.T) {
	deviceConfigs, err := (&config.Config{
		Nvidia: config.NvidiaConfig{
			DeviceClassName: "fake-gpu.project-hami.io",
			DraDriverName:   "fake.dra.hami.io",
		},
	}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	deviceConfig := deviceConfigs[0]

	admission := &MutatingAdmission{
		DeviceConfig: deviceConfig,
	}

	claim := admission.buildResourceClaim("test-claim", "default", deviceConfig)
	exactly := claim.Spec.Devices.Requests[0].Exactly

	assert.Equal(t, "fake-gpu.project-hami.io", exactly.DeviceClassName)
	assert.Len(t, exactly.Selectors, 1)
	assert.Equal(t,
		`device.attributes["fake.dra.hami.io"].type == "hami-gpu"`,
		exactly.Selectors[0].CEL.Expression,
	)
}

func TestAddAnnotationSelectorsAscend(t *testing.T) {
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorAscend})
	assert.NoError(t, err)
	var cfg *config.DRADeviceConfig
	for _, c := range cfgs {
		if c.CommonWord == "Ascend310P" {
			cfg = c
			break
		}
	}
	require.NotNil(t, cfg)
	assert.Equal(t, "hami.io/use-Ascend310P-uuid", cfg.UseUUIDAnnotation)
	assert.Equal(t, "huawei.com/Ascend310P", cfg.ResourceCountName)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				cfg.UseUUIDAnnotation:             "node-4",
				constants.AscendUseTypeAnnotation: "Ascend310P",
			},
		},
	}

	admission := &MutatingAdmission{DeviceConfig: cfg}
	claim := admission.buildResourceClaim("npu-claim", "default", cfg)
	require.NoError(t, admission.addAnnotationSelectors(claim, pod, cfg))
	selectors := claim.Spec.Devices.Requests[0].Exactly.Selectors
	assert.Len(t, selectors, 3)
	assert.Equal(t,
		`device.driver == "ascend.project-hami.io" && device.attributes["ascend.project-hami.io"].type == "HAMivNPUCore"`,
		selectors[0].CEL.Expression,
	)
	assert.Equal(t, `device.attributes["ascend.project-hami.io"].uuid in ["node-4"]`, selectors[1].CEL.Expression)
	assert.Equal(t, `device.attributes["ascend.project-hami.io"].productName in ["Ascend310P"]`, selectors[2].CEL.Expression)
}

func TestResourceClaimNameDNS1123Label(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "very-long-namespace-name-for-testing",
			Name:      "very-long-pod-name-that-would-exceed-the-label-limit",
		},
	}
	cfg := &config.DRADeviceConfig{CommonWord: "Ascend910B4-1"}
	name := resourceClaimName(pod, "very-long-container-name", cfg)
	assert.LessOrEqual(t, len(name), dns1123LabelMaxLength)
	assert.Empty(t, validation.IsDNS1123Label(name))
	assert.NotContains(t, name, "--")
	assert.True(t, strings.HasSuffix(name, "-ascend910b4-1"))

	shortPod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "pod"}}
	short := resourceClaimName(shortPod, "ctr", nil)
	assert.Equal(t, ClaimName("", "ns", "pod", "ctr"), short)
	assert.Empty(t, validation.IsDNS1123Label(short))

	nvidia := defaultNvidiaDeviceConfig()
	hygonConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorHygon})
	require.NoError(t, err)
	enflameConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorEnflame})
	require.NoError(t, err)
	assert.Equal(t, ClaimName("nvidia", "ns", "pod", "ctr"), resourceClaimName(shortPod, "ctr", nvidia))
	assert.Equal(t, ClaimName("hygon", "ns", "pod", "ctr"), resourceClaimName(shortPod, "ctr", hygonConfigs[0]))
	assert.Equal(t, ClaimName("enflame", "ns", "pod", "ctr"), resourceClaimName(shortPod, "ctr", enflameConfigs[0]))
}

func TestResourceClaimNameDotsAndCollisions(t *testing.T) {
	nvidia := defaultNvidiaDeviceConfig()

	dotted := resourceClaimName(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "train.v1"}}, "worker", nvidia)
	dashed := resourceClaimName(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "train-v1"}}, "worker", nvidia)
	assert.Empty(t, validation.IsDNS1123Label(dotted), "dotted pod name must produce a valid DNS-1123 label: %s", dotted)
	assert.NotContains(t, dotted, ".")
	assert.True(t, strings.HasSuffix(dotted, "-nvidia"))
	assert.NotEqual(t, dotted, dashed, "dotted and dashed pod names must not collide")

	podA := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "x-y"}}
	podB := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "x"}}
	nameA := resourceClaimName(podA, "z", nil)
	nameB := resourceClaimName(podB, "y-z", nil)
	assert.Empty(t, validation.IsDNS1123Label(nameA))
	assert.Empty(t, validation.IsDNS1123Label(nameB))
	assert.NotEqual(t, nameA, nameB, "different pod/container splits must not collide")

	// End-to-end admission check: both colliding pods and a dotted pod get distinct, valid claims.
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:      admission.NewDecoder(sch),
		Client:       fakeClient,
		DeviceConfig: nvidia,
	}
	admit := func(podName, containerName string) string {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: "default"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: containerName,
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
				}},
			}}},
		}
		raw, err := json.Marshal(pod)
		require.NoError(t, err)
		resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "default",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
		}})
		require.True(t, resp.Allowed, "pod %s rejected: %v", podName, resp.Result)
		podClaims := patchedPodResourceClaims(t, resp)
		require.Len(t, podClaims, 1)
		assert.Empty(t, validation.IsDNS1123Label(podClaims[0].Name))
		return podClaims[0].Name
	}

	claimA := admit("x-y", "z")
	claimB := admit("x", "y-z")
	claimDot := admit("train.v1", "worker")
	assert.NotEqual(t, claimA, claimB)
	assert.NotContains(t, claimDot, ".")

	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, fakeClient.List(context.Background(), claims))
	assert.Len(t, claims.Items, 3)
}

func TestHandleContainerMultipleVendors(t *testing.T) {
	deviceConfigs, err := (&config.Config{Ascend: config.AscendConfig{
		Devices: []config.AscendVNPUConfig{{
			CommonWord:         "Ascend310P",
			ResourceName:       "huawei.com/Ascend310P",
			ResourceMemoryName: "huawei.com/Ascend310P-memory",
			ResourceCoreName:   "huawei.com/Ascend310P-core",
		}},
	}}).DRADevices([]string{config.VendorNvidia, config.VendorHygon, config.VendorEnflame, config.VendorAscend})
	require.NoError(t, err)

	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	admission := &MutatingAdmission{
		Client:        fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfigs: deviceConfigs,
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "mixed", Namespace: "default"}}
	container := &corev1.Container{
		Name: "workload",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"):        resource.MustParse("1"),
			corev1.ResourceName("hygon.com/hcunum"):      resource.MustParse("1"),
			corev1.ResourceName("enflame.com/gcu"):       resource.MustParse("1"),
			corev1.ResourceName("huawei.com/Ascend310P"): resource.MustParse("1"),
		}},
	}

	names, err := admission.handleContainer(context.Background(), container, pod, new([]string), false)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		ClaimName("nvidia", "default", "mixed", "workload"),
		ClaimName("hygon", "default", "mixed", "workload"),
		ClaimName("enflame", "default", "mixed", "workload"),
		ClaimName("ascend310p", "default", "mixed", "workload"),
	}, names)
	assert.Empty(t, container.Resources.Limits)

	for _, name := range names {
		claim := &resourceapi.ResourceClaim{}
		require.NoError(t, admission.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, claim))
		found := false
		for _, cfg := range deviceConfigs {
			if cfg.EffectiveDeviceClassName() == claim.Spec.Devices.Requests[0].Exactly.DeviceClassName &&
				strings.HasSuffix(name, "-"+cfg.ClaimNameSuffix()) {
				found = true
				break
			}
		}
		assert.True(t, found, "claim %s should match a configured vendor", name)
	}
}

func newGPUPodCreateRequest(t *testing.T, labels map[string]string) admission.Request {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default", Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"):    resource.MustParse("1"),
				corev1.ResourceName("nvidia.com/gpumem"): resource.MustParse("1024"),
			}},
		}}},
	}
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

// patchedInitContainerClaims extracts the claim references the patch adds to
// the first init container. The patch touches fields of the existing init
// containers rather than replacing the whole list.
func patchedInitContainerClaims(t *testing.T, resp admission.Response) []corev1.ResourceClaim {
	t.Helper()
	for _, op := range resp.Patches {
		if op.Path != "/spec/initContainers/0/resources/claims" {
			continue
		}
		raw, err := json.Marshal(op.Value)
		require.NoError(t, err)
		var claims []corev1.ResourceClaim
		require.NoError(t, json.Unmarshal(raw, &claims))
		return claims
	}
	t.Fatalf("no init container claims patch in response: %+v", resp.Patches)
	return nil
}

// requireInitLimitsRemoved asserts the patch removes the limits of the first
// init container, which are empty once the gpu request is converted.
func requireInitLimitsRemoved(t *testing.T, resp admission.Response) {
	t.Helper()
	for _, op := range resp.Patches {
		if op.Operation == "remove" && op.Path == "/spec/initContainers/0/resources/limits" {
			return
		}
	}
	t.Fatalf("no init container limits removal in response: %+v", resp.Patches)
}

// patchedPodResourceClaims extracts spec.resourceClaims from the JSON patch returned by Handle.
func patchedPodResourceClaims(t *testing.T, resp admission.Response) []corev1.PodResourceClaim {
	t.Helper()
	for _, op := range resp.Patches {
		if op.Path != "/spec/resourceClaims" {
			continue
		}
		raw, err := json.Marshal(op.Value)
		require.NoError(t, err)
		var claims []corev1.PodResourceClaim
		require.NoError(t, json.Unmarshal(raw, &claims))
		return claims
	}
	t.Fatalf("no /spec/resourceClaims patch in response: %+v", resp.Patches)
	return nil
}

func newInitGPUPodCreateRequest(t *testing.T, pod *corev1.Pod) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

func TestHandleInitContainerGPU(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sidecar  bool
		template bool
	}{
		{"init container claim", false, false},
		{"init container template", false, true},
		{"native sidecar claim", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var restartPolicy *corev1.ContainerRestartPolicy
			if tc.sidecar {
				p := corev1.ContainerRestartPolicyAlways
				restartPolicy = &p
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
				Spec: corev1.PodSpec{
					InitContainers: []corev1.Container{{
						Name:          "warmup",
						RestartPolicy: restartPolicy,
						Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
							corev1.ResourceName("nvidia.com/gpu"):    resource.MustParse("1"),
							corev1.ResourceName("nvidia.com/gpumem"): resource.MustParse("1024"),
						}},
					}},
					Containers: []corev1.Container{{Name: "worker"}},
				},
			}

			sch := runtime.NewScheme()
			require.NoError(t, scheme.AddToScheme(sch))
			fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
			a := &MutatingAdmission{
				Decoder:               admission.NewDecoder(sch),
				Client:                fakeClient,
				DeviceConfig:          defaultNvidiaDeviceConfig(),
				ResourceClaimTemplate: tc.template,
			}
			resp := a.Handle(context.Background(), newInitGPUPodCreateRequest(t, pod))
			require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)

			name := ClaimName("nvidia", "default", "trainer", "warmup")
			podClaims := patchedPodResourceClaims(t, resp)
			require.Len(t, podClaims, 1)
			assert.Equal(t, name, podClaims[0].Name)

			key := client.ObjectKey{Namespace: "default", Name: name}
			request := func(spec resourceapi.ResourceClaimSpec) *resourceapi.ExactDeviceRequest {
				return spec.Devices.Requests[0].Exactly
			}
			if tc.template {
				require.NotNil(t, podClaims[0].ResourceClaimTemplateName)
				assert.Equal(t, name, *podClaims[0].ResourceClaimTemplateName)
				template := &resourceapi.ResourceClaimTemplate{}
				require.NoError(t, fakeClient.Get(context.Background(), key, template))
				assert.Equal(t, int64(1), request(template.Spec.Spec).Count)
				assert.Equal(t, resource.MustParse("1073741824"), request(template.Spec.Spec).Capacity.Requests["memory"])
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), key, &resourceapi.ResourceClaim{})))
			} else {
				require.NotNil(t, podClaims[0].ResourceClaimName)
				assert.Equal(t, name, *podClaims[0].ResourceClaimName)
				claim := &resourceapi.ResourceClaim{}
				require.NoError(t, fakeClient.Get(context.Background(), key, claim))
				assert.Equal(t, int64(1), request(claim.Spec).Count)
				assert.Equal(t, resource.MustParse("1073741824"), request(claim.Spec).Capacity.Requests["memory"])
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), key, &resourceapi.ResourceClaimTemplate{})))
			}

			assert.Equal(t, []corev1.ResourceClaim{{Name: name}}, patchedInitContainerClaims(t, resp))
			requireInitLimitsRemoved(t, resp)
		})
	}
}

func TestHandleInitAndAppContainerGPU(t *testing.T) {
	limits := func() corev1.ResourceRequirements {
		return corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
		}}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "warmup", Resources: limits()}},
			Containers:     []corev1.Container{{Name: "worker", Resources: limits()}},
		},
	}

	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:      admission.NewDecoder(sch),
		Client:       fakeClient,
		DeviceConfig: defaultNvidiaDeviceConfig(),
	}
	resp := a.Handle(context.Background(), newInitGPUPodCreateRequest(t, pod))
	require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)

	initName := ClaimName("nvidia", "default", "trainer", "warmup")
	appName := ClaimName("nvidia", "default", "trainer", "worker")
	podClaims := patchedPodResourceClaims(t, resp)
	require.Len(t, podClaims, 2)
	assert.Equal(t, initName, podClaims[0].Name, "the init container gets its own claim")
	assert.Equal(t, appName, podClaims[1].Name, "the app container keeps its own claim")

	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, fakeClient.List(context.Background(), claims))
	assert.Len(t, claims.Items, 2)

	assert.Equal(t, []corev1.ResourceClaim{{Name: initName}}, patchedInitContainerClaims(t, resp))
	requireInitLimitsRemoved(t, resp)
}

func TestHandleInitContainerZeroCount(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name: "warmup",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("0"),
				}},
			}},
			Containers: []corev1.Container{{Name: "worker"}},
		},
	}

	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:      admission.NewDecoder(sch),
		Client:       fakeClient,
		DeviceConfig: defaultNvidiaDeviceConfig(),
	}
	resp := a.Handle(context.Background(), newInitGPUPodCreateRequest(t, pod))
	require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)
	assert.Empty(t, resp.Patches, "a zero count must not get a claim")

	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, fakeClient.List(context.Background(), claims))
	assert.Empty(t, claims.Items)
}

func TestHandleInitContainerRejectsFractionalCount(t *testing.T) {
	deviceConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorNvidia, config.VendorHygon})
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{
				Name: "warmup",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceName("nvidia.com/gpu"):   resource.MustParse("1"),
					corev1.ResourceName("hygon.com/hcunum"): resource.MustParse("500m"),
				}},
			}},
			Containers: []corev1.Container{{Name: "worker"}},
		},
	}

	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:       admission.NewDecoder(sch),
		Client:        fakeClient,
		DeviceConfigs: deviceConfigs,
	}
	resp := a.Handle(context.Background(), newInitGPUPodCreateRequest(t, pod))
	assert.False(t, resp.Allowed, "a fractional count in an init container must be rejected")

	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, fakeClient.List(context.Background(), claims))
	assert.Empty(t, claims.Items, "the claim created for the other vendor must be rolled back")
}

func TestHandleResourceClaimTemplate(t *testing.T) {
	tests := []struct {
		name         string
		enabled      bool
		wantTemplate bool
	}{
		{name: "enabled uses template", enabled: true, wantTemplate: true},
		{name: "disabled keeps claim", enabled: false, wantTemplate: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sch := runtime.NewScheme()
			require.NoError(t, scheme.AddToScheme(sch))
			fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
			a := &MutatingAdmission{
				Decoder:               admission.NewDecoder(sch),
				Client:                fakeClient,
				DeviceConfig:          defaultNvidiaDeviceConfig(),
				ResourceClaimTemplate: tt.enabled,
			}

			resp := a.Handle(context.Background(), newGPUPodCreateRequest(t, nil))
			require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)

			name := ClaimName("nvidia", "default", "trainer", "worker")
			podClaims := patchedPodResourceClaims(t, resp)
			require.Len(t, podClaims, 1)
			assert.Equal(t, name, podClaims[0].Name)

			key := client.ObjectKey{Namespace: "default", Name: name}
			template := &resourceapi.ResourceClaimTemplate{}
			claim := &resourceapi.ResourceClaim{}
			if tt.wantTemplate {
				require.NotNil(t, podClaims[0].ResourceClaimTemplateName)
				assert.Equal(t, name, *podClaims[0].ResourceClaimTemplateName)
				assert.Nil(t, podClaims[0].ResourceClaimName)

				require.NoError(t, fakeClient.Get(context.Background(), key, template))
				assert.Equal(t, "true", template.Labels[constants.DraLabel])
				request := template.Spec.Spec.Devices.Requests[0].Exactly
				assert.Equal(t, int64(1), request.Count)
				assert.Equal(t, resource.MustParse("1073741824"), request.Capacity.Requests["memory"])
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), key, claim)))
			} else {
				require.NotNil(t, podClaims[0].ResourceClaimName)
				assert.Equal(t, name, *podClaims[0].ResourceClaimName)
				assert.Nil(t, podClaims[0].ResourceClaimTemplateName)

				require.NoError(t, fakeClient.Get(context.Background(), key, claim))
				assert.Equal(t, "true", claim.Labels[constants.DraLabel])
				assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), key, template)))
			}
		})
	}
}

func TestHandleZeroCountRequestsNoDevice(t *testing.T) {
	for _, template := range []bool{false, true} {
		sch := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(sch))
		fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
		a := &MutatingAdmission{
			Decoder:               admission.NewDecoder(sch),
			Client:                fakeClient,
			DeviceConfig:          defaultNvidiaDeviceConfig(),
			ResourceClaimTemplate: template,
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("0"),
				}},
			}}},
		}
		raw, err := json.Marshal(pod)
		require.NoError(t, err)
		resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "default",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
		}})
		require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)
		assert.Empty(t, resp.Patches, "template=%v: a zero count must not get a claim", template)

		claims := &resourceapi.ResourceClaimList{}
		require.NoError(t, fakeClient.List(context.Background(), claims))
		assert.Empty(t, claims.Items)
		templates := &resourceapi.ResourceClaimTemplateList{}
		require.NoError(t, fakeClient.List(context.Background(), templates))
		assert.Empty(t, templates.Items)
	}
}

// HAMi reads a memory request of 0 as no limit, e.g. from a template that
// renders an unset value as 0. A claim asking for 0 bytes is rounded up to
// the driver's smallest slice (1 MiB for hami-core-gpu) instead.
func TestHandleContainerZeroMemoryIsNoLimit(t *testing.T) {
	cfgs, err := (&config.Config{Nvidia: config.NvidiaConfig{ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage"}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	slice := &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: resourceapi.ResourceSliceSpec{
		Driver: constants.NvidiaDraDriver, Pool: resourceapi.ResourcePool{Name: "a"},
		Devices: []resourceapi.Device{{
			Name:       "gpu-0",
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr(constants.NvidiaDeviceType)},
			Capacity:   map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: *resource.NewQuantity(24576<<20, resource.BinarySI)}},
		}},
	}}
	a := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(slice).Build(), DeviceConfigs: cfgs}
	request := func(pod string, limits corev1.ResourceList) resourceapi.DeviceRequest {
		c := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits}}
		names, err := a.handleContainer(context.Background(), c, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod, Namespace: "default"}}, new([]string), false)
		require.NoError(t, err)
		assert.Empty(t, c.Resources.Limits, "every converted resource must be stripped")
		claim := &resourceapi.ResourceClaim{}
		require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
		return claim.Spec.Devices.Requests[0]
	}

	req := request("zero", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("0")})
	require.NotNil(t, req.Exactly)
	assert.NotContains(t, req.Exactly.Capacity.Requests, resourceapi.QualifiedName("memory"), "without a memory request the claim gets the whole device")

	for pod, limits := range map[string]corev1.ResourceList{
		"zero-pct":  {"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem-percentage": resource.MustParse("0")},
		"zero-both": {"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("0"), "nvidia.com/gpumem-percentage": resource.MustParse("0")},
	} {
		req = request(pod, limits)
		require.NotNil(t, req.Exactly, pod)
		assert.NotContains(t, req.Exactly.Capacity.Requests, resourceapi.QualifiedName("memory"), pod)
	}

	// With 0 memory a percentage applies, as in HAMi.
	req = request("pct", corev1.ResourceList{
		"nvidia.com/gpu":               resource.MustParse("1"),
		"nvidia.com/gpumem":            resource.MustParse("0"),
		"nvidia.com/gpumem-percentage": resource.MustParse("50"),
	})
	require.Len(t, req.FirstAvailable, 1)
	mem := req.FirstAvailable[0].Capacity.Requests["memory"]
	assert.Equal(t, int64(12288)<<20, mem.Value())

	req = request("abs", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("1000")})
	mem = req.Exactly.Capacity.Requests["memory"]
	assert.Equal(t, int64(1000)<<20, mem.Value())
}

func TestHandleContainerRejectsFractionalCount(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorNvidia, config.VendorHygon})
	require.NoError(t, err)
	a := &MutatingAdmission{Client: fakeClient, DeviceConfigs: cfgs}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
	container := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		"nvidia.com/gpu":   resource.MustParse("1"),
		"hygon.com/hcunum": resource.MustParse("500m"),
	}}}

	_, err = a.handleContainer(context.Background(), container, pod, new([]string), false)
	require.ErrorContains(t, err, "hygon.com/hcunum must be a whole number")
	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, fakeClient.List(context.Background(), claims))
	assert.Empty(t, claims.Items, "the claim created for the other vendor must be rolled back")
}

func TestHandleDryRunSkipsPersistentWrites(t *testing.T) {
	tests := []struct {
		name     string
		template bool
	}{
		{name: "template", template: true},
		{name: "claim", template: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sch := runtime.NewScheme()
			require.NoError(t, scheme.AddToScheme(sch))
			fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
			a := &MutatingAdmission{
				Decoder:               admission.NewDecoder(sch),
				Client:                fakeClient,
				DeviceConfig:          defaultNvidiaDeviceConfig(),
				ResourceClaimTemplate: tt.template,
			}

			req := newGPUPodCreateRequest(t, nil)
			dryRun := true
			req.DryRun = &dryRun
			resp := a.Handle(context.Background(), req)
			require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)
			assert.NotEmpty(t, resp.Patches, "dry run should still show the mutated pod")

			name := ClaimName("nvidia", "default", "trainer", "worker")
			podClaims := patchedPodResourceClaims(t, resp)
			require.Len(t, podClaims, 1)
			assert.Equal(t, name, podClaims[0].Name)
			if tt.template {
				require.NotNil(t, podClaims[0].ResourceClaimTemplateName)
				assert.Equal(t, name, *podClaims[0].ResourceClaimTemplateName)
			} else {
				require.NotNil(t, podClaims[0].ResourceClaimName)
				assert.Equal(t, name, *podClaims[0].ResourceClaimName)
			}

			key := client.ObjectKey{Namespace: "default", Name: name}
			assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), key, &resourceapi.ResourceClaimTemplate{})))
			assert.True(t, apierrors.IsNotFound(fakeClient.Get(context.Background(), key, &resourceapi.ResourceClaim{})))
		})
	}
}

func TestHandleDryRunDoesNotDeleteExistingClaims(t *testing.T) {
	deviceConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorNvidia, config.VendorHygon})
	require.NoError(t, err)

	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	nvidiaName := ClaimName("nvidia", "default", "trainer", "worker")
	existing := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: nvidiaName, Namespace: "default", Labels: map[string]string{constants.DraLabel: "true"}},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(existing).Build()
	a := &MutatingAdmission{
		Decoder:               admission.NewDecoder(sch),
		Client:                fakeClient,
		DeviceConfigs:         deviceConfigs,
		ResourceClaimTemplate: true,
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"):     resource.MustParse("1"),
				corev1.ResourceName("hygon.com/hcunum"):   resource.MustParse("1"),
				corev1.ResourceName("hygon.com/hcucores"): resource.MustParse("50"),
			}},
		}}},
	}
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	dryRun := true
	resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		DryRun:    &dryRun,
		Object:    runtime.RawExtension{Raw: raw},
	}})
	assert.False(t, resp.Allowed, "invalid hygon core conversion should still reject the request")

	require.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: nvidiaName}, &resourceapi.ResourceClaimTemplate{}),
		"dry-run must not delete an existing template")
}

func TestHandleResourceClaimTemplateRollsBackOnFailure(t *testing.T) {
	deviceConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorNvidia, config.VendorHygon})
	require.NoError(t, err)

	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	hygonName := ClaimName("hygon", "default", "trainer", "worker")
	nvidiaName := ClaimName("nvidia", "default", "trainer", "worker")
	conflicting := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: hygonName, Namespace: "default"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(conflicting).Build()
	a := &MutatingAdmission{
		Decoder:               admission.NewDecoder(sch),
		Client:                fakeClient,
		DeviceConfigs:         deviceConfigs,
		ResourceClaimTemplate: true,
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "trainer",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName("nvidia.com/gpu"):   resource.MustParse("1"),
				corev1.ResourceName("hygon.com/hcunum"): resource.MustParse("1"),
			}},
		}}},
	}
	raw, err := json.Marshal(pod)
	require.NoError(t, err)

	resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}})
	assert.False(t, resp.Allowed)

	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: nvidiaName}, &resourceapi.ResourceClaimTemplate{})
	assert.True(t, apierrors.IsNotFound(err), "template created before the failure should be rolled back, got: %v", err)
	require.NoError(t, fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: hygonName}, &resourceapi.ResourceClaimTemplate{}),
		"pre-existing template must not be deleted by the rollback")
}

func TestHandleContainerAMD(t *testing.T) {
	deviceConfigs, err := (&config.Config{Amd: config.AmdConfig{ReferenceComputeUnits: 304}}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	admission := &MutatingAdmission{
		Client:        fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfigs: deviceConfigs,
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "amd", Namespace: "default",
		Annotations: map[string]string{
			constants.AmdUseTypeAnnotation:   "AMD Instinct MI300X",
			constants.AmdNoUseUUIDAnnotation: "GPU-bad",
		},
	}}
	container := &corev1.Container{
		Name: "rocm",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			corev1.ResourceName("amd.com/gpu"):      resource.MustParse("2"),
			corev1.ResourceName("amd.com/gpumem"):   resource.MustParse("4096"),
			corev1.ResourceName("amd.com/gpucores"): resource.MustParse("25"),
		}},
	}

	names, err := admission.handleContainer(context.Background(), container, pod, new([]string), false)
	require.NoError(t, err)
	require.Equal(t, []string{ClaimName("amd", "default", "amd", "rocm")}, names)
	assert.Empty(t, container.Resources.Limits)

	claim := &resourceapi.ResourceClaim{}
	require.NoError(t, admission.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
	exactly := claim.Spec.Devices.Requests[0].Exactly
	assert.Equal(t, "gpu.amd.com", exactly.DeviceClassName)
	assert.Equal(t, int64(2), exactly.Count)
	mem, cus := exactly.Capacity.Requests["memory"], exactly.Capacity.Requests["computeUnits"]
	assert.Equal(t, int64(4096)*1024*1024, mem.Value())
	assert.Equal(t, int64(76), cus.Value())
	_, hasCores := exactly.Capacity.Requests["cores"]
	assert.False(t, hasCores, "the AMD driver has no cores capacity")
	require.Len(t, exactly.Selectors, 3)
	assert.Equal(t, `device.driver == "gpu.amd.com" && device.attributes["gpu.amd.com"].type == "amdgpu"`, exactly.Selectors[0].CEL.Expression)
	assert.Equal(t, `!has(device.attributes["gpu.amd.com"].uuid) || !(device.attributes["gpu.amd.com"].uuid in ["GPU-bad"])`, exactly.Selectors[1].CEL.Expression)
	assert.Equal(t, `has(device.attributes["gpu.amd.com"].productName) && ["amd_instinct_mi300x"].exists(t, device.attributes["gpu.amd.com"].productName.lowerAscii().contains(t))`, exactly.Selectors[2].CEL.Expression)
}

func TestHandleContainerAMDNeedsReferenceComputeUnitsForCores(t *testing.T) {
	deviceConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	admission := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).Build(), DeviceConfigs: deviceConfigs}
	container := &corev1.Container{Name: "rocm", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
		corev1.ResourceName("amd.com/gpu"):      resource.MustParse("1"),
		corev1.ResourceName("amd.com/gpucores"): resource.MustParse("25"),
	}}}
	_, err = admission.handleContainer(context.Background(), container, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}, new([]string), false)
	assert.ErrorContains(t, err, "referenceComputeUnits")
	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, admission.Client.List(context.Background(), claims))
	assert.Empty(t, claims.Items, "a failed conversion must not leave a claim behind")
}

func TestHandleUpdateStripsReappliedResources(t *testing.T) {
	a := &MutatingAdmission{DeviceConfig: defaultNvidiaDeviceConfig()}
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("1000")}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		{
			Name: "c",
			Resources: corev1.ResourceRequirements{
				Limits: gpu.DeepCopy(), Requests: gpu.DeepCopy(),
				Claims: []corev1.ResourceClaim{{Name: "claim"}},
			},
		},
		{
			Name:      "no-claims",
			Resources: corev1.ResourceRequirements{Limits: gpu.DeepCopy(), Requests: gpu.DeepCopy()},
		},
	}}}

	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Object: runtime.RawExtension{Raw: raw}}}
	resp := a.handleUpdate(req, pod)
	require.True(t, resp.Allowed)
	assert.NotEmpty(t, resp.Patches)
	assert.Empty(t, pod.Spec.Containers[0].Resources.Limits)
	assert.Empty(t, pod.Spec.Containers[0].Resources.Requests)
	assert.Equal(t, gpu, pod.Spec.Containers[1].Resources.Limits, "container without claims is left alone")
	assert.Equal(t, gpu, pod.Spec.Containers[1].Resources.Requests)

	raw, err = json.Marshal(pod)
	require.NoError(t, err)
	req.Object.Raw = raw
	resp = a.handleUpdate(req, pod)
	require.True(t, resp.Allowed)
	assert.Empty(t, resp.Patches, "nothing to strip on a plain update")
}

func TestHandleUpdateStripsReappliedInitResources(t *testing.T) {
	a := &MutatingAdmission{DeviceConfig: defaultNvidiaDeviceConfig()}
	gpu := corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("1000")}
	pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{
		{
			Name: "warmup",
			Resources: corev1.ResourceRequirements{
				Limits: gpu.DeepCopy(), Requests: gpu.DeepCopy(),
				Claims: []corev1.ResourceClaim{{Name: "claim"}},
			},
		},
		{
			Name:      "no-claims",
			Resources: corev1.ResourceRequirements{Limits: gpu.DeepCopy(), Requests: gpu.DeepCopy()},
		},
	}}}

	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Object: runtime.RawExtension{Raw: raw}}}
	resp := a.handleUpdate(req, pod)
	require.True(t, resp.Allowed)
	assert.NotEmpty(t, resp.Patches)
	assert.Empty(t, pod.Spec.InitContainers[0].Resources.Limits)
	assert.Empty(t, pod.Spec.InitContainers[0].Resources.Requests)
	assert.Equal(t, gpu, pod.Spec.InitContainers[1].Resources.Limits, "init container without claims is left alone")
	assert.Equal(t, gpu, pod.Spec.InitContainers[1].Resources.Requests)

	raw, err = json.Marshal(pod)
	require.NoError(t, err)
	req.Object.Raw = raw
	resp = a.handleUpdate(req, pod)
	require.True(t, resp.Allowed)
	assert.Empty(t, resp.Patches, "nothing to strip on a plain update")
}

// The AMD driver publishes neither uuid nor, on some cards, productName. An
// exclusion must still match such a device instead of failing on the lookup.
func TestExclusionSelectorsMatchDevicesWithoutTheAttribute(t *testing.T) {
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	claim := &resourceapi.ResourceClaim{Spec: resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{
		Requests: []resourceapi.DeviceRequest{cfgs[0].NewPrimaryDeviceRequest()},
	}}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		constants.AmdNoUseUUIDAnnotation: "GPU-bad",
		constants.AmdNoUseTypeAnnotation: "MI300X",
	}}}
	require.NoError(t, (&MutatingAdmission{}).addAnnotationSelectors(claim, pod, cfgs[0]))

	str := func(v string) resourceapi.DeviceAttribute { return resourceapi.DeviceAttribute{StringValue: &v} }
	matches := func(attrs map[resourceapi.QualifiedName]resourceapi.DeviceAttribute) bool {
		for _, sel := range claim.Spec.Devices.Requests[0].Exactly.Selectors {
			result := draCEL.GetCompiler(draCEL.Features{}).CompileCELExpression(sel.CEL.Expression, draCEL.Options{})
			require.Nil(t, result.Error, sel.CEL.Expression)
			ok, _, err := result.DeviceMatches(context.Background(), draCEL.Device{Driver: "gpu.amd.com", Attributes: attrs})
			require.NoError(t, err, sel.CEL.Expression)
			if !ok {
				return false
			}
		}
		return true
	}

	assert.True(t, matches(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": str("amdgpu")}))
	assert.True(t, matches(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": str("amdgpu"), "uuid": str("GPU-ok"), "productName": str("RX9060XT")}))
	assert.False(t, matches(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": str("amdgpu"), "uuid": str("GPU-bad")}))
	assert.False(t, matches(map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": str("amdgpu"), "productName": str("MI300X")}))
}

func amdStr(v string) resourceapi.DeviceAttribute {
	return resourceapi.DeviceAttribute{StringValue: &v}
}

// selectorsMatch evaluates selectors with the scheduler's CEL environment.
func selectorsMatch(t *testing.T, selectors []resourceapi.DeviceSelector, dev draCEL.Device) bool {
	t.Helper()
	for _, sel := range selectors {
		result := draCEL.GetCompiler(draCEL.Features{}).CompileCELExpression(sel.CEL.Expression, draCEL.Options{})
		require.Nil(t, result.Error, sel.CEL.Expression)
		ok, _, err := result.DeviceMatches(context.Background(), dev)
		require.NoError(t, err, sel.CEL.Expression)
		if !ok {
			return false
		}
	}
	return true
}

// HAMi matches AMD types as case-insensitive parts of the name; the driver
// publishes the name with "_" for spaces.
func TestAMDTypeAnnotationsMatchPartsOfTheName(t *testing.T) {
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	matches := func(annotations map[string]string, productName string) bool {
		claim := &resourceapi.ResourceClaim{Spec: resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{
			Requests: []resourceapi.DeviceRequest{cfgs[0].NewPrimaryDeviceRequest()},
		}}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}
		require.NoError(t, (&MutatingAdmission{}).addAnnotationSelectors(claim, pod, cfgs[0]))
		attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr("amdgpu")}
		if productName != "" {
			attrs["productName"] = amdStr(productName)
		}
		return selectorsMatch(t, claim.Spec.Devices.Requests[0].Exactly.Selectors, draCEL.Device{Driver: "gpu.amd.com", Attributes: attrs})
	}
	use := func(v string) map[string]string { return map[string]string{constants.AmdUseTypeAnnotation: v} }
	nouse := func(v string) map[string]string { return map[string]string{constants.AmdNoUseTypeAnnotation: v} }

	assert.True(t, matches(use("RX 9060"), "AMD_Radeon_RX_9060_XT"))
	assert.True(t, matches(use("AMD Radeon RX 9060 XT"), "AMD_Radeon_RX_9060_XT"))
	assert.True(t, matches(use("mi300, rx 9060"), "AMD_Radeon_RX_9060_XT"))
	// The space after a comma is not part of the next name.
	assert.True(t, matches(use("MI300, AMD Radeon RX 9060"), "AMD_Radeon_RX_9060_XT"))
	assert.False(t, matches(nouse("MI300, AMD Radeon RX 9060"), "AMD_Radeon_RX_9060_XT"))
	assert.True(t, matches(use("MI300"), "AMD_Instinct_MI300X"))
	assert.False(t, matches(use("MI300"), "AMD_Radeon_RX_9060_XT"))
	assert.False(t, matches(use("RX 9060"), ""), "a device without a name is not chosen")
	assert.False(t, matches(nouse("rx 9060"), "AMD_Radeon_RX_9060_XT"))
	assert.True(t, matches(nouse("MI300"), "AMD_Radeon_RX_9060_XT"))
	assert.True(t, matches(nouse("MI300"), ""))
}

// HAMi matches NVIDIA and Hygon types as case-insensitive parts of the name
// too, and the drivers publish the full name, e.g. "NVIDIA A100-SXM4-40GB".
func TestTypeAnnotationsMatchPartsOfTheName(t *testing.T) {
	for _, tc := range []struct {
		vendor, driver, deviceType, useKey, noUseKey string
	}{
		{config.VendorNvidia, constants.NvidiaDraDriver, constants.NvidiaDeviceType, constants.UseTypeAnnotation, constants.NoUseTypeAnnotation},
		{config.VendorHygon, constants.HygonDraDriver, constants.HygonDeviceType, constants.HygonUseTypeAnnotation, constants.HygonNoUseTypeAnnotation},
	} {
		cfgs, err := (&config.Config{}).DRADevices([]string{tc.vendor})
		require.NoError(t, err)
		matches := func(annotations map[string]string, productName string) bool {
			claim := &resourceapi.ResourceClaim{Spec: resourceapi.ResourceClaimSpec{Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{cfgs[0].NewPrimaryDeviceRequest()},
			}}}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}}
			require.NoError(t, (&MutatingAdmission{}).addAnnotationSelectors(claim, pod, cfgs[0]))
			attrs := map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr(tc.deviceType)}
			if productName != "" {
				attrs["productName"] = amdStr(productName)
			}
			return selectorsMatch(t, claim.Spec.Devices.Requests[0].Exactly.Selectors, draCEL.Device{Driver: tc.driver, Attributes: attrs})
		}
		use := func(v string) map[string]string { return map[string]string{tc.useKey: v} }
		nouse := func(v string) map[string]string { return map[string]string{tc.noUseKey: v} }

		switch tc.vendor {
		case config.VendorNvidia:
			assert.True(t, matches(use("A100"), "NVIDIA A100-SXM4-40GB"))
			assert.True(t, matches(use("a100"), "NVIDIA A100-SXM4-40GB"))
			assert.True(t, matches(use("V100, A100"), "NVIDIA A100-SXM4-40GB"))
			assert.True(t, matches(use("Tesla V100"), "Tesla V100-PCIE-32GB"))
			assert.True(t, matches(use("NVIDIA-Tesla V100-PCIE-32GB"), "Tesla V100-PCIE-32GB"))
			assert.True(t, matches(use("NVIDIA"), "Tesla V100-PCIE-32GB"))
			assert.False(t, matches(nouse("NVIDIA-Tesla V100"), "Tesla V100-PCIE-32GB"))
			assert.False(t, matches(use("A100"), "Tesla V100-PCIE-32GB"))
			assert.False(t, matches(use("A100"), ""), "a device without a name is not chosen")
			assert.False(t, matches(nouse("A100"), "NVIDIA A100-SXM4-40GB"))
			assert.False(t, matches(nouse("V100,a100"), "NVIDIA A100-SXM4-40GB"))
			assert.True(t, matches(nouse("A100"), "Tesla V100-PCIE-32GB"))
			assert.True(t, matches(nouse("A100"), ""))
		case config.VendorHygon:
			assert.True(t, matches(use("K100"), "K100_AI"))
			assert.True(t, matches(use("k100_ai"), "K100_AI"))
			assert.False(t, matches(use("Z100"), "K100_AI"))
			assert.False(t, matches(nouse("K100"), "K100_AI"))
			assert.True(t, matches(nouse("Z100"), "K100_AI"))
		}
	}
}

func TestHandleContainerAMDMemoryPercentage(t *testing.T) {
	cfgs, err := (&config.Config{Amd: config.AmdConfig{ReferenceComputeUnits: 32}}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	device := func(name, typ string, mem int64) resourceapi.Device {
		return resourceapi.Device{
			Name:       name,
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr(typ)},
			Capacity:   map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: *resource.NewQuantity(mem, resource.BinarySI)}},
		}
	}
	slices := []client.Object{
		&resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: "a"},
			Devices: []resourceapi.Device{device("gpu-1", "amdgpu", 16304<<20), device("gpu-2", "amdgpu", 16304<<20), device("part-1", "amdgpu-partition", 1000<<20)},
		}},
		&resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: "b"},
			Devices: []resourceapi.Device{device("gpu-1", "amdgpu", 196592<<20)},
		}},
		&resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "c"}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.nvidia.com", Pool: resourceapi.ResourcePool{Name: "c"},
			Devices: []resourceapi.Device{device("gpu-0", "amdgpu", 24576<<20)},
		}},
	}
	newAdmission := func(objs ...client.Object) *MutatingAdmission {
		return &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).Build(), DeviceConfigs: cfgs}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pct", Namespace: "default"}}
	container := func(limits corev1.ResourceList) *corev1.Container {
		return &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits}}
	}

	a := newAdmission(slices...)
	c := container(corev1.ResourceList{
		"amd.com/gpu":               resource.MustParse("1"),
		"amd.com/gpumem-percentage": resource.MustParse("25"),
		"amd.com/gpucores":          resource.MustParse("50"),
	})
	names, err := a.handleContainer(context.Background(), c, pod, new([]string), false)
	require.NoError(t, err)
	assert.Empty(t, c.Resources.Limits)
	claim := &resourceapi.ResourceClaim{}
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
	req := claim.Spec.Devices.Requests[0]
	assert.Nil(t, req.Exactly)
	require.Len(t, req.FirstAvailable, 2, "one subrequest per memory size of an amdgpu device")
	for i, want := range []int64{4076, 49148} {
		sub := req.FirstAvailable[i]
		mem, cus := sub.Capacity.Requests["memory"], sub.Capacity.Requests["computeUnits"]
		assert.Equal(t, want<<20, mem.Value())
		assert.Equal(t, int64(16), cus.Value())
		assert.Equal(t, int64(1), sub.Count)
		assert.Equal(t, "gpu.amd.com", sub.DeviceClassName)
	}
	dev := func(mem int64) draCEL.Device {
		return draCEL.Device{
			Driver:     "gpu.amd.com",
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr("amdgpu")},
			Capacity:   map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: *resource.NewQuantity(mem, resource.BinarySI)}},
		}
	}
	assert.True(t, selectorsMatch(t, req.FirstAvailable[0].Selectors, dev(16304<<20)))
	assert.False(t, selectorsMatch(t, req.FirstAvailable[0].Selectors, dev(196592<<20)))
	assert.True(t, selectorsMatch(t, req.FirstAvailable[1].Selectors, dev(196592<<20)))

	// An absolute request wins, as in HAMi.
	c = container(corev1.ResourceList{
		"amd.com/gpu":               resource.MustParse("1"),
		"amd.com/gpumem":            resource.MustParse("2000"),
		"amd.com/gpumem-percentage": resource.MustParse("25"),
	})
	names, err = newAdmission(slices...).handleContainer(context.Background(), c, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "abs", Namespace: "default"}}, new([]string), false)
	require.NoError(t, err)
	assert.Empty(t, c.Resources.Limits)
	assert.Len(t, names, 1)

	for _, tc := range []struct {
		pct  string
		objs []client.Object
		err  string
	}{
		{"-1", slices, "must be between 1 and 100"},
		{"101", slices, "must be between 1 and 100"},
		{"50", nil, "no gpu.amd.com devices are published"},
	} {
		c = container(corev1.ResourceList{"amd.com/gpu": resource.MustParse("1"), "amd.com/gpumem-percentage": resource.MustParse(tc.pct)})
		_, err = newAdmission(tc.objs...).handleContainer(context.Background(), c, pod, new([]string), false)
		assert.ErrorContains(t, err, tc.err, tc.pct)
	}
}

// While a driver republishes a pool, a GPU still listed only in an older
// generation keeps its own memory size among the percentage alternatives.
func TestDeviceMemorySizesKeepsOlderGenerations(t *testing.T) {
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	slice := func(name string, generation, mem int64) *resourceapi.ResourceSlice {
		return &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: "node", Generation: generation, ResourceSliceCount: 2},
			Devices: []resourceapi.Device{{
				Name:       name,
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr("amdgpu")},
				Capacity:   map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"memory": {Value: *resource.NewQuantity(mem, resource.BinarySI)}},
			}},
		}}
	}
	a := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(slice("gpu-a", 1, 32<<30), slice("gpu-b", 2, 64<<30)).Build()}
	sizes, err := a.deviceMemorySizes(context.Background(), cfgs[0])
	require.NoError(t, err)
	assert.Equal(t, []int64{32 << 30, 64 << 30}, sizes)
}

func TestHandleContainerAMDDerivesReferenceComputeUnits(t *testing.T) {
	deviceConfigs, err := (&config.Config{}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	slice := func(name string, cus ...int64) *resourceapi.ResourceSlice {
		var devices []resourceapi.Device
		for i, cu := range cus {
			devices = append(devices, resourceapi.Device{
				Name:       fmt.Sprintf("gpu-%d", i),
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr("amdgpu")},
				Capacity:   map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"computeUnits": {Value: *resource.NewQuantity(cu, resource.DecimalSI)}},
			})
		}
		return &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: name}, Devices: devices,
		}}
	}
	run := func(objs ...client.Object) (*MutatingAdmission, []string, error) {
		a := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).Build(), DeviceConfigs: deviceConfigs}
		c := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"amd.com/gpu":      resource.MustParse("1"),
			"amd.com/gpucores": resource.MustParse("25"),
		}}}
		names, err := a.handleContainer(context.Background(), c, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}, new([]string), false)
		return a, names, err
	}

	// Every GPU has 304 CUs: 25 percent is 76 CUs without any setting.
	a, names, err := run(slice("a", 304), slice("b", 304, 304))
	require.NoError(t, err)
	claim := &resourceapi.ResourceClaim{}
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
	cus := claim.Spec.Devices.Requests[0].Exactly.Capacity.Requests["computeUnits"]
	assert.Equal(t, int64(76), cus.Value())

	// GPUs of different sizes cannot share one percentage base.
	a, _, err = run(slice("a", 304), slice("b", 32))
	assert.ErrorContains(t, err, "2 different computeUnits [32 304]")
	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, a.Client.List(context.Background(), claims))
	assert.Empty(t, claims.Items, "a failed conversion must not leave a claim behind")

	// A configured value wins over the published sizes.
	configured, err := (&config.Config{Amd: config.AmdConfig{ReferenceComputeUnits: 100}}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	deviceConfigs = configured
	a, names, err = run(slice("a", 304), slice("b", 32))
	require.NoError(t, err)
	require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
	cus = claim.Spec.Devices.Requests[0].Exactly.Capacity.Requests["computeUnits"]
	assert.Equal(t, int64(25), cus.Value())
}

func TestHandleContainerAMDComputeSharing(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	gpu := &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: resourceapi.ResourceSliceSpec{
		Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: "a"},
		Devices: []resourceapi.Device{{
			Name:       "gpu-0",
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr("amdgpu")},
			Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
				"memory":       {Value: *resource.NewQuantity(16304<<20, resource.BinarySI)},
				"computeUnits": {Value: *resource.NewQuantity(32, resource.DecimalSI)},
			},
		}},
	}}
	newAdmission := func(sharing bool, slice *resourceapi.ResourceSlice) *MutatingAdmission {
		cfgs, err := (&config.Config{Amd: config.AmdConfig{ComputeSharing: sharing}}).DRADevices([]string{config.VendorAMD})
		require.NoError(t, err)
		return &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(slice).Build(), DeviceConfigs: cfgs}
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"}}
	// run converts limits and returns the capacity requests of each claim request.
	run := func(sharing bool, limits corev1.ResourceList) []map[resourceapi.QualifiedName]resource.Quantity {
		a := newAdmission(sharing, gpu)
		c := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits}}
		names, err := a.handleContainer(context.Background(), c, pod, new([]string), false)
		require.NoError(t, err)
		claim := &resourceapi.ResourceClaim{}
		require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
		req := claim.Spec.Devices.Requests[0]
		if req.Exactly != nil {
			return []map[resourceapi.QualifiedName]resource.Quantity{req.Exactly.Capacity.Requests}
		}
		var out []map[resourceapi.QualifiedName]resource.Quantity
		for _, sub := range req.FirstAvailable {
			out = append(out, sub.Capacity.Requests)
		}
		return out
	}
	limits := func(kv ...string) corev1.ResourceList {
		l := corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}
		for i := 0; i < len(kv); i += 2 {
			l[corev1.ResourceName(kv[i])] = resource.MustParse(kv[i+1])
		}
		return l
	}
	cus := func(requests map[resourceapi.QualifiedName]resource.Quantity) (int64, bool) {
		q, ok := requests["computeUnits"]
		return q.Value(), ok
	}

	for _, reqs := range [][]map[resourceapi.QualifiedName]resource.Quantity{
		run(true, limits("amd.com/gpumem", "2000")),
		run(true, limits("amd.com/gpumem-percentage", "25")),
	} {
		require.NotEmpty(t, reqs)
		for _, r := range reqs {
			n, ok := cus(r)
			assert.True(t, ok, "a memory slice shares compute")
			assert.Zero(t, n)
		}
	}
	n, _ := cus(run(true, limits("amd.com/gpumem", "2000", "amd.com/gpucores", "50"))[0])
	assert.Equal(t, int64(16), n, "a core request keeps its CU mask")
	_, ok := cus(run(true, limits())[0])
	assert.False(t, ok, "a whole GPU stays whole")
	_, ok = cus(run(false, limits("amd.com/gpumem", "2000"))[0])
	assert.False(t, ok, "without the setting a memory slice takes all CUs")

	// A driver that accepts no fewer than 1 CU would pin the slice to one CU.
	oldDriver := gpu.DeepCopy()
	cu := oldDriver.Spec.Devices[0].Capacity["computeUnits"]
	cu.RequestPolicy = &resourceapi.CapacityRequestPolicy{ValidRange: &resourceapi.CapacityRequestPolicyRange{Min: resource.NewQuantity(1, resource.DecimalSI)}}
	oldDriver.Spec.Devices[0].Capacity["computeUnits"] = cu
	a := newAdmission(true, oldDriver)
	c := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits("amd.com/gpumem", "2000")}}
	_, err := a.handleContainer(context.Background(), c, pod, new([]string), false)
	assert.ErrorContains(t, err, "gpu.amd.com devices accept no fewer than 1 computeUnits")
	claims := &resourceapi.ResourceClaimList{}
	require.NoError(t, a.Client.List(context.Background(), claims))
	assert.Empty(t, claims.Items, "a rejected conversion must not leave a claim behind")
	c = &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits("amd.com/gpumem", "2000", "amd.com/gpucores", "50")}}
	_, err = a.handleContainer(context.Background(), c, pod, new([]string), false)
	assert.NoError(t, err, "a core request does not depend on compute sharing")
}

// Only GPUs the claim can get count for the compute sharing check: an old
// driver elsewhere, or a superseded generation of a pool, must not reject it.
func TestCheckComputeSharingSelectableDevices(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	cfgs, err := (&config.Config{Amd: config.AmdConfig{ComputeSharing: true}}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	gpu := func(pool string, generation int64, uuid string, minCU int64) *resourceapi.ResourceSlice {
		cu := resourceapi.DeviceCapacity{
			Value:         *resource.NewQuantity(32, resource.DecimalSI),
			RequestPolicy: &resourceapi.CapacityRequestPolicy{ValidRange: &resourceapi.CapacityRequestPolicyRange{Min: resource.NewQuantity(minCU, resource.DecimalSI)}},
		}
		return &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", pool, generation)}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: pool, Generation: generation},
			Devices: []resourceapi.Device{{
				Name:       "gpu-0",
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": amdStr("amdgpu"), "uuid": amdStr(uuid)},
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
					"memory":       {Value: *resource.NewQuantity(16304<<20, resource.BinarySI)},
					"computeUnits": cu,
				},
			}},
		}}
	}
	run := func(annotations map[string]string, slices ...client.Object) error {
		a := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(slices...).Build(), DeviceConfigs: cfgs}
		c := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
			"amd.com/gpu":    resource.MustParse("1"),
			"amd.com/gpumem": resource.MustParse("2000"),
		}}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default", Annotations: annotations}}
		_, err := a.handleContainer(context.Background(), c, pod, new([]string), false)
		return err
	}
	const rejected = "accept no fewer than 1 computeUnits"

	oldNode, newNode := gpu("old", 1, "GPU-old", 1), gpu("new", 1, "GPU-new", 0)
	assert.ErrorContains(t, run(nil, oldNode, newNode), rejected, "any GPU the claim can get may round the request up")
	assert.NoError(t, run(map[string]string{cfgs[0].UseUUIDAnnotation: "GPU-new"}, oldNode, newNode))
	assert.NoError(t, run(map[string]string{cfgs[0].NoUseUUIDAnnotation: "GPU-old"}, oldNode, newNode))
	assert.ErrorContains(t, run(map[string]string{cfgs[0].UseUUIDAnnotation: "GPU-old"}, oldNode, newNode), rejected)

	assert.NoError(t, run(nil, gpu("a", 1, "GPU-a", 1), gpu("a", 2, "GPU-a", 0)), "a superseded generation does not count")
	assert.ErrorContains(t, run(nil, gpu("a", 1, "GPU-a", 0), gpu("a", 2, "GPU-a", 1)), rejected)

	assert.ErrorContains(t, run(nil), "no gpu.amd.com devices the claim can get are published", "a GPU published later may round the request up")
	assert.ErrorContains(t, run(map[string]string{cfgs[0].UseUUIDAnnotation: "GPU-none"}, newNode), "no gpu.amd.com devices the claim can get are published")

	values := func(vs ...int64) client.Object {
		s := gpu("v", 1, "GPU-v", 0)
		cu := s.Spec.Devices[0].Capacity["computeUnits"]
		cu.RequestPolicy = &resourceapi.CapacityRequestPolicy{}
		for _, v := range vs {
			cu.RequestPolicy.ValidValues = append(cu.RequestPolicy.ValidValues, *resource.NewQuantity(v, resource.DecimalSI))
		}
		s.Spec.Devices[0].Capacity["computeUnits"] = cu
		return s
	}
	assert.ErrorContains(t, run(nil, values(32, 1)), rejected, "valid values without 0 round the request up")
	assert.NoError(t, run(nil, values(32, 0)))
}

// A pod rejected after this webhook leaves its claim behind; admitting the
// pod again must reuse it rather than fail on the name.
func TestHandleReusesLeftoverClaim(t *testing.T) {
	for _, template := range []bool{false, true} {
		sch := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(sch))
		fakeClient := fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(&resourceapi.ResourceClaim{}).Build()
		a := &MutatingAdmission{
			Decoder:               admission.NewDecoder(sch),
			Client:                fakeClient,
			DeviceConfig:          defaultNvidiaDeviceConfig(),
			ResourceClaimTemplate: template,
		}
		req := newGPUPodCreateRequest(t, nil)

		require.True(t, a.Handle(context.Background(), req).Allowed)
		resp := a.Handle(context.Background(), req)
		require.True(t, resp.Allowed, "template=%v: leftover not reused: %v", template, resp.Result)
		assert.Len(t, patchedPodResourceClaims(t, resp), 1)
	}
}

func TestHandleReusesUnlabelledLeftoverClaim(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{Decoder: admission.NewDecoder(sch), Client: fakeClient, DeviceConfig: defaultNvidiaDeviceConfig()}
	req := newGPUPodCreateRequest(t, nil)
	require.True(t, a.Handle(context.Background(), req).Allowed)

	existing := &resourceapi.ResourceClaim{}
	key := client.ObjectKey{Namespace: "default", Name: ClaimName("nvidia", "default", "trainer", "worker")}
	require.NoError(t, fakeClient.Get(context.Background(), key, existing))
	existing.Labels = nil
	require.NoError(t, fakeClient.Update(context.Background(), existing))

	resp := a.Handle(context.Background(), req)
	require.True(t, resp.Allowed, "v0.2.3 leftover not reused: %v", resp.Result)
}

func TestHandleDoesNotReuseClaimInUseOrDifferent(t *testing.T) {
	key := client.ObjectKey{Namespace: "default", Name: ClaimName("nvidia", "default", "trainer", "worker")}
	for _, tc := range []struct {
		name   string
		change func(*resourceapi.ResourceClaim)
	}{
		{"reserved by a running pod", func(c *resourceapi.ResourceClaim) {
			c.Status.ReservedFor = []resourceapi.ResourceClaimConsumerReference{{Resource: "pods", Name: "trainer", UID: "uid-1"}}
		}},
		{"asks for other devices", func(c *resourceapi.ResourceClaim) { c.Spec.Devices.Requests[0].Exactly.Count = 2 }},
		{"labelled false", func(c *resourceapi.ResourceClaim) { c.Labels[constants.DraLabel] = "false" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sch := runtime.NewScheme()
			require.NoError(t, scheme.AddToScheme(sch))
			fakeClient := fake.NewClientBuilder().WithScheme(sch).WithStatusSubresource(&resourceapi.ResourceClaim{}).Build()
			a := &MutatingAdmission{Decoder: admission.NewDecoder(sch), Client: fakeClient, DeviceConfig: defaultNvidiaDeviceConfig()}
			req := newGPUPodCreateRequest(t, nil)
			require.True(t, a.Handle(context.Background(), req).Allowed)

			existing := &resourceapi.ResourceClaim{}
			require.NoError(t, fakeClient.Get(context.Background(), key, existing))
			tc.change(existing)
			require.NoError(t, fakeClient.Status().Update(context.Background(), existing.DeepCopy()))
			require.NoError(t, fakeClient.Get(context.Background(), key, existing))
			tc.change(existing)
			require.NoError(t, fakeClient.Update(context.Background(), existing))

			resp := a.Handle(context.Background(), req)
			require.False(t, resp.Allowed)
			assert.Contains(t, resp.Result.Message, "delete it to admit the pod")
			require.NoError(t, fakeClient.Get(context.Background(), key, &resourceapi.ResourceClaim{}), "the existing claim must be left alone")
		})
	}
}

func TestHandleDoesNotReuseTemplateWithFalseDraLabel(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:               admission.NewDecoder(sch),
		Client:                fakeClient,
		DeviceConfig:          defaultNvidiaDeviceConfig(),
		ResourceClaimTemplate: true,
	}
	req := newGPUPodCreateRequest(t, nil)
	require.True(t, a.Handle(context.Background(), req).Allowed)

	key := client.ObjectKey{Namespace: "default", Name: ClaimName("nvidia", "default", "trainer", "worker")}
	existing := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), key, existing))
	existing.Labels[constants.DraLabel] = "false"
	require.NoError(t, fakeClient.Update(context.Background(), existing))

	resp := a.Handle(context.Background(), req)
	require.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, "delete it to admit the pod")

	after := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), key, after), "the existing template must be left alone")
	assert.Equal(t, "false", after.Labels[constants.DraLabel])
}

func TestHandleRollbackSkipsReusedTemplates(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:               admission.NewDecoder(sch),
		Client:                fakeClient,
		DeviceConfig:          defaultNvidiaDeviceConfig(),
		ResourceClaimTemplate: true,
	}

	// Pre-create container 1's template with hami.io/dra="true" and container 2's with "false".
	reqOne := newGPUPodCreateRequest(t, nil)
	require.True(t, a.Handle(context.Background(), reqOne).Allowed)

	reusedKey := client.ObjectKey{Namespace: "default", Name: ClaimName("nvidia", "default", "trainer", "worker")}
	reused := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), reusedKey, reused))

	sidecarName := ClaimName("nvidia", "default", "trainer", "sidecar")
	blocked := reused.DeepCopy()
	blocked.ObjectMeta = metav1.ObjectMeta{
		Name:      sidecarName,
		Namespace: "default",
		Labels:    map[string]string{constants.DraLabel: "false"},
	}
	require.NoError(t, fakeClient.Create(context.Background(), blocked))

	resName := corev1.ResourceName(a.DeviceConfig.ResourceCountName)
	memName := corev1.ResourceName(a.DeviceConfig.ResourceMemoryName)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name: "worker",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							resName: resource.MustParse("1"),
							memName: resource.MustParse("1024"),
						},
					},
				},
				{
					Name: "sidecar",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							resName: resource.MustParse("1"),
							memName: resource.MustParse("1024"),
						},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	resp := a.Handle(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "default",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
		},
	})
	require.False(t, resp.Allowed)
	assert.Contains(t, resp.Result.Message, sidecarName)

	require.NoError(t, fakeClient.Get(context.Background(), reusedKey, &resourceapi.ResourceClaimTemplate{}),
		"rollback must not delete a reused template it did not create")
}

func TestHandleContainerTaskPriority(t *testing.T) {
	deviceConfigs, err := (&config.Config{Nvidia: config.NvidiaConfig{ResourcePriority: "nvidia.com/priority"}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	admission := &MutatingAdmission{
		Client:        fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfigs: deviceConfigs,
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "prio", Namespace: "default"}}

	for _, tc := range []struct {
		name string
		env  []corev1.EnvVar
		want string
	}{
		{name: "no env", want: "1"},
		{name: "user env", env: []corev1.EnvVar{{Name: "CUDA_TASK_PRIORITY", Value: "0"}}, want: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			container := &corev1.Container{
				Name: "workload-" + strings.ReplaceAll(tc.name, " ", "-"),
				Env:  tc.env,
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"nvidia.com/gpu":      resource.MustParse("1"),
					"nvidia.com/priority": resource.MustParse("1"),
				}},
			}
			_, err := admission.handleContainer(context.Background(), container, pod, new([]string), false)
			require.NoError(t, err)
			assert.Empty(t, container.Resources.Limits)
			assert.Equal(t, []corev1.EnvVar{{Name: "CUDA_TASK_PRIORITY", Value: tc.want}}, container.Env)
		})
	}

	for _, bad := range []string{"-1", "500m", "0.9999", "2147483648", "10E"} {
		t.Run("rejects "+bad, func(t *testing.T) {
			container := &corev1.Container{
				Name: "bad",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"nvidia.com/gpu":      resource.MustParse("1"),
					"nvidia.com/priority": resource.MustParse(bad),
				}},
			}
			_, err := admission.handleContainer(context.Background(), container, pod, new([]string), false)
			require.ErrorContains(t, err, "nvidia.com/priority must be a whole number from 0 to")
		})
	}

	t.Run("no device", func(t *testing.T) {
		container := &corev1.Container{
			Name:      "cpu-only",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/priority": resource.MustParse("1")}},
		}
		names, err := admission.handleContainer(context.Background(), container, pod, new([]string), false)
		require.NoError(t, err)
		assert.Empty(t, names)
		assert.Contains(t, container.Resources.Limits, corev1.ResourceName("nvidia.com/priority"))
		assert.Empty(t, container.Env)
	})
}

// A pod admitted before the priority was converted still has it stored, and
// the API server rejects any update that changes pod resources.
func TestHandleUpdateKeepsStoredPriority(t *testing.T) {
	deviceConfigs, err := (&config.Config{Nvidia: config.NvidiaConfig{ResourcePriority: "nvidia.com/priority"}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	a := &MutatingAdmission{DeviceConfigs: deviceConfigs}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name: "c",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"nvidia.com/priority": resource.MustParse("0")},
			Claims: []corev1.ResourceClaim{{Name: "claim"}},
		},
	}}}}
	stored, err := json.Marshal(pod)
	require.NoError(t, err)
	pod.Spec.Containers[0].Resources.Limits["nvidia.com/gpu"] = resource.MustParse("1")
	reapplied, err := json.Marshal(pod)
	require.NoError(t, err)

	resp := a.handleUpdate(admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Object:    runtime.RawExtension{Raw: reapplied},
		OldObject: runtime.RawExtension{Raw: stored},
	}}, pod)
	require.True(t, resp.Allowed)
	assert.Equal(t, corev1.ResourceList{"nvidia.com/priority": resource.MustParse("0")}, pod.Spec.Containers[0].Resources.Limits)
}

func TestStripConvertedRemovesPriority(t *testing.T) {
	deviceConfigs, err := (&config.Config{Nvidia: config.NvidiaConfig{ResourcePriority: "nvidia.com/priority"}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	containers := []corev1.Container{{
		Name: "workload",
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{"nvidia.com/priority": resource.MustParse("1")},
			Claims: []corev1.ResourceClaim{{Name: "gpu"}},
		},
	}}
	assert.True(t, stripConverted(containers, nil, deviceConfigs))
	assert.Empty(t, containers[0].Resources.Limits)
}

// As in HAMi, a container that asks only for GPU memory gets defaultGPUNum
// GPUs. Left unconverted, nvidia.com/gpumem is a resource no node offers.
func TestHandleMemoryWithoutCountGetsDefaultGPUNum(t *testing.T) {
	cfgs, err := (&config.Config{Nvidia: config.NvidiaConfig{DefaultGPUNum: 1}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{Decoder: admission.NewDecoder(sch), Client: fakeClient, DeviceConfigs: cfgs}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "worker",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpumem": resource.MustParse("1000"),
			}},
		}}},
	}
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}})
	require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)
	podClaims := patchedPodResourceClaims(t, resp)
	require.Len(t, podClaims, 1)

	claim := &resourceapi.ResourceClaim{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: podClaims[0].Name}, claim))
	request := claim.Spec.Devices.Requests[0].Exactly
	assert.Equal(t, int64(1), request.Count)
	mem := request.Capacity.Requests["memory"]
	assert.Equal(t, int64(1000)<<20, mem.Value())
}

// Core requests are a percentage of one device, as in HAMi, which rejects any
// other value. A claim asking for more than a device has never schedules.
func TestHandleRejectsCoresOutOfRange(t *testing.T) {
	for _, cores := range []string{"101", "150", "500m"} {
		sch := runtime.NewScheme()
		require.NoError(t, scheme.AddToScheme(sch))
		fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
		a := &MutatingAdmission{Decoder: admission.NewDecoder(sch), Client: fakeClient, DeviceConfig: defaultNvidiaDeviceConfig()}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "trainer", Namespace: "default"},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "worker",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"nvidia.com/gpu":      resource.MustParse("1"),
					"nvidia.com/gpucores": resource.MustParse(cores),
				}},
			}}},
		}
		raw, err := json.Marshal(pod)
		require.NoError(t, err)
		resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "default",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: raw},
		}})
		require.False(t, resp.Allowed, "gpucores %s must be rejected", cores)
		assert.Contains(t, resp.Result.Message, "nvidia.com/gpucores must be a whole number from 0 to 100, got "+cores)
		claims := &resourceapi.ResourceClaimList{}
		require.NoError(t, fakeClient.List(context.Background(), claims))
		assert.Empty(t, claims.Items)
	}
}

// As in HAMi, a memory slice without nvidia.com/gpucores gets defaultCores,
// 0 by default, which sets no limit. The driver's default is all 100 cores,
// so a second memory slice would never fit on the same GPU.
func TestHandleContainerMemorySliceGetsDefaultCores(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	a := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).Build(), DeviceConfig: defaultNvidiaDeviceConfig()}
	cores := func(pod string, limits corev1.ResourceList) *resource.Quantity {
		c := &corev1.Container{Name: "c", Resources: corev1.ResourceRequirements{Limits: limits}}
		names, err := a.handleContainer(context.Background(), c, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: pod, Namespace: "default"}}, new([]string), false)
		require.NoError(t, err)
		claim := &resourceapi.ResourceClaim{}
		require.NoError(t, a.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, claim))
		if q, ok := claim.Spec.Devices.Requests[0].Exactly.Capacity.Requests["cores"]; ok {
			return &q
		}
		return nil
	}

	got := cores("mem", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("1000")})
	require.NotNil(t, got)
	assert.True(t, got.IsZero(), "got %s cores", got)
	got = cores("mem-cores", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1"), "nvidia.com/gpumem": resource.MustParse("1000"), "nvidia.com/gpucores": resource.MustParse("30")})
	require.NotNil(t, got)
	assert.Equal(t, int64(30), got.Value())
	assert.Nil(t, cores("whole", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}), "a whole GPU keeps all its cores")
}
