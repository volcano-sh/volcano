/*
Copyright 2026 The Volcano Authors.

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

package api

import (
	v1 "k8s.io/api/core/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	fwk "k8s.io/kube-scheduler/framework"
	corev1helper "k8s.io/kubernetes/pkg/apis/core/v1/helper"
	"k8s.io/kubernetes/pkg/features"
)

// DRAExtendedResourceResolver returns the DeviceClass resolver of draManager when extended
// resources may be backed by DRA (KEP-5004), and nil otherwise. A nil result disables delegation
// in IsDRADelegatedResource, so callers can pass it on without further checks.
func DRAExtendedResourceResolver(draManager fwk.SharedDRAManager) fwk.DeviceClassResolver {
	if draManager == nil ||
		!utilfeature.DefaultFeatureGate.Enabled(features.DynamicResourceAllocation) ||
		!utilfeature.DefaultFeatureGate.Enabled(features.DRAExtendedResource) {
		return nil
	}
	return draManager.DeviceClassResolver()
}

// IsDRADelegatedResource reports whether rName is allocated by DRA instead of node allocatable
// on node. It mirrors kube-scheduler's noderesources.shouldDelegateResourceToDRA: the resource is
// delegated when the node does not advertise it in allocatable (no device plugin) and a
// DeviceClass maps the resource name through spec.extendedResourceName.
// A nil node only checks the DeviceClass mapping.
func IsDRADelegatedResource(rName v1.ResourceName, node *v1.Node, resolver fwk.DeviceClassResolver) bool {
	if resolver == nil || !corev1helper.IsExtendedResourceName(rName) {
		return false
	}
	if node != nil {
		if quant, ok := node.Status.Allocatable[rName]; ok && !quant.IsZero() {
			return false
		}
	}
	return resolver.GetDeviceClass(rName) != nil
}

// HasDRADelegatedResource reports whether any scalar resource in r is delegated to DRA on node.
func (r *Resource) HasDRADelegatedResource(node *v1.Node, resolver fwk.DeviceClassResolver) bool {
	if r == nil || resolver == nil {
		return false
	}
	for name := range r.ScalarResources {
		if IsDRADelegatedResource(name, node, resolver) {
			return true
		}
	}
	return false
}

// WithoutDRADelegatedResources returns r without the scalar resources that are delegated to DRA
// on node. Delegated resources are not part of node allocatable, so they must be left out when r
// is compared with or subtracted from a node's Idle/FutureIdle. r is never mutated; when nothing
// is delegated, r itself is returned.
func (r *Resource) WithoutDRADelegatedResources(node *v1.Node, resolver fwk.DeviceClassResolver) *Resource {
	if !r.HasDRADelegatedResource(node, resolver) {
		return r
	}
	filtered := r.Clone()
	for name := range r.ScalarResources {
		if IsDRADelegatedResource(name, node, resolver) {
			delete(filtered.ScalarResources, name)
		}
	}
	return filtered
}

// WithoutClusterDRADelegatedResources returns r without the extended resources that a DeviceClass
// maps to DRA and that no node advertises, i.e. that are missing from the cluster total. Such
// resources are not part of any cluster- or queue-level capacity, so they must be left out of
// enqueue and queue quota checks; the DRA predicate decides whether the devices are available.
// Resources that some node serves through a device plugin keep their normal accounting.
// r is never mutated; when nothing is left out, r itself is returned.
func (r *Resource) WithoutClusterDRADelegatedResources(total *Resource, resolver fwk.DeviceClassResolver) *Resource {
	if r == nil || resolver == nil {
		return r
	}
	var filtered *Resource
	for name := range r.ScalarResources {
		if total != nil && total.ScalarResources[name] > 0 {
			continue
		}
		if !IsDRADelegatedResource(name, nil, resolver) {
			continue
		}
		if filtered == nil {
			filtered = r.Clone()
		}
		delete(filtered.ScalarResources, name)
	}
	if filtered == nil {
		return r
	}
	return filtered
}
