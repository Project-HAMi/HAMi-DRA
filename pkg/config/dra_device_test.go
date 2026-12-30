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

package config

import (
	"k8s.io/apimachinery/pkg/api/resource"
	"math"
	"testing"

	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDRADeviceHygonDefaults(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorHygon})
	assert.NoError(t, err)
	cfg := cfgs[0]
	assert.Equal(t, "hygon.com/hcunum", cfg.ResourceCountName)
	assert.Equal(t, "dra.hygon.com", cfg.EffectiveDeviceClassName())
	assert.Equal(t, "hcu", cfg.RequestName)
}

func TestConvertCoresWithReferenceComputeUnits(t *testing.T) {
	cfgs, err := (&Config{
		Hygon: HygonConfig{ReferenceComputeUnits: 120},
	}).DRADevices([]string{VendorHygon})
	assert.NoError(t, err)
	cfg := cfgs[0]

	converted, err := cfg.ConvertCores(*resource.NewQuantity(60, resource.DecimalSI))
	assert.NoError(t, err)
	assert.Equal(t, int64(72), converted.Value())

	rounded, err := cfg.ConvertCores(*resource.NewQuantity(1, resource.DecimalSI))
	assert.NoError(t, err)
	assert.Equal(t, int64(2), rounded.Value())
}

func TestConvertCoresHygonRequiresReferenceComputeUnits(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorHygon})
	assert.NoError(t, err)
	cfg := cfgs[0]

	_, err = cfg.ConvertCores(*resource.NewQuantity(50, resource.DecimalSI))
	assert.Error(t, err)
}

func TestConvertMemoryMiB(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorHygon})
	assert.NoError(t, err)
	cfg := cfgs[0]

	converted, err := cfg.ConvertMemory(*resource.NewQuantity(2000, resource.DecimalSI))
	assert.NoError(t, err)
	assert.Equal(t, int64(2000*1024*1024), converted.Value())
}

func TestConvertMemoryRejectsOverflow(t *testing.T) {
	cfg := &DRADeviceConfig{}
	_, err := cfg.ConvertMemory(*resource.NewQuantity(math.MaxInt64/(1024*1024)+1, resource.DecimalSI))
	assert.Error(t, err)
	_, err = cfg.ConvertMemory(*resource.NewQuantity(-1, resource.DecimalSI))
	assert.Error(t, err)
}

func TestNvidiaKeepsMemoryPercentageName(t *testing.T) {
	cfg := draDeviceFromNvidia(&NvidiaConfig{ResourceMemoryPercentageName: "nvidia.com/gpumem-percentage"})
	assert.Equal(t, "nvidia.com/gpumem-percentage", cfg.ResourceMemoryPercentageName)
}

func TestDRADeviceEnflameDefaults(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorEnflame})
	require.NoError(t, err)
	require.Len(t, cfgs, 1)
	cfg := cfgs[0]
	assert.Equal(t, VendorEnflame, cfg.Vendor)
	assert.Equal(t, "enflame.com/gcu", cfg.ResourceCountName)
	assert.Equal(t, "enflame.com/gcu-memory", cfg.ResourceMemoryName)
	assert.Equal(t, "enflame.com/gcu-core", cfg.ResourceCoreName)
	assert.Equal(t, constants.EnflameDraDriver, cfg.EffectiveDeviceClassName())
	assert.Equal(t, constants.EnflameDraDriver, cfg.EffectiveDraDriverName())
	assert.Equal(t, "gcu", cfg.RequestName)
	assert.Equal(t, constants.EnflameDeviceType, cfg.DeviceType)
	assert.Equal(t, constants.EnflameUseUUIDAnnotation, cfg.UseUUIDAnnotation)
	assert.Equal(t, "enflame", cfg.ClaimNameSuffix())
	assert.Equal(t,
		`device.driver == "gcu.enflame.com" && device.attributes["gcu.enflame.com"].type == "gcu"`,
		cfg.TypeSelectorExpression(),
	)
}

func TestDRADeviceAscendDefaults(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorAscend})
	assert.NoError(t, err)
	assert.Len(t, cfgs, 7)

	words := make([]string, 0, len(cfgs))
	var cfg310P *DRADeviceConfig
	for _, cfg := range cfgs {
		words = append(words, cfg.CommonWord)
		if cfg.CommonWord == "Ascend310P" {
			cfg310P = cfg
		}
	}
	assert.Equal(t, []string{
		"Ascend910A", "Ascend910B2", "Ascend910B3", "Ascend910B4-1",
		"Ascend910B4", "Ascend310P", "Ascend910C",
	}, words)

	require.NotNil(t, cfg310P)
	assert.Equal(t, "huawei.com/Ascend310P", cfg310P.ResourceCountName)
	assert.Equal(t, "huawei.com/Ascend310P-memory", cfg310P.ResourceMemoryName)
	assert.Equal(t, "huawei.com/Ascend310P-core", cfg310P.ResourceCoreName)
	assert.Equal(t, "hami.io/use-Ascend310P-uuid", cfg310P.UseUUIDAnnotation)
	assert.Equal(t, constants.AscendDeviceClassName, cfg310P.EffectiveDeviceClassName())
	assert.Equal(t, constants.AscendDraDriver, cfg310P.EffectiveDraDriverName())
	assert.Equal(t, constants.AscendRequestName, cfg310P.RequestName)
	assert.Equal(t, constants.AscendHAMivNPUCoreDeviceType, cfg310P.DeviceType)
	assert.Equal(t,
		`device.driver == "ascend.project-hami.io" && device.attributes["ascend.project-hami.io"].type == "HAMivNPUCore"`,
		cfg310P.TypeSelectorExpression(),
	)

	req := cfg310P.NewPrimaryDeviceRequest()
	assert.Equal(t, "npu", req.Name)
	require.NotNil(t, req.Exactly)
	assert.Nil(t, req.FirstAvailable)
	assert.Equal(t, constants.AscendDeviceClassName, req.Exactly.DeviceClassName)
}

func TestDRADeviceAscendLegacySingleChip(t *testing.T) {
	cfgs, err := (&Config{Ascend: AscendConfig{
		ResourceCountName:  "huawei.com/Ascend910B3",
		ResourceMemoryName: "huawei.com/Ascend910B3-memory",
		ResourceCoreName:   "huawei.com/Ascend910B3-core",
	}}).DRADevices([]string{VendorAscend})
	assert.NoError(t, err)
	cfg := cfgs[0]
	assert.Equal(t, "Ascend910B3", cfg.CommonWord)
	assert.Equal(t, "huawei.com/Ascend910B3", cfg.ResourceCountName)
	assert.Equal(t, "hami.io/use-Ascend910B3-uuid", cfg.UseUUIDAnnotation)
}

func TestDRADeviceAscendEmptyResourceNameIndexes(t *testing.T) {
	_, err := (&Config{Ascend: AscendConfig{
		Devices: []AscendVNPUConfig{
			{CommonWord: "bad-key"},
			{CommonWord: "also-bad"},
		},
	}}).DRADevices([]string{VendorAscend})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty resourceName at indexes [0 1]")
}

func TestDRADevicesMultipleVendors(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorNvidia, VendorHygon, VendorEnflame, VendorAscend})
	require.NoError(t, err)
	require.Len(t, cfgs, 10)
	assert.Equal(t, VendorNvidia, cfgs[0].Vendor)
	assert.Equal(t, VendorHygon, cfgs[1].Vendor)
	assert.Equal(t, VendorEnflame, cfgs[2].Vendor)
	assert.Equal(t, VendorAscend, cfgs[3].Vendor)
	assert.Equal(t, "nvidia", cfgs[0].ClaimNameSuffix())
	assert.Equal(t, "hygon", cfgs[1].ClaimNameSuffix())
	assert.Equal(t, "enflame", cfgs[2].ClaimNameSuffix())
	assert.Equal(t, "ascend910a", cfgs[3].ClaimNameSuffix())
}

func TestDRADevicesValidation(t *testing.T) {
	tests := []struct {
		name    string
		config  Config
		vendors []string
		message string
	}{
		{name: "empty", message: "at least one device vendor"},
		{name: "legacy", config: Config{LegacyVendor: VendorHygon}, vendors: []string{VendorNvidia}, message: "vendor was removed"},
		{name: "duplicate", vendors: []string{VendorNvidia, VendorNvidia}, message: "duplicate device vendor"},
		{name: "unknown", vendors: []string{"unknown"}, message: "unsupported device vendor"},
		{
			name:    "resource collision",
			config:  Config{Hygon: HygonConfig{ResourceCountName: "nvidia.com/gpu"}},
			vendors: []string{VendorNvidia, VendorHygon},
			message: "configured by both",
		},
		{
			name:    "priority collision",
			config:  Config{Nvidia: NvidiaConfig{ResourcePriority: "nvidia.com/gpu"}},
			vendors: []string{VendorNvidia},
			message: "configured by both",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.config.DRADevices(tt.vendors)
			require.ErrorContains(t, err, tt.message)
		})
	}
}

func TestDRADeviceAMDDefaults(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorAMD})
	assert.NoError(t, err)
	cfg := cfgs[0]
	assert.Equal(t, "amd.com/gpu", cfg.ResourceCountName)
	assert.Equal(t, "amd.com/gpumem", cfg.ResourceMemoryName)
	assert.Equal(t, "amd.com/gpucores", cfg.ResourceCoreName)
	assert.Equal(t, "gpu.amd.com", cfg.EffectiveDeviceClassName())
	assert.Equal(t, "gpu.amd.com", cfg.EffectiveDraDriverName())
	assert.Equal(t, "gpu", cfg.RequestName)
	// the AMD driver names its compute capacity computeUnits, not cores
	assert.Equal(t, "computeUnits", cfg.EffectiveCoreCapacityName())
	assert.Equal(t, "amd", cfg.ClaimNameSuffix())
	assert.Equal(t, `device.driver == "gpu.amd.com" && device.attributes["gpu.amd.com"].type == "amdgpu"`, cfg.TypeSelectorExpression())
	assert.Equal(t, "amd.com/use-gpu-uuid", cfg.UseUUIDAnnotation)
	assert.Equal(t, "amd.com/nouse-gputype", cfg.NoUseTypeAnnotation)
}

func TestConvertCoresAMD(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorAMD})
	assert.NoError(t, err)
	_, err = cfgs[0].ConvertCores(*resource.NewQuantity(25, resource.DecimalSI))
	assert.ErrorContains(t, err, "amd.com/gpucores")

	cfgs, err = (&Config{Amd: AmdConfig{ReferenceComputeUnits: 304}}).DRADevices([]string{VendorAMD})
	assert.NoError(t, err)
	converted, err := cfgs[0].ConvertCores(*resource.NewQuantity(25, resource.DecimalSI))
	assert.NoError(t, err)
	assert.Equal(t, int64(76), converted.Value()) // 25% of an MI300X's 304 CUs
	rounded, err := cfgs[0].ConvertCores(*resource.NewQuantity(1, resource.DecimalSI))
	assert.NoError(t, err)
	assert.Equal(t, int64(4), rounded.Value()) // rounds up
}

func TestDRADeviceAMDWithOtherVendors(t *testing.T) {
	cfgs, err := (&Config{}).DRADevices([]string{VendorNvidia, VendorAMD, VendorHygon})
	assert.NoError(t, err)
	assert.Equal(t, VendorAMD, cfgs[1].Vendor)
	_, err = (&Config{Amd: AmdConfig{ResourceCountName: "nvidia.com/gpu"}}).DRADevices([]string{VendorNvidia, VendorAMD})
	assert.ErrorContains(t, err, "configured by both")
}

func TestConvertCoresAcceptsWholeNumberForms(t *testing.T) {
	cfg := &DRADeviceConfig{ResourceCoreName: "nvidia.com/gpucores"}
	for _, cores := range []string{"0", "1000m", "1.0", "100"} {
		_, err := cfg.ConvertCores(resource.MustParse(cores))
		assert.NoError(t, err, cores)
	}
	for _, cores := range []string{"101", "500m", "-1", "99.9999999", "1e18", "2Ei"} {
		_, err := cfg.ConvertCores(resource.MustParse(cores))
		assert.Error(t, err, cores)
	}
}
