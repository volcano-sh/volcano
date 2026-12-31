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
	resourceapi "k8s.io/api/resource/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
)

// draExtendedResourcePlaceholder is the quantity (in milli units, i.e. 10^9 devices) that a node
// gets for an extended resource backed by DRA (KEP-5004) that it does not advertise itself. It is
// large enough that Volcano's resource checks always pass for that resource; the DRA plugin's
// Filter decides whether devices are available, as kube-scheduler's noderesources.Fit does.
const draExtendedResourcePlaceholder = 1e12

// DRAExtendedResourceEnabled reports whether extended resources may be backed by DRA (KEP-5004).
func DRAExtendedResourceEnabled() bool {
	return utilfeature.DefaultFeatureGate.Enabled(features.DynamicResourceAllocation) &&
		utilfeature.DefaultFeatureGate.Enabled(features.DRAExtendedResource)
}

// NewDRAExtendedResources returns the extended resource names that the DeviceClasses map to DRA,
// each set to the placeholder quantity. A pod can ask for a DeviceClass under two names: the one
// set in spec.extendedResourceName, if any, and deviceclass.resource.kubernetes.io/<class name>.
func NewDRAExtendedResources(classes []*resourceapi.DeviceClass) *Resource {
	res := EmptyResource()
	for _, class := range classes {
		if class == nil {
			continue
		}
		if name := class.Spec.ExtendedResourceName; name != nil && *name != "" {
			res.SetScalar(v1.ResourceName(*name), draExtendedResourcePlaceholder)
		}
		res.SetScalar(v1.ResourceName(resourceapi.ResourceDeviceClassPrefix+class.Name), draExtendedResourcePlaceholder)
	}
	return res
}

// ListDRAExtendedResources returns NewDRAExtendedResources for the DeviceClasses known to
// draManager, or nil when DRA extended resources are disabled. Only the names that the DRA
// manager's DeviceClassResolver maps to a DeviceClass are kept, so that Volcano and the DRA
// plugin agree. They can differ when two DeviceClasses share an extendedResourceName and one
// of them is deleted: the resolver drops the name while the other class still lists it.
func ListDRAExtendedResources(draManager fwk.SharedDRAManager) *Resource {
	if draManager == nil || !DRAExtendedResourceEnabled() {
		return nil
	}
	classes, err := draManager.DeviceClasses().List()
	if err != nil {
		klog.ErrorS(err, "Failed to list DeviceClasses for DRA extended resources")
		return nil
	}
	res := NewDRAExtendedResources(classes)
	resolver := draManager.DeviceClassResolver()
	for name := range res.ScalarResources {
		if resolver == nil || resolver.GetDeviceClass(name) == nil {
			delete(res.ScalarResources, name)
		}
	}
	return res
}

// AddDRAExtendedResources adds to r the placeholder quantity of each resource in draExtendedResources
// that node does not advertise in its allocatable. A resource the node serves through a device plugin
// keeps its real amount. The DRA plugin treats a missing allocatable as "delegate to DRA", so only
// Volcano's view is changed, never node.Status.Allocatable.
func AddDRAExtendedResources(r *Resource, node *v1.Node, draExtendedResources *Resource) {
	if r == nil || node == nil || draExtendedResources == nil {
		return
	}
	for name, quantity := range draExtendedResources.ScalarResources {
		if q, ok := node.Status.Allocatable[name]; ok && !q.IsZero() {
			continue
		}
		r.AddScalar(name, quantity)
	}
}

// subDRAExtendedResources removes from r what AddDRAExtendedResources added for the same node
// and draExtendedResources. A resource whose quantity drops to zero is removed, as if it had
// never been added.
func subDRAExtendedResources(r *Resource, node *v1.Node, draExtendedResources *Resource) {
	if r == nil || r.ScalarResources == nil || node == nil || draExtendedResources == nil {
		return
	}
	for name, quantity := range draExtendedResources.ScalarResources {
		if q, ok := node.Status.Allocatable[name]; ok && !q.IsZero() {
			continue
		}
		r.ScalarResources[name] -= quantity
		if r.ScalarResources[name] == 0 {
			delete(r.ScalarResources, name)
		}
	}
}
