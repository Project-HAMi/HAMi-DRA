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

package volcano

import (
	"context"
	"encoding/json"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	vcv1alpha1 "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	busv1alpha1 "volcano.sh/apis/pkg/apis/bus/v1alpha1"

	"github.com/Project-HAMi/HAMi-DRA/pkg/config"
	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	"github.com/Project-HAMi/HAMi-DRA/pkg/webhook/dra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var quickstartJob = &vcv1alpha1.Job{
	ObjectMeta: metav1.ObjectMeta{
		Name:      "quickstart-job",
		Namespace: "default",
	},
	Spec: vcv1alpha1.JobSpec{
		MinAvailable:  3,
		SchedulerName: "volcano",
		Policies: []vcv1alpha1.LifecyclePolicy{
			{
				Event:  busv1alpha1.PodFailedEvent,
				Action: busv1alpha1.RestartJobAction,
			},
		},
		Tasks: []vcv1alpha1.TaskSpec{
			{
				Replicas: 3,
				Name:     "completion-task",
				Policies: []vcv1alpha1.LifecyclePolicy{
					{
						Event:  busv1alpha1.TaskCompletedEvent,
						Action: busv1alpha1.CompleteJobAction,
					},
				},
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:    "busybox-container",
								Image:   "busybox:latest",
								Command: []string{"sh", "-c", `echo "Job is running and will complete!"; sleep 100; echo "Job done!"`},
								Resources: corev1.ResourceRequirements{
									Requests: corev1.ResourceList{
										corev1.ResourceCPU:                       resource.MustParse("1"),
										corev1.ResourceName("nvidia.com/gpu"):    resource.MustParse("1"),
										corev1.ResourceName("nvidia.com/gpumem"): resource.MustParse("1000"),
									},
									Limits: corev1.ResourceList{
										corev1.ResourceCPU:                       resource.MustParse("1"),
										corev1.ResourceName("nvidia.com/gpu"):    resource.MustParse("1"),
										corev1.ResourceName("nvidia.com/gpumem"): resource.MustParse("1000"),
									},
								},
							},
						},
						RestartPolicy: corev1.RestartPolicyNever,
					},
				},
			},
		},
	},
}

func TestMutatingAdmission_Handle(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))

	decoder := admission.NewDecoder(sch)
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()

	deviceConfig := &config.DRADeviceConfig{
		ResourceCountName:  "nvidia.com/gpu",
		ResourceMemoryName: "nvidia.com/gpumem",
		ResourceCoreName:   "nvidia.com/gpucores",
		RequestName:        "gpu",
		DeviceType:         constants.NvidiaDeviceType,
	}

	tests := []struct {
		name        string
		job         *vcv1alpha1.Job
		wantPatched bool
	}{
		{
			name:        "quickstart-job from vcjob-quickstart.yaml",
			job:         quickstartJob.DeepCopy(),
			wantPatched: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jobRaw, err := json.Marshal(tt.job)
			require.NoError(t, err)

			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Namespace: tt.job.Namespace,
					Operation: admissionv1.Create,
					Object: runtime.RawExtension{
						Raw: jobRaw,
					},
				},
			}

			admission := &MutatingAdmission{
				Decoder:      decoder,
				Client:       fakeClient,
				DeviceConfig: deviceConfig,
			}

			resp := admission.Handle(context.Background(), req)

			if tt.wantPatched {
				assert.True(t, resp.Allowed, "expected patch to be allowed")
				assert.NotEmpty(t, resp.Patches, "expected non-empty patch")
			} else {
				assert.True(t, resp.Allowed, "expected allowed response")
				if resp.Patch != nil {
					assert.Empty(t, resp.Patches, "expected no patch when no GPU count resource")
				}
			}
		})
	}
}

func TestHandleTaskProcessesAllContainers(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))

	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()

	admission := &MutatingAdmission{
		Client: fakeClient,
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName:  "nvidia.com/gpu",
			ResourceMemoryName: "nvidia.com/gpumem",
			ResourceCoreName:   "nvidia.com/gpucores",
			RequestName:        "gpu",
		},
	}

	gpuResources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
		},
	}
	task := &vcv1alpha1.TaskSpec{
		Name: "multi-gpu-task",
		Template: corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "gpu-one", Resources: *gpuResources.DeepCopy()},
					{Name: "cpu-only"},
					{Name: "gpu-two", Resources: *gpuResources.DeepCopy()},
				},
			},
		},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "multi", Namespace: "default"}}

	rctNames, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{
		dra.ClaimName("", "default", "multi", "multi-gpu-task", "gpu-one"),
		dra.ClaimName("", "default", "multi", "multi-gpu-task", "gpu-two"),
	}, rctNames)

	for _, i := range []int{0, 2} {
		container := task.Template.Spec.Containers[i]
		assert.NotContains(t, container.Resources.Limits, corev1.ResourceName("nvidia.com/gpu"),
			"GPU count resource should be removed from container %s", container.Name)
		require.Len(t, container.Resources.Claims, 1, "container %s should reference a claim", container.Name)
	}
	assert.Empty(t, task.Template.Spec.Containers[1].Resources.Claims, "cpu-only container should be untouched")
}

func TestHandleTaskRecordsGenerateNameAsOwner(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	admission := &MutatingAdmission{
		Client:       fakeClient,
		DeviceConfig: &config.DRADeviceConfig{ResourceCountName: "nvidia.com/gpu", RequestName: "gpu"},
	}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
		}}}},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{GenerateName: "train-", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	require.Len(t, names, 1)
	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	assert.Equal(t, "train-", rct.Annotations[constants.DraOwnerAnnotation])
}

func TestHandleCleansUpTemplatesOnPartialFailure(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))

	// A template with the second container's name already exists, so its
	// Create fails after the first container's template was created.
	existing := &resourceapi.ResourceClaimTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: dra.ClaimName("", "default", "leak", "leak-task", "gpu-two"), Namespace: "default"},
	}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(existing).Build()

	mutating := &MutatingAdmission{
		Decoder: admission.NewDecoder(sch),
		Client:  fakeClient,
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName: "nvidia.com/gpu",
			RequestName:       "gpu",
		},
	}

	gpuResources := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceName("nvidia.com/gpu"): resource.MustParse("1"),
		},
	}
	job := &vcv1alpha1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "leak", Namespace: "default"},
		Spec: vcv1alpha1.JobSpec{
			Tasks: []vcv1alpha1.TaskSpec{{
				Name: "leak-task",
				Template: corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "gpu-one", Resources: *gpuResources.DeepCopy()},
							{Name: "gpu-two", Resources: *gpuResources.DeepCopy()},
						},
					},
				},
			}},
		},
	}

	jobRaw, err := json.Marshal(job)
	require.NoError(t, err)
	resp := mutating.Handle(context.Background(), admission.Request{
		AdmissionRequest: admissionv1.AdmissionRequest{
			Namespace: "default",
			Operation: admissionv1.Create,
			Object:    runtime.RawExtension{Raw: jobRaw},
		},
	})
	require.False(t, resp.Allowed, "request should fail when a template cannot be created")

	err = fakeClient.Get(context.Background(),
		client.ObjectKey{Namespace: "default", Name: dra.ClaimName("", "default", "leak", "leak-task", "gpu-one")},
		&resourceapi.ResourceClaimTemplate{})
	assert.True(t, apierrors.IsNotFound(err), "template created before the failure should be deleted, got: %v", err)
}

func TestBuildResourceClaimTemplateUsesConfiguredDriver(t *testing.T) {
	admission := &MutatingAdmission{
		DeviceConfig: &config.DRADeviceConfig{
			DeviceClassName: "fake-gpu.project-hami.io",
			DraDriverName:   "fake.dra.hami.io",
			RequestName:     "gpu",
			DeviceType:      constants.NvidiaDeviceType,
		},
	}

	template := admission.buildResourceClaimTemplate("test-template", "default", "j", admission.DeviceConfig)
	exactly := template.Spec.Spec.Devices.Requests[0].Exactly

	assert.Equal(t, "fake-gpu.project-hami.io", exactly.DeviceClassName)
	assert.Equal(t, "true", template.Labels[constants.DraLabel])
	assert.Equal(t, "j", template.Annotations[constants.DraOwnerAnnotation])
	assert.Len(t, exactly.Selectors, 1)
	assert.Equal(t,
		`device.attributes["fake.dra.hami.io"].type == "hami-gpu"`,
		exactly.Selectors[0].CEL.Expression,
	)
}

func TestHandleTaskSameTaskNameInTwoJobs(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	admission := &MutatingAdmission{
		Client: fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName: "nvidia.com/gpu",
			RequestName:       "gpu",
		},
	}
	newTask := func() *vcv1alpha1.TaskSpec {
		return &vcv1alpha1.TaskSpec{Name: "worker", Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "main", Resources: corev1.ResourceRequirements{
				Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
			}}},
		}}}
	}

	var got []string
	for _, jobName := range []string{"job-a", "job-b"} {
		job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "default"}}
		names, _, err := admission.handleTask(context.Background(), newTask(), job, nil)
		require.NoError(t, err)
		got = append(got, names...)
	}
	assert.Equal(t, []string{
		dra.ClaimName("", "default", "job-a", "worker", "main"),
		dra.ClaimName("", "default", "job-b", "worker", "main"),
	}, got)
}

func TestHandleTaskDottedAndCollidingNames(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	admission := &MutatingAdmission{
		Client: fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName: "nvidia.com/gpu",
			RequestName:       "gpu",
			Vendor:            config.VendorNvidia,
		},
	}
	run := func(jobName, taskName, containerName string) string {
		job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "default"}}
		task := &vcv1alpha1.TaskSpec{
			Name: taskName,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: containerName,
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
					},
				}},
			}},
		}
		names, _, err := admission.handleTask(context.Background(), task, job, nil)
		require.NoError(t, err)
		require.Len(t, names, 1)
		assert.Empty(t, validation.IsDNS1123Label(names[0]), "template name must be a valid DNS-1123 label: %s", names[0])
		return names[0]
	}

	dotted := run("train.v1", "worker", "main")
	dashed := run("train-v1", "worker", "main")
	assert.NotContains(t, dotted, ".")
	assert.NotEqual(t, dotted, dashed)

	splitA := run("x-y", "z", "c")
	splitB := run("x", "y-z", "c")
	splitC := run("x", "y", "z-c")
	assert.NotEqual(t, splitA, splitB)
	assert.NotEqual(t, splitB, splitC)
	assert.NotEqual(t, splitA, splitC)
}

func TestHandleDryRunDoesNotCreateTemplates(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))
	jobRaw, err := json.Marshal(quickstartJob)
	require.NoError(t, err)
	dryRun := true
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Namespace: quickstartJob.Namespace,
		Object:    runtime.RawExtension{Raw: jobRaw},
		DryRun:    &dryRun,
	}}
	a := &MutatingAdmission{
		Decoder: admission.NewDecoder(sch),
		Client:  fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName: "nvidia.com/gpu",
			RequestName:       "gpu",
		},
	}

	resp := a.Handle(context.Background(), req)
	require.True(t, resp.Allowed)
	assert.NotEmpty(t, resp.Patches, "dry run should still show the mutated job")
	templates := &resourceapi.ResourceClaimTemplateList{}
	require.NoError(t, a.Client.List(context.Background(), templates))
	assert.Empty(t, templates.Items)
}

func TestHandleTaskUsesConfiguredCoreCapacityName(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()

	admission := &MutatingAdmission{
		Client: fakeClient,
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName:     "amd.com/gpu",
			ResourceCoreName:      "amd.com/gpucores",
			RequestName:           "gpu",
			CoreCapacityName:      "computeUnits",
			ReferenceComputeUnits: 304,
		},
	}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"amd.com/gpu":      resource.MustParse("1"),
				"amd.com/gpucores": resource.MustParse("50"),
			}},
		}}}},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	require.Len(t, names, 1)

	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	caps := rct.Spec.Spec.Devices.Requests[0].Exactly.Capacity.Requests
	assert.Contains(t, caps, resourceapi.QualifiedName("computeUnits"))
	assert.NotContains(t, caps, resourceapi.QualifiedName("cores"))
}

func TestHandleTaskComputeSharing(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))
	cfgs, err := (&config.Config{Amd: config.AmdConfig{ComputeSharing: true}}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	gpu := func(name string, minCU int64) *resourceapi.ResourceSlice {
		typ, uuid := "amdgpu", "GPU-"+name
		return &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: resourceapi.ResourceSliceSpec{
			Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: name},
			Devices: []resourceapi.Device{{
				Name:       "gpu-0",
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": {StringValue: &typ}, "uuid": {StringValue: &uuid}},
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{"computeUnits": {
					Value:         resource.MustParse("32"),
					RequestPolicy: &resourceapi.CapacityRequestPolicy{ValidRange: &resourceapi.CapacityRequestPolicyRange{Min: resource.NewQuantity(minCU, resource.DecimalSI)}},
				}},
			}},
		}}
	}
	slice := func(annotations map[string]string) *vcv1alpha1.TaskSpec {
		return &vcv1alpha1.TaskSpec{Name: "t", Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
			Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "slice", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"amd.com/gpu": resource.MustParse("1"), "amd.com/gpumem": resource.MustParse("2000"),
				}}},
			}},
		}}
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}
	// As on the Pod path, a driver that rounds 0 CUs up, or none published yet,
	// rejects the job; only GPUs the task's annotations allow count.
	run := func(annotations map[string]string, objs ...client.Object) error {
		_, _, err := (&MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).Build(), DeviceConfig: cfgs[0]}).handleTask(context.Background(), slice(annotations), job, nil)
		return err
	}
	assert.ErrorContains(t, run(nil, gpu("old", 1)), "accept no fewer than 1 computeUnits")
	assert.ErrorContains(t, run(nil), "compute sharing cannot be checked")
	assert.ErrorContains(t, run(nil, gpu("old", 1), gpu("new", 0)), "accept no fewer than 1 computeUnits")
	assert.NoError(t, run(map[string]string{cfgs[0].UseUUIDAnnotation: "GPU-new"}, gpu("old", 1), gpu("new", 0)))

	admission := &MutatingAdmission{Client: fake.NewClientBuilder().WithScheme(sch).WithObjects(gpu("new", 0)).Build(), DeviceConfig: cfgs[0]}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "slice", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"amd.com/gpu": resource.MustParse("1"), "amd.com/gpumem": resource.MustParse("2000"),
			}}},
			{Name: "whole", Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"amd.com/gpu": resource.MustParse("1"),
			}}},
		}}},
	}
	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	require.Len(t, names, 2)

	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, admission.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	cus, ok := rct.Spec.Spec.Devices.Requests[0].Exactly.Capacity.Requests["computeUnits"]
	assert.True(t, ok)
	assert.Zero(t, cus.Value())
	require.NoError(t, admission.Client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[1]}, rct))
	assert.NotContains(t, rct.Spec.Spec.Devices.Requests[0].Exactly.Capacity.Requests, resourceapi.QualifiedName("computeUnits"))
}

// A job rejected after this webhook leaves its templates behind; resubmitting
// it reuses them, but a same-named template of another job is not taken over.
func TestHandleTaskReusesLeftoverTemplate(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	admission := &MutatingAdmission{
		Client:       fakeClient,
		DeviceConfig: &config.DRADeviceConfig{ResourceCountName: "nvidia.com/gpu", RequestName: "gpu"},
	}
	newTask := func() *vcv1alpha1.TaskSpec {
		return &vcv1alpha1.TaskSpec{
			Name: "t",
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name:      "c",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}}}},
		}
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), newTask(), job, nil)
	require.NoError(t, err)
	_, _, err = admission.handleTask(context.Background(), newTask(), job, nil)
	require.NoError(t, err, "the job's own leftover template must be reused")

	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	rct.Annotations[constants.DraOwnerAnnotation] = "someone-else"
	require.NoError(t, fakeClient.Update(context.Background(), rct))
	_, _, err = admission.handleTask(context.Background(), newTask(), job, nil)
	require.ErrorContains(t, err, "delete it to admit the job")
}

// The Volcano path converts a task like the Pod path converts a pod: type
// annotations become selectors, a memory percentage is sized by the published
// devices, and core percentages work without referenceComputeUnits.
func TestHandleTaskConvertsLikeThePodPath(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	str := func(v string) resourceapi.DeviceAttribute { return resourceapi.DeviceAttribute{StringValue: &v} }
	gpu := func(name string, mem int64) resourceapi.Device {
		return resourceapi.Device{
			Name:       name,
			Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{"type": str("amdgpu")},
			Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
				"memory":       {Value: *resource.NewQuantity(mem, resource.BinarySI)},
				"computeUnits": {Value: resource.MustParse("304")},
			},
		}
	}
	slice := &resourceapi.ResourceSlice{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: resourceapi.ResourceSliceSpec{
		Driver: "gpu.amd.com", Pool: resourceapi.ResourcePool{Name: "a"},
		Devices: []resourceapi.Device{gpu("gpu-1", 196592<<20)},
	}}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(slice).Build()
	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	admission := &MutatingAdmission{Client: fakeClient, DeviceConfigs: cfgs}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{constants.AmdNoUseTypeAnnotation: "MI210"}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"amd.com/gpu":               resource.MustParse("1"),
					"amd.com/gpumem-percentage": resource.MustParse("25"),
					"amd.com/gpucores":          resource.MustParse("25"),
				}},
			}}},
		},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	assert.Empty(t, task.Template.Spec.Containers[0].Resources.Limits, "every converted resource must be stripped")
	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	req := rct.Spec.Spec.Devices.Requests[0]
	require.Len(t, req.FirstAvailable, 1, "the memory percentage is sized by the published GPU")
	sub := req.FirstAvailable[0]
	mem, cus := sub.Capacity.Requests["memory"], sub.Capacity.Requests["computeUnits"]
	assert.Equal(t, int64(49148)<<20, mem.Value())
	assert.Equal(t, int64(76), cus.Value(), "25% of the published 304 CUs")
	var exprs []string
	for _, sel := range sub.Selectors {
		exprs = append(exprs, sel.CEL.Expression)
	}
	assert.Contains(t, strings.Join(exprs, " "), "mi210", "the nouse-gputype annotation becomes a selector")
}

// As on the Pod path, a memory request of 0 sets no limit instead of
// asking for 0 bytes, which the scheduler rounds up to the smallest slice.
func TestHandleTaskZeroMemoryIsNoLimit(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	cfgs, err := (&config.Config{Nvidia: config.NvidiaConfig{ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage"}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	admission := &MutatingAdmission{Client: fakeClient, DeviceConfigs: cfgs}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":               resource.MustParse("1"),
				"nvidia.com/gpumem":            resource.MustParse("0"),
				"nvidia.com/gpumem-percentage": resource.MustParse("0"),
			}},
		}}}},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	assert.Empty(t, task.Template.Spec.Containers[0].Resources.Limits, "every converted resource must be stripped")
	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	assert.NotContains(t, rct.Spec.Spec.Devices.Requests[0].Exactly.Capacity.Requests, resourceapi.QualifiedName("memory"))
}

func TestHandleTaskZeroCoresIsNoLimit(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	cfgs, err := (&config.Config{Amd: config.AmdConfig{ReferenceComputeUnits: 304}}).DRADevices([]string{config.VendorAMD})
	require.NoError(t, err)
	admission := &MutatingAdmission{Client: fakeClient, DeviceConfigs: cfgs}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"amd.com/gpu":      resource.MustParse("1"),
				"amd.com/gpumem":   resource.MustParse("8000"),
				"amd.com/gpucores": resource.MustParse("0"),
			}},
		}}}},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	assert.Empty(t, task.Template.Spec.Containers[0].Resources.Limits, "every converted resource must be stripped")
	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	cus, ok := rct.Spec.Spec.Devices.Requests[0].Exactly.Capacity.Requests["computeUnits"]
	assert.True(t, ok && cus.IsZero(), "gpucores: 0 must ask for 0 computeUnits")
}

// kubectl apply patches a job as JSON merge patch, so a re-applied job has
// its device resources back and the claims of its creation gone. The update
// is converted again, reusing the job's template, without duplicating claims.
func TestConvertJobOnUpdate(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Client:       fakeClient,
		DeviceConfig: &config.DRADeviceConfig{ResourceCountName: "nvidia.com/gpu", RequestName: "gpu"},
	}
	applied := &vcv1alpha1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Spec: vcv1alpha1.JobSpec{Tasks: []vcv1alpha1.TaskSpec{{
			Name: "t",
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name:      "c",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}}}},
		}}},
	}
	created := applied.DeepCopy()
	_, _, err := a.convertJob(context.Background(), created, nil)
	require.NoError(t, err)

	keptClaims := created.DeepCopy()
	keptClaims.Spec.Tasks[0].Template.Spec.Containers[0].Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	for name, job := range map[string]*vcv1alpha1.Job{"claims lost by the merge patch": applied.DeepCopy(), "claims kept": keptClaims} {
		_, _, err := a.convertJob(context.Background(), job, nil)
		require.NoError(t, err, name)
		assert.Equal(t, created.Spec, job.Spec, "%s: the update must end up as the created job", name)
	}
	templates := &resourceapi.ResourceClaimTemplateList{}
	require.NoError(t, fakeClient.List(context.Background(), templates))
	assert.Len(t, templates.Items, 1)
}

// A failed request rolls back only the templates it created, not one it reused
// from a job that already exists.
func TestHandleRollbackKeepsReusedTemplate(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))
	conflicting := &resourceapi.ResourceClaimTemplate{ObjectMeta: metav1.ObjectMeta{Name: dra.ClaimName("", "default", "j", "t2", "c"), Namespace: "default"}}
	fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(conflicting).Build()
	mutating := &MutatingAdmission{
		Decoder:      admission.NewDecoder(sch),
		Client:       fakeClient,
		DeviceConfig: &config.DRADeviceConfig{ResourceCountName: "nvidia.com/gpu", RequestName: "gpu"},
	}
	newTask := func(name string) vcv1alpha1.TaskSpec {
		return vcv1alpha1.TaskSpec{
			Name: name,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name:      "c",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
			}}}},
		}
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}
	// The existing job "j" already uses this template.
	task := newTask("t1")
	_, _, err := mutating.handleTask(context.Background(), &task, job, nil)
	require.NoError(t, err)

	job.Spec.Tasks = []vcv1alpha1.TaskSpec{newTask("t1"), newTask("t2")}
	raw, err := json.Marshal(job)
	require.NoError(t, err)
	resp := mutating.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}})
	require.False(t, resp.Allowed)

	err = fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: dra.ClaimName("", "default", "j", "t1", "c")}, &resourceapi.ResourceClaimTemplate{})
	assert.NoError(t, err, "a reused template must survive the rollback")
}

func TestHandleTaskSetsTaskPriority(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))
	admission := &MutatingAdmission{
		Client: fake.NewClientBuilder().WithScheme(sch).Build(),
		DeviceConfig: &config.DRADeviceConfig{
			ResourceCountName:    "nvidia.com/gpu",
			ResourcePriorityName: "nvidia.com/priority",
			RequestName:          "gpu",
		},
	}
	task := &vcv1alpha1.TaskSpec{
		Name: "prio",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "gpu",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				"nvidia.com/gpu":      resource.MustParse("1"),
				"nvidia.com/priority": resource.MustParse("1"),
			}},
		}}}},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "job", Namespace: "default"}}

	_, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	container := task.Template.Spec.Containers[0]
	assert.Empty(t, container.Resources.Limits)
	assert.Equal(t, []corev1.EnvVar{{Name: "CUDA_TASK_PRIORITY", Value: "1"}}, container.Env)
}

// A job converted before the priority was keeps the resource on a re-apply,
// Volcano rejects any change of its tasks.
func TestHandleUpdateKeepsStoredPriority(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))
	newJob := func() *vcv1alpha1.Job {
		return &vcv1alpha1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
			Spec: vcv1alpha1.JobSpec{Tasks: []vcv1alpha1.TaskSpec{{Name: "t", Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name: "c",
				Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
					"nvidia.com/gpu":      resource.MustParse("1"),
					"nvidia.com/priority": resource.MustParse("0"),
				}},
			}}}}}}},
		}
	}
	for name, priority := range map[string]string{"stored unconverted": "", "stored converted": "nvidia.com/priority"} {
		t.Run(name, func(t *testing.T) {
			a := &MutatingAdmission{
				Decoder:      admission.NewDecoder(sch),
				Client:       fake.NewClientBuilder().WithScheme(sch).Build(),
				DeviceConfig: &config.DRADeviceConfig{ResourceCountName: "nvidia.com/gpu", ResourcePriorityName: priority, RequestName: "gpu"},
			}
			stored := newJob()
			_, _, err := a.convertJob(context.Background(), stored, nil)
			require.NoError(t, err)
			oldRaw, err := json.Marshal(stored)
			require.NoError(t, err)
			raw, err := json.Marshal(newJob())
			require.NoError(t, err)

			a.DeviceConfig.ResourcePriorityName = "nvidia.com/priority"
			resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Update,
				Object:    runtime.RawExtension{Raw: raw},
				OldObject: runtime.RawExtension{Raw: oldRaw},
			}})
			require.True(t, resp.Allowed, "%v", resp.Result)
			patches, err := json.Marshal(resp.Patches)
			require.NoError(t, err)
			assert.Equal(t, priority != "", strings.Contains(string(patches), "CUDA_TASK_PRIORITY"))
			assert.Equal(t, priority != "", strings.Contains(string(patches), `resources/limits"`), "the priority must only be removed when the stored job lacks it")
		})
	}
}

// A Volcano job created before the hash was added carries the old template name
// in its stored spec. Re-applying it without claims must keep the exact stored
// spec and reuse the existing template instead of creating a second one.
func TestHandleUpdateKeepsLegacyTemplateName(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	require.NoError(t, vcv1alpha1.AddToScheme(sch))

	cfgs, err := (&config.Config{}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	cfg := cfgs[0]

	type taskLayout struct {
		name       string
		containers []struct {
			name    string
			oldName string
		}
	}
	tests := []struct {
		name  string
		tasks []taskLayout
	}{
		{
			name: "suffixed legacy name",
			tasks: []taskLayout{{
				name: "t",
				containers: []struct{ name, oldName string }{
					{name: "c", oldName: "default-j-t-c-nvidia"},
				},
			}},
		},
		{
			name: "two tasks with two containers each",
			tasks: []taskLayout{
				{
					name: "t1",
					containers: []struct{ name, oldName string }{
						{name: "c1", oldName: "default-j-t1-c1-nvidia"},
						{name: "c2", oldName: "default-j-t1-c2-nvidia"},
					},
				},
				{
					name: "t2",
					containers: []struct{ name, oldName string }{
						{name: "c1", oldName: "default-j-t2-c1-nvidia"},
						{name: "c2", oldName: "default-j-t2-c2-nvidia"},
					},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &MutatingAdmission{
				Decoder:      admission.NewDecoder(sch),
				DeviceConfig: cfg,
			}

			var objs []client.Object
			var wantNames []string
			stored := &vcv1alpha1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "j",
					Namespace: "default",
					Labels:    map[string]string{constants.DraLabel: "true"},
				},
			}
			reapplied := stored.DeepCopy()

			for _, tl := range tt.tasks {
				storedTask := vcv1alpha1.TaskSpec{Name: tl.name}
				reappliedTask := vcv1alpha1.TaskSpec{Name: tl.name}
				for _, c := range tl.containers {
					oldName := c.oldName
					tpl := a.buildResourceClaimTemplate(oldName, "default", "j", cfg)
					tpl.Spec.Spec.Devices.Requests[0].Exactly.Count = 1
					objs = append(objs, tpl)
					wantNames = append(wantNames, oldName)

					storedTask.Template.Spec.ResourceClaims = append(storedTask.Template.Spec.ResourceClaims, corev1.PodResourceClaim{
						Name:                      oldName,
						ResourceClaimTemplateName: &oldName,
					})
					storedTask.Template.Spec.Containers = append(storedTask.Template.Spec.Containers, corev1.Container{
						Name: c.name,
						Resources: corev1.ResourceRequirements{
							Claims: []corev1.ResourceClaim{{Name: oldName}},
						},
					})
					reappliedTask.Template.Spec.Containers = append(reappliedTask.Template.Spec.Containers, corev1.Container{
						Name: c.name,
						Resources: corev1.ResourceRequirements{
							Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
						},
					})
				}
				stored.Spec.Tasks = append(stored.Spec.Tasks, storedTask)
				reapplied.Spec.Tasks = append(reapplied.Spec.Tasks, reappliedTask)
			}

			fakeClient := fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).Build()
			a.Client = fakeClient

			storedRaw, err := json.Marshal(stored)
			require.NoError(t, err)
			reappliedRaw, err := json.Marshal(reapplied)
			require.NoError(t, err)

			resp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Namespace: "default",
				Operation: admissionv1.Update,
				Object:    runtime.RawExtension{Raw: reappliedRaw},
				OldObject: runtime.RawExtension{Raw: storedRaw},
			}})
			require.True(t, resp.Allowed, "unexpected rejection: %v", resp.Result)

			want := admission.PatchResponseFromRaw(reappliedRaw, storedRaw)
			assert.ElementsMatch(t, want.Patches, resp.Patches, "re-applied pre-upgrade job must keep the exact stored spec")

			templates := &resourceapi.ResourceClaimTemplateList{}
			require.NoError(t, fakeClient.List(context.Background(), templates))
			var gotNames []string
			for _, item := range templates.Items {
				gotNames = append(gotNames, item.Name)
			}
			assert.ElementsMatch(t, wantNames, gotNames, "must keep only the stored templates without creating duplicates")
		})
	}

	// New jobs created after the upgrade must still get the new hashed name.
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	a := &MutatingAdmission{
		Decoder:      admission.NewDecoder(sch),
		Client:       fakeClient,
		DeviceConfig: cfg,
	}
	fresh := &vcv1alpha1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "new-job", Namespace: "default"},
		Spec: vcv1alpha1.JobSpec{Tasks: []vcv1alpha1.TaskSpec{{
			Name: "t",
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name: "c",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
					},
				}},
			}},
		}}},
	}
	freshRaw, err := json.Marshal(fresh)
	require.NoError(t, err)
	createResp := a.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Namespace: "default",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: freshRaw},
	}})
	require.True(t, createResp.Allowed, "unexpected rejection: %v", createResp.Result)
	newName := dra.ClaimName("nvidia", "default", "new-job", "t", "c")
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: newName}, &resourceapi.ResourceClaimTemplate{}))
}

func TestHandleTaskCoresWithoutCountGetsDefaultGPUNum(t *testing.T) {
	sch := runtime.NewScheme()
	require.NoError(t, scheme.AddToScheme(sch))
	fakeClient := fake.NewClientBuilder().WithScheme(sch).Build()
	cfgs, err := (&config.Config{Nvidia: config.NvidiaConfig{DefaultGPUNum: 1}}).DRADevices([]string{config.VendorNvidia})
	require.NoError(t, err)
	admission := &MutatingAdmission{Client: fakeClient, DeviceConfigs: cfgs}
	task := &vcv1alpha1.TaskSpec{
		Name: "t",
		Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "c",
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpucores": resource.MustParse("30")}},
		}}}},
	}
	job := &vcv1alpha1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"}}

	names, _, err := admission.handleTask(context.Background(), task, job, nil)
	require.NoError(t, err)
	require.Len(t, names, 1)
	assert.Empty(t, task.Template.Spec.Containers[0].Resources.Limits, "every converted resource must be stripped")
	rct := &resourceapi.ResourceClaimTemplate{}
	require.NoError(t, fakeClient.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: names[0]}, rct))
	assert.Equal(t, int64(1), rct.Spec.Spec.Devices.Requests[0].Exactly.Count)
}
