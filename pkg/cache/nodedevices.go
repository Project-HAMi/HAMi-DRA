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
	"fmt"
	"maps"
	"sort"
	"sync"

	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/klog/v2"
)

type NodeDevices struct {
	Nodes  map[string]*NodeDeviceInfo
	mu     sync.RWMutex
	Claims *ClaimsCache
	// update serializes slice and claim events, which arrive from different
	// informers, so a claim is never counted twice or lost in between. Readers
	// take it too, so they never see a claim update half applied.
	update sync.RWMutex
}

type NodeDeviceInfo struct {
	mu sync.RWMutex
	// Devices is the concatenation of the devices of the newest-generation
	// ResourceSlices per (Driver, Pool.Name) on the node.
	Devices []*NodeDevice
	// slices keeps the devices and pool metadata per ResourceSlice name, since a
	// node can publish several slices (pools over 128 devices, several drivers,
	// generation bumps).
	slices map[string]sliceEntry
}

type poolKey struct {
	driver   string
	poolName string
}

type sliceEntry struct {
	driver     string
	poolName   string
	generation int64
	devices    []*NodeDevice
}

type ClaimsCache struct {
	Mux    sync.RWMutex
	Claims map[string]*DeviceAllocation // key: claim key (namespace/name)
}

type NodeDevice struct {
	Name         string
	Driver       string
	Pool         string
	UUID         string
	Minor        *int64
	Architecture string
	Brand        string
	ProductName  string
	CoresTotal   int64
	CoresUsed    int64
	// CoreScale is the core amount that makes up the whole device, i.e. its
	// capacity: 100 for NVIDIA's percent-based "cores", the core count for
	// Hygon and Ascend, the CU count for "computeUnits" (AMD).
	CoreScale   int64
	MemoryTotal int64
	MemoryUsed  int64
}

type DeviceAllocation struct {
	AllocationResults []*AllocationResult
	UsedBy            []string
	NodeName          string
}

type AllocationResult struct {
	Namespace   string
	Driver      string
	Pool        string
	DeviceName  string
	Cores       int64
	Memory      int64
	WholeDevice bool
}

func NewNodeDevices() *NodeDevices {
	return &NodeDevices{
		Nodes: make(map[string]*NodeDeviceInfo),
		Claims: &ClaimsCache{
			Claims: make(map[string]*DeviceAllocation),
		},
	}
}

func (n *NodeDevices) ParseNodeDevice(slice *resourceapi.ResourceSlice) []*NodeDevice {
	klog.V(4).InfoS("Parsing ResourceSlice", "name", slice.Name, "node", slice.Spec.NodeName)
	nodeDevices := []*NodeDevice{}
	for _, device := range slice.Spec.Devices {
		coresTotal := device.Capacity[constants.DeviceCapacityCores].Value
		if _, ok := device.Capacity[constants.DeviceCapacityCores]; !ok {
			if cu, ok := device.Capacity[constants.DeviceCapacityComputeUnits]; ok {
				coresTotal = cu.Value
			}
		}
		memoryTotal := device.Capacity[constants.DeviceCapacityMemory].Value

		uuid := ""
		if uuidAttr, ok := device.Attributes[constants.DeviceAttributeUUID]; ok && uuidAttr.StringValue != nil {
			uuid = *uuidAttr.StringValue
		}
		if uuid == "" {
			klog.Warningf("Device UUID is empty, omitting pod metric collection for device=%s, resourceSlice=%s",
				device.Name, slice.Name)
		}

		// Minor is the device's minor number, nil when the driver does not publish one.
		var minor *int64
		if minorAttr, ok := device.Attributes[constants.DeviceAttributeMinor]; ok && minorAttr.IntValue != nil {
			v := *minorAttr.IntValue
			minor = &v
		}

		architecture := ""
		if archAttr, ok := device.Attributes[constants.DeviceAttributeArchitecture]; ok && archAttr.StringValue != nil {
			architecture = *archAttr.StringValue
		}

		brand := ""
		if brandAttr, ok := device.Attributes[constants.DeviceAttributeBrand]; ok && brandAttr.StringValue != nil {
			brand = *brandAttr.StringValue
		}

		productName := ""
		if productAttr, ok := device.Attributes[constants.DeviceAttributeProductName]; ok && productAttr.StringValue != nil {
			productName = *productAttr.StringValue
		}

		nodeDevices = append(nodeDevices, &NodeDevice{
			Name:         device.Name,
			Driver:       slice.Spec.Driver,
			Pool:         slice.Spec.Pool.Name,
			UUID:         uuid,
			Minor:        minor,
			Architecture: architecture,
			Brand:        brand,
			ProductName:  productName,
			CoresTotal:   coresTotal.Value(),
			CoresUsed:    0,
			CoreScale:    coresTotal.Value(),
			MemoryTotal:  memoryTotal.Value(),
			MemoryUsed:   0,
		})
	}
	return nodeDevices
}

// GetDevices returns a copy of the devices on the node.
func (n *NodeDevices) GetDevices(nodeName string) []*NodeDevice {
	n.update.RLock()
	defer n.update.RUnlock()
	n.mu.RLock()
	nodeInfo := n.Nodes[nodeName]
	n.mu.RUnlock()

	if nodeInfo == nil {
		return nil
	}

	nodeInfo.mu.RLock()
	defer nodeInfo.mu.RUnlock()

	deviceCopies := make([]*NodeDevice, len(nodeInfo.Devices))
	for i, device := range nodeInfo.Devices {
		deviceCopy := *device
		if device.Minor != nil {
			minor := *device.Minor
			deviceCopy.Minor = &minor
		}
		deviceCopies[i] = &deviceCopy
	}
	return deviceCopies
}

// setSliceDevices stores the devices of one ResourceSlice on a node, or removes
// the slice when devices is nil, then rebuilds the node's device list from the
// highest Pool.Generation per (Driver, Pool.Name) and recomputes usage from
// the cached claims. A node with no slices left is dropped.
func (n *NodeDevices) setSliceDevices(nodeName string, slice *resourceapi.ResourceSlice, devices []*NodeDevice) {
	if slice == nil {
		return
	}
	n.update.Lock()
	defer n.update.Unlock()
	claims := n.GetAllClaims()

	n.mu.Lock()
	defer n.mu.Unlock()

	info, ok := n.Nodes[nodeName]
	if !ok {
		if devices == nil {
			return
		}
		info = &NodeDeviceInfo{}
		n.Nodes[nodeName] = info
	}
	info.mu.Lock()
	defer info.mu.Unlock()

	if info.slices == nil {
		info.slices = make(map[string]sliceEntry)
	}
	if devices == nil {
		delete(info.slices, slice.Name)
	} else {
		info.slices[slice.Name] = sliceEntry{
			driver:     slice.Spec.Driver,
			poolName:   slice.Spec.Pool.Name,
			generation: slice.Spec.Pool.Generation,
			devices:    devices,
		}
	}
	if len(info.slices) == 0 {
		delete(n.Nodes, nodeName)
		return
	}

	newestGen := make(map[poolKey]int64)
	for _, entry := range info.slices {
		key := poolKey{driver: entry.driver, poolName: entry.poolName}
		if cur, exists := newestGen[key]; !exists || entry.generation > cur {
			newestGen[key] = entry.generation
		}
	}

	names := make([]string, 0, len(info.slices))
	for name := range info.slices {
		names = append(names, name)
	}
	sort.Strings(names)
	info.Devices = make([]*NodeDevice, 0)
	for _, name := range names {
		entry := info.slices[name]
		if entry.generation < newestGen[poolKey{driver: entry.driver, poolName: entry.poolName}] {
			continue
		}
		for _, device := range entry.devices {
			// Devices of the other slices still hold their usage; it is recounted below.
			device.CoresUsed, device.MemoryUsed = 0, 0
			info.Devices = append(info.Devices, device)
		}
	}

	// Usage is derived from the claims, so claims seen before their slice, or
	// before a slice was recreated, are counted as soon as the devices exist.
	for _, alloc := range claims {
		if alloc.NodeName != nodeName {
			continue
		}
		for _, result := range alloc.AllocationResults {
			for _, device := range info.Devices {
				if device.Allocated(result) {
					if result.WholeDevice {
						result.Cores = device.CoresTotal
						result.Memory = device.MemoryTotal
					}
					device.CoresUsed += result.Cores
					device.MemoryUsed += result.Memory
					break
				}
			}
		}
	}
}

func (n *NodeDevices) GetAllNodes() []string {
	n.mu.RLock()
	defer n.mu.RUnlock()

	nodes := make([]string, 0, len(n.Nodes))
	for nodeName := range n.Nodes {
		nodes = append(nodes, nodeName)
	}
	return nodes
}

func (n *NodeDevices) GetAllClaims() map[string]*DeviceAllocation {
	n.Claims.Mux.RLock()
	defer n.Claims.Mux.RUnlock()

	result := make(map[string]*DeviceAllocation)
	maps.Copy(result, n.Claims.Claims)
	return result
}

func (n *NodeDevices) onAddClaim(claim *resourceapi.ResourceClaim) {
	n.update.Lock()
	defer n.update.Unlock()
	n.addClaim(claim)
}

func (n *NodeDevices) addClaim(claim *resourceapi.ResourceClaim) {
	if claim.Status.Allocation == nil {
		klog.V(5).Infof("ResourceClaim %s/%s has no allocation yet", claim.Namespace, claim.Name)
		return
	}

	claimKey := fmt.Sprintf("%s/%s", claim.Namespace, claim.Name)

	if claim.Status.Allocation.Devices.Results != nil {

		allocation := &DeviceAllocation{}
		usedBy := []string{}
		for _, used := range claim.Status.ReservedFor {
			usedBy = append(usedBy, used.Name)
		}
		allocation.UsedBy = usedBy
		nodeName, err := getNodeNameFromNodeSelector(claim.Status.Allocation.NodeSelector)
		if err != nil {
			klog.Warningf("Failed to get node name from node selector: %v", err)
			return
		}
		allocation.NodeName = nodeName

		for _, result := range claim.Status.Allocation.Devices.Results {
			if result.Device == "" {
				klog.Warningf("ResourceClaim %s/%s has no device", claim.Namespace, claim.Name)
				continue
			}
			allocationResult := &AllocationResult{
				Namespace:   claim.Namespace,
				Driver:      result.Driver,
				Pool:        result.Pool,
				DeviceName:  result.Device,
				WholeDevice: result.ConsumedCapacity == nil,
			}
			if result.ConsumedCapacity != nil {
				coresPerDevice := consumedCores(result.ConsumedCapacity)
				memoryPerDevice := result.ConsumedCapacity[constants.DeviceCapacityMemory]
				allocationResult.Cores = coresPerDevice.Value()
				allocationResult.Memory = memoryPerDevice.Value()
			}
			klog.V(5).Infof("Increasing node usage for device %s on node %s: CoresUsed=%d, MemoryUsed=%d, WholeDevice=%t",
				result.Device, nodeName, allocationResult.Cores, allocationResult.Memory, allocationResult.WholeDevice)
			n.increaseNodeUsage(nodeName, allocationResult)
			allocation.AllocationResults = append(allocation.AllocationResults, allocationResult)
		}

		n.Claims.Mux.Lock()
		n.Claims.Claims[claimKey] = allocation
		n.Claims.Mux.Unlock()
	}
}

func (n *NodeDevices) onDeleteClaim(claim *resourceapi.ResourceClaim) {
	n.update.Lock()
	defer n.update.Unlock()
	n.deleteClaim(claim)
}

func (n *NodeDevices) deleteClaim(claim *resourceapi.ResourceClaim) {
	claimKey := fmt.Sprintf("%s/%s", claim.Namespace, claim.Name)

	n.Claims.Mux.RLock()
	allocation, ok := n.Claims.Claims[claimKey]
	n.Claims.Mux.RUnlock()

	if !ok {
		if claim.Status.Allocation == nil {
			return
		}

		if claim.Status.Allocation.Devices.Results != nil {
			nodeName, err := getNodeNameFromNodeSelector(claim.Status.Allocation.NodeSelector)
			if err != nil {
				klog.Warningf("Failed to get node name from node selector: %v", err)
				return
			}
			for _, result := range claim.Status.Allocation.Devices.Results {
				if result.Device != "" {
					ar := &AllocationResult{
						Driver:      result.Driver,
						Pool:        result.Pool,
						DeviceName:  result.Device,
						WholeDevice: result.ConsumedCapacity == nil,
					}
					if result.ConsumedCapacity != nil {
						coresPerDevice := consumedCores(result.ConsumedCapacity)
						memoryPerDevice := result.ConsumedCapacity[constants.DeviceCapacityMemory]
						ar.Cores = coresPerDevice.Value()
						ar.Memory = memoryPerDevice.Value()
					}
					klog.V(5).Infof("Decreasing node usage for device %s on node %s: CoresUsed=%d, MemoryUsed=%d",
						result.Device, nodeName, ar.Cores, ar.Memory)
					n.decreaseNodeUsage(nodeName, ar)
				}
			}
		}
		return
	}

	for _, result := range allocation.AllocationResults {
		klog.V(1).Infof("Decreasing node usage for device %s on node %s: CoresUsed=%d, MemoryUsed=%d",
			result.DeviceName, allocation.NodeName, result.Cores, result.Memory)
		n.decreaseNodeUsage(allocation.NodeName, result)
	}

	n.Claims.Mux.Lock()
	delete(n.Claims.Claims, claimKey)
	n.Claims.Mux.Unlock()
}

func (n *NodeDevices) onUpdateClaim(oldClaim, newClaim *resourceapi.ResourceClaim) {
	n.update.Lock()
	defer n.update.Unlock()
	n.deleteClaim(oldClaim)
	n.addClaim(newClaim)
}

func (n *NodeDevices) increaseNodeUsage(nodeName string, result *AllocationResult) {
	n.mu.RLock()
	nodeInfo := n.Nodes[nodeName]
	n.mu.RUnlock()

	if nodeInfo == nil {
		klog.Warningf("Node %s not found when updating device usage", nodeName)
		return
	}

	nodeInfo.mu.Lock()
	defer nodeInfo.mu.Unlock()

	for _, device := range nodeInfo.Devices {
		if device.Allocated(result) {
			if result.WholeDevice {
				result.Cores = device.CoresTotal
				result.Memory = device.MemoryTotal
			}
			device.CoresUsed += result.Cores
			device.MemoryUsed += result.Memory
			klog.V(5).Infof("Updated device %s (%s) on node %s: CoresUsed=%d, MemoryUsed=%d",
				device.Name, device.UUID, nodeName, device.CoresUsed, device.MemoryUsed)
			break
		}
	}
}

func (n *NodeDevices) decreaseNodeUsage(nodeName string, result *AllocationResult) {
	n.mu.RLock()
	nodeInfo := n.Nodes[nodeName]
	n.mu.RUnlock()

	if nodeInfo == nil {
		klog.Warningf("Node %s not found when decreasing device usage", nodeName)
		return
	}

	nodeInfo.mu.Lock()
	defer nodeInfo.mu.Unlock()

	for _, device := range nodeInfo.Devices {
		if device.Allocated(result) {
			cores := result.Cores
			memory := result.Memory
			if result.WholeDevice && cores == 0 && memory == 0 {
				cores = device.CoresTotal
				memory = device.MemoryTotal
			}
			device.CoresUsed -= cores
			device.MemoryUsed -= memory
			if device.CoresUsed < 0 {
				klog.Warningf("CoresUsed is less than 0 for device %s (%s) on node %s", device.Name, device.UUID, nodeName)
				device.CoresUsed = 0
			}
			if device.MemoryUsed < 0 {
				klog.Warningf("MemoryUsed is less than 0 for device %s (%s) on node %s", device.Name, device.UUID, nodeName)
				device.MemoryUsed = 0
			}
			klog.V(5).Infof("Released device %s (%s) on node %s: CoresUsed=%d, MemoryUsed=%d",
				device.Name, device.UUID, nodeName, device.CoresUsed, device.MemoryUsed)
			break
		}
	}
}

func getNodeNameFromNodeSelector(nodeSelector *v1.NodeSelector) (string, error) {
	if nodeSelector != nil && nodeSelector.NodeSelectorTerms != nil {
		for _, match := range nodeSelector.NodeSelectorTerms {
			for _, matchField := range match.MatchFields {
				if matchField.Key == "metadata.name" && matchField.Operator == v1.NodeSelectorOpIn {
					if len(matchField.Values) == 0 {
						return "", fmt.Errorf("node selector value is empty")
					}
					return matchField.Values[0], nil
				}
			}
		}
	}
	return "", fmt.Errorf("node selector does not contain metadata.name")
}

// consumedCores returns the "cores" a result consumed, or its "computeUnits"
// for drivers that publish CUs instead (AMD).
func consumedCores(consumed map[resourceapi.QualifiedName]resource.Quantity) resource.Quantity {
	if q, ok := consumed[constants.DeviceCapacityCores]; ok {
		return q
	}
	return consumed[constants.DeviceCapacityComputeUnits]
}

// Allocated reports whether result was allocated from this device.
// Device names are unique only within a driver's pool.
func (d *NodeDevice) Allocated(result *AllocationResult) bool {
	return d.Name == result.DeviceName && d.Pool == result.Pool && (result.Driver == "" || d.Driver == result.Driver)
}

// CoreRatio returns cores as a fraction of the whole device.
func (d *NodeDevice) CoreRatio(cores int64) float64 {
	if d.CoreScale <= 0 {
		return float64(cores) / 100
	}
	return float64(cores) / float64(d.CoreScale)
}
