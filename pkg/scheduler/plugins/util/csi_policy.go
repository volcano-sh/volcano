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

package util

import (
	"maps"
	"math"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/component-helpers/storage/ephemeral"
	storagehelpers "k8s.io/component-helpers/storage/volume"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
)

type policyVolume struct {
	resource v1.ResourceName
	identity string
}

type policyAttachment struct {
	policyVolume
	group string
	node  string
}

// CSIPolicy tracks CSI usage for queue and job fairness only. It never changes
// TaskInfo requests or NodeInfo resources: NodeVolumeLimits remains responsible
// for placement. Each group is charged once per volume handle on each node,
// until its last holder leaves. Different groups retain independent shares.
type CSIPolicy struct {
	Total      *api.Resource
	volumes    map[api.TaskID][]policyVolume
	holders    map[policyAttachment]int
	placements map[api.TaskID][]policyAttachment
}

func csiPolicyResource(driver string) v1.ResourceName {
	return v1.ResourceName("attachable-volumes-csi-" + strings.ReplaceAll(driver, "/", "-"))
}

// NewCSIPolicy snapshots volume identities once per session. Missing PVCs do not
// prevent tasks entering the cache; VolumeBinding handles them at placement and
// a later session observes newly created PVCs.
func NewCSIPolicy(ssn *framework.Session) *CSIPolicy {
	p := &CSIPolicy{
		Total:      &api.Resource{ScalarResources: make(map[v1.ResourceName]float64)},
		volumes:    make(map[api.TaskID][]policyVolume),
		holders:    make(map[policyAttachment]int),
		placements: make(map[api.TaskID][]policyAttachment),
	}
	factory := ssn.InformerFactory()
	if factory == nil {
		return p
	}
	for name := range ssn.Nodes {
		node, err := factory.Storage().V1().CSINodes().Lister().Get(name)
		if err != nil {
			continue
		}
		for _, driver := range node.Spec.Drivers {
			// Unlimited drivers should not dominate fairness. Keep a finite
			// upper bound so proportion's arithmetic never encounters Inf-Inf.
			limit := float64(math.MaxInt32)
			if driver.Allocatable != nil && driver.Allocatable.Count != nil {
				limit = float64(*driver.Allocatable.Count)
			}
			p.Total.ScalarResources[csiPolicyResource(driver.Name)] += limit
		}
	}
	if len(p.Total.ScalarResources) == 0 {
		return p
	}
	for _, job := range ssn.Jobs {
		for _, task := range job.Tasks {
			seen := sets.New[policyVolume]()
			for _, vol := range task.Pod.Spec.Volumes {
				var claim string
				switch {
				case vol.PersistentVolumeClaim != nil:
					claim = vol.PersistentVolumeClaim.ClaimName
				case vol.Ephemeral != nil:
					claim = ephemeral.VolumeClaimName(task.Pod, &vol)
				default:
					continue
				}
				pvc, err := factory.Core().V1().PersistentVolumeClaims().Lister().PersistentVolumeClaims(task.Namespace).Get(claim)
				if err != nil || (vol.Ephemeral != nil && ephemeral.VolumeIsForPod(task.Pod, pvc) != nil) {
					continue
				}
				driver, identity := "", "pvc/"+task.Namespace+"/"+claim
				if pvc.Spec.VolumeName != "" {
					pv, err := factory.Core().V1().PersistentVolumes().Lister().Get(pvc.Spec.VolumeName)
					if err == nil {
						if pv.Spec.CSI == nil {
							continue
						}
						driver, identity = pv.Spec.CSI.Driver, "handle/"+pv.Spec.CSI.VolumeHandle
					}
				}
				if driver == "" {
					sc, err := factory.Storage().V1().StorageClasses().Lister().Get(storagehelpers.GetPersistentVolumeClaimClass(pvc))
					if err != nil {
						continue
					}
					driver = sc.Provisioner
					if actual, ok := sc.Parameters["csi.storage.k8s.io/csi-driver-name"]; ok {
						driver = actual
					}
				}
				rn := csiPolicyResource(driver)
				if _, registered := p.Total.ScalarResources[rn]; !registered {
					continue
				}
				seen.Insert(policyVolume{resource: rn, identity: identity})
			}
			if len(seen) > 0 {
				p.volumes[task.UID] = seen.UnsortedList()
			}
		}
	}
	return p
}

// Demand is an upper bound before placement: each pending pod may need a slot
// on a different node. Actual allocated usage is deduplicated by Add/Remove.
func (p *CSIPolicy) Demand(task *api.TaskInfo) *api.Resource {
	if len(p.volumes[task.UID]) == 0 {
		return api.EmptyResource()
	}
	r := &api.Resource{ScalarResources: make(map[v1.ResourceName]float64)}
	for _, vol := range p.volumes[task.UID] {
		r.ScalarResources[vol.resource]++
	}
	return r
}

// Additional returns the additional usage of placing task in group on node.
func (p *CSIPolicy) Additional(task *api.TaskInfo, group, node string) *api.Resource {
	if len(p.volumes[task.UID]) == 0 {
		return api.EmptyResource()
	}
	r := &api.Resource{ScalarResources: make(map[v1.ResourceName]float64)}
	for _, vol := range p.volumes[task.UID] {
		if p.holders[policyAttachment{policyVolume: vol, group: group, node: node}] == 0 {
			r.ScalarResources[vol.resource]++
		}
	}
	return r
}

// Add returns the CSI usage gained, leaving task.Resreq untouched.
func (p *CSIPolicy) Add(task *api.TaskInfo, group, node string) *api.Resource {
	if len(p.volumes[task.UID]) == 0 {
		return api.EmptyResource()
	}
	if _, exists := p.placements[task.UID]; exists {
		return api.EmptyResource()
	}
	r := p.Additional(task, group, node)
	attachments := make([]policyAttachment, 0, len(p.volumes[task.UID]))
	for _, vol := range p.volumes[task.UID] {
		key := policyAttachment{policyVolume: vol, group: group, node: node}
		p.holders[key]++
		attachments = append(attachments, key)
	}
	p.placements[task.UID] = attachments
	return r
}

// Remove releases a group's slot only after its last holder on that node leaves.
func (p *CSIPolicy) Remove(task *api.TaskInfo) *api.Resource {
	if len(p.placements[task.UID]) == 0 {
		return api.EmptyResource()
	}
	r := &api.Resource{ScalarResources: make(map[v1.ResourceName]float64)}
	for _, key := range p.placements[task.UID] {
		p.holders[key]--
		if p.holders[key] == 0 {
			delete(p.holders, key)
			r.ScalarResources[key.resource]++
		}
	}
	delete(p.placements, task.UID)
	return r
}

// Clone isolates tentative victim selection and topology simulation. Volume
// identities and attachment slices are immutable during a session.
func (p *CSIPolicy) Clone() *CSIPolicy {
	if p == nil {
		return nil
	}
	return &CSIPolicy{Total: p.Total, volumes: p.volumes, holders: maps.Clone(p.holders), placements: maps.Clone(p.placements)}
}
