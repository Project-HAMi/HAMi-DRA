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

package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestNewCache(t *testing.T) {
	// Use fake client for testing to avoid requiring real Kubernetes cluster
	client := fake.NewSimpleClientset()
	c := NewCacheWithClient(client)
	if c == nil {
		t.Fatal("NewCacheWithClient() returned nil")
	}
	if c.NodeDevices == nil {
		t.Error("NodeDevices should not be nil")
	}
	if c.stopCh == nil {
		t.Error("stopCh should not be nil")
	}
	if c.ready.Load() {
		t.Error("Cache should not be ready initially")
	}
}

func TestCache_Start_Stop(t *testing.T) {
	// Create a fake Kubernetes client
	client := fake.NewSimpleClientset()

	// Create cache with fake client
	c := NewCacheWithClient(client)

	// Start cache
	err := c.Start(context.Background())
	if err != nil {
		t.Fatalf("Start() failed: %v", err)
	}

	// Wait a bit for informers to sync
	time.Sleep(100 * time.Millisecond)

	// Check if ready
	if !c.IsReady() {
		t.Error("Cache should be ready after Start()")
	}

	// Stop cache
	c.Stop()

	// Check if stopped
	if c.IsReady() {
		t.Error("Cache should not be ready after Stop()")
	}
}

func TestCache_StartWaitsForInitialHandlers(t *testing.T) {
	for name, obj := range map[string]runtime.Object{
		"slice": createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-a"),
		"claim": createTestResourceClaim("claim-a", "default", "node-1", "gpu-0", 30, 1024),
	} {
		t.Run(name, func(t *testing.T) {
			c := NewCacheWithClient(fake.NewSimpleClientset(obj))
			defer c.Stop()

			// Keep the initial add handler from updating NodeDevices while the
			// informer is free to finish populating its own store.
			c.NodeDevices.update.Lock()
			done := make(chan error, 1)
			go func() { done <- c.Start(t.Context()) }()
			select {
			case err := <-done:
				c.NodeDevices.update.Unlock()
				t.Fatalf("Start returned with an initial handler blocked: err=%v, ready=%v", err, c.IsReady())
			case <-time.After(500 * time.Millisecond):
				c.NodeDevices.update.Unlock()
			}

			select {
			case err := <-done:
				if err != nil || !c.IsReady() {
					t.Fatalf("Start returned %v, ready=%v", err, c.IsReady())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("cache did not become ready after releasing the handler")
			}
		})
	}
}

func TestCache_StartReturnsWhenContextEnds(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "resourceslices", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("resourceslices is forbidden")
	})
	c := NewCacheWithClient(client)
	defer c.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- c.Start(ctx) }()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Start succeeded although the list keeps failing")
		}
		if c.IsReady() {
			t.Error("cache must not be ready")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after its context ended")
	}
}

// The context only bounds the sync; the informers keep running after it ends.
func TestCache_InformersOutliveStartContext(t *testing.T) {
	client := fake.NewSimpleClientset()
	c := NewCacheWithClient(client)
	defer c.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cancel()

	slice := createTestResourceSlice("late", "node-1", "gpu-0", "uuid-0")
	if _, err := client.ResourceV1().ResourceSlices().Create(context.Background(), slice, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(c.NodeDevices.GetDevices("node-1")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a slice created after Start's context ended was never seen")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCache_GetDevices(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
	}

	// Initially should be empty
	nodeNames := c.NodeDevices.GetAllNodes()
	if len(nodeNames) != 0 {
		t.Errorf("Expected empty nodes list, got %d nodes", len(nodeNames))
	}

	// Add some devices manually
	minor := int64(1)
	nodeName := "test-node"
	c.NodeDevices.mu.Lock()
	nodeInfo := &NodeDeviceInfo{
		Devices: []*NodeDevice{
			{
				Name:         "gpu0",
				Driver:       "hami-core-gpu.project-hami.io",
				UUID:         "test-uuid-1",
				Minor:        &minor,
				Architecture: "sm_80",
				Brand:        "NVIDIA",
				ProductName:  "Tesla V100",
				CoresTotal:   100,
				CoresUsed:    50,
				MemoryTotal:  16000,
				MemoryUsed:   8000,
			},
		},
	}
	c.NodeDevices.Nodes[nodeName] = nodeInfo
	c.NodeDevices.mu.Unlock()

	// Get devices using GetDevices
	devices := c.NodeDevices.GetDevices(nodeName)
	if devices == nil {
		t.Fatalf("Expected devices for node %s", nodeName)
	}

	if len(devices) != 1 {
		t.Fatalf("Expected 1 device, got %d", len(devices))
	}

	device := devices[0]
	if device.Name != "gpu0" {
		t.Errorf("Expected device name 'gpu0', got '%s'", device.Name)
	}
	if device.CoresTotal != 100 {
		t.Errorf("Expected CoresTotal 100, got %d", device.CoresTotal)
	}
	if device.CoresUsed != 50 {
		t.Errorf("Expected CoresUsed 50, got %d", device.CoresUsed)
	}
	if device.Driver != "hami-core-gpu.project-hami.io" {
		t.Errorf("Expected driver 'hami-core-gpu.project-hami.io', got '%s'", device.Driver)
	}

	// Verify GetDevices returns a copy (modifying returned devices shouldn't affect original)
	device.CoresUsed = 999
	c.NodeDevices.mu.RLock()
	originalDevice := c.NodeDevices.Nodes[nodeName].Devices[0]
	c.NodeDevices.mu.RUnlock()
	if originalDevice.CoresUsed != 50 {
		t.Error("Modifying returned device should not affect original device")
	}

	*device.Minor = 99
	if *originalDevice.Minor != 1 {
		t.Error("Modifying returned device minor should not affect original device")
	}
}

func TestCache_onAddSlice(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	nodeName := "test-node"
	slice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")

	// Test adding slice
	c.onAddSlice(slice)

	// Verify device was added
	c.NodeDevices.mu.RLock()
	nodeInfo, ok := c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	if !ok {
		t.Fatal("Device should be added to cache")
	}

	nodeInfo.mu.RLock()
	devices := nodeInfo.Devices
	nodeInfo.mu.RUnlock()

	if len(devices) != 1 {
		t.Fatalf("Expected 1 device, got %d", len(devices))
	}

	device := devices[0]
	if device.Name != "gpu0" {
		t.Errorf("Expected device name 'gpu0', got '%s'", device.Name)
	}
	if device.UUID != "test-uuid-1" {
		t.Errorf("Expected UUID 'test-uuid-1', got '%s'", device.UUID)
	}
}

func TestNodeDevices_ParseNodeDeviceDriver(t *testing.T) {
	slice := createTestResourceSlice("test-slice", "test-node", "gpu0", "test-uuid-1")
	slice.Spec.Driver = "hami-core-gpu.project-hami.io"

	devices := NewNodeDevices().ParseNodeDevice(slice)

	if len(devices) != 1 {
		t.Fatalf("Expected 1 device, got %d", len(devices))
	}
	if devices[0].Driver != "hami-core-gpu.project-hami.io" {
		t.Errorf("Expected driver 'hami-core-gpu.project-hami.io', got '%s'", devices[0].Driver)
	}
}

func TestNodeDevices_ParseNodeDeviceMinor(t *testing.T) {
	slice := createTestResourceSlice("test-slice", "test-node", "gpu1", "test-uuid-1")
	minor := int64(1)
	slice.Spec.Devices[0].Attributes[constants.DeviceAttributeMinor] = resourceapi.DeviceAttribute{IntValue: &minor}

	devices := NewNodeDevices().ParseNodeDevice(slice)

	if devices[0].Minor == nil {
		t.Fatal("Expected minor 1, got nil")
	}
	if *devices[0].Minor != 1 {
		t.Errorf("Expected minor 1, got %d", *devices[0].Minor)
	}
}

func TestNodeDevices_ParseNodeDeviceWithoutMinor(t *testing.T) {
	slice := createTestResourceSlice("test-slice", "test-node", "gpu0", "test-uuid-1")

	devices := NewNodeDevices().ParseNodeDevice(slice)

	if devices[0].Minor != nil {
		t.Errorf("Expected no minor, got %d", *devices[0].Minor)
	}
}

func TestCache_onUpdateSlice(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	nodeName := "test-node"
	oldSlice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")
	newSlice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")

	// Add initial slice
	c.onAddSlice(oldSlice)

	// Update slice
	c.onUpdateSlice(oldSlice, newSlice)

	// Verify device still exists
	c.NodeDevices.mu.RLock()
	nodeInfo, ok := c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	if !ok {
		t.Fatal("Device should still exist after update")
	}

	nodeInfo.mu.RLock()
	devices := nodeInfo.Devices
	nodeInfo.mu.RUnlock()

	if len(devices) != 1 {
		t.Fatalf("Expected 1 device, got %d", len(devices))
	}
}

func TestCache_onDeleteSlice(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	nodeName := "test-node"
	slice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")

	// Add slice
	c.onAddSlice(slice)

	// Verify device exists
	c.NodeDevices.mu.RLock()
	_, ok := c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	if !ok {
		t.Fatal("Device should exist before delete")
	}

	// Delete slice
	c.onDeleteSlice(slice)

	// Verify device was removed
	c.NodeDevices.mu.RLock()
	_, ok = c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	if ok {
		t.Error("Device should be removed after delete")
	}
}

func TestCache_onAddSlice_NoNodeName(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	// Create slice without node name
	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-slice",
		},
		Spec: resourceapi.ResourceSliceSpec{
			NodeName: nil, // No node name
			Devices: []resourceapi.Device{
				{
					Name: "gpu0",
					Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
						constants.DeviceCapacityCores: {
							Value: resource.MustParse("100"),
						},
						constants.DeviceCapacityMemory: {
							Value: resource.MustParse("16000"),
						},
					},
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						constants.DeviceAttributeUUID: {
							StringValue: stringPtr("test-uuid-1"),
						},
					},
				},
			},
		},
	}

	// Should not panic and should skip
	c.onAddSlice(slice)

	// Verify no devices were added
	c.NodeDevices.mu.RLock()
	if len(c.NodeDevices.Nodes) != 0 {
		t.Error("No devices should be added when node name is missing")
	}
	c.NodeDevices.mu.RUnlock()
}

func TestCache_onAddClaim_NoAllocation(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	// Create claim without allocation
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-claim",
			Namespace: "default",
		},
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{
					{
						Name: "gpu",
						Exactly: &resourceapi.ExactDeviceRequest{
							Count: 1,
						},
					},
				},
			},
		},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: nil, // No allocation
		},
	}

	// Should not panic
	c.onAddClaim(claim)

	// Verify no allocations were recorded
	c.NodeDevices.Claims.Mux.RLock()
	if len(c.NodeDevices.Claims.Claims) != 0 {
		t.Error("No allocations should be recorded when allocation is nil")
	}
	c.NodeDevices.Claims.Mux.RUnlock()
}

func TestCache_onAddClaim_WithAllocation(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	// First add a device
	nodeName := "test-node"
	slice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")
	c.onAddSlice(slice)

	// Create claim with allocation
	claim := createTestResourceClaim("test-claim", "default", nodeName, "gpu0", 50, 8000)

	c.onAddClaim(claim)

	// Verify device usage was updated
	c.NodeDevices.mu.RLock()
	nodeInfo, ok := c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	if !ok {
		t.Fatal("Device should exist")
	}

	nodeInfo.mu.RLock()
	devices := nodeInfo.Devices
	nodeInfo.mu.RUnlock()

	if len(devices) != 1 {
		t.Fatalf("Expected 1 device, got %d", len(devices))
	}

	device := devices[0]
	if device.CoresUsed != 50 {
		t.Errorf("Expected CoresUsed 50, got %d", device.CoresUsed)
	}
	if device.MemoryUsed != 8000 {
		t.Errorf("Expected MemoryUsed 8000, got %d", device.MemoryUsed)
	}

	// Verify allocation was recorded
	c.NodeDevices.Claims.Mux.RLock()
	allocation, ok := c.NodeDevices.Claims.Claims["default/test-claim"]
	c.NodeDevices.Claims.Mux.RUnlock()

	if !ok {
		t.Error("Allocation should be recorded")
	}

	if allocation == nil {
		t.Error("Allocation should not be nil")
	}
}

func TestCache_onDeleteClaim(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	// First add a device
	nodeName := "test-node"
	slice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")
	c.onAddSlice(slice)

	// Create and add claim
	claim := createTestResourceClaim("test-claim", "default", nodeName, "gpu0", 50, 8000)

	c.onAddClaim(claim)

	// Verify device usage
	c.NodeDevices.mu.RLock()
	nodeInfo := c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	nodeInfo.mu.RLock()
	devices := nodeInfo.Devices
	nodeInfo.mu.RUnlock()

	if devices[0].CoresUsed != 50 {
		t.Errorf("Expected CoresUsed 50 before delete, got %d", devices[0].CoresUsed)
	}

	// Delete claim
	c.onDeleteClaim(claim)

	// Verify device usage was released
	c.NodeDevices.mu.RLock()
	nodeInfo = c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	c.NodeDevices.Claims.Mux.RLock()
	_, ok := c.NodeDevices.Claims.Claims["default/test-claim"]
	c.NodeDevices.Claims.Mux.RUnlock()

	nodeInfo.mu.RLock()
	devices = nodeInfo.Devices
	nodeInfo.mu.RUnlock()

	if devices[0].CoresUsed != 0 {
		t.Errorf("Expected CoresUsed 0 after delete, got %d", devices[0].CoresUsed)
	}

	if ok {
		t.Error("Allocation record should be removed after delete")
	}
}

func TestCache_onUpdateClaim(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	// First add a device
	nodeName := "test-node"
	slice := createTestResourceSlice("test-slice", nodeName, "gpu0", "test-uuid-1")
	c.onAddSlice(slice)

	oldClaim := createTestResourceClaim("test-claim", "default", nodeName, "gpu0", 50, 8000)
	newClaim := createTestResourceClaim("test-claim", "default", nodeName, "gpu0", 75, 12000)

	c.onAddClaim(oldClaim)
	c.onUpdateClaim(oldClaim, newClaim)

	// Verify device usage was updated
	c.NodeDevices.mu.RLock()
	nodeInfo := c.NodeDevices.Nodes[nodeName]
	c.NodeDevices.mu.RUnlock()

	nodeInfo.mu.RLock()
	devices := nodeInfo.Devices
	nodeInfo.mu.RUnlock()

	if devices[0].CoresUsed != 75 {
		t.Errorf("Expected CoresUsed 75 after update, got %d", devices[0].CoresUsed)
	}
	if devices[0].MemoryUsed != 12000 {
		t.Errorf("Expected MemoryUsed 12000 after update, got %d", devices[0].MemoryUsed)
	}
}

func TestCache_IsReady(t *testing.T) {
	c := &Cache{
		NodeDevices: NewNodeDevices(),
		stopCh:      make(chan struct{}),
	}

	if c.IsReady() {
		t.Error("Cache should not be ready initially")
	}

	c.ready.Store(true)
	if !c.IsReady() {
		t.Error("Cache should be ready after setting ready to true")
	}
}

// Helper functions

func createTestResourceSlice(name, nodeName, deviceName, uuid string) *resourceapi.ResourceSlice {
	return &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   "test-driver",
			Pool:     resourceapi.ResourcePool{Name: nodeName},
			NodeName: stringPtr(nodeName),
			Devices: []resourceapi.Device{
				{
					Name: deviceName,
					Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
						constants.DeviceCapacityCores: {
							Value: resource.MustParse("100"),
						},
						constants.DeviceCapacityMemory: {
							Value: resource.MustParse("16000"),
						},
					},
					Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
						constants.DeviceAttributeUUID: {
							StringValue: stringPtr(uuid),
						},
						constants.DeviceAttributeArchitecture: {
							StringValue: stringPtr("sm_80"),
						},
						constants.DeviceAttributeBrand: {
							StringValue: stringPtr("NVIDIA"),
						},
						constants.DeviceAttributeProductName: {
							StringValue: stringPtr("Tesla V100"),
						},
					},
				},
			},
		},
	}
}

func stringPtr(s string) *string {
	return &s
}

// createTestResourceClaim creates a ResourceClaim with allocation and NodeSelector
func createTestResourceClaim(name, namespace, nodeName, deviceName string, cores, memory int64) *resourceapi.ResourceClaim {
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{
					{
						Name: "gpu",
						Exactly: &resourceapi.ExactDeviceRequest{
							Count: 1,
							Capacity: &resourceapi.CapacityRequirements{
								Requests: map[resourceapi.QualifiedName]resource.Quantity{
									constants.DeviceCapacityCores:  resource.MustParse(fmt.Sprintf("%d", cores)),
									constants.DeviceCapacityMemory: resource.MustParse(fmt.Sprintf("%d", memory)),
								},
							},
						},
					},
				},
			},
		},
		Status: resourceapi.ResourceClaimStatus{
			Allocation: &resourceapi.AllocationResult{
				NodeSelector: &v1.NodeSelector{
					NodeSelectorTerms: []v1.NodeSelectorTerm{
						{
							MatchFields: []v1.NodeSelectorRequirement{
								{
									Key:      "metadata.name",
									Operator: v1.NodeSelectorOpIn,
									Values:   []string{nodeName},
								},
							},
						},
					},
				},
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{
						{
							Request: "gpu",
							Driver:  "test-driver",
							Pool:    nodeName,
							Device:  deviceName,
							ConsumedCapacity: map[resourceapi.QualifiedName]resource.Quantity{
								constants.DeviceCapacityCores:  resource.MustParse(fmt.Sprintf("%d", cores)),
								constants.DeviceCapacityMemory: resource.MustParse(fmt.Sprintf("%d", memory)),
							},
						},
					},
				},
			},
		},
	}
}

// AMD's DRA driver publishes computeUnits instead of a percent-based cores
// capacity; the cache counts CUs and scales them by the device's CU count.
func TestCache_ComputeUnitsCountAsCores(t *testing.T) {
	c := &Cache{NodeDevices: NewNodeDevices(), stopCh: make(chan struct{})}
	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "amd"},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   "gpu.amd.com",
			Pool:     resourceapi.ResourcePool{Name: "gpu-node"},
			NodeName: stringPtr("gpu-node"),
			Devices: []resourceapi.Device{{
				Name: "gpu-1-129",
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
					constants.DeviceCapacityComputeUnits: {Value: resource.MustParse("32")},
					constants.DeviceCapacityMemory:       {Value: resource.MustParse("16304Mi")},
				},
			}},
		},
	}
	c.onAddSlice(slice)
	claim := createTestResourceClaim("slice", "default", "gpu-node", "gpu-1-129", 0, 2097152000)
	claim.Status.Allocation.Devices.Results[0].Driver = "gpu.amd.com"
	claim.Status.Allocation.Devices.Results[0].ConsumedCapacity = map[resourceapi.QualifiedName]resource.Quantity{
		constants.DeviceCapacityComputeUnits: resource.MustParse("16"),
		constants.DeviceCapacityMemory:       resource.MustParse("2097152000"),
	}
	c.onAddClaim(claim)

	device := c.NodeDevices.GetDevices("gpu-node")[0]
	if device.CoresTotal != 32 || device.CoresUsed != 16 {
		t.Fatalf("got CoresTotal %d CoresUsed %d, want 32 and 16", device.CoresTotal, device.CoresUsed)
	}
	if got := device.CoreRatio(device.CoresUsed); got != 0.5 {
		t.Errorf("CoreRatio(CoresUsed) = %v, want 0.5", got)
	}
	if got := device.CoreRatio(device.CoresTotal); got != 1 {
		t.Errorf("CoreRatio(CoresTotal) = %v, want 1", got)
	}
}

// Hygon and Ascend publish their absolute core count as "cores", so a ratio
// is relative to that count, not to 100.
func TestCache_AbsoluteCoresScaleByCapacity(t *testing.T) {
	c := &Cache{NodeDevices: NewNodeDevices(), stopCh: make(chan struct{})}
	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "hygon"},
		Spec: resourceapi.ResourceSliceSpec{
			Driver:   "dra.hygon.com",
			Pool:     resourceapi.ResourcePool{Name: "hcu-node"},
			NodeName: stringPtr("hcu-node"),
			Devices: []resourceapi.Device{{
				Name: "hcu-0",
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
					constants.DeviceCapacityCores:  {Value: resource.MustParse("120")},
					constants.DeviceCapacityMemory: {Value: resource.MustParse("64Gi")},
				},
			}},
		},
	}
	c.onAddSlice(slice)
	claim := createTestResourceClaim("half", "default", "hcu-node", "hcu-0", 60, 1024)
	claim.Status.Allocation.Devices.Results[0].Driver = "dra.hygon.com"
	c.onAddClaim(claim)

	device := c.NodeDevices.GetDevices("hcu-node")[0]
	if got := device.CoreRatio(device.CoresUsed); got != 0.5 {
		t.Errorf("CoreRatio(CoresUsed) = %v, want 0.5", got)
	}
	if got := device.CoreRatio(device.CoresTotal); got != 1 {
		t.Errorf("CoreRatio(CoresTotal) = %v, want 1", got)
	}
}

func TestCache_MultipleSlicesPerNode(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())
	a := createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0")
	b := createTestResourceSlice("slice-b", "node-1", "gpu-1", "uuid-1")

	c.onAddSlice(a)
	c.onAddSlice(b)
	if got := len(c.NodeDevices.GetDevices("node-1")); got != 2 {
		t.Fatalf("expected devices of both slices, got %d", got)
	}

	c.onDeleteSlice(a)
	devices := c.NodeDevices.GetDevices("node-1")
	if len(devices) != 1 || devices[0].Name != "gpu-1" {
		t.Fatalf("deleting one slice must keep the other's devices, got %+v", devices)
	}

	c.onDeleteSlice(b)
	if got := c.NodeDevices.GetDevices("node-1"); len(got) != 0 {
		t.Errorf("node should be gone once its last slice is deleted, got %d devices", len(got))
	}
}

func TestCache_OtherSliceUpdateKeepsUsage(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())
	a := createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0")
	b := createTestResourceSlice("slice-b", "node-1", "gpu-1", "uuid-1")
	c.onAddSlice(a)
	c.onAddSlice(b)
	c.NodeDevices.onAddClaim(createTestResourceClaim("claim-1", "default", "node-1", "gpu-0", 30, 1024))

	// An update of slice-b, such as an informer resync, must not count claim-1 again.
	c.onUpdateSlice(b, b)
	c.onUpdateSlice(b, b)
	for _, d := range c.NodeDevices.GetDevices("node-1") {
		if d.Name == "gpu-0" && (d.CoresUsed != 30 || d.MemoryUsed != 1024) {
			t.Fatalf("gpu-0 usage = %d cores %d memory, want 30 and 1024", d.CoresUsed, d.MemoryUsed)
		}
	}
}

func TestCache_SameDeviceNameOnTwoDrivers(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())
	a := createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0")
	b := createTestResourceSlice("slice-b", "node-1", "gpu-0", "uuid-1")
	b.Spec.Driver = "other-driver"
	c.onAddSlice(a)
	c.onAddSlice(b)
	claim := createTestResourceClaim("claim-1", "default", "node-1", "gpu-0", 30, 1024)
	claim.Status.Allocation.Devices.Results[0].Driver = "other-driver"
	c.NodeDevices.onAddClaim(claim)
	c.onUpdateSlice(a, a)

	for _, d := range c.NodeDevices.GetDevices("node-1") {
		want := int64(0)
		if d.Driver == "other-driver" {
			want = 30
		}
		if d.CoresUsed != want {
			t.Errorf("%s/%s CoresUsed = %d, want %d", d.Driver, d.Name, d.CoresUsed, want)
		}
	}
	c.NodeDevices.onDeleteClaim(claim)
	for _, d := range c.NodeDevices.GetDevices("node-1") {
		if d.CoresUsed != 0 {
			t.Errorf("%s/%s CoresUsed = %d after the claim is gone", d.Driver, d.Name, d.CoresUsed)
		}
	}
}

func TestCache_SameDeviceNameInTwoPools(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())
	a := createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-a")
	b := createTestResourceSlice("slice-b", "node-1", "gpu-0", "uuid-b")
	a.Spec.Pool.Name = "pool-a"
	b.Spec.Pool.Name = "pool-b"
	c.onAddSlice(a)
	c.onAddSlice(b)

	claim := createTestResourceClaim("claim-1", "default", "node-1", "gpu-0", 30, 1024)
	claim.Status.Allocation.Devices.Results[0].Pool = "pool-b"
	check := func(cores, memory int64) {
		t.Helper()
		devices := c.GetDevices("node-1")
		if len(devices) != 2 {
			t.Fatalf("got %d devices, want 2", len(devices))
		}
		for _, d := range devices {
			var wantCores, wantMemory int64
			if d.UUID == "uuid-b" {
				wantCores, wantMemory = cores, memory
			}
			if d.CoresUsed != wantCores || d.MemoryUsed != wantMemory {
				t.Errorf("%s got cores=%d memory=%d, want cores=%d memory=%d", d.UUID, d.CoresUsed, d.MemoryUsed, wantCores, wantMemory)
			}
		}
	}
	c.onAddClaim(claim)
	check(30, 1024)
	c.onUpdateSlice(a, a)
	check(30, 1024)
	c.onDeleteClaim(claim)
	check(0, 0)
}

// Slice and claim events come from different informers; usage must come out
// the same whatever their order.
func TestCache_ConcurrentSliceAndClaimEvents(t *testing.T) {
	for run := range 20 {
		c := NewCacheWithClient(fake.NewSimpleClientset())
		a := createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0")
		c.onAddSlice(a)
		var wg sync.WaitGroup
		for i := range 100 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				c.NodeDevices.onAddClaim(createTestResourceClaim(fmt.Sprintf("claim-%d", i), "default", "node-1", "gpu-0", 1, 1))
			}()
			go func() {
				defer wg.Done()
				c.onUpdateSlice(a, a)
			}()
		}
		wg.Wait()
		if d := c.NodeDevices.GetDevices("node-1")[0]; d.CoresUsed != 100 {
			t.Fatalf("run %d: CoresUsed = %d after 100 claims, want 100", run, d.CoresUsed)
		}
	}
}

// A claim update must not show the claim's device as free while it is applied.
func TestCache_ClaimUpdateIsAtomic(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())
	c.onAddSlice(createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0"))
	claim := createTestResourceClaim("claim-1", "default", "node-1", "gpu-0", 30, 1024)
	c.NodeDevices.onAddClaim(claim)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 2000 {
			c.NodeDevices.onUpdateClaim(claim, claim)
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		if d := c.NodeDevices.GetDevices("node-1")[0]; d.CoresUsed != 30 {
			t.Fatalf("CoresUsed = %d during a claim update, want 30", d.CoresUsed)
		}
	}
}

func TestCache_ClaimBeforeSliceIsCounted(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())

	c.NodeDevices.onAddClaim(createTestResourceClaim("claim-1", "default", "node-1", "gpu-0", 30, 1024))
	c.onAddSlice(createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0"))

	devices := c.NodeDevices.GetDevices("node-1")
	if len(devices) != 1 || devices[0].CoresUsed != 30 || devices[0].MemoryUsed != 1024 {
		t.Fatalf("usage of a claim seen before its slice must be applied, got %+v", devices)
	}

	// Recreating the slice must not lose the usage either.
	c.onDeleteSlice(createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0"))
	c.onAddSlice(createTestResourceSlice("slice-a", "node-1", "gpu-0", "uuid-0"))
	devices = c.NodeDevices.GetDevices("node-1")
	if len(devices) != 1 || devices[0].CoresUsed != 30 {
		t.Fatalf("usage must survive slice recreation, got %+v", devices)
	}
}

func TestCache_SliceGenerationFiltering(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())

	makeSlice := func(name, driver, poolName string, gen int64, devName, uuid string) *resourceapi.ResourceSlice {
		s := createTestResourceSlice(name, "node-1", devName, uuid)
		s.Spec.Driver = driver
		s.Spec.Pool = resourceapi.ResourcePool{Name: poolName, Generation: gen}
		return s
	}

	gen1 := makeSlice("node-1-nvidia-gen1", "gpu.nvidia.com", "node-1", 1, "gpu-0", "uuid-0")
	gen2 := makeSlice("node-1-nvidia-gen2", "gpu.nvidia.com", "node-1", 2, "gpu-0", "uuid-0")
	gen2Part2 := makeSlice("node-1-nvidia-gen2-b", "gpu.nvidia.com", "node-1", 2, "gpu-1", "uuid-1")
	amdGen1 := makeSlice("node-1-amd-gen1", "gpu.amd.com", "node-1", 1, "amd-0", "amd-uuid-0")

	claim := createTestResourceClaim("claim-1", "default", "node-1", "gpu-0", 30, 1024)
	claim.Status.Allocation.Devices.Results[0].Driver = "gpu.nvidia.com"
	c.NodeDevices.onAddClaim(claim)
	c.onAddSlice(gen1)
	c.onAddSlice(gen2)

	// Only gen2 should be exposed, with the claim's usage intact.
	devices := c.NodeDevices.GetDevices("node-1")
	if len(devices) != 1 {
		t.Fatalf("expected 1 device after gen2 supersedes gen1, got %d: %+v", len(devices), devices)
	}
	if devices[0].Name != "gpu-0" || devices[0].CoresUsed != 30 || devices[0].MemoryUsed != 1024 {
		t.Fatalf("unexpected device state: %+v", devices[0])
	}

	// A second slice in the same newest generation (multi-slice pool) must be retained,
	// and a different driver using the same Pool.Name at a lower generation must not be suppressed.
	c.onAddSlice(gen2Part2)
	c.onAddSlice(amdGen1)
	devices = c.NodeDevices.GetDevices("node-1")
	if len(devices) != 3 {
		t.Fatalf("expected 3 devices (2 nvidia gen2 + 1 amd gen1), got %d: %+v", len(devices), devices)
	}

	// Deleting gen2 slices exposes gen1 again if it is still in cache.
	c.onDeleteSlice(gen2)
	c.onDeleteSlice(gen2Part2)
	devices = c.NodeDevices.GetDevices("node-1")
	if len(devices) != 2 {
		t.Fatalf("expected 2 devices (nvidia gen1 + amd gen1) after deleting gen2, got %d", len(devices))
	}
}

func TestCache_WholeDeviceAllocationWithoutConsumedCapacity(t *testing.T) {
	c := NewCacheWithClient(fake.NewSimpleClientset())
	nodeName := "node-1"
	uuid := "AMD-GPU-0"

	slice := &resourceapi.ResourceSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "node-1-amd"},
		Spec: resourceapi.ResourceSliceSpec{
			NodeName: &nodeName,
			Driver:   constants.AmdDraDriver,
			Pool:     resourceapi.ResourcePool{Name: "node-1", Generation: 1},
			Devices: []resourceapi.Device{{
				Name: "gpu-0",
				Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
					constants.DeviceAttributeUUID: {StringValue: &uuid},
				},
				Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
					constants.DeviceCapacityComputeUnits: {Value: *resource.NewQuantity(32, resource.DecimalSI)},
					constants.DeviceCapacityMemory:       {Value: *resource.NewQuantity(16<<30, resource.BinarySI)},
				},
			}},
		},
	}

	// Exclusive whole-device DRA allocation sets ConsumedCapacity = nil.
	claim := &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "whole-gpu-claim", Namespace: "default"},
		Status: resourceapi.ResourceClaimStatus{
			ReservedFor: []resourceapi.ResourceClaimConsumerReference{{
				Resource: "pods",
				Name:     "whole-gpu-pod",
			}},
			Allocation: &resourceapi.AllocationResult{
				NodeSelector: &v1.NodeSelector{
					NodeSelectorTerms: []v1.NodeSelectorTerm{{
						MatchFields: []v1.NodeSelectorRequirement{{
							Key:      "metadata.name",
							Operator: v1.NodeSelectorOpIn,
							Values:   []string{"node-1"},
						}},
					}},
				},
				Devices: resourceapi.DeviceAllocationResult{
					Results: []resourceapi.DeviceRequestAllocationResult{{
						Request:          "gpu",
						Driver:           constants.AmdDraDriver,
						Pool:             "node-1",
						Device:           "gpu-0",
						ConsumedCapacity: nil,
					}},
				},
			},
		},
	}

	// Admin access leaves the device free, so it must not count.
	admin := claim.DeepCopy()
	admin.Name = "admin-claim"
	admin.Status.Allocation.Devices.Results[0].AdminAccess = new(true)

	c.onAddClaim(claim)
	c.onAddClaim(admin)
	before := *c.GetAllClaims()["default/whole-gpu-claim"].AllocationResults[0]
	c.onAddSlice(slice)
	// The collector reads the results without the lock.
	if after := *c.GetAllClaims()["default/whole-gpu-claim"].AllocationResults[0]; after != before {
		t.Fatalf("a slice changed a published result from %+v to %+v", before, after)
	}

	devices := c.NodeDevices.GetDevices("node-1")
	if len(devices) != 1 {
		t.Fatalf("expected 1 device, got %d", len(devices))
	}
	if devices[0].CoresUsed != 32 || devices[0].MemoryUsed != 16<<30 {
		t.Fatalf("expected whole device capacity accounted (cores=32, memory=%d), got cores=%d, memory=%d",
			16<<30, devices[0].CoresUsed, devices[0].MemoryUsed)
	}
	claims := c.NodeDevices.GetAllClaims()
	alloc, ok := claims["default/whole-gpu-claim"]
	if !ok || len(alloc.AllocationResults) != 1 {
		t.Fatalf("expected 1 allocation result in claim cache, got %+v", alloc)
	}

	c.onDeleteClaim(claim)
	devices = c.NodeDevices.GetDevices("node-1")
	if devices[0].CoresUsed != 0 || devices[0].MemoryUsed != 0 {
		t.Fatalf("expected usage released after claim deletion, got cores=%d, memory=%d",
			devices[0].CoresUsed, devices[0].MemoryUsed)
	}

	c.onAddClaim(claim)
	c.onDeleteClaim(admin)
	if used := c.GetDevices("node-1")[0]; used.CoresUsed != 32 || used.MemoryUsed != 16<<30 {
		t.Fatalf("expected the admin claim's deletion to keep the whole device in use, got cores=%d, memory=%d",
			used.CoresUsed, used.MemoryUsed)
	}
}
