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

package metrics

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Project-HAMi/HAMi-DRA/pkg/cache"
	"github.com/Project-HAMi/HAMi-DRA/pkg/config"
	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func newTestCollector(withDevice, legacy bool) *Collector {
	c := cache.NewCacheWithClient(fake.NewSimpleClientset())
	if withDevice {
		c.NodeDevices.Nodes["node1"] = &cache.NodeDeviceInfo{
			Devices: []*cache.NodeDevice{
				{
					Name:        "gpu0",
					Driver:      "hami-core-gpu.project-hami.io",
					UUID:        "uuid-1",
					Brand:       "NVIDIA",
					ProductName: "V100",
					CoresTotal:  100,
					CoresUsed:   50,
					MemoryTotal: 16777216,
					MemoryUsed:  8388608,
				},
			},
		}
	}
	c.NodeDevices.Claims.Claims["default/claim1"] = &cache.DeviceAllocation{
		NodeName: "node1",
		UsedBy:   []string{"pod1"},
		AllocationResults: []*cache.AllocationResult{
			{Namespace: "default", DeviceName: "gpu0", Cores: 50, Memory: 8388608},
		},
	}
	return NewCollector(c, legacy, (&config.Config{}).DeviceTypes())
}

func TestCollect_NodeMetrics(t *testing.T) {
	want := `
# HELP hami_dra_gpu_memory_limit_bytes Device memory limit for a certain GPU
# TYPE hami_dra_gpu_memory_limit_bytes gauge
hami_dra_gpu_memory_limit_bytes{device_index="0",device_name="gpu0",device_type="NVIDIA-V100",device_uuid="uuid-1",node="node1"} 16777216
# HELP hami_dra_gpu_core_limit_ratio Device core limit for a certain GPU
# TYPE hami_dra_gpu_core_limit_ratio gauge
hami_dra_gpu_core_limit_ratio{device_index="0",device_name="gpu0",device_type="NVIDIA-V100",device_uuid="uuid-1",node="node1"} 1
# HELP hami_dra_gpu_memory_allocated_bytes Device memory allocated for a certain GPU
# TYPE hami_dra_gpu_memory_allocated_bytes gauge
hami_dra_gpu_memory_allocated_bytes{device_index="0",device_name="gpu0",device_type="NVIDIA-V100",device_uuid="uuid-1",node="node1"} 8388608
# HELP hami_dra_gpu_core_allocated_ratio Device core allocated for a certain GPU
# TYPE hami_dra_gpu_core_allocated_ratio gauge
hami_dra_gpu_core_allocated_ratio{device_index="0",device_name="gpu0",device_type="NVIDIA-V100",device_uuid="uuid-1",node="node1"} 0.5
`
	names := []string{
		"hami_dra_gpu_memory_limit_bytes",
		"hami_dra_gpu_core_limit_ratio",
		"hami_dra_gpu_memory_allocated_bytes",
		"hami_dra_gpu_core_allocated_ratio",
	}
	if err := testutil.CollectAndCompare(newTestCollector(true, false), strings.NewReader(want), names...); err != nil {
		t.Errorf("node metrics mismatch: %v", err)
	}
}

func TestCollect_PodMetrics(t *testing.T) {
	want := `
# HELP hami_dra_vgpu_memory_allocated_bytes vGPU Device memory allocated for a container
# TYPE hami_dra_vgpu_memory_allocated_bytes gauge
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-1",namespace="default",node="node1",pod="pod1"} 8388608
# HELP hami_dra_vgpu_core_allocated_ratio vGPU Device core allocated for a container
# TYPE hami_dra_vgpu_core_allocated_ratio gauge
hami_dra_vgpu_core_allocated_ratio{device_uuid="uuid-1",namespace="default",node="node1",pod="pod1"} 0.5
`
	names := []string{
		"hami_dra_vgpu_memory_allocated_bytes",
		"hami_dra_vgpu_core_allocated_ratio",
	}
	if err := testutil.CollectAndCompare(newTestCollector(true, false), strings.NewReader(want), names...); err != nil {
		t.Errorf("pod metrics mismatch: %v", err)
	}
}

// newPodTestCollector puts each allocation in its own claim on node1, all
// held by pod1. Legacy metrics are on, as in the chart default.
func newPodTestCollector(devices []*cache.NodeDevice, allocations []*cache.AllocationResult) *Collector {
	c := cache.NewCacheWithClient(fake.NewSimpleClientset())
	c.NodeDevices.Nodes["node1"] = &cache.NodeDeviceInfo{Devices: devices}
	for i, allocation := range allocations {
		c.NodeDevices.Claims.Claims[fmt.Sprintf("default/claim%d", i+1)] = &cache.DeviceAllocation{
			NodeName:          "node1",
			UsedBy:            []string{"pod1"},
			AllocationResults: []*cache.AllocationResult{allocation},
		}
	}
	return NewCollector(c, true, (&config.Config{}).DeviceTypes())
}

func TestCollect_PodMetricsSumClaimsOnSameDevice(t *testing.T) {
	// pod1 has two claims on gpu0 and one on gpu1
	col := newPodTestCollector(
		[]*cache.NodeDevice{
			{Name: "gpu0", UUID: "uuid-1", Brand: "NVIDIA", ProductName: "V100"},
			{Name: "gpu1", UUID: "uuid-2", Brand: "NVIDIA", ProductName: "V100"},
		},
		[]*cache.AllocationResult{
			{Namespace: "default", DeviceName: "gpu0", Cores: 50, Memory: 8388608},
			{Namespace: "default", DeviceName: "gpu0", Cores: 20, Memory: 4194304},
			{Namespace: "default", DeviceName: "gpu1", Cores: 10, Memory: 2097152},
		},
	)
	want := `
# HELP hami_dra_vgpu_memory_allocated_bytes vGPU Device memory allocated for a container
# TYPE hami_dra_vgpu_memory_allocated_bytes gauge
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-1",namespace="default",node="node1",pod="pod1"} 12582912
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-2",namespace="default",node="node1",pod="pod1"} 2097152
# HELP hami_dra_vgpu_core_allocated_ratio vGPU Device core allocated for a container
# TYPE hami_dra_vgpu_core_allocated_ratio gauge
hami_dra_vgpu_core_allocated_ratio{device_uuid="uuid-1",namespace="default",node="node1",pod="pod1"} 0.7
hami_dra_vgpu_core_allocated_ratio{device_uuid="uuid-2",namespace="default",node="node1",pod="pod1"} 0.1
# HELP vGPUDeviceMemoryAllocated vGPU Device memory allocated for a container
# TYPE vGPUDeviceMemoryAllocated gauge
vGPUDeviceMemoryAllocated{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1",podname="pod1",podnamespace="default"} 12
vGPUDeviceMemoryAllocated{devicebrand="NVIDIA",deviceidx="1",devicename="gpu1",deviceproductname="V100",deviceuuid="uuid-2",nodeid="node1",podname="pod1",podnamespace="default"} 2
# HELP vGPUDeviceCoreAllocated vGPU Device core allocated for a container
# TYPE vGPUDeviceCoreAllocated gauge
vGPUDeviceCoreAllocated{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1",podname="pod1",podnamespace="default"} 70
vGPUDeviceCoreAllocated{devicebrand="NVIDIA",deviceidx="1",devicename="gpu1",deviceproductname="V100",deviceuuid="uuid-2",nodeid="node1",podname="pod1",podnamespace="default"} 10
`
	names := []string{
		"hami_dra_vgpu_memory_allocated_bytes",
		"hami_dra_vgpu_core_allocated_ratio",
		"vGPUDeviceMemoryAllocated",
		"vGPUDeviceCoreAllocated",
	}
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), names...); err != nil {
		t.Errorf("pod metrics mismatch: %v", err)
	}
}

func TestCollect_PodMetricsWholeDevice(t *testing.T) {
	col := newPodTestCollector(
		[]*cache.NodeDevice{{Name: "gpu0", UUID: "uuid-1", CoresTotal: 32, CoreScale: 32, MemoryTotal: 16 << 30}},
		[]*cache.AllocationResult{{Namespace: "default", DeviceName: "gpu0", WholeDevice: true}},
	)
	want := `
# HELP hami_dra_vgpu_core_allocated_ratio vGPU Device core allocated for a container
# TYPE hami_dra_vgpu_core_allocated_ratio gauge
hami_dra_vgpu_core_allocated_ratio{device_uuid="uuid-1",namespace="default",node="node1",pod="pod1"} 1
# HELP hami_dra_vgpu_memory_allocated_bytes vGPU Device memory allocated for a container
# TYPE hami_dra_vgpu_memory_allocated_bytes gauge
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-1",namespace="default",node="node1",pod="pod1"} 1.7179869184e+10
`
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), "hami_dra_vgpu_core_allocated_ratio", "hami_dra_vgpu_memory_allocated_bytes"); err != nil {
		t.Error(err)
	}
}

func TestCollect_PodMetricsMatchDriver(t *testing.T) {
	col := newPodTestCollector(
		[]*cache.NodeDevice{
			{Name: "gpu0", Driver: "a.example.com", UUID: "uuid-a"},
			{Name: "gpu0", Driver: "b.example.com", UUID: "uuid-b"},
		},
		[]*cache.AllocationResult{{Namespace: "default", Driver: "b.example.com", DeviceName: "gpu0", Cores: 50, Memory: 1}},
	)
	want := `
# HELP hami_dra_vgpu_memory_allocated_bytes vGPU Device memory allocated for a container
# TYPE hami_dra_vgpu_memory_allocated_bytes gauge
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-b",namespace="default",node="node1",pod="pod1"} 1
`
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), "hami_dra_vgpu_memory_allocated_bytes"); err != nil {
		t.Errorf("pod metric on the wrong device: %v", err)
	}
}

func TestCollect_PodMetricsSeparatePools(t *testing.T) {
	col := newPodTestCollector(
		[]*cache.NodeDevice{
			{Name: "gpu0", Driver: "gpu.example.com", Pool: "pool-a", UUID: "uuid-a"},
			{Name: "gpu0", Driver: "gpu.example.com", Pool: "pool-b", UUID: "uuid-b"},
		},
		[]*cache.AllocationResult{
			{Namespace: "default", Driver: "gpu.example.com", Pool: "pool-a", DeviceName: "gpu0", Memory: 1024},
			{Namespace: "default", Driver: "gpu.example.com", Pool: "pool-b", DeviceName: "gpu0", Memory: 2048},
		},
	)
	want := `
# HELP hami_dra_vgpu_memory_allocated_bytes vGPU Device memory allocated for a container
# TYPE hami_dra_vgpu_memory_allocated_bytes gauge
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-a",namespace="default",node="node1",pod="pod1"} 1024
hami_dra_vgpu_memory_allocated_bytes{device_uuid="uuid-b",namespace="default",node="node1",pod="pod1"} 2048
`
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), "hami_dra_vgpu_memory_allocated_bytes"); err != nil {
		t.Errorf("pod metrics across pools: %v", err)
	}
}

func TestCollect_DeviceIndexUsesMinor(t *testing.T) {
	// The slice lists gpu1 before gpu0, so each position differs from the minor.
	minor0, minor1 := int64(0), int64(1)
	col := newPodTestCollector(
		[]*cache.NodeDevice{
			{Name: "gpu1", UUID: "uuid-2", Minor: &minor1, Brand: "NVIDIA", ProductName: "V100", MemoryTotal: 16777216},
			{Name: "gpu0", UUID: "uuid-1", Minor: &minor0, Brand: "NVIDIA", ProductName: "V100", MemoryTotal: 16777216},
		},
		[]*cache.AllocationResult{
			{Namespace: "default", DeviceName: "gpu1", Cores: 10, Memory: 2097152},
		},
	)
	want := `
# HELP hami_dra_gpu_memory_limit_bytes Device memory limit for a certain GPU
# TYPE hami_dra_gpu_memory_limit_bytes gauge
hami_dra_gpu_memory_limit_bytes{device_index="0",device_name="gpu0",device_type="V100",device_uuid="uuid-1",node="node1"} 16777216
hami_dra_gpu_memory_limit_bytes{device_index="1",device_name="gpu1",device_type="V100",device_uuid="uuid-2",node="node1"} 16777216
# HELP vGPUDeviceMemoryAllocated vGPU Device memory allocated for a container
# TYPE vGPUDeviceMemoryAllocated gauge
vGPUDeviceMemoryAllocated{devicebrand="NVIDIA",deviceidx="1",devicename="gpu1",deviceproductname="V100",deviceuuid="uuid-2",nodeid="node1",podname="pod1",podnamespace="default"} 2
`
	names := []string{"hami_dra_gpu_memory_limit_bytes", "vGPUDeviceMemoryAllocated"}
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), names...); err != nil {
		t.Errorf("device index mismatch: %v", err)
	}
}

func TestCollect_PodMetricsSkipDeviceWithoutUUID(t *testing.T) {
	// pod1 holds two devices that have no uuid attribute
	col := newPodTestCollector(
		[]*cache.NodeDevice{
			{Name: "gpu0", Brand: "NVIDIA", ProductName: "V100"},
			{Name: "gpu1", Brand: "NVIDIA", ProductName: "V100"},
		},
		[]*cache.AllocationResult{
			{Namespace: "default", DeviceName: "gpu0", Cores: 50, Memory: 8388608},
			{Namespace: "default", DeviceName: "gpu1", Cores: 10, Memory: 2097152},
		},
	)
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(col)
	for name, want := range map[string]int{
		// both would be {device_uuid=""}, so they are not exported
		"hami_dra_vgpu_memory_allocated_bytes": 0,
		"hami_dra_vgpu_core_allocated_ratio":   0,
		// legacy metrics still tell the devices apart by devicename
		"vGPUDeviceMemoryAllocated": 2,
		"vGPUDeviceCoreAllocated":   2,
	} {
		got, err := testutil.GatherAndCount(reg, name)
		if err != nil {
			t.Fatalf("scrape failed: %v", err)
		}
		if got != want {
			t.Errorf("%s: got %d series, want %d", name, got, want)
		}
	}
}

func TestCollect_MissingDevice(t *testing.T) {
	// device not in cache, pod metrics are skipped
	if got := testutil.CollectAndCount(newTestCollector(false, false)); got != 0 {
		t.Errorf("expected 0 metrics, got %d", got)
	}
}

func TestCollect_LegacyDisabled(t *testing.T) {
	col := newTestCollector(true, false)
	for _, name := range []string{
		"GPUDeviceMemoryLimit",
		"GPUDeviceCoreLimit",
		"GPUDeviceMemoryAllocated",
		"GPUDeviceCoreAllocated",
		"vGPUDeviceMemoryAllocated",
		"vGPUDeviceCoreAllocated",
	} {
		if got := testutil.CollectAndCount(col, name); got != 0 {
			t.Errorf("legacy metric %s emitted while the flag is off, got %d", name, got)
		}
	}
}

// The legacy pod metric is on a 0-100 scale like the node metric, also for
// devices whose cores are an absolute count (AMD CUs here).
func TestCollect_LegacyPodCoresArePercent(t *testing.T) {
	c := cache.NewCacheWithClient(fake.NewSimpleClientset())
	c.NodeDevices.Nodes["node1"] = &cache.NodeDeviceInfo{Devices: []*cache.NodeDevice{{
		Name: "gpu0", UUID: "uuid-1", CoresTotal: 32, CoresUsed: 16, CoreScale: 32,
	}}}
	c.NodeDevices.Claims.Claims["default/claim1"] = &cache.DeviceAllocation{
		NodeName:          "node1",
		UsedBy:            []string{"pod1"},
		AllocationResults: []*cache.AllocationResult{{Namespace: "default", DeviceName: "gpu0", Cores: 16}},
	}
	col := NewCollector(c, true, (&config.Config{}).DeviceTypes())
	want := `
# HELP GPUDeviceCoreAllocated Device core allocated for a certain GPU
# TYPE GPUDeviceCoreAllocated gauge
GPUDeviceCoreAllocated{devicebrand="",deviceidx="0",devicename="gpu0",deviceproductname="",deviceuuid="uuid-1",nodeid="node1"} 50
# HELP vGPUDeviceCoreAllocated vGPU Device core allocated for a container
# TYPE vGPUDeviceCoreAllocated gauge
vGPUDeviceCoreAllocated{devicebrand="",deviceidx="0",devicename="gpu0",deviceproductname="",deviceuuid="uuid-1",nodeid="node1",podname="pod1",podnamespace="default"} 50
`
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), "GPUDeviceCoreAllocated", "vGPUDeviceCoreAllocated"); err != nil {
		t.Errorf("legacy core metrics mismatch: %v", err)
	}
}

func TestCollect_LegacyEnabled(t *testing.T) {
	want := `
# HELP GPUDeviceMemoryLimit Device memory limit for a certain GPU
# TYPE GPUDeviceMemoryLimit gauge
GPUDeviceMemoryLimit{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1"} 16
# HELP GPUDeviceCoreLimit Device core limit for a certain GPU
# TYPE GPUDeviceCoreLimit gauge
GPUDeviceCoreLimit{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1"} 100
# HELP GPUDeviceMemoryAllocated Device memory allocated for a certain GPU
# TYPE GPUDeviceMemoryAllocated gauge
GPUDeviceMemoryAllocated{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1"} 8
# HELP GPUDeviceCoreAllocated Device core allocated for a certain GPU
# TYPE GPUDeviceCoreAllocated gauge
GPUDeviceCoreAllocated{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1"} 50
# HELP vGPUDeviceMemoryAllocated vGPU Device memory allocated for a container
# TYPE vGPUDeviceMemoryAllocated gauge
vGPUDeviceMemoryAllocated{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1",podname="pod1",podnamespace="default"} 8
# HELP vGPUDeviceCoreAllocated vGPU Device core allocated for a container
# TYPE vGPUDeviceCoreAllocated gauge
vGPUDeviceCoreAllocated{devicebrand="NVIDIA",deviceidx="0",devicename="gpu0",deviceproductname="V100",deviceuuid="uuid-1",nodeid="node1",podname="pod1",podnamespace="default"} 50
`
	names := []string{
		"GPUDeviceMemoryLimit",
		"GPUDeviceCoreLimit",
		"GPUDeviceMemoryAllocated",
		"GPUDeviceCoreAllocated",
		"vGPUDeviceMemoryAllocated",
		"vGPUDeviceCoreAllocated",
	}
	col := newTestCollector(true, true)
	if err := testutil.CollectAndCompare(col, strings.NewReader(want), names...); err != nil {
		t.Errorf("legacy metrics mismatch: %v", err)
	}
	// additive, not a toggle: the new metrics are still emitted
	if got := testutil.CollectAndCount(col, "hami_dra_gpu_memory_limit_bytes"); got != 1 {
		t.Errorf("expected the new metric alongside the legacy ones, got %d", got)
	}
}

func TestCollect_SkipsSupersededResourceSliceGenerations(t *testing.T) {
	nodeName := "node1"
	minor := int64(0)
	makeSlice := func(name string, gen int64) *resourceapi.ResourceSlice {
		return &resourceapi.ResourceSlice{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: resourceapi.ResourceSliceSpec{
				NodeName: &nodeName,
				Driver:   "gpu.nvidia.com",
				Pool:     resourceapi.ResourcePool{Name: nodeName, Generation: gen},
				Devices: []resourceapi.Device{
					{
						Name: "gpu-0",
						Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
							constants.DeviceAttributeUUID:        {StringValue: new("uuid-0")},
							constants.DeviceAttributeProductName: {StringValue: new("V100")},
							constants.DeviceAttributeMinor:       {IntValue: &minor},
						},
						Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
							constants.DeviceCapacityCores:  {Value: resource.MustParse("100")},
							constants.DeviceCapacityMemory: {Value: resource.MustParse("16Gi")},
						},
					},
				},
			},
		}
	}

	client := fake.NewSimpleClientset(makeSlice("node1-gpu-gen1", 1), makeSlice("node1-gpu-gen2", 2))
	c := cache.NewCacheWithClient(client)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("failed to start cache: %v", err)
	}
	defer c.Stop()

	reg := prometheus.NewRegistry()
	col := NewCollector(c, false, (&config.Config{}).DeviceTypes())
	if err := reg.Register(col); err != nil {
		t.Fatalf("failed to register collector: %v", err)
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather() must not fail with duplicate metrics for superseded generations: %v", err)
	}
	if len(mfs) != 4 {
		t.Fatalf("expected 4 metric families, got %d", len(mfs))
	}
}
