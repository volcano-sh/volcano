/*
Copyright 2018 The Kubernetes Authors.
Copyright 2018-2025 The Volcano Authors.

Modifications made by Volcano authors:
- Migrated from custom predicate logic to Kubernetes native scheduler plugins (NodeAffinity, NodePorts, InterPodAffinity, VolumeBinding, DRA, etc.) for better compatibility
- Added multiple extension points: PrePredicate, BatchNodeOrder, SimulateAddTask, SimulateRemoveTask, etc.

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

package predicates

import (
	"context"
	"fmt"
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	utilFeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler/apis/config"
	k8sframework "k8s.io/kubernetes/pkg/scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/feature"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/interpodaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeaffinity"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodedeclaredfeatures"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeports"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodeunschedulable"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/nodevolumelimits"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/podtopologyspread"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/tainttoleration"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumebinding"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumerestrictions"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/volumezone"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates/hintprovider"
	"volcano.sh/volcano/pkg/scheduler/plugins/util"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/k8s"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/nodescore"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/resourcefit"
)

const (
	// PluginName indicates name of volcano scheduler plugin.
	PluginName = "predicates"

	// NodeAffinityEnable is the key for enabling Node Affinity Predicates in scheduler configmap
	NodeAffinityEnable = "predicate.NodeAffinityEnable"

	// NodePortsEnable is the key for enabling Node Port Predicates in scheduler configmap
	NodePortsEnable = "predicate.NodePortsEnable"

	// TaintTolerationEnable is the key for enabling Taint Toleration Predicates in scheduler configmap
	TaintTolerationEnable = "predicate.TaintTolerationEnable"

	// PodAffinityEnable is the key for enabling Pod Affinity Predicates in scheduler configmap
	PodAffinityEnable = "predicate.PodAffinityEnable"

	// NodeVolumeLimitsEnable is the key for enabling Node Volume Limits Predicates in scheduler configmap
	NodeVolumeLimitsEnable = "predicate.NodeVolumeLimitsEnable"

	// VolumeRestrictionsEnable controls volume conflict checks, including RWOP PVC exclusivity.
	VolumeRestrictionsEnable = "predicate.VolumeRestrictionsEnable"

	// VolumeZoneEnable is the key for enabling Volume Zone Predicates in scheduler configmap
	VolumeZoneEnable = "predicate.VolumeZoneEnable"

	// PodTopologySpreadEnable is the key for enabling Pod Topology Spread Predicates in scheduler configmap
	PodTopologySpreadEnable = "predicate.PodTopologySpreadEnable"

	// VolumeBindingEnable is the key for enabling Volume Binding Predicates in scheduler configmap
	VolumeBindingEnable = "predicate.VolumeBindingEnable"

	// DynamicResourceAllocationEnable is the key for enabling Dynamic Resource Allocation Predicates in scheduler configmap
	DynamicResourceAllocationEnable = "predicate.DynamicResourceAllocationEnable"

	// CachePredicate control cache predicate feature
	CachePredicate = "predicate.CacheEnable"
)

var (
	volumeBindingPluginInstance *volumebinding.VolumeBinding
	volumeBindingPluginOnce     sync.Once

	dynamicResourceAllocationPlugins = map[informers.SharedInformerFactory]*dynamicresources.DynamicResources{}
)

type PredicatesPlugin struct {
	// Arguments given for the plugin
	pluginArguments framework.Arguments

	enabledPredicates predicateEnable

	features feature.Features

	FilterPlugins       map[string]fwk.FilterPlugin
	StableFilterPlugins map[string]fwk.FilterPlugin // Subset of FilterPlugins for cache-stable filters
	PreFilterPlugins    map[string]fwk.PreFilterPlugin
	PreScorePlugins     map[string]fwk.PreScorePlugin
	ReservePlugins      map[string]fwk.ReservePlugin
	PreBindPlugins      map[string]fwk.PreBindPlugin
	ScorePlugins        map[string]nodescore.BaseScorePlugin
	ScoreWeights        map[string]int // Weight for each score plugin

	// FilterOrder lists all registered filters in order. Predicate evaluates the
	// cache-stable subset first, then uses this order for the remaining filters.
	FilterOrder []string

	// SimulateFilterOrder lists the enabled filters to rerun after adding or removing a victim:
	//
	//  1. NodePorts, NodeVolumeLimits, VolumeRestrictions: port and volume usage can change.
	//  2. InterPodAffinity, PodTopologySpread: the set of matching pods can change.
	//  3. DynamicResources: candidate selection tolerates Unschedulable, so simulation
	//     must check whether the incoming pod's claims actually fit.
	//
	// Simulation skips the stable node filters, VolumeZone and VolumeBinding. The node
	// already passed their applicable checks, and changing victims cannot change those results.
	SimulateFilterOrder []string

	StableFilterOrder []string
	PreFilterOrder    []string
	PreScoreOrder     []string
	ReserveOrder      []string
	PreBindOrder      []string
	ScoreOrder        []string
	PredicateCache    *predicateCache
	Handle            fwk.Handle

	// draPipelined are the DRA devices promised to tasks pipelined in this session.
	draPipelined draPipelinedDevices

	// draExtendedResources holds the extended resources that DeviceClasses map to DRA (KEP-5004).
	// It is nil unless the DynamicResourceAllocation and DRAExtendedResource feature gates are enabled.
	draExtendedResources *api.Resource
}

// New return predicate plugin
func New(arguments framework.Arguments) framework.Plugin {
	predicate := predicateEnable{
		nodeAffinityEnable:              true,
		nodePortEnable:                  true,
		taintTolerationEnable:           true,
		podAffinityEnable:               true,
		nodeVolumeLimitsEnable:          true,
		volumeRestrictionsEnable:        true,
		volumeZoneEnable:                true,
		podTopologySpreadEnable:         true,
		cacheEnable:                     false,
		volumeBindingEnable:             true,
		dynamicResourceAllocationEnable: utilFeature.DefaultFeatureGate.Enabled(features.DynamicResourceAllocation),
		nodeDeclaredFeaturesEnable:      utilFeature.DefaultFeatureGate.Enabled(features.NodeDeclaredFeatures),
	}

	// Checks whether predicate enable args is provided or not.
	// If args were given by scheduler configmap, cover the values in predicateEnable struct.
	arguments.GetBool(&predicate.nodeAffinityEnable, NodeAffinityEnable)
	arguments.GetBool(&predicate.nodePortEnable, NodePortsEnable)
	arguments.GetBool(&predicate.taintTolerationEnable, TaintTolerationEnable)
	arguments.GetBool(&predicate.podAffinityEnable, PodAffinityEnable)
	arguments.GetBool(&predicate.nodeVolumeLimitsEnable, NodeVolumeLimitsEnable)
	arguments.GetBool(&predicate.volumeRestrictionsEnable, VolumeRestrictionsEnable)
	arguments.GetBool(&predicate.volumeZoneEnable, VolumeZoneEnable)
	arguments.GetBool(&predicate.podTopologySpreadEnable, PodTopologySpreadEnable)
	arguments.GetBool(&predicate.volumeBindingEnable, VolumeBindingEnable)
	arguments.GetBool(&predicate.cacheEnable, CachePredicate)

	features := feature.Features{
		EnableStorageCapacityScoring:                 utilFeature.DefaultFeatureGate.Enabled(features.StorageCapacityScoring),
		EnableNodeInclusionPolicyInPodTopologySpread: utilFeature.DefaultFeatureGate.Enabled(features.NodeInclusionPolicyInPodTopologySpread),
		EnableMatchLabelKeysInPodTopologySpread:      utilFeature.DefaultFeatureGate.Enabled(features.MatchLabelKeysInPodTopologySpread),
		EnableDRAAdminAccess:                         utilFeature.DefaultFeatureGate.Enabled(features.DRAAdminAccess),
		EnableDynamicResourceAllocation:              utilFeature.DefaultFeatureGate.Enabled(features.DynamicResourceAllocation),
		EnableVolumeAttributesClass:                  utilFeature.DefaultFeatureGate.Enabled(features.VolumeAttributesClass),
		EnableDRAExtendedResource:                    utilFeature.DefaultFeatureGate.Enabled(features.DRAExtendedResource),
		EnableDRAPrioritizedList:                     utilFeature.DefaultFeatureGate.Enabled(features.DRAPrioritizedList),
		EnableDRAConsumableCapacity:                  utilFeature.DefaultFeatureGate.Enabled(features.DRAConsumableCapacity),
		EnableDRADeviceTaints:                        utilFeature.DefaultFeatureGate.Enabled(features.DRADeviceTaints),
		EnableDRASchedulerFilterTimeout:              utilFeature.DefaultFeatureGate.Enabled(features.DRASchedulerFilterTimeout),
		EnableDRAResourceClaimDeviceStatus:           utilFeature.DefaultFeatureGate.Enabled(features.DRAResourceClaimDeviceStatus),
		EnableDRADeviceBindingConditions:             utilFeature.DefaultFeatureGate.Enabled(features.DRADeviceBindingConditions),
		EnableDRAPartitionableDevices:                utilFeature.DefaultFeatureGate.Enabled(features.DRAPartitionableDevices),
		EnableNodeDeclaredFeatures:                   utilFeature.DefaultFeatureGate.Enabled(features.NodeDeclaredFeatures),
		EnableDRAFractionalCapacityRange:             utilFeature.DefaultFeatureGate.Enabled(features.DRAFractionalCapacityRange),
		EnableDRADerivedAttributes:                   utilFeature.DefaultFeatureGate.Enabled(features.DRADerivedAttributes),
		EnableDRAOptionalNodeOperations:              utilFeature.DefaultFeatureGate.Enabled(features.DRAOptionalNodeOperations),
		EnableDRADeviceCompatibilityGroups:           utilFeature.DefaultFeatureGate.Enabled(features.DRADeviceCompatibilityGroups),
		EnableVolumeLimitScaling:                     utilFeature.DefaultFeatureGate.Enabled(features.VolumeLimitScaling),
	}
	return &PredicatesPlugin{pluginArguments: arguments, enabledPredicates: predicate, features: features}
}

func (pp *PredicatesPlugin) Name() string {
	return PluginName
}

type predicateEnable struct {
	nodeAffinityEnable              bool
	nodePortEnable                  bool
	taintTolerationEnable           bool
	podAffinityEnable               bool
	nodeVolumeLimitsEnable          bool
	volumeRestrictionsEnable        bool
	volumeZoneEnable                bool
	podTopologySpreadEnable         bool
	cacheEnable                     bool
	volumeBindingEnable             bool
	dynamicResourceAllocationEnable bool
	nodeDeclaredFeaturesEnable      bool
}

// bind context extension information of predicates
type BindContextExtension struct {
	State *k8sframework.CycleState
}

func (pp *PredicatesPlugin) OnSessionOpen(ssn *framework.Session) {
	pl := ssn.PodLister
	pp.draExtendedResources = ssn.DRAExtendedResources()

	nodeMap := ssn.NodeMap
	handle := k8s.NewFramework(nil,
		k8s.WithSnapshotSharedLister(ssn.KubeSnapshot),
		k8s.WithSharedDRAManager(ssn.SharedDRAManager()),
		k8s.WithSharedCSIManager(nodevolumelimits.NewCSIManager(ssn.InformerFactory().Storage().V1().CSINodes().Lister())),
		k8s.WithClientSet(ssn.KubeClient()),
		k8s.WithInformerFactory(ssn.InformerFactory()),
	)
	pp.Handle = handle

	pp.InitPlugin()

	// Initialize PredicateCache if enabled
	if pp.enabledPredicates.cacheEnable {
		pp.PredicateCache = predicateCacheNew()
	}

	// Register event handlers to update task info in PodLister & nodeMap
	ssn.AddEventHandler(&framework.EventHandler{
		AllocateFunc: func(event *framework.Event) {
			pp.onAllocate(ssn, event)
		},
		DeallocateFunc: func(event *framework.Event) {
			klog.V(4).Infoln("predicates, deallocate", event.Task.NodeName)
			pod := pl.UpdateTask(event.Task, "")
			nodeName := event.Task.NodeName
			node, err := pp.Handle.SnapshotSharedLister().NodeInfos().Get(nodeName)
			if err != nil {
				klog.Errorf("predicates, get node %s info failed: %v", nodeName, err)
				return
			}

			// Get volcano NodeInfo from session for device deallocation
			nodeInfo, ok := ssn.Nodes[nodeName]
			if !ok {
				klog.Errorf("Failed to get node %s info from cache", nodeName)
				return
			}

			// run unReserve plugins
			pp.runUnReservePlugins(ssn, event)

			for _, val := range api.RegisteredDevices {
				if devices, ok := nodeInfo.Others[val].(api.Devices); ok {
					if api.IsNilDevice(devices) {
						continue
					}
					if !devices.HasDeviceRequest(pod) {
						continue
					}

					// deallocate pod gpu id
					reservation, err := devices.Release(ssn.KubeClient(), pod)
					if err != nil {
						klog.Errorf("Device %s release failed for pod %s/%s, err:%s", val, pod.Namespace, pod.Name, err.Error())
						return
					}
					if reservation != nil {
						if keys := reservation.AnnotationKeys(); len(keys) > 0 {
							event.Task.DeletePodAnnotations(keys...)
						}
					}
				} else {
					klog.Warningf("Devices %s assertion conversion failed, skip", val)
				}
			}

			if err = node.RemovePod(klog.FromContext(context.TODO()), pod); err != nil {
				klog.Errorf("predicates, remove pod %s/%s from node [%s] error: %v", pod.Namespace, pod.Name, nodeName, err)
				return
			}
			if snapshot, ok := pp.Handle.SnapshotSharedLister().(*k8s.Snapshot); ok {
				snapshot.UpdateNodeAffinityLists(nodeName)
			}
			klog.V(4).Infof("predicates, update pod %s/%s deallocate from node [%s]", pod.Namespace, pod.Name, nodeName)
		},
	})

	ssn.AddPrePredicateFn(pp.Name(), func(task *api.TaskInfo) error {
		state := ssn.GetCycleState(task.UID)
		nodeInfoList, err := pp.Handle.SnapshotSharedLister().NodeInfos().List()
		if err != nil {
			klog.Errorf("Failed to list nodes from snapshot: %v", err)
			return err
		}
		return pp.PrePredicate(task, state, nodeInfoList)
	})

	ssn.AddPredicateFn(pp.Name(), func(task *api.TaskInfo, node *api.NodeInfo) error {
		state := ssn.GetCycleState(task.UID)
		return pp.Predicate(task, node, state)
	})

	// TODO: Need to unify the plugins in nodeorder to predicates.
	// Currently, if the volumebinding plugin crosses predicates plugins and nodeorder plugins, it involves two initializations, which increases memory overhead.
	// Therefore, a BatchNodeOrder extension point needs to be added in here, as volumebinding involves PreScore and Score extension points
	ssn.AddBatchNodeOrderFn(pp.Name(), func(task *api.TaskInfo, nodes []*api.NodeInfo) (map[string]float64, error) {
		state := ssn.GetCycleState(task.UID)
		// The candidate nodes have already been selected by PredicateNodes.
		// Reusing them here avoids expanding BatchNodeOrder back to the full scheduler snapshot.
		nodeInfoList := nodescore.NodeInfosForCandidateNodes(nodes, nodeMap)
		return pp.BatchNodeOrder(task, nodeInfoList, state)
	})

	ssn.RegisterBinder(pp.Name(), pp)

	if ssn.RejectionTrackingEnabled() {
		// Add hint provider for PredicateFn and PrePredicateFn.
		hintPlugins := make(map[string]fwk.Plugin, len(pp.FilterPlugins)+len(pp.PreFilterPlugins))
		for name, plugin := range pp.FilterPlugins {
			hintPlugins[name] = plugin
		}
		for name, plugin := range pp.PreFilterPlugins {
			hintPlugins[name] = plugin
		}
		for name, plugin := range hintPlugins {
			ext, ok := plugin.(fwk.EnqueueExtensions)
			if !ok {
				continue
			}
			ssn.AddHintProvider(name, &hintprovider.KubeHintProvider{Ext: ext})
		}
		// Volcano's built-in node resource predicate is not a wrapped Kubernetes plugin.
		ssn.AddHintProvider(resourcefit.ProviderName, &hintprovider.ResourceFitHintProvider{DRAExtendedResources: pp.draExtendedResources})
	}

	ssn.AddSimulateAddTaskFn(pp.Name(), func(ctx context.Context, cycleState fwk.CycleState, taskToSchedule, taskToAdd *api.TaskInfo, nodeInfo *api.NodeInfo) error {
		draSimulateAdd(cycleState, taskToAdd.Pod)
		return pp.runPreFilterExtensions(ctx, cycleState, taskToSchedule, taskToAdd, nodeInfo, fwk.PreFilterExtensions.AddPod)
	})

	ssn.AddSimulateRemoveTaskFn(pp.Name(), func(ctx context.Context, cycleState fwk.CycleState, taskToSchedule, taskToRemove *api.TaskInfo, nodeInfo *api.NodeInfo) error {
		draSimulateRemove(cycleState, taskToRemove.Pod)
		return pp.runPreFilterExtensions(ctx, cycleState, taskToSchedule, taskToRemove, nodeInfo, fwk.PreFilterExtensions.RemovePod)
	})

	// Add SimulatePredicate function
	ssn.AddSimulatePredicateFn(pp.Name(), func(ctx context.Context, cycleState fwk.CycleState, task *api.TaskInfo, node *api.NodeInfo) error {
		k8sNodeInfo := k8sframework.NewNodeInfo(node.Pods()...)
		k8sNodeInfo.SetNode(node.Node)

		for _, name := range pp.SimulateFilterOrder {
			plugin, exists := pp.FilterPlugins[name]
			if !exists || handleSkipPredicatePlugin(cycleState, name) {
				continue
			}
			if status := plugin.Filter(ctx, cycleState, task.Pod, k8sNodeInfo); !status.IsSuccess() {
				if name == dynamicresources.Name {
					rechecked := pp.draRecheckFilterResult(ctx, task, node, cycleState, api.ConvertPredicateStatus(status))
					if rechecked.Code == api.Success {
						continue
					}
				}
				return fmt.Errorf("running Filter on plugin %q for node %s: %w", name, node.Name, status.AsError())
			}
		}

		// Device-aware check: use FilterNode (pure read, no side effects) so that
		// the topology-aware preemption dry-run correctly accounts for device
		// availability after simulated victim removals.
		for _, val := range api.RegisteredDevices {
			devObj, ok := node.Others[val]
			if !ok {
				continue
			}
			devs, ok := devObj.(api.Devices)
			if !ok {
				continue
			}
			if api.IsNilDevice(devs) {
				continue
			}
			if !devs.HasDeviceRequest(task.Pod) {
				continue
			}
			if code, msg, err := devs.FilterNode(task.Pod, ""); code != 0 || err != nil {
				klog.Errorf("SimulatePredicate device %s FilterNode failed for task %s/%s on node %s: code=%d msg=%s err=%v",
					val, task.Namespace, task.Name, node.Name, code, msg, err)
				return fmt.Errorf("device %s cannot fit task %s/%s on node %s: %s", val, task.Namespace, task.Name, node.Name, msg)
			}
		}
		return nil
	})
}

func (pp *PredicatesPlugin) runPreFilterExtensions(
	ctx context.Context,
	cycleState fwk.CycleState,
	taskToSchedule, task *api.TaskInfo,
	nodeInfo *api.NodeInfo,
	update func(fwk.PreFilterExtensions, context.Context, fwk.CycleState, *v1.Pod, fwk.PodInfo, fwk.NodeInfo) *fwk.Status,
) error {
	podInfo, err := k8sframework.NewPodInfo(task.Pod)
	if err != nil {
		return fmt.Errorf("failed to create pod info: %w", err)
	}

	k8sNodeInfo := k8sframework.NewNodeInfo(nodeInfo.Pods()...)
	k8sNodeInfo.SetNode(nodeInfo.Node)

	for _, name := range pp.PreFilterOrder {
		plugin, exists := pp.PreFilterPlugins[name]
		if !exists || handleSkipPredicatePlugin(cycleState, name) {
			continue
		}
		ext := plugin.PreFilterExtensions()
		if ext == nil {
			continue
		}

		if status := update(ext, ctx, cycleState, taskToSchedule.Pod, podInfo, k8sNodeInfo); !status.IsSuccess() {
			return fmt.Errorf("updating PreFilter plugin %q for pod %s/%s on node %s: %w", name, task.Namespace, task.Name, nodeInfo.Name, status.AsError())
		}
	}

	return nil
}

// PrePredicate runs all PreFilter plugins for the given task.
// It is safe here to directly use the state to run plugins because we have already initialized the cycle state
// for each pending pod when open session and will not meet nil state.
func (pp *PredicatesPlugin) PrePredicate(task *api.TaskInfo, state *k8sframework.CycleState, nodeInfoList []fwk.NodeInfo) error {
	util.ResetDRAFutureIdle(state)
	// Run all PreFilter plugins
	for _, name := range pp.PreFilterOrder {
		plugin, exists := pp.PreFilterPlugins[name]
		if !exists {
			continue
		}
		_, status := plugin.PreFilter(context.TODO(), state, task.Pod, nodeInfoList)
		if err := handleSkipPrePredicatePlugin(status, state, task, name); err != nil {
			return err
		}
	}

	return nil
}

func (pp *PredicatesPlugin) InitPlugin() {
	filterPlugins := map[string]fwk.FilterPlugin{}
	stableFilterPlugins := map[string]fwk.FilterPlugin{} // Subset for cache-stable filters
	prefilterPlugins := map[string]fwk.PreFilterPlugin{}
	preScorePlugins := map[string]fwk.PreScorePlugin{}
	reservePlugins := map[string]fwk.ReservePlugin{}
	scorePlugins := map[string]nodescore.BaseScorePlugin{}
	preBindPlugins := map[string]fwk.PreBindPlugin{}
	scoreWeights := map[string]int{} // Weight for each score plugin
	var filterOrder, simulateFilterOrder []string
	var stableFilterOrder []string
	var preFilterOrder []string
	var preScoreOrder []string
	var reserveOrder []string
	var preBindOrder []string
	var scoreOrder []string

	addFilterPlugin := func(name string, plugin fwk.FilterPlugin) {
		filterPlugins[name] = plugin
		filterOrder = append(filterOrder, name)
	}
	addSimulatedFilter := func(name string, plugin fwk.FilterPlugin) {
		addFilterPlugin(name, plugin)
		simulateFilterOrder = append(simulateFilterOrder, name)
	}
	addStableFilterPlugin := func(name string, plugin fwk.FilterPlugin) {
		stableFilterPlugins[name] = plugin
		stableFilterOrder = append(stableFilterOrder, name)
	}
	addPreFilterPlugin := func(name string, plugin fwk.PreFilterPlugin) {
		prefilterPlugins[name] = plugin
		preFilterOrder = append(preFilterOrder, name)
	}
	addPreScorePlugin := func(name string, plugin fwk.PreScorePlugin) {
		preScorePlugins[name] = plugin
		preScoreOrder = append(preScoreOrder, name)
	}
	addReservePlugin := func(name string, plugin fwk.ReservePlugin) {
		reservePlugins[name] = plugin
		reserveOrder = append(reserveOrder, name)
	}
	addPreBindPlugin := func(name string, plugin fwk.PreBindPlugin) {
		preBindPlugins[name] = plugin
		preBindOrder = append(preBindOrder, name)
	}
	addScorePlugin := func(name string, plugin nodescore.BaseScorePlugin, weight int) {
		scorePlugins[name] = plugin
		scoreOrder = append(scoreOrder, name)
		scoreWeights[name] = weight
	}

	// Initialize k8s plugins
	// TODO: Add more predicates, k8s.io/kubernetes/pkg/scheduler/framework/plugins/legacy_registry.go
	// 1. NodeUnschedulable (stable filter for cache)
	if plugin, err := nodeunschedulable.New(context.TODO(), nil, pp.Handle, pp.features); err == nil {
		nodeUnscheduleFilter := plugin.(*nodeunschedulable.NodeUnschedulable)
		addFilterPlugin(nodeunschedulable.Name, nodeUnscheduleFilter)
		addStableFilterPlugin(nodeunschedulable.Name, nodeUnscheduleFilter)
	} else {
		klog.Errorf("Failed to init %s plugin %v", nodeunschedulable.Name, err)
	}

	// 2. NodeAffinity (stable filter for cache)
	if pp.enabledPredicates.nodeAffinityEnable {
		nodeAffinityArgs := config.NodeAffinityArgs{
			AddedAffinity: &v1.NodeAffinity{},
		}
		if plugin, err := nodeaffinity.New(context.TODO(), &nodeAffinityArgs, pp.Handle, pp.features); err == nil {
			nodeAffinityFilter := plugin.(*nodeaffinity.NodeAffinity)
			addFilterPlugin(nodeaffinity.Name, nodeAffinityFilter)
			addStableFilterPlugin(nodeaffinity.Name, nodeAffinityFilter)
			addPreFilterPlugin(nodeaffinity.Name, nodeAffinityFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", nodeaffinity.Name, err)
		}
	}
	// 3. NodePorts
	if pp.enabledPredicates.nodePortEnable {
		if plugin, err := nodeports.New(context.TODO(), nil, pp.Handle, pp.features); err == nil {
			nodePortFilter := plugin.(*nodeports.NodePorts)
			addSimulatedFilter(nodeports.Name, nodePortFilter)
			addPreFilterPlugin(nodeports.Name, nodePortFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", nodeports.Name, err)
		}
	}
	// 4. TaintToleration (stable filter for cache)
	if pp.enabledPredicates.taintTolerationEnable {
		if plugin, err := tainttoleration.New(context.TODO(), nil, pp.Handle, pp.features); err == nil {
			tolerationFilter := plugin.(*tainttoleration.TaintToleration)
			addFilterPlugin(tainttoleration.Name, tolerationFilter)
			addStableFilterPlugin(tainttoleration.Name, tolerationFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", tainttoleration.Name, err)
		}
	}
	// 5. InterPodAffinity
	if pp.enabledPredicates.podAffinityEnable {
		plArgs := &config.InterPodAffinityArgs{}
		if plugin, err := interpodaffinity.New(context.TODO(), plArgs, pp.Handle, pp.features); err == nil {
			podAffinityFilter := plugin.(*interpodaffinity.InterPodAffinity)
			addSimulatedFilter(interpodaffinity.Name, podAffinityFilter)
			addPreFilterPlugin(interpodaffinity.Name, podAffinityFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", interpodaffinity.Name, err)
		}
	}
	// 6. NodeVolumeLimits
	if pp.enabledPredicates.nodeVolumeLimitsEnable {
		if plugin, err := nodevolumelimits.NewCSI(context.TODO(), nil, pp.Handle, pp.features); err == nil {
			nodeVolumeLimitsCSIFilter := plugin.(*nodevolumelimits.CSILimits)
			addSimulatedFilter(nodevolumelimits.CSIName, nodeVolumeLimitsCSIFilter)
			addPreFilterPlugin(nodevolumelimits.CSIName, nodeVolumeLimitsCSIFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", nodevolumelimits.CSIName, err)
		}
	}
	// 7. VolumeRestrictions
	if pp.enabledPredicates.volumeRestrictionsEnable {
		if plugin, err := volumerestrictions.New(context.TODO(), nil, pp.Handle, pp.features); err == nil {
			volumeRestrictionsFilter := plugin.(*volumerestrictions.VolumeRestrictions)
			addSimulatedFilter(volumerestrictions.Name, volumeRestrictionsFilter)
			addPreFilterPlugin(volumerestrictions.Name, volumeRestrictionsFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", volumerestrictions.Name, err)
		}
	}
	// 8. VolumeZone
	if pp.enabledPredicates.volumeZoneEnable {
		if plugin, err := volumezone.New(context.TODO(), nil, pp.Handle, pp.features); err == nil {
			volumeZoneFilter := plugin.(*volumezone.VolumeZone)
			addFilterPlugin(volumezone.Name, volumeZoneFilter)
			addPreFilterPlugin(volumezone.Name, volumeZoneFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", volumezone.Name, err)
		}
	}
	// 9. PodTopologySpread
	if pp.enabledPredicates.podTopologySpreadEnable {
		// Setting cluster level default constraints is not support for now.
		ptsArgs := &config.PodTopologySpreadArgs{DefaultingType: config.SystemDefaulting}
		if plugin, err := podtopologyspread.New(context.TODO(), ptsArgs, pp.Handle, pp.features); err == nil {
			podTopologySpreadFilter := plugin.(*podtopologyspread.PodTopologySpread)
			addSimulatedFilter(podtopologyspread.Name, podTopologySpreadFilter)
			addPreFilterPlugin(podtopologyspread.Name, podTopologySpreadFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", podtopologyspread.Name, err)
		}
	}
	// 10. VolumeBinding
	if pp.enabledPredicates.volumeBindingEnable {
		vbArgs := defaultVolumeBindingArgs()
		// Currently, we support initializing the VolumeBinding plugin once, but do not support hot loading the plugin after modifying the VolumeBinding parameters.
		// This is because VolumeBinding involves AssumeCache, which contains eventHandler. If VolumeBinding is initialized multiple times,
		// eventHandler will be added continuously, causing memory leaks. For details, see: https://github.com/volcano-sh/volcano/issues/2554.
		// Therefore, if users need to modify the VolumeBinding parameters, users need to restart the scheduler.
		volumeBindingPluginOnce.Do(func() {
			setUpVolumeBindingArgs(vbArgs, pp.pluginArguments)

			plugin, err := volumebinding.New(context.TODO(), vbArgs.VolumeBindingArgs, pp.Handle, pp.features)
			if err != nil {
				klog.Fatalf("failed to create volume binding plugin with args %+v: %v", vbArgs, err)
			}
			volumeBindingPluginInstance = plugin.(*volumebinding.VolumeBinding)
		})

		addFilterPlugin(volumebinding.Name, volumeBindingPluginInstance)
		addPreFilterPlugin(volumebinding.Name, volumeBindingPluginInstance)
		addReservePlugin(volumebinding.Name, volumeBindingPluginInstance)
		addPreBindPlugin(volumebinding.Name, volumeBindingPluginInstance)
		addPreScorePlugin(volumebinding.Name, volumeBindingPluginInstance)
		addScorePlugin(volumebinding.Name, volumeBindingPluginInstance, vbArgs.Weight)
	}
	// 11. DRA
	if pp.enabledPredicates.dynamicResourceAllocationEnable {
		// Since Kubernetes 1.37 DRA registers a pod informer indexer, so create it once per factory.
		factory := pp.Handle.SharedInformerFactory()
		dynamicResourceAllocationPlugin, ok := dynamicResourceAllocationPlugins[factory]
		if !ok {
			draArgs := defaultDynamicResourcesArgs()
			setUpDynamicResourcesArgs(draArgs, pp.pluginArguments)
			plugin, err := dynamicresources.New(context.TODO(), draArgs.DynamicResourcesArgs, pp.Handle, pp.features)
			if err != nil {
				klog.Fatalf("failed to create dra plugin with err: %v", err)
			}
			dynamicResourceAllocationPlugin = plugin.(*dynamicresources.DynamicResources)
			dynamicResourceAllocationPlugins[factory] = dynamicResourceAllocationPlugin
		}
		addSimulatedFilter(dynamicresources.Name, dynamicResourceAllocationPlugin)
		addPreFilterPlugin(dynamicresources.Name, dynamicResourceAllocationPlugin)
		addReservePlugin(dynamicresources.Name, dynamicResourceAllocationPlugin)
		addPreBindPlugin(dynamicresources.Name, dynamicResourceAllocationPlugin)
		addScorePlugin(dynamicresources.Name, dynamicResourceAllocationPlugin, 1)
	}
	// 12. NodeDeclaredFeatures (stable filter for cache)
	if pp.enabledPredicates.nodeDeclaredFeaturesEnable {
		if plugin, err := nodedeclaredfeatures.New(context.TODO(), nil, pp.Handle, pp.features); err == nil {
			nodeDeclaredFeaturesFilter := plugin.(*nodedeclaredfeatures.NodeDeclaredFeatures)
			addFilterPlugin(nodedeclaredfeatures.Name, nodeDeclaredFeaturesFilter)
			addStableFilterPlugin(nodedeclaredfeatures.Name, nodeDeclaredFeaturesFilter)
			addPreFilterPlugin(nodedeclaredfeatures.Name, nodeDeclaredFeaturesFilter)
		} else {
			klog.Errorf("Failed to init %s plugin %v", nodedeclaredfeatures.Name, err)
		}
	}

	pp.FilterPlugins = filterPlugins
	pp.StableFilterPlugins = stableFilterPlugins
	pp.PreFilterPlugins = prefilterPlugins
	pp.PreScorePlugins = preScorePlugins
	pp.ReservePlugins = reservePlugins
	pp.PreBindPlugins = preBindPlugins
	pp.ScorePlugins = scorePlugins
	pp.ScoreWeights = scoreWeights
	pp.FilterOrder = filterOrder
	pp.SimulateFilterOrder = simulateFilterOrder
	pp.StableFilterOrder = stableFilterOrder
	pp.PreFilterOrder = preFilterOrder
	pp.PreScoreOrder = preScoreOrder
	pp.ReserveOrder = reserveOrder
	pp.PreBindOrder = preBindOrder
	pp.ScoreOrder = scoreOrder
}

// Predicate runs all Filter plugins for the given task and node.
func (pp *PredicatesPlugin) Predicate(task *api.TaskInfo, node *api.NodeInfo, state *k8sframework.CycleState) error {
	predicateStatus := make([]*api.Status, 0)
	nodeInfo, err := pp.Handle.SnapshotSharedLister().NodeInfos().Get(node.Name)
	if err != nil {
		klog.V(4).Infof("NodeInfo predicates Task <%s/%s> on Node <%s> failed, node info not found",
			task.Namespace, task.Name, node.Name)
		nodeInfoStatus := &api.Status{
			Code:   api.Error,
			Reason: "node info not found",
			Plugin: pp.Name(),
		}
		predicateStatus = append(predicateStatus, nodeInfoStatus)
		return api.NewFitErrWithStatus(task, node, predicateStatus...)
	}

	if node.Allocatable.MaxTaskNum <= len(nodeInfo.GetPods()) {
		klog.V(4).Infof("NodePodNumber predicates Task <%s/%s> on Node <%s> failed, allocatable <%d>, existed <%d>",
			task.Namespace, task.Name, node.Name, node.Allocatable.MaxTaskNum, len(nodeInfo.GetPods()))
		podsNumStatus := &api.Status{
			Code:                  api.Unschedulable,
			Reason:                api.NodePodNumberExceeded,
			Plugin:                resourcefit.ProviderName,
			InsufficientResources: []string{string(v1.ResourcePods)},
		}
		predicateStatus = append(predicateStatus, podsNumStatus)
	}

	predicateByStablefilter := func(nodeInfo fwk.NodeInfo) ([]*api.Status, bool, error) {
		// Run all stable filter plugins (for cache)
		predicateStatus := make([]*api.Status, 0)

		for _, name := range pp.StableFilterOrder {
			plugin, exists := pp.StableFilterPlugins[name]
			if !exists {
				continue
			}
			if handleSkipPredicatePlugin(state, name) {
				continue
			}
			status := plugin.Filter(context.TODO(), state, task.Pod, nodeInfo)
			filterStatus := api.ConvertPredicateStatus(status)
			if filterStatus.Code != api.Success {
				if filterStatus.Plugin == "" {
					filterStatus.Plugin = name
				}
				predicateStatus = append(predicateStatus, filterStatus)
				if util.ShouldAbort(filterStatus) {
					return predicateStatus, false, fmt.Errorf("plugin %s predicates failed %s", name, status.Message())
				}
			}
		}

		return predicateStatus, true, nil
	}

	// Check PredicateWithCache
	var fit bool
	predicateCacheStatus := make([]*api.Status, 0)
	if pp.enabledPredicates.cacheEnable {
		fit, err = pp.PredicateCache.PredicateWithCache(node.Name, task.Pod)
		if err != nil {
			predicateCacheStatus, fit, _ = predicateByStablefilter(nodeInfo)
			pp.PredicateCache.UpdateCache(node.Name, task.Pod, fit)
		} else {
			if !fit {
				err = fmt.Errorf("plugin equivalence cache predicates failed")
				predicateCacheStatus = append(predicateCacheStatus, &api.Status{
					Code: api.Error, Reason: err.Error(), Plugin: CachePredicate,
				})
			}
		}
	} else {
		predicateCacheStatus, fit, _ = predicateByStablefilter(nodeInfo)
	}

	predicateStatus = append(predicateStatus, predicateCacheStatus...)
	if !fit {
		return api.NewFitErrWithStatus(task, node, predicateStatus...)
	}

	// Run all Filter plugins (except those in StableFilterPlugins)
	for _, name := range pp.FilterOrder {
		plugin, exists := pp.FilterPlugins[name]
		if !exists {
			continue
		}
		// Skip plugins that are already handled in predicateByStablefilter
		if _, isStable := pp.StableFilterPlugins[name]; isStable {
			continue
		}

		// Check if this plugin should be skipped
		if handleSkipPredicatePlugin(state, name) {
			continue
		}

		status := plugin.Filter(context.TODO(), state, task.Pod, nodeInfo)
		filterStatus := api.ConvertPredicateStatus(status)
		if name == dynamicresources.Name {
			// The claims may fit once the devices being released on the node are free.
			filterStatus = pp.draRecheckFilterResult(context.TODO(), task, node, state, filterStatus)
		}
		if filterStatus.Code != api.Success {
			if filterStatus.Plugin == "" {
				filterStatus.Plugin = name
			}
			predicateStatus = append(predicateStatus, filterStatus)
			if util.ShouldAbort(filterStatus) {
				return api.NewFitErrWithStatus(task, node, predicateStatus...)
			}
		}
	}

	if len(predicateStatus) > 0 {
		return api.NewFitErrWithStatus(task, node, predicateStatus...)
	}

	return nil
}

// BatchNodeOrder runs all Score plugins for the given task and nodes.
func (pp *PredicatesPlugin) BatchNodeOrder(task *api.TaskInfo, nodes []fwk.NodeInfo, state *k8sframework.CycleState) (map[string]float64, error) {
	// Preserve the configured plugin order while adapting it to RunScorePlugins' common input.
	preScorePluginEntries := make([]nodescore.PreScorePluginEntry, 0, len(pp.PreScoreOrder))
	for _, name := range pp.PreScoreOrder {
		plugin, exists := pp.PreScorePlugins[name]
		if !exists {
			continue
		}
		preScorePluginEntries = append(preScorePluginEntries, nodescore.PreScorePluginEntry{Name: name, Plugin: plugin})
	}

	scorePluginEntries := make([]nodescore.ScorePluginEntry, 0, len(pp.ScoreOrder))
	for _, name := range pp.ScoreOrder {
		plugin, exists := pp.ScorePlugins[name]
		if !exists {
			continue
		}
		weight := 1
		if w, exists := pp.ScoreWeights[name]; exists {
			weight = w
		}
		scorePluginEntries = append(scorePluginEntries, nodescore.ScorePluginEntry{Name: name, Plugin: plugin, Weight: weight})
	}

	nodeScores, err := nodescore.RunScorePlugins(preScorePluginEntries, scorePluginEntries, state, task.Pod, nodes)
	if err != nil {
		return nil, err
	}
	klog.V(4).Infof("Batch Total Score for task %s/%s is: %v", task.Namespace, task.Name, nodeScores)
	return nodeScores, nil
}

// onAllocate adds a task to the predicates node info once it is placed on a node.
//
// A task that is restored after a rolled-back eviction is still bound to the node:
// its volumes and claims were never released, so this cycle has no prefilter state
// to reserve against. Reserving it again fails with "not found" and returns before
// the pod is added back, which leaves the victim missing from the node info used by
// later predicates and by node scoring.
//
// The same task also comes back with its device accounting already restored:
// Statement.unevict calls NodeInfo.UpdateTask before it fires this event, and
// UpdateTask's AddTask puts the pod back on the device its gpu-index annotation
// names. Allocating it again would place the pod on a second device, so the shared
// device plugins are skipped for a restore as well.
func (pp *PredicatesPlugin) onAllocate(ssn *framework.Session, event *framework.Event) {
	klog.V(4).Infoln("predicates, allocate", event.Task.NodeName)
	pod := ssn.PodLister.UpdateTask(event.Task, event.Task.NodeName)
	nodeName := event.Task.NodeName
	node, err := pp.Handle.SnapshotSharedLister().NodeInfos().Get(nodeName)
	if err != nil {
		klog.Errorf("predicates, get node %s info failed: %v", nodeName, err)
		return
	}
	nodeInfo, ok := ssn.Nodes[nodeName]
	if !ok {
		klog.Errorf("Failed to get node %s info from cache", nodeName)
		return
	}
	if !event.Restore {
		// run reserve plugins
		pp.runReservePlugins(ssn, event)
		if event.Err != nil {
			return
		}
		//predicate gpu sharing
		for _, val := range api.RegisteredDevices {
			if devices, ok := nodeInfo.Others[val].(api.Devices); ok {
				if api.IsNilDevice(devices) {
					continue
				}
				if !devices.HasDeviceRequest(pod) {
					continue
				}

				reservation, err := devices.Allocate(ssn.KubeClient(), pod)
				if err != nil {
					klog.Errorf("AllocateToPod failed %s", err.Error())
					event.Err = err
					return
				}
				if reservation != nil && len(reservation.Annotations) > 0 {
					event.Task.MergePodAnnotations(reservation.Annotations)
				}
			} else {
				klog.Warningf("Devices %s assertion conversion failed, skip", val)
			}
		}
	}
	// ignore this err since apiserver doesn't properly validate affinity terms
	// and we can't fix the validation for backwards compatibility.
	podInfo, _ := k8sframework.NewPodInfo(pod)
	node.AddPodInfo(podInfo)
	if snapshot, ok := pp.Handle.SnapshotSharedLister().(*k8s.Snapshot); ok {
		snapshot.UpdateNodeAffinityLists(nodeName)
	}
	klog.V(4).Infof("predicates, update pod %s/%s allocate to node [%s]", pod.Namespace, pod.Name, nodeName)
}

func (pp *PredicatesPlugin) runReservePlugins(ssn *framework.Session, event *framework.Event) {
	state := ssn.GetCycleState(event.Task.UID)

	for _, name := range pp.ReserveOrder {
		plugin, exists := pp.ReservePlugins[name]
		if !exists {
			continue
		}
		var status *fwk.Status
		if name == dynamicresources.Name && event.Task.Status == api.Pipelined {
			// Devices which are still being released cannot be reserved upstream.
			status = pp.draReservePipelined(ssn, event.Task, state, plugin)
		} else {
			status = plugin.Reserve(context.TODO(), state, event.Task.Pod, event.Task.Pod.Spec.NodeName)
		}
		if !status.IsSuccess() {
			klog.Errorf("Reserve plugin %s failed for pod %s/%s: %v", name, event.Task.Namespace, event.Task.Name, status.AsError())
			event.Err = status.AsError()
			return
		}
	}
}

func (pp *PredicatesPlugin) runUnReservePlugins(ssn *framework.Session, event *framework.Event) {
	state := ssn.GetCycleState(event.Task.UID)
	pp.runUnreservePluginsWithState(context.TODO(), state, event.Task.Pod, event.Task.Pod.Spec.NodeName)
	// Undo draReservePipelined.
	pp.draPipelined.drop(event.Task.UID)
}

func (pp *PredicatesPlugin) runUnreservePluginsWithState(ctx context.Context, state *k8sframework.CycleState, pod *v1.Pod, nodeName string) {
	for i := len(pp.ReserveOrder) - 1; i >= 0; i-- {
		plugin, exists := pp.ReservePlugins[pp.ReserveOrder[i]]
		if !exists {
			continue
		}
		plugin.Unreserve(ctx, state, pod, nodeName)
	}
}

// needsPreBind judges whether the pod needs set up extension information in bind context
// to execute extra extension points like PreBind.
// Currently, if a pod has any of the following resources, we assume that the pod needs to pass extension information:
// 1. With volumes (for VolumeBinding plugin)
// 2. With resourceClaims (for DRA plugin)
// 3. With extended resources mapped to a DeviceClass (for DRA plugin, KEP-5004): the DRA plugin
// creates the ResourceClaim for them in PreBind, so these pods need PreBind even without resourceClaims.
// If a pod doesn't contain any of the above resources, the pod doesn't need to set up extension information in bind context.
func (pp *PredicatesPlugin) needsPreBind(task *api.TaskInfo) bool {
	// Check if pod has volumes that need binding (only when VolumeBinding is enabled)
	if pp.enabledPredicates.volumeBindingEnable {
		for _, vol := range task.Pod.Spec.Volumes {
			if vol.PersistentVolumeClaim != nil || vol.Ephemeral != nil {
				return true
			}
		}
	}

	// Check if pod has resource claims (only when DRA is enabled)
	if pp.enabledPredicates.dynamicResourceAllocationEnable {
		if len(task.Pod.Spec.ResourceClaims) > 0 {
			return true
		}
		// The node is not checked: when the node serves the resource through a device plugin,
		// the DRA plugin has no claim to create and its PreBind returns early.
		if pp.features.EnableDRAExtendedResource && pp.draExtendedResources != nil {
			for name := range task.Resreq.ScalarResources {
				if _, ok := pp.draExtendedResources.ScalarResources[name]; ok {
					return true
				}
			}
		}
	}

	return false
}

func (pp *PredicatesPlugin) PreBind(ctx context.Context, bindCtx *cache.BindContext) error {
	if !pp.needsPreBind(bindCtx.TaskInfo) {
		return nil
	}

	state := bindCtx.Extensions[pp.Name()].(*BindContextExtension).State

	// Run all PreBind plugins
	for _, name := range pp.PreBindOrder {
		plugin, exists := pp.PreBindPlugins[name]
		if !exists {
			continue
		}
		status := plugin.PreBind(ctx, state, bindCtx.TaskInfo.Pod, bindCtx.TaskInfo.Pod.Spec.NodeName)
		if !status.IsSuccess() {
			klog.Errorf("PreBind plugin %s failed for pod %s/%s: %v", name, bindCtx.TaskInfo.Namespace, bindCtx.TaskInfo.Name, status.AsError())
			return status.AsError()
		}
	}

	return nil
}

func (pp *PredicatesPlugin) PreBindRollBack(ctx context.Context, bindCtx *cache.BindContext) {
	if !pp.needsPreBind(bindCtx.TaskInfo) {
		return
	}

	state := bindCtx.Extensions[pp.Name()].(*BindContextExtension).State
	pp.runUnreservePluginsWithState(ctx, state, bindCtx.TaskInfo.Pod, bindCtx.TaskInfo.Pod.Spec.NodeName)
}

func (pp *PredicatesPlugin) SetupBindContextExtension(state *k8sframework.CycleState, bindCtx *cache.BindContext) {
	if !pp.needsPreBind(bindCtx.TaskInfo) {
		return
	}

	bindCtx.Extensions[pp.Name()] = &BindContextExtension{State: state}
}

func handleSkipPredicatePlugin(state fwk.CycleState, pluginName string) bool {
	return state.GetSkipFilterPlugins().Has(pluginName)
}

func handleSkipPrePredicatePlugin(status *fwk.Status, state *k8sframework.CycleState, task *api.TaskInfo, pluginName string) error {
	if state.GetSkipFilterPlugins() == nil {
		state.SetSkipFilterPlugins(sets.New[string]())
	}

	if status.IsSkip() {
		state.GetSkipFilterPlugins().Insert(pluginName)
		klog.V(5).Infof("The predicate of plugin %s will skip execution for pod <%s/%s>, because the status returned by pre-predicate is skip",
			pluginName, task.Namespace, task.Name)
		return nil
	}

	if status.IsSuccess() {
		// In one session, allocate and preempt can run PreFilter for the same pending task
		// using the same CycleState. If an RWOP claim was free during allocate but is now
		// in use, the earlier Skip would suppress the Filter that checks the conflict.
		state.GetSkipFilterPlugins().Delete(pluginName)
		return nil
	}

	if status.Code() == fwk.Unschedulable || status.Code() == fwk.UnschedulableAndUnresolvable {
		// Preserve the rejecting plugin so its events can trigger a retry.
		return &api.PrePredicateError{
			Plugin: pluginName,
			Reason: fmt.Sprintf("plugin %s pre-predicates failed %s", pluginName, status.Message()),
		}
	}

	// Other errors such as fwk.Error, we should return an error to stop scheduling and log the error.
	return fmt.Errorf("plugin %s pre-predicates failed %s", pluginName, status.Message())
}

// OnSessionClose releases the reservations of tasks that were placed but not dispatched for binding,
// e.g. when the gang is only pipelined. The placement is dropped with the session, while reservations
// live in caches shared across sessions. Dispatched tasks are in Binding status and are left alone:
// their reservations are released by PreBind or PreBindRollBack.
func (pp *PredicatesPlugin) OnSessionClose(ssn *framework.Session) {
	if len(pp.ReservePlugins) == 0 {
		return
	}

	for _, job := range ssn.Jobs {
		for _, status := range []api.TaskStatus{api.Allocated, api.Pipelined} {
			for _, task := range job.TaskStatusIndex[status] {
				pp.runUnReservePlugins(ssn, &framework.Event{Task: task})
			}
		}
	}
}

// ResetVolumeBindingPluginForTest resets the volumeBindingPluginInstance and volumeBindingPluginOnce for testing purposes only.
// This function is necessary because volumeBindingPluginInstance is a global variable initialized with sync.Once,
// which ensures it's only initialized once. However, in test environments, especially when running multiple tests that use the predicates plugin,
// we need to reset this instance to ensure each test has a clean state with its own PVC/PV configurations.
// Without this reset, tests that run later would use the volumeBindingPlugin instance initialized by earlier tests,
// which may not have the correct PVC/PV information for the current test, leading to failures.
//
// WARNING: This function should NEVER be used in production code, only in tests.
func ResetVolumeBindingPluginForTest() {
	volumeBindingPluginInstance = nil
	volumeBindingPluginOnce = sync.Once{}
}
