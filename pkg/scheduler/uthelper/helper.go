/*
Copyright 2024 The Volcano Authors.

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

package uthelper

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync/atomic"
	"time"

	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"

	"volcano.sh/apis/pkg/apis/scheduling"
	vcapisv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	topologyv1alpha1 "volcano.sh/apis/pkg/apis/topology/v1alpha1"
	"volcano.sh/volcano/pkg/scheduler/api"
	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/scheduler/util"
)

func init() {
	metrics.InitKubeSchedulerRelatedMetrics()
}

// RegisterPlugins plugins
func RegisterPlugins(plugins map[string]framework.PluginBuilder) {
	for name, plugin := range plugins {
		framework.RegisterPluginBuilder(name, plugin)
	}
}

// TestCommonStruct is the most common used resource when do UT
// others can wrap it in a new struct
type TestCommonStruct struct {
	// Name test case name
	Name string
	// Plugins plugins for each case
	Plugins map[string]framework.PluginBuilder
	// Resource objects that need to be added to schedulercache
	Pods                      []*v1.Pod
	Nodes                     []*v1.Node
	HyperNodesSetByTier       map[int]sets.Set[string]
	HyperNodes                map[string]sets.Set[string]
	HyperNodesMap             map[string]*api.HyperNodeInfo
	HyperNodesTierNameMap     api.HyperNodeTierNameMap
	RealNodesList             map[string][]*api.NodeInfo
	HyperNodesReadyToSchedule bool
	PodGroups                 []*vcapisv1.PodGroup
	Queues                    []*vcapisv1.Queue
	PriClass                  []*schedulingv1.PriorityClass
	ResourceQuotas            []*v1.ResourceQuota
	PVs                       []*v1.PersistentVolume
	PVCs                      []*v1.PersistentVolumeClaim
	SCs                       []*storagev1.StorageClass
	// DRA related resources
	ResourceSlices []*resourcev1.ResourceSlice
	DeviceClasses  []*resourcev1.DeviceClass
	ResourceClaims []*resourcev1.ResourceClaim
	// ExpectBindMap the expected bind results.
	// bind results: ns/podName -> nodeName
	ExpectBindMap map[string]string
	// ExpectPipeLined the expected pipelined results.
	// pipelined results: map[jobID][]{nodeName}
	ExpectPipeLined map[string][]string
	// ExpectEvicted the expected evicted results.
	// evicted pods list of ns/podName
	ExpectEvicted []string
	// ExpectStatus the expected final podgroup status.
	ExpectStatus map[api.JobID]scheduling.PodGroupPhase
	// ExpectTaskStatusNums represents the expected number map of various TaskStatuses in podgroup
	ExpectTaskStatusNums map[api.JobID]map[schedulingapi.TaskStatus]int
	// ExpectBindsNum the expected bind events numbers.
	ExpectBindsNum int
	// ExpectEvictNum the expected evict events numbers, include preempted and reclaimed evict events
	ExpectEvictNum int

	ExpectBindNumsInHyperNode []int

	// MinimalBindCheck true will only check both bind num, false by default.
	MinimalBindCheck bool

	// BindTimeout is how long CheckBind waits for each expected bind request, 300ms by default.
	BindTimeout time.Duration

	// Shard test configuration (optional). When NodesInShard is non-nil/non-empty,
	// RegisterSession caller should set options.ServerOpts and ssn.NodesInShard after session is created.
	ShardingMode string
	ShardName    string
	NodesInShard []string

	// fake interface instance when check results need
	stop       chan struct{}
	binder     cache.Binder
	evictor    cache.Evictor
	stsUpdator cache.StatusUpdater
	ssn        *framework.Session // store opened session
}

var _ Interface = &TestCommonStruct{}

// RegisterSession opens a Session with the supplied scheduler configuration and options.
func (test *TestCommonStruct) RegisterSession(tiers []conf.Tier, config []conf.Configuration, opts ...framework.SessionOption) *framework.Session {
	schedulerCache := test.createSchedulerCache()
	RegisterPlugins(test.Plugins)
	test.ssn = framework.OpenSession(schedulerCache, tiers, config, opts...)
	return test.ssn
}

// createSchedulerCache create scheduler cache
func (test *TestCommonStruct) createSchedulerCache() *cache.SchedulerCache {
	binder := util.NewFakeBinder(0)
	evictor := util.NewFakeEvictor(0)
	test.stsUpdator = &util.FakeStatusUpdater{}
	test.binder = binder
	test.evictor = evictor
	test.stop = make(chan struct{})
	// Create scheduler cache with self-defined binder and evictor
	schedulerCache := cache.NewCustomMockSchedulerCache("utmock-scheduler", binder, evictor, test.stsUpdator, nil, nil)

	// Initial provisioning resources
	kubeClient := schedulerCache.Client()
	for _, sc := range test.SCs {
		kubeClient.StorageV1().StorageClasses().Create(context.Background(), sc, metav1.CreateOptions{})
	}
	for _, pv := range test.PVs {
		kubeClient.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{})
	}
	for _, pvc := range test.PVCs {
		kubeClient.CoreV1().PersistentVolumeClaims(pvc.Namespace).Create(context.Background(), pvc, metav1.CreateOptions{})
	}
	for _, dc := range test.DeviceClasses {
		kubeClient.ResourceV1().DeviceClasses().Create(context.Background(), dc, metav1.CreateOptions{})
	}
	for _, rc := range test.ResourceClaims {
		kubeClient.ResourceV1().ResourceClaims(rc.Namespace).Create(context.Background(), rc, metav1.CreateOptions{})
	}
	for _, rs := range test.ResourceSlices {
		kubeClient.ResourceV1().ResourceSlices().Create(context.Background(), rs, metav1.CreateOptions{})
	}
	// need to immediately run the cache to make sure the resources are added
	schedulerCache.Run(test.stop)
	schedulerCache.WaitForCacheSync(test.stop)
	test.waitForDRACaches(schedulerCache)
	// Nodes get the DRA extended resources from the DeviceClass event handler.
	schedulerCache.WaitForDeviceClassHandlerSync(test.stop)

	for _, node := range test.Nodes {
		schedulerCache.AddOrUpdateNode(node)
	}
	for _, pod := range test.Pods {
		schedulerCache.AddPod(pod)
	}
	for _, pg := range test.PodGroups {
		schedulerCache.AddPodGroupV1beta1(pg)
	}
	for _, queue := range test.Queues {
		schedulerCache.AddQueueV1beta1(queue)
	}
	for _, pc := range test.PriClass {
		schedulerCache.AddPriorityClass(pc)
	}
	for _, rq := range test.ResourceQuotas {
		schedulerCache.AddResourceQuota(rq)
	}
	ready := new(atomic.Bool)
	ready.Store(true)
	for _, hni := range test.HyperNodesMap {
		if hni.HyperNode == nil {
			continue
		}
		for _, member := range hni.HyperNode.Spec.Members {
			if member.Type != topologyv1alpha1.MemberTypeHyperNode {
				continue
			}
			if member.Selector.ExactMatch == nil { // todo support other selector method
				continue
			}
			child := member.Selector.ExactMatch.Name
			hni.Children.Insert(child)
			if childInfo, found := test.HyperNodesMap[child]; found {
				childInfo.Parent = hni.Name
			}
		}
	}
	schedulerCache.HyperNodesInfo = schedulingapi.NewHyperNodesInfoWithCache(test.HyperNodesMap, test.HyperNodesSetByTier, test.HyperNodes, ready)

	return schedulerCache
}

// waitForDRACaches waits until the DRA caches have the ResourceClaims, their
// allocated devices and the ResourceSlices of the test. They are filled by
// informer event handlers, which WaitForCacheSync does not wait for. A pod
// added too early does not find its ResourceClaim and is dropped.
func (test *TestCommonStruct) waitForDRACaches(schedulerCache *cache.SchedulerCache) {
	mgr := schedulerCache.SharedDRAManager()
	if mgr == nil || (len(test.ResourceClaims) == 0 && len(test.ResourceSlices) == 0) {
		return
	}
	synced := func(context.Context) (bool, error) {
		resourceSlices, err := mgr.ResourceSlices().ListWithDeviceTaintRules()
		if err != nil || len(resourceSlices) < len(test.ResourceSlices) {
			return false, nil
		}
		allocated, err := mgr.ResourceClaims().ListAllAllocatedDevices()
		if err != nil {
			return false, nil
		}
		for _, claim := range test.ResourceClaims {
			if _, err := mgr.ResourceClaims().Get(claim.Namespace, claim.Name); err != nil {
				return false, nil
			}
			if claim.Status.Allocation == nil {
				continue
			}
			for _, result := range claim.Status.Allocation.Devices.Results {
				// Devices with admin access or shares are tracked elsewhere.
				if ptr.Deref(result.AdminAccess, false) || result.ShareID != nil {
					continue
				}
				if !allocated.Has(structured.MakeDeviceID(result.Driver, result.Pool, result.Device)) {
					return false, nil
				}
			}
		}
		return true, nil
	}
	if err := wait.PollUntilContextTimeout(context.Background(), time.Millisecond, 10*time.Second, true, synced); err != nil {
		klog.Errorf("The DRA caches did not catch up with the test resources: %v", err)
	}
}

// Run choose to run passed in actions; if no actions provided, will panic
func (test *TestCommonStruct) Run(actions []framework.Action) {
	if len(actions) == 0 {
		panic("no actions provided, please specify a list of actions to execute")
	}

	// registry actions in conf variables
	conf.EnabledActionMap = make(map[string]bool, len(actions))
	for _, action := range actions {
		conf.EnabledActionMap[action.Name()] = true
	}

	for _, action := range actions {
		action.Initialize()
		action.Execute(test.ssn)
		action.UnInitialize()
	}
}

// Close do release resource and clean up
func (test *TestCommonStruct) Close() {
	framework.CloseSession(test.ssn)
	framework.CleanupPluginBuilders()
	close(test.stop)
}

// CheckAll checks all the need status
func (test *TestCommonStruct) CheckAll(caseIndex int) (err error) {
	// update all jobs' status
	ju := framework.NewJobUpdater(test.ssn)
	ju.UpdateAll()

	if err = test.CheckBind(caseIndex); err != nil {
		return
	}
	if err = test.CheckEvict(caseIndex); err != nil {
		return
	}
	if err = test.CheckPipelined(caseIndex); err != nil {
		return
	}
	if err = test.CheckTaskStatusNums(caseIndex); err != nil {
		return
	}
	return test.CheckPGStatus(caseIndex)
}

// CheckBind check expected bind result
func (test *TestCommonStruct) CheckBind(caseIndex int) error {
	if test.ExpectBindsNum != len(test.ExpectBindMap) && !test.MinimalBindCheck {
		return fmt.Errorf("invalid setting for binding check: want bind count %d, want bind result length %d", test.ExpectBindsNum, len(test.ExpectBindMap))
	}

	binder := test.binder.(*util.FakeBinder)
	bindTimeout := test.BindTimeout
	if bindTimeout == 0 {
		bindTimeout = 300 * time.Millisecond
	}
	for i := 0; i < test.ExpectBindsNum; i++ {
		select {
		case <-binder.Channel:
		case <-time.After(bindTimeout):
			return fmt.Errorf("failed to get Bind request in case %d(%s)", caseIndex, test.Name)
		}
	}

	// in case expected test.BindsNum is 0, but actually there is a binding and wait the binding goroutine to run
	select {
	case <-time.After(300 * time.Millisecond):
	case key := <-binder.Channel:
		return fmt.Errorf("unexpect binding %s in case %d(%s)", key, caseIndex, test.Name)
	}

	if test.MinimalBindCheck {
		return nil
	}

	binds := binder.Binds()
	if len(test.ExpectBindMap) != len(binds) {
		return fmt.Errorf("case %d(%s) check bind: \nwant: %v\n got %v ", caseIndex, test.Name, test.ExpectBindMap, binds)
	}
	for key, value := range test.ExpectBindMap {
		got := binds[key]
		if value != got {
			return fmt.Errorf("case %d(%s)  check bind: \nwant: %v->%v\n got: %v->%v ", caseIndex, test.Name, key, value, key, got)
		}
	}
	return nil
}

// CheckEvict check the evicted result
func (test *TestCommonStruct) CheckEvict(caseIndex int) error {
	if test.ExpectEvictNum != len(test.ExpectEvicted) {
		return fmt.Errorf("invalid setting for evicting check: want evict count %d, want evict result length %d", test.ExpectEvictNum, len(test.ExpectEvicted))
	}
	evictor := test.evictor.(*util.FakeEvictor)
	for i := 0; i < test.ExpectEvictNum; i++ {
		select {
		case <-evictor.Channel:
		case <-time.After(300 * time.Millisecond):
			return fmt.Errorf("failed to get Evict request in case %d(%s)", caseIndex, test.Name)
		}
	}

	// in case expected test.EvictNum is 0, but actually there is an evicting and wait the evicting goroutine to run
	select {
	case <-time.After(50 * time.Millisecond):
	case key := <-evictor.Channel:
		return fmt.Errorf("unexpect evicted %s in case %d(%s)", key, caseIndex, test.Name)
	}

	evicts := evictor.Evicts()
	if len(test.ExpectEvicted) != len(evicts) {
		return fmt.Errorf("case %d(%s) check evict: \nwant: %v\n got %v ", caseIndex, test.Name, test.ExpectEvicted, evicts)
	}

	expect := map[string]int{} // evicted number
	got := map[string]int{}
	for _, v := range test.ExpectEvicted {
		expect[v]++
	}
	for _, v := range evicts {
		got[v]++
	}

	if !equality.Semantic.DeepEqual(expect, got) {
		return fmt.Errorf("case %d(%s) check evict: \nwant: %v\n got: %v ", caseIndex, test.Name, expect, got)
	}
	return nil
}

func (test *TestCommonStruct) CheckTaskStatusNums(caseIndex int) error {
	ssn := test.ssn
	for jobID, taskStatusMap := range test.ExpectTaskStatusNums {
		job := ssn.Jobs[jobID]
		if job == nil {
			return fmt.Errorf("case %d(%s) check podgroup status, job <%v> doesn't exist in session", caseIndex, test.Name, jobID)
		}
		for status, expectNum := range taskStatusMap {
			if expectNum != len(job.TaskStatusIndex[status]) {
				return fmt.Errorf("case %d(%s) check podgroup <%v> task status %v: want %d, got %d", caseIndex, test.Name, jobID, status, expectNum, len(job.TaskStatusIndex[status]))
			}
		}
	}
	return nil
}

// CheckPGStatus check job's podgroups status
func (test *TestCommonStruct) CheckPGStatus(caseIndex int) error {
	ssn := test.ssn
	for jobID, phase := range test.ExpectStatus {
		job := ssn.Jobs[jobID]
		if job == nil {
			return fmt.Errorf("case %d(%s) check podgroup status, job <%v> doesn't exist in session", caseIndex, test.Name, jobID)
		}
		got := job.PodGroup.Status.Phase
		if phase != got {
			return fmt.Errorf("case %d(%s) check podgroup <%v> status:\n want: %v, got: %v", caseIndex, test.Name, jobID, phase, got)
		}
	}
	return nil
}

// CheckPipelined checks pipeline results
func (test *TestCommonStruct) CheckPipelined(caseIndex int) error {
	ssn := test.ssn
	for jobID, nodes := range test.ExpectPipeLined {
		job := ssn.Jobs[api.JobID(jobID)]
		if job == nil {
			return fmt.Errorf("case %d(%s) check pipeline, job <%v> doesn't exist in session", caseIndex, test.Name, jobID)
		}
		pipeLined := job.TaskStatusIndex[api.Pipelined]
		if len(pipeLined) == 0 {
			return fmt.Errorf("case %d(%s) check pipeline, want pipelined job: %v, actually, no tasks pipelined to nodes %v", caseIndex, test.Name, jobID, nodes)
		}
		for _, task := range pipeLined {
			if !Contains(nodes, task.NodeName) {
				return fmt.Errorf("case %d(%s) check pipeline: actual: %v->%v, want: %v->%v", caseIndex, test.Name, task.Name, task.NodeName, task.Name, nodes)
			}
		}
	}
	return nil
}

// CheckBind check expected bind result
func (test *TestCommonStruct) CheckBindInHyperNode(caseIndex int) error {
	binder := test.binder.(*util.FakeBinder)
	for i := 0; i < test.ExpectBindsNum; i++ {
		select {
		case <-binder.Channel:
		case <-time.After(300 * time.Millisecond):
			return fmt.Errorf("failed to get Bind request in case %d(%s)", caseIndex, test.Name)
		}
	}

	// in case expected test.BindsNum is 0, but actually there is a binding and wait the binding goroutine to run
	select {
	case <-time.After(300 * time.Millisecond):
	case key := <-binder.Channel:
		return fmt.Errorf("unexpect binding %s in case %d(%s)", key, caseIndex, test.Name)
	}

	if test.MinimalBindCheck {
		return nil
	}

	binds := binder.Binds()

	if test.ExpectBindsNum != len(binds) {
		return fmt.Errorf("invalid setting for binding check: want bind count %d, want bind result length %d", test.ExpectBindsNum, len(binds))
	}

	realHyperNode := make(map[string]int, 0)
	for _, node := range binds {
		hyperNode := util.FindHyperNodeForNode(node, test.ssn.RealNodesList, test.ssn.HyperNodesTiers, test.ssn.HyperNodesSetByTier)
		realHyperNode[hyperNode] += 1
	}

	actualBindNums := make([]int, 0, len(realHyperNode))
	for _, value := range realHyperNode {
		actualBindNums = append(actualBindNums, value)
	}
	sort.Ints(actualBindNums)

	if !slices.Equal(actualBindNums, test.ExpectBindNumsInHyperNode) {
		return fmt.Errorf("case %d(%s) check bind: \nwant: %v\n got: %v ", caseIndex, test.Name, test.ExpectBindNumsInHyperNode, actualBindNums)
	}

	return nil
}
