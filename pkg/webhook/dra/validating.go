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
	"net/http"

	"github.com/Project-HAMi/HAMi-DRA/pkg/config"
	"github.com/Project-HAMi/HAMi-DRA/pkg/constants"
	corev1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// ValidatingAdmission validates API request when creating/updating/deleting.
type ValidatingAdmission struct {
	Decoder admission.Decoder
	Client  client.Client
	// Reader reads ResourceClaims and ResourceClaimTemplates directly from the API server to avoid a cluster-wide informer.
	Reader        client.Reader
	DeviceConfig  *config.DRADeviceConfig
	DeviceConfigs []*config.DRADeviceConfig
}

// Check if our ValidatingAdmission implements necessary interface
var _ admission.Handler = &ValidatingAdmission{}

// Handle deletes the ResourceClaims and ResourceClaimTemplates when a DRA-managed Pod is deleted.
func (v *ValidatingAdmission) Handle(ctx context.Context, req admission.Request) admission.Response {
	if req.DryRun != nil && *req.DryRun {
		// Send the claim writes as dry run too, so a dry run changes nothing.
		dry := *v
		dry.Client = client.NewDryRunClient(v.Client)
		v = &dry
	}
	pod := &corev1.Pod{}

	if err := json.Unmarshal(req.OldObject.Raw, pod); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if _, ok := pod.Labels[constants.DraLabel]; !ok {
		return admission.Allowed("")
	}
	klog.V(5).Infof("Validating Pod(%s/%s) for request: %s", req.Namespace, pod.Name, req.Operation)

	legacyOwned := legacyGeneratedClaimNames(pod, activeDeviceConfigs(v.DeviceConfig, v.DeviceConfigs))
	resourceClaimNameList := getResourceClaimName(pod)
	for _, resourceClaimName := range resourceClaimNameList {
		v.deleteResourceClaim(ctx, pod.Namespace, resourceClaimName, legacyOwned[resourceClaimName])
	}

	for _, templateName := range getResourceClaimTemplateName(pod) {
		v.deleteResourceClaimTemplate(ctx, pod.Namespace, templateName)
	}

	return admission.Allowed("")
}

// deleteResourceClaim deletes the claim only if the mutating webhook created it,
// so user-managed claims shared by other Pods are left alone.
func (v *ValidatingAdmission) deleteResourceClaim(ctx context.Context, namespace, name string, isLegacyOwned bool) {
	claim := &resourceapi.ResourceClaim{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, claim); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Warningf("Failed to get ResourceClaim %s/%s: %v", namespace, name, err)
		}
		return
	}
	if claim.Labels[constants.DraLabel] != "true" && (claim.Labels[constants.DraLabel] != "" || !isLegacyOwned) {
		return
	}
	err := v.Client.Delete(ctx, claim, client.Preconditions{UID: &claim.UID})
	if err != nil && !apierrors.IsNotFound(err) {
		klog.Warningf("Failed to delete ResourceClaim %s/%s: %v", namespace, name, err)
	}
}

// legacyGeneratedClaimNames returns the exact ResourceClaim names the mutating
// webhook could have generated for pod (both the current hashed format and the
// pre-hash v0.2.3 format), so unlabelled webhook claims are still cleaned up
// on Pod deletion without matching arbitrary user claims by prefix.
func legacyGeneratedClaimNames(pod *corev1.Pod, cfgs []*config.DRADeviceConfig) map[string]bool {
	if pod.Name == "" {
		return nil
	}
	names := make(map[string]bool, len(pod.Spec.Containers)*(len(cfgs)+1)*2)
	for i := range pod.Spec.Containers {
		containerName := pod.Spec.Containers[i].Name
		names[legacyResourceClaimName(pod, containerName, nil)] = true
		names[resourceClaimName(pod, containerName, nil)] = true
		for _, cfg := range cfgs {
			names[legacyResourceClaimName(pod, containerName, cfg)] = true
			names[resourceClaimName(pod, containerName, cfg)] = true
		}
	}
	return names
}

// deleteResourceClaimTemplate deletes the template only if the mutating webhook created it,
// so user-managed templates shared by other Pods are left alone.
func (v *ValidatingAdmission) deleteResourceClaimTemplate(ctx context.Context, namespace, name string) {
	template := &resourceapi.ResourceClaimTemplate{}
	if err := v.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, template); err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Warningf("Failed to get ResourceClaimTemplate %s/%s: %v", namespace, name, err)
		}
		return
	}
	if template.Labels[constants.DraLabel] != "true" {
		return
	}
	err := v.Client.Delete(ctx, template, client.Preconditions{UID: &template.UID})
	if err != nil && !apierrors.IsNotFound(err) {
		klog.Warningf("Failed to delete ResourceClaimTemplate %s/%s: %v", namespace, name, err)
	}
}

func getResourceClaimName(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.ResourceClaims))
	for _, rc := range pod.Spec.ResourceClaims {
		if rc.ResourceClaimName != nil {
			names = append(names, *rc.ResourceClaimName)
		}
	}
	return names
}

func getResourceClaimTemplateName(pod *corev1.Pod) []string {
	names := make([]string, 0, len(pod.Spec.ResourceClaims))
	for _, rc := range pod.Spec.ResourceClaims {
		if rc.ResourceClaimTemplateName != nil {
			names = append(names, *rc.ResourceClaimTemplateName)
		}
	}
	return names
}
