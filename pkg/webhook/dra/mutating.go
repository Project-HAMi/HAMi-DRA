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
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	draCEL "k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/Project-HAMi/HAMi-DRA/pkg/config"
	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
)

// MutatingAdmission mutates API request if necessary.
type MutatingAdmission struct {
	Decoder admission.Decoder
	Client  client.Client
	// Reader reads a same-named claim or template directly from the API server
	// to check whether it can be reused, without a cluster-wide informer.
	Reader        client.Reader
	DeviceConfig  *config.DRADeviceConfig
	DeviceConfigs []*config.DRADeviceConfig
	// ResourceClaimTemplate makes every converted Pod reference a ResourceClaimTemplate.
	// Kubernetes then generates the ResourceClaim for that Pod.
	ResourceClaimTemplate bool
}

// Check if our MutatingAdmission implements necessary interface
var _ admission.Handler = &MutatingAdmission{}

// Handle yields a response to an AdmissionRequest.
func (a *MutatingAdmission) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.DryRun != nil && *req.DryRun {
		// Send the claim writes as dry run too, so a dry run changes nothing.
		dry := *a
		dry.Client = client.NewDryRunClient(a.Client)
		a = &dry
	}
	pod := &corev1.Pod{}
	err := a.Decoder.Decode(req, pod)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	klog.V(5).Infof("Mutating Pod(%s/%s) for request: %s", req.Namespace, pod.Name, req.Operation)
	if req.Operation == admissionv1.Update {
		return a.handleUpdate(req, pod)
	}
	needPatch := false
	createdList := []string{}
	asTemplate := a.ResourceClaimTemplate
	warnings := ExtendedResourceWarnings(ctx, a.Client, a.configs(), append(slices.Clone(pod.Spec.Containers), pod.Spec.InitContainers...))
	for _, w := range warnings {
		klog.Warningf("Pod(%s/%s): %s", req.Namespace, pod.Name, w)
	}

	convertedInit, err := a.convertContainers(ctx, pod, pod.Spec.InitContainers, &createdList, asTemplate)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	convertedApp, err := a.convertContainers(ctx, pod, pod.Spec.Containers, &createdList, asTemplate)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	needPatch = convertedInit || convertedApp

	klog.V(5).InfoS("Pod after patching", "pod", pod)
	if !needPatch {
		klog.V(5).Infof("No need to patch Pod(%s/%s) for request: %s", req.Namespace, pod.Name, req.Operation)
		return admission.Allowed("")
	}

	if pod.Labels == nil {
		pod.Labels = make(map[string]string)
	}
	pod.Labels[constants.DraLabel] = "true"
	marshaledBytes, err := json.Marshal(pod)
	if err != nil {
		a.deleteResourceClaims(ctx, pod.Namespace, createdList, asTemplate)
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, marshaledBytes).WithWarnings(warnings...)
}

// convertContainers converts the extended resources of every container in
// containers, appending a claim reference to each converted container and to
// the pod. containers must be one of the pod's own slices (Containers or
// InitContainers) so the mutations land in the pod that gets marshaled.
func (a *MutatingAdmission) convertContainers(ctx context.Context, pod *corev1.Pod, containers []corev1.Container, createdClaims *[]string, asTemplate bool) (bool, error) {
	needPatch := false
	for i := range containers {
		container := &containers[i]
		rcNames, err := a.handleContainer(ctx, container, pod, createdClaims, asTemplate)
		if err != nil {
			return needPatch, err
		}
		for _, rcName := range rcNames {
			needPatch = true
			container.Resources.Claims = append(container.Resources.Claims, corev1.ResourceClaim{Name: rcName})
			podClaim := corev1.PodResourceClaim{Name: rcName}
			if asTemplate {
				podClaim.ResourceClaimTemplateName = &rcName
			} else {
				podClaim.ResourceClaimName = &rcName
			}
			pod.Spec.ResourceClaims = append(pod.Spec.ResourceClaims, podClaim)
		}
	}
	return needPatch, nil
}

// handleUpdate strips the converted resources again when a pod that already
// got its claims is re-applied, since pod resources can't change after create.
// For the same reason a resource the stored pod still has, such as a priority
// from before it was converted, is kept.
func (a *MutatingAdmission) handleUpdate(req admission.Request, pod *corev1.Pod) admission.Response {
	stored := &corev1.Pod{}
	if len(req.OldObject.Raw) > 0 {
		if err := json.Unmarshal(req.OldObject.Raw, stored); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}
	stripped := stripConverted(pod.Spec.Containers, stored.Spec.Containers, a.configs())
	stripped = stripConverted(pod.Spec.InitContainers, stored.Spec.InitContainers, a.configs()) || stripped
	if !stripped {
		return admission.Allowed("")
	}
	marshaledBytes, err := json.Marshal(pod)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return admission.PatchResponseFromRaw(req.Object.Raw, marshaledBytes)
}

// stripConverted removes the resources this webhook converts to claims from
// containers that already hold claims, unless the stored container has them too,
// and reports whether any were found.
func stripConverted(containers, stored []corev1.Container, cfgs []*config.DRADeviceConfig) bool {
	found := false
	for i := range containers {
		res := &containers[i].Resources
		if len(res.Claims) == 0 {
			continue
		}
		for _, cfg := range cfgs {
			for _, name := range []string{cfg.ResourceCountName, cfg.ResourceCoreName, cfg.ResourceMemoryName, cfg.ResourceMemoryPercentageName, cfg.ResourcePriorityName} {
				if name == "" {
					continue
				}
				if i < len(stored) {
					if _, ok := stored[i].Resources.Limits[corev1.ResourceName(name)]; ok {
						continue
					}
				}
				_, inLimits := res.Limits[corev1.ResourceName(name)]
				_, inRequests := res.Requests[corev1.ResourceName(name)]
				if inLimits || inRequests {
					delete(res.Limits, corev1.ResourceName(name))
					delete(res.Requests, corev1.ResourceName(name))
					found = true
				}
			}
		}
	}
	return found
}

// newClaimObject wraps spec in a ResourceClaim, or in a ResourceClaimTemplate when asTemplate is set.
// Both carry the DRA label so that Pod deletion only removes claims and templates this webhook created.
func newClaimObject(name, namespace string, spec resourceapi.ResourceClaimSpec, asTemplate bool) client.Object {
	meta := metav1.ObjectMeta{
		Name:      name,
		Namespace: namespace,
		Labels:    map[string]string{constants.DraLabel: "true"},
	}
	if asTemplate {
		return &resourceapi.ResourceClaimTemplate{
			ObjectMeta: meta,
			Spec:       resourceapi.ResourceClaimTemplateSpec{Spec: spec},
		}
	}
	return &resourceapi.ResourceClaim{ObjectMeta: meta, Spec: spec}
}

// createClaimObject creates obj and reports whether it was newly created.
// The pod has no UID yet to own it, so when the pod is rejected after this
// webhook (quota, another webhook) the object stays behind under the name the
// pod gets again on retry. Such a leftover is reused: not being deleted, not
// reserved by a pod, and with the same spec. v0.2.3 left its claims unlabelled.
func (a *MutatingAdmission) createClaimObject(ctx context.Context, obj client.Object) (bool, error) {
	err := a.Client.Create(ctx, obj)
	if err == nil {
		return true, nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return false, err
	}
	reader := a.Reader
	if reader == nil {
		reader = a.Client
	}
	key := client.ObjectKeyFromObject(obj)
	switch want := obj.(type) {
	case *resourceapi.ResourceClaim:
		existing := &resourceapi.ResourceClaim{}
		if getErr := reader.Get(ctx, key, existing); getErr == nil && existing.DeletionTimestamp == nil &&
			(existing.Labels[constants.DraLabel] == "true" || existing.Labels[constants.DraLabel] == "") &&
			len(existing.Status.ReservedFor) == 0 && equality.Semantic.DeepEqual(existing.Spec, want.Spec) {
			klog.V(4).Infof("Reusing ResourceClaim %s left by an earlier admission", key)
			return false, nil
		}
	case *resourceapi.ResourceClaimTemplate:
		existing := &resourceapi.ResourceClaimTemplate{}
		if getErr := reader.Get(ctx, key, existing); getErr == nil && existing.DeletionTimestamp == nil &&
			existing.Labels[constants.DraLabel] == "true" && equality.Semantic.DeepEqual(existing.Spec.Spec, want.Spec.Spec) {
			klog.V(4).Infof("Reusing ResourceClaimTemplate %s left by an earlier admission", key)
			return false, nil
		}
	}
	return false, fmt.Errorf("%w; it is in use or asks for other devices, delete it to admit the pod", err)
}

func claimKind(asTemplate bool) string {
	if asTemplate {
		return "ResourceClaimTemplate"
	}
	return "ResourceClaim"
}

func (a *MutatingAdmission) deleteResourceClaims(ctx context.Context, namespace string, rcNames []string, asTemplate bool) {
	for _, rcName := range rcNames {
		obj := newClaimObject(rcName, namespace, resourceapi.ResourceClaimSpec{}, asTemplate)
		if deletionErr := a.Client.Delete(ctx, obj); deletionErr != nil {
			klog.V(5).Infof("Failed to delete %s(%s/%s) after an error occurs", claimKind(asTemplate), namespace, rcName)
		}
	}
}

func (a *MutatingAdmission) configs() []*config.DRADeviceConfig {
	return activeDeviceConfigs(a.DeviceConfig, a.DeviceConfigs)
}

func activeDeviceConfigs(single *config.DRADeviceConfig, multi []*config.DRADeviceConfig) []*config.DRADeviceConfig {
	if len(multi) > 0 {
		return multi
	}
	if single != nil {
		return []*config.DRADeviceConfig{single}
	}
	return nil
}

func (a *MutatingAdmission) handleContainer(ctx context.Context, container *corev1.Container, pod *corev1.Pod, createdClaims *[]string, asTemplate bool) ([]string, error) {
	var rcNames []string
	cleanup := func() {
		a.deleteResourceClaims(ctx, pod.Namespace, *createdClaims, asTemplate)
	}

	for _, cfg := range a.configs() {
		countResourceName := corev1.ResourceName(cfg.ResourceCountName)
		countQty, ok := cfg.Count(container.Resources.Limits)
		// As with the device plugin, a zero count asks for no device. A claim
		// with count 0 would be defaulted to one whole device.
		if !ok || countQty.Sign() <= 0 {
			continue
		}
		if countQty.MilliValue()%1000 != 0 {
			// The API server rejects a fractional extended resource, but only
			// after it is stripped here, so a claim would round it up.
			cleanup()
			return nil, fmt.Errorf("%s must be a whole number, got %s", countResourceName, countQty.String())
		}

		rcName := resourceClaimName(pod, container.Name, cfg)
		resourceclaim := a.buildResourceClaim(rcName, pod.Namespace, cfg)
		resourceclaim.Spec.Devices.Requests[0].Exactly.Count = countQty.Value()

		a.removeResource(container, countResourceName)
		if err := ApplyTaskPriority(container, cfg); err != nil {
			cleanup()
			return nil, err
		}

		if coreQty, ok := container.Resources.Limits[corev1.ResourceName(cfg.ResourceCoreName)]; ok {
			coreCfg, err := a.withReferenceComputeUnits(ctx, cfg)
			if err != nil {
				cleanup()
				return nil, err
			}
			converted, err := coreCfg.ConvertCores(coreQty)
			if err != nil {
				cleanup()
				return nil, err
			}
			resourceclaim.Spec.Devices.Requests[0].Exactly.Capacity.Requests[resourceapi.QualifiedName(cfg.EffectiveCoreCapacityName())] = converted
			a.removeResource(container, corev1.ResourceName(cfg.ResourceCoreName))
		}
		memQty, hasMem := container.Resources.Limits[corev1.ResourceName(cfg.ResourceMemoryName)]
		// As in HAMi, a memory request of 0 sets no limit. A 0-byte claim would
		// be rounded up to the driver's smallest slice, not the whole device.
		hasMem = hasMem && !memQty.IsZero()
		if hasMem {
			memory, err := cfg.ConvertMemory(memQty)
			if err != nil {
				cleanup()
				return nil, err
			}
			resourceclaim.Spec.Devices.Requests[0].Exactly.Capacity.Requests["memory"] = memory
		}
		a.removeResource(container, corev1.ResourceName(cfg.ResourceMemoryName))
		var pctQty *resource.Quantity
		if pctName := corev1.ResourceName(cfg.ResourceMemoryPercentageName); pctName != "" {
			if q, ok := container.Resources.Limits[pctName]; ok {
				a.removeResource(container, pctName)
				// As in HAMi, an absolute memory request wins over a percentage,
				// and a percentage of 0 sets no limit either.
				if !hasMem && !q.IsZero() {
					pctQty = &q
				}
			}
		}

		if err := a.completeClaim(ctx, resourceclaim, pod, cfg, pctQty); err != nil {
			cleanup()
			return nil, err
		}

		obj := newClaimObject(rcName, pod.Namespace, resourceclaim.Spec, asTemplate)
		created, err := a.createClaimObject(ctx, obj)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("failed to create %s %s/%s: %w", claimKind(asTemplate), pod.Namespace, rcName, err)
		}
		if created {
			*createdClaims = append(*createdClaims, rcName)
		}
		klog.V(4).Infof("Successfully created %s %s/%s", claimKind(asTemplate), pod.Namespace, rcName)
		rcNames = append(rcNames, rcName)
	}
	return rcNames, nil
}

// taskPriorityEnv is read by HAMi-core: 0 is high priority, 1 is low.
const taskPriorityEnv = "CUDA_TASK_PRIORITY"

// ApplyTaskPriority turns the priority resource into HAMi-core's
// CUDA_TASK_PRIORITY, as HAMi does, for a container that gets a device. No
// node advertises the resource in DRA mode, so it is removed. A value the
// user already set in the env wins, so reapplying the pod spec is stable.
func ApplyTaskPriority(container *corev1.Container, cfg *config.DRADeviceConfig) error {
	name := corev1.ResourceName(cfg.ResourcePriorityName)
	if name == "" {
		return nil
	}
	q, ok := container.Resources.Limits[name]
	// MilliValue rounds 0.9999 up to 1000, AsScale reports the lost fraction.
	// HAMi-core reads the value as an int, a larger one would overflow.
	if _, whole := q.AsScale(0); ok && (q.Sign() < 0 || !whole || q.CmpInt64(math.MaxInt32) > 0) {
		return fmt.Errorf("%s must be a whole number from 0 to %d, got %s", name, math.MaxInt32, q.String())
	}
	delete(container.Resources.Limits, name)
	delete(container.Resources.Requests, name)
	if !ok {
		return nil
	}
	for _, env := range container.Env {
		if env.Name == taskPriorityEnv {
			return nil
		}
	}
	container.Env = append(container.Env, corev1.EnvVar{Name: taskPriorityEnv, Value: fmt.Sprint(q.Value())})
	return nil
}

// dns1123LabelMaxLength is the Kubernetes DNS-1123 label limit, which applies
// to PodResourceClaim.Name (and remains valid for ResourceClaim object names).
const dns1123LabelMaxLength = 63

// ClaimName builds a DNS-1123 label from parts (such as namespace, pod, and
// container) plus an optional vendor suffix. It appends an 8-hex-character
// hash of the parts joined by "/" so different splits like ("x-y", "z") and
// ("x", "y-z") do not collide, and replaces dots with dashes so dotted
// DNS-1123 subdomain names like "train.v1" stay valid labels.
func ClaimName(suffix string, parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "/")))
	tail := fmt.Sprintf("-%x", h[:4])
	if suffix != "" {
		tail = fmt.Sprintf("%s-%s", tail, strings.ReplaceAll(suffix, ".", "-"))
	}
	base := strings.ReplaceAll(strings.Join(parts, "-"), ".", "-")
	if len(base)+len(tail) <= dns1123LabelMaxLength {
		return base + tail
	}
	maxBase := dns1123LabelMaxLength - len(tail)
	if maxBase <= 0 {
		return truncateDNS1123Label(base + tail)
	}
	prefix := strings.TrimRight(base[:maxBase], "-")
	if prefix == "" {
		return strings.TrimLeft(tail, "-")
	}
	return prefix + tail
}

// LegacyClaimName matches the pre-hash name format used before ClaimName was
// introduced so pre-upgrade Pods and Volcano Jobs keep working on upgrade.
func LegacyClaimName(suffix string, parts ...string) string {
	name := strings.Join(parts, "-")
	if suffix != "" {
		name = fmt.Sprintf("%s-%s", name, suffix)
	}
	return truncateDNS1123Label(name)
}

func resourceClaimName(pod *corev1.Pod, containerName string, cfg *config.DRADeviceConfig) string {
	owner := pod.Name
	if owner == "" {
		owner = rand.String(5)
	}
	suffix := ""
	if cfg != nil {
		suffix = cfg.ClaimNameSuffix()
	}
	return ClaimName(suffix, pod.Namespace, owner, containerName)
}

// legacyResourceClaimName matches the pre-hash name format used before this
// change so ValidatingAdmission still cleans up unlabelled pre-upgrade claims.
func legacyResourceClaimName(pod *corev1.Pod, containerName string, cfg *config.DRADeviceConfig) string {
	suffix := ""
	if cfg != nil {
		suffix = cfg.ClaimNameSuffix()
	}
	return LegacyClaimName(suffix, pod.Namespace, pod.Name, containerName)
}

func truncateDNS1123Label(name string) string {
	if len(name) <= dns1123LabelMaxLength {
		return name
	}
	h := sha256.Sum256([]byte(name))
	suffix := fmt.Sprintf("-%x", h[:4])
	prefixLen := dns1123LabelMaxLength - len(suffix)
	prefix := strings.TrimRight(name[:prefixLen], "-")
	if prefix == "" {
		return strings.TrimLeft(suffix, "-")
	}
	return prefix + suffix
}

// buildResourceClaim creates a ResourceClaim with default selectors.
func (a *MutatingAdmission) buildResourceClaim(name, namespace string, cfg *config.DRADeviceConfig) *resourceapi.ResourceClaim {
	if cfg == nil {
		cfg = a.DeviceConfig
	}
	return &resourceapi.ResourceClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    map[string]string{constants.DraLabel: "true"},
		},
		Spec: resourceapi.ResourceClaimSpec{
			Devices: resourceapi.DeviceClaim{
				Requests: []resourceapi.DeviceRequest{
					cfg.NewPrimaryDeviceRequest(),
				},
			},
		},
	}
}

// removeResource removes a resource from both Requests and Limits
func (a *MutatingAdmission) removeResource(container *corev1.Container, resourceName corev1.ResourceName) {
	if container.Resources.Requests != nil {
		delete(container.Resources.Requests, resourceName)
	}
	if container.Resources.Limits != nil {
		delete(container.Resources.Limits, resourceName)
	}
}

// celStringList converts a comma-separated annotation value into CEL string
// literals, trimming whitespace and dropping empty elements.
func celStringList(raw string) []string {
	var literals []string
	for _, v := range strings.Split(raw, ",") {
		if v = strings.TrimSpace(v); v != "" {
			literals = append(literals, strconv.Quote(v))
		}
	}
	return literals
}

// addAnnotationSelectors adds device selectors based on pod annotations.
// It fails closed: an annotation that yields no usable value is an error,
// so an allow-list that resolved to empty cannot silently match any device.
func (a *MutatingAdmission) addAnnotationSelectors(resourceclaim *resourceapi.ResourceClaim, pod *corev1.Pod, cfg *config.DRADeviceConfig) error {
	exactly := resourceclaim.Spec.Devices.Requests[0].Exactly
	if cfg == nil {
		cfg = a.DeviceConfig
	}
	draDriverName := cfg.EffectiveDraDriverName()

	if pod == nil || pod.Annotations == nil {
		return nil
	}

	for _, sel := range []struct {
		annotation string
		field      string
		negate     bool
	}{
		{cfg.UseUUIDAnnotation, "uuid", false},
		{cfg.NoUseUUIDAnnotation, "uuid", true},
		{cfg.UseTypeAnnotation, "productName", false},
		{cfg.NoUseTypeAnnotation, "productName", true},
	} {
		raw, ok := pod.Annotations[sel.annotation]
		if !ok {
			continue
		}
		literals := celStringList(raw)
		if len(literals) == 0 {
			return fmt.Errorf("annotation %s has no usable value: %q", sel.annotation, raw)
		}
		attr := fmt.Sprintf(`device.attributes[%q].%s`, draDriverName, sel.field)
		match := fmt.Sprintf(`%s in [%s]`, attr, strings.Join(literals, ","))
		substring := sel.field == "productName" && cfg.TypeSubstringMatch
		if substring {
			var parts []string
			for _, v := range strings.Split(raw, ",") {
				if v = strings.TrimSpace(v); v != "" {
					parts = append(parts, strconv.Quote(typeNamePart(cfg, v)))
				}
			}
			name := attr + ".lowerAscii()"
			if cfg.Vendor == config.VendorNvidia {
				// HAMi and the monitor show "Tesla V100" as "NVIDIA-Tesla V100".
				name = `("nvidia-" + ` + name + `)`
			}
			match = fmt.Sprintf(`[%s].exists(t, %s.contains(t))`, strings.Join(parts, ","), name)
		}
		expr := match
		switch {
		case sel.negate:
			// A device without the attribute is not on the exclusion list; looking
			// it up anyway is a CEL runtime error that blocks the allocation.
			expr = "!has(" + attr + ") || !(" + match + ")"
		case substring:
			expr = "has(" + attr + ") && " + match
		}
		exactly.Selectors = append(exactly.Selectors, resourceapi.DeviceSelector{
			CEL: &resourceapi.CELDeviceSelector{Expression: expr},
		})
	}
	return nil
}

// typeNamePart lower-cases a type annotation to match it against the
// lower-cased productName. The AMD driver publishes the name with "_" for
// spaces and without parentheses, so for AMD "Radeon RX 9060" becomes
// "radeon_rx_9060" and finds "AMD_Radeon_RX_9060_XT".
func typeNamePart(cfg *config.DRADeviceConfig, raw string) string {
	raw = strings.ToLower(raw)
	if cfg.Vendor != config.VendorAMD {
		return raw
	}
	return strings.NewReplacer(" ", "_", "(", "", ")", "").Replace(raw)
}

// requestMemoryPercentage turns a share of each device's memory into one
// subrequest per memory size the driver publishes, since a claim can only
// request an absolute capacity. The scheduler uses the first subrequest a
// device fits, so each device gets the share of its own memory.
func (a *MutatingAdmission) requestMemoryPercentage(ctx context.Context, claim *resourceapi.ResourceClaim, cfg *config.DRADeviceConfig, pctQty resource.Quantity) error {
	pct := pctQty.Value()
	if pct < 1 || pct > 100 {
		return fmt.Errorf("%s must be between 1 and 100, got %s", cfg.ResourceMemoryPercentageName, pctQty.String())
	}
	sizes, err := a.deviceMemorySizes(ctx, cfg)
	if err != nil {
		return err
	}
	if len(sizes) == 0 {
		return fmt.Errorf("no %s devices are published, so %s cannot be sized", cfg.EffectiveDraDriverName(), cfg.ResourceMemoryPercentageName)
	}
	if len(sizes) > resourceapi.FirstAvailableDeviceRequestMaxSize {
		return fmt.Errorf("%s devices come in %d memory sizes, %s supports at most %d", cfg.EffectiveDraDriverName(), len(sizes), cfg.ResourceMemoryPercentageName, resourceapi.FirstAvailableDeviceRequestMaxSize)
	}

	req := &claim.Spec.Devices.Requests[0]
	exactly := req.Exactly
	for i, size := range sizes {
		// HAMi sizes the share in whole MiB, at least 1.
		mib := max((size>>20)*pct/100, 1)
		requests := maps.Clone(exactly.Capacity.Requests)
		requests["memory"] = *resource.NewQuantity(mib<<20, resource.BinarySI)
		req.FirstAvailable = append(req.FirstAvailable, resourceapi.DeviceSubRequest{
			Name:            fmt.Sprintf("mem-%d", i),
			DeviceClassName: exactly.DeviceClassName,
			Selectors: append(slices.Clone(exactly.Selectors), resourceapi.DeviceSelector{CEL: &resourceapi.CELDeviceSelector{
				Expression: fmt.Sprintf(`device.capacity[%q].memory.compareTo(quantity(%q)) == 0`, cfg.EffectiveDraDriverName(), strconv.FormatInt(size, 10)),
			}}),
			AllocationMode: exactly.AllocationMode,
			Count:          exactly.Count,
			Tolerations:    exactly.Tolerations,
			Capacity:       &resourceapi.CapacityRequirements{Requests: requests},
		})
	}
	req.Exactly = nil
	return nil
}

// deviceMemorySizes returns the distinct memory capacities, in bytes, of the
// devices of cfg's driver and type in the published ResourceSlices.
func (a *MutatingAdmission) deviceMemorySizes(ctx context.Context, cfg *config.DRADeviceConfig) ([]int64, error) {
	return a.deviceCapacities(ctx, cfg, "memory", cfg.ResourceMemoryPercentageName)
}

// withReferenceComputeUnits returns cfg with ReferenceComputeUnits set for a
// core percentage. A configured value wins. Otherwise, for AMD, it is the
// computeUnits of the published GPUs when they all have the same count; GPUs
// of different sizes need the value set, since one percentage then maps to
// several CU counts.
func (a *MutatingAdmission) withReferenceComputeUnits(ctx context.Context, cfg *config.DRADeviceConfig) (*config.DRADeviceConfig, error) {
	if cfg.DeviceType != constants.AmdDeviceType || cfg.ReferenceComputeUnits > 0 {
		return cfg, nil
	}
	sizes, err := a.deviceCapacities(ctx, cfg, "computeUnits", cfg.ResourceCoreName)
	if err != nil {
		return nil, err
	}
	switch len(sizes) {
	case 0:
		// Nothing is published yet; ConvertCores reports the missing setting.
		return cfg, nil
	case 1:
		withRef := *cfg
		withRef.ReferenceComputeUnits = sizes[0]
		return &withRef, nil
	default:
		return nil, fmt.Errorf("%s devices have %d different computeUnits %v, set referenceComputeUnits to convert %s requests", cfg.EffectiveDraDriverName(), len(sizes), sizes, cfg.ResourceCoreName)
	}
}

// deviceCapacities returns the distinct values of the capacity capName of the
// devices of cfg's driver and type in the published ResourceSlices; what names
// the request they size, for the error.
func (a *MutatingAdmission) deviceCapacities(ctx context.Context, cfg *config.DRADeviceConfig, capName, what string) ([]int64, error) {
	seen := map[int64]bool{}
	var sizes []int64
	err := a.eachDevice(ctx, cfg, what, false, func(d resourceapi.Device) {
		if c, ok := d.Capacity[resourceapi.QualifiedName(capName)]; ok && !seen[c.Value.Value()] {
			seen[c.Value.Value()] = true
			sizes = append(sizes, c.Value.Value())
		}
	})
	slices.Sort(sizes)
	return sizes, err
}

// completeClaim adds the annotation selectors, then the 0-core request of
// compute sharing, checked against only the devices the selectors allow, then
// the memory percentage, which copies the request into its alternatives.
func (a *MutatingAdmission) completeClaim(ctx context.Context, claim *resourceapi.ResourceClaim, pod *corev1.Pod, cfg *config.DRADeviceConfig, pctQty *resource.Quantity) error {
	if err := a.addAnnotationSelectors(claim, pod, cfg); err != nil {
		return err
	}
	exactly := claim.Spec.Devices.Requests[0].Exactly
	_, hasMem := exactly.Capacity.Requests["memory"]
	cores := resourceapi.QualifiedName(cfg.EffectiveCoreCapacityName())
	if _, ok := exactly.Capacity.Requests[cores]; !ok && cfg.DefaultCores != nil && (hasMem || pctQty != nil) {
		// Without it the slice takes the driver's default, all cores, and
		// no other slice fits on the device.
		exactly.Capacity.Requests[cores] = *cfg.DefaultCores
	}
	if cfg.ShareCompute(exactly.Capacity.Requests, hasMem || pctQty != nil) {
		if err := a.checkComputeSharing(ctx, cfg, exactly.Selectors); err != nil {
			return err
		}
	}
	if pctQty != nil {
		return a.requestMemoryPercentage(ctx, claim, cfg, *pctQty)
	}
	return nil
}

// checkComputeSharing rejects a 0-core request when a published device that
// selectors can pick accepts no fewer than some cores: the scheduler would
// round the request up and the driver would pin the slice to those few cores.
func (a *MutatingAdmission) checkComputeSharing(ctx context.Context, cfg *config.DRADeviceConfig, selectors []resourceapi.DeviceSelector) error {
	compiler := draCEL.GetCompiler(draCEL.Features{EnableConsumableCapacity: true})
	compiled := make([]draCEL.CompilationResult, 0, len(selectors))
	for _, sel := range selectors {
		if sel.CEL == nil {
			continue
		}
		result := compiler.CompileCELExpression(sel.CEL.Expression, draCEL.Options{})
		if result.Error != nil {
			return fmt.Errorf("compile selector %q: %w", sel.CEL.Expression, result.Error)
		}
		compiled = append(compiled, result)
	}
	selectable := func(d resourceapi.Device) bool {
		dev := draCEL.Device{Driver: cfg.EffectiveDraDriverName(), AllowMultipleAllocations: d.AllowMultipleAllocations, Attributes: d.Attributes, Capacity: d.Capacity}
		for _, result := range compiled {
			// A device the selector fails on is kept: the check fails closed.
			if ok, _, err := result.DeviceMatches(ctx, dev); err == nil && !ok {
				return false
			}
		}
		return true
	}

	name := resourceapi.QualifiedName(cfg.EffectiveCoreCapacityName())
	var minimum *resource.Quantity
	found := false
	err := a.eachDevice(ctx, cfg, "compute sharing", true, func(d resourceapi.Device) {
		if !selectable(d) {
			return
		}
		found = true
		if c, ok := d.Capacity[name]; ok {
			if m := leastAboveZero(c.RequestPolicy); m != nil {
				minimum = m
			}
		}
	})
	if err != nil {
		return err
	}
	// A device published later may round the request up, so nothing is assumed.
	if !found {
		return fmt.Errorf("no %s devices the claim can get are published, so compute sharing cannot be checked", cfg.EffectiveDraDriverName())
	}
	if minimum != nil {
		return fmt.Errorf("%s devices accept no fewer than %s %s, so compute sharing cannot request 0; update the driver or turn compute sharing off", cfg.EffectiveDraDriverName(), minimum.String(), name)
	}
	return nil
}

// leastAboveZero returns the request p rounds 0 up to, or nil if p accepts 0.
func leastAboveZero(p *resourceapi.CapacityRequestPolicy) *resource.Quantity {
	if p == nil {
		return nil
	}
	if r := p.ValidRange; r != nil && r.Min != nil && r.Min.Sign() > 0 {
		return r.Min
	}
	if len(p.ValidValues) == 0 {
		return nil
	}
	least := slices.MinFunc(p.ValidValues, func(x, y resource.Quantity) int { return x.Cmp(y) })
	if least.Sign() > 0 {
		return &least
	}
	return nil
}

// eachDevice calls fn for every device of cfg's driver and type in the
// published ResourceSlices; what names the request they serve, for the error.
// With newestOnly, slices of a pool older than its newest generation are
// skipped, as the scheduler does while a driver replaces them. Sizing keeps
// them: until every slice of a pool is republished, the old ones still hold
// devices the new generation does not show yet.
func (a *MutatingAdmission) eachDevice(ctx context.Context, cfg *config.DRADeviceConfig, what string, newestOnly bool, fn func(resourceapi.Device)) error {
	// The cached List waits for the informer to sync; bound it like
	// ExtendedResourceWarnings does so admission can't hang on it.
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list := &resourceapi.ResourceSliceList{}
	if err := a.Client.List(listCtx, list); err != nil {
		return fmt.Errorf("listing ResourceSlices for %s: %w", what, err)
	}
	newest := map[string]int64{}
	for _, rs := range list.Items {
		if rs.Spec.Driver == cfg.EffectiveDraDriverName() {
			newest[rs.Spec.Pool.Name] = max(newest[rs.Spec.Pool.Name], rs.Spec.Pool.Generation)
		}
	}
	for _, rs := range list.Items {
		if rs.Spec.Driver != cfg.EffectiveDraDriverName() || (newestOnly && rs.Spec.Pool.Generation < newest[rs.Spec.Pool.Name]) {
			continue
		}
		for _, d := range rs.Spec.Devices {
			if t := d.Attributes["type"].StringValue; t != nil && *t == cfg.DeviceType {
				fn(d)
			}
		}
	}
	return nil
}
