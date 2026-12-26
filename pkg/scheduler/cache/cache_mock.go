/*
Copyright 2023 The Volcano Authors.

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
	"math"
	"os"
	"strconv"

	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"
	resourceslicetracker "k8s.io/dynamic-resource-allocation/resourceslice/tracker"
	"k8s.io/klog/v2"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/util/assumecache"

	fakevcClient "volcano.sh/apis/pkg/client/clientset/versioned/fake"
	"volcano.sh/volcano/cmd/scheduler/app/options"
	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
	schedulercache "volcano.sh/volcano/pkg/schedulercommon/cache"
)

// NewCustomMockSchedulerCache returns a mock scheduler cache with custom interface
func NewCustomMockSchedulerCache(schedulerName string,
	binder Binder,
	evictor Evictor,
	statusUpdater StatusUpdater,
	PodGroupBinder BatchBinder,
	recorder record.EventRecorder,
) *SchedulerCache {
	options.Default() // init options first because cache may reference server opts in options
	msc := newMockSchedulerCache(schedulerName)
	// add all events handlers
	msc.addEventHandler()
	msc.Recorder = recorder
	msc.Binder = binder
	msc.Evictor = evictor
	msc.StatusUpdater = statusUpdater
	msc.PodGroupBinder = PodGroupBinder
	checkAndSetDefaultInterface(msc)
	msc.HyperNodesInfo = schedulingapi.NewHyperNodesInfo(msc.nodeInformer.Lister())
	return msc
}

// NewDefaultMockSchedulerCache returns a mock scheduler cache with interface mocked with default fake clients
// Notes that default events recorder's buffer only has a length 100;
// when use it do performance test, should use a &FakeRecorder{} without length limit to avoid block
func NewDefaultMockSchedulerCache(schedulerName string) *SchedulerCache {
	options.Default() // init options first because cache may reference server opts in options
	msc := newMockSchedulerCache(schedulerName)
	// add all events handlers
	msc.addEventHandler()
	checkAndSetDefaultInterface(msc)
	msc.HyperNodesInfo = schedulingapi.NewHyperNodesInfo(msc.nodeInformer.Lister())
	return msc
}

// ShutdownMockSchedulerCache releases the workqueues created by the mock cache
// constructors. Call it after closing all Sessions using the cache. Closing a
// Session alone does not stop these queues or their background goroutines.
func ShutdownMockSchedulerCache(sc *SchedulerCache) {
	sc.errTasks.ShutDown()
	sc.nodeQueue.ShutDown()
	sc.DeletedJobs.ShutDown()
	sc.hyperNodesQueue.ShutDown()
}

func checkAndSetDefaultInterface(sc *SchedulerCache) {
	if sc.Recorder == nil {
		sc.Recorder = record.NewFakeRecorder(100) // to avoid blocking, we can pass in &FakeRecorder{} to NewCustomMockSchedulerCache
	}
	if sc.Binder == nil {
		sc.Binder = &DefaultBinder{
			kubeclient: sc.kubeClient,
			recorder:   sc.Recorder,
		}
	}
	if sc.Evictor == nil {
		sc.Evictor = &defaultEvictor{
			kubeclient: sc.kubeClient,
			recorder:   sc.Recorder,
		}
	}
	if sc.StatusUpdater == nil {
		sc.StatusUpdater = &defaultStatusUpdater{
			kubeclient: sc.kubeClient,
			vcclient:   sc.vcClient,
		}
	}
	if sc.PodGroupBinder == nil {
		sc.PodGroupBinder = &podgroupBinder{
			kubeclient: sc.kubeClient,
			vcclient:   sc.vcClient,
		}
	}
}

func getNodeWorkers() uint32 {
	if options.ServerOpts != nil && options.ServerOpts.NodeWorkerThreads > 0 {
		return options.ServerOpts.NodeWorkerThreads
	}
	threads, err := strconv.Atoi(os.Getenv("NODE_WORKER_THREADS"))
	if err == nil && threads > 0 && threads <= math.MaxUint32 {
		return uint32(threads)
	}
	return 2 //default 2
}

// newMockSchedulerCache init the mock scheduler cache structure
func newMockSchedulerCache(schedulerName string) *SchedulerCache {
	msc := &SchedulerCache{
		Jobs:                   make(map[schedulingapi.JobID]*schedulingapi.JobInfo),
		Nodes:                  make(map[string]*schedulingapi.NodeInfo),
		Queues:                 make(map[schedulingapi.QueueID]*schedulingapi.QueueInfo),
		PriorityClasses:        make(map[string]*schedulingv1.PriorityClass),
		errTasks:               workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]()),
		nodeQueue:              workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[schedulercache.QueueObjectWrapper]()),
		DeletedJobs:            workqueue.NewTypedRateLimitingQueue[string](workqueue.DefaultTypedControllerRateLimiter[string]()),
		hyperNodesQueue:        workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[schedulercache.QueueObjectWrapper]()),
		kubeClient:             fake.NewSimpleClientset(),
		vcClient:               fakevcClient.NewSimpleClientset(),
		restConfig:             nil,
		defaultQueue:           "default",
		schedulerNames:         []string{schedulerName},
		nodeSelectorLabels:     make(map[string]sets.Empty),
		NamespaceCollection:    make(map[string]*schedulingapi.NamespaceCollection),
		CSINodesStatus:         make(map[string]*schedulingapi.CSINodeStatusInfo),
		imageStates:            make(map[string]*imageState),
		InUseNodesInShard:      sets.Set[string]{},
		shardUpdateCoordinator: NewShardUpdateCoordinator(),
		NodeShards:             make(map[string]*schedulingapi.NodeShardInfo),

		NodeList:       []string{},
		binderRegistry: NewBinderRegistry(),
		resyncPeriod:   0,
	}
	if options.ServerOpts != nil && len(options.ServerOpts.NodeSelector) > 0 {
		msc.updateNodeSelectors(options.ServerOpts.NodeSelector)
	}
	msc.setBatchBindParallel()
	msc.nodeWorkers = getNodeWorkers()
	msc.initMockInformers()

	return msc
}

// initMockInformers initializes the informer factory and DRA manager for mock cache
func (sc *SchedulerCache) initMockInformers() {
	// Initialize informer factory with fake client
	informerFactory := informers.NewSharedInformerFactory(sc.kubeClient, sc.resyncPeriod)
	sc.informerFactory = informerFactory

	// Create node informer
	sc.nodeInformer = informerFactory.Core().V1().Nodes()

	// Create PVC informer (required by addPodCSIVolumesToTask for pods
	// referencing a PersistentVolumeClaim). Materialise via Informer() so
	// SharedInformerFactory.Start actually starts it — matches the real
	// newSchedulerCache wiring.
	sc.pvcInformer = informerFactory.Core().V1().PersistentVolumeClaims()
	sc.pvcInformer.Informer()

	// Initialize DRA manager if feature is enabled
	if utilfeature.DefaultFeatureGate.Enabled(kubefeatures.DynamicResourceAllocation) {
		ctx := context.TODO()
		logger := klog.FromContext(ctx)
		resourceClaimInformer := informerFactory.Resource().V1().ResourceClaims().Informer()
		resourceClaimCache := assumecache.NewAssumeCache(logger, resourceClaimInformer, "ResourceClaim", "", nil)
		sc.resourceClaimCache = resourceClaimCache
		resourceSliceTrackerOpts := resourceslicetracker.Options{
			EnableDeviceTaintRules: utilfeature.DefaultFeatureGate.Enabled(kubefeatures.DRADeviceTaintRules),
			SliceInformer:          informerFactory.Resource().V1().ResourceSlices(),
			KubeClient:             sc.kubeClient,
		}
		// If device taints are disabled, the additional informers are not needed and
		// the tracker turns into a simple wrapper around the slice informer.
		if resourceSliceTrackerOpts.EnableDeviceTaintRules {
			resourceSliceTrackerOpts.TaintInformer = informerFactory.Resource().V1().DeviceTaintRules()
		}
		resourceSliceTracker, err := resourceslicetracker.StartTracker(ctx, resourceSliceTrackerOpts)
		if err != nil {
			klog.V(3).Infof("couldn't start resource slice tracker: %v", err)
		}
		sc.sharedDRAManager = dynamicresources.NewDRAManager(ctx, resourceClaimCache, resourceSliceTracker, informerFactory)
	}
}

// WaitForDeviceClassHandlerSync waits until the DeviceClass event handler has processed the initial
// DeviceClass list, so that nodes have their DRA extended resources (KEP-5004) before a session opens.
// The real scheduler gets the same guarantee from WaitForHandlerSync.
func (sc *SchedulerCache) WaitForDeviceClassHandlerSync(stopCh <-chan struct{}) bool {
	handler, ok := sc.registeredHandlers["deviceClass"]
	if !ok {
		return true
	}
	return cache.WaitForCacheSync(stopCh, handler.HasSynced)
}
