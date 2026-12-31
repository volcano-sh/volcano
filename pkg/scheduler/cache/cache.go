/*
 Copyright 2021 The Volcano Authors.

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
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/informers"
	infov1 "k8s.io/client-go/informers/core/v1"
	schedv1 "k8s.io/client-go/informers/scheduling/v1"
	storagev1 "k8s.io/client-go/informers/storage/v1"
	"k8s.io/client-go/kubernetes"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	resourceslicetracker "k8s.io/dynamic-resource-allocation/resourceslice/tracker"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"
	kubefeatures "k8s.io/kubernetes/pkg/features"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/kubernetes/pkg/scheduler/util/assumecache"
	"stathat.com/c/consistent"

	batch "volcano.sh/apis/pkg/apis/batch/v1alpha1"
	"volcano.sh/apis/pkg/apis/scheduling"
	schedulingscheme "volcano.sh/apis/pkg/apis/scheduling/scheme"
	vcv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	vcclient "volcano.sh/apis/pkg/client/clientset/versioned"
	"volcano.sh/apis/pkg/client/clientset/versioned/scheme"
	vcinformer "volcano.sh/apis/pkg/client/informers/externalversions"
	cpuinformerv1 "volcano.sh/apis/pkg/client/informers/externalversions/nodeinfo/v1alpha1"
	vcinformerv1 "volcano.sh/apis/pkg/client/informers/externalversions/scheduling/v1beta1"
	shardinformerv1alpha1 "volcano.sh/apis/pkg/client/informers/externalversions/shard/v1alpha1"
	topologyinformerv1alpha1 "volcano.sh/apis/pkg/client/informers/externalversions/topology/v1alpha1"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/features"
	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/scheduler/metrics/source"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	schedulercache "volcano.sh/volcano/pkg/schedulercommon/cache"
	"volcano.sh/volcano/pkg/util"
)

const (
	// default interval for sync data from metrics server, the value is 30s
	defaultMetricsInternal = 30 * time.Second

	handlerSyncPollPeriod = 100 * time.Millisecond
)

func init() {
	schemeBuilder := runtime.SchemeBuilder{
		v1.AddToScheme,
	}

	utilruntime.Must(schemeBuilder.AddToScheme(scheme.Scheme))
}

// Option configures optional SchedulerCache dependencies.
type Option func(*SchedulerCache)

// WithUnschedulableJobCache configures the JobCache that receives informer events.
func WithUnschedulableJobCache(jobCache *unschedulable.JobCache) Option {
	return func(cache *SchedulerCache) {
		cache.unschedulableJobCache = jobCache
	}
}

// New returns the Scheduler cache interface.
func New(config *rest.Config, schedulerNames []string, defaultQueue string, nodeSelectors []string, nodeWorkers uint32, resyncPeriod time.Duration, resourceSyncTimeout time.Duration, cacheOptions ...Option) Cache {
	return newSchedulerCache(config, schedulerNames, defaultQueue, nodeSelectors, nodeWorkers, resyncPeriod, resourceSyncTimeout, cacheOptions...)
}

// SchedulerCache cache for the kube batch
type SchedulerCache struct {
	sync.Mutex

	kubeClient   kubernetes.Interface
	restConfig   *rest.Config
	vcClient     vcclient.Interface
	defaultQueue string
	// schedulerName is the name for volcano scheduler
	schedulerNames     []string
	nodeSelectorLabels map[string]sets.Empty
	metricsConf        map[string]string

	resyncPeriod                  time.Duration
	podInformer                   infov1.PodInformer
	nodeInformer                  infov1.NodeInformer
	hyperNodeInformer             topologyinformerv1alpha1.HyperNodeInformer
	podGroupInformerV1beta1       vcinformerv1.PodGroupInformer
	queueInformerV1beta1          vcinformerv1.QueueInformer
	namespaceQueueInformerV1beta1 vcinformerv1.NamespaceQueueInformer
	pvInformer                    infov1.PersistentVolumeInformer
	pvcInformer                   infov1.PersistentVolumeClaimInformer
	scInformer                    storagev1.StorageClassInformer
	vaInformer                    storagev1.VolumeAttachmentInformer
	pcInformer                    schedv1.PriorityClassInformer
	quotaInformer                 infov1.ResourceQuotaInformer
	csiNodeInformer               storagev1.CSINodeInformer
	csiDriverInformer             storagev1.CSIDriverInformer
	csiStorageCapacityInformer    storagev1.CSIStorageCapacityInformer
	cpuInformer                   cpuinformerv1.NumatopologyInformer
	nodeShardInformer             shardinformerv1alpha1.NodeShardInformer

	Binder         Binder
	Evictor        Evictor
	StatusUpdater  StatusUpdater
	PodGroupBinder BatchBinder

	Recorder record.EventRecorder

	Jobs                 map[schedulingapi.JobID]*schedulingapi.JobInfo
	Nodes                map[string]*schedulingapi.NodeInfo
	Queues               map[schedulingapi.QueueID]*schedulingapi.QueueInfo
	NodeShards           map[string]*schedulingapi.NodeShardInfo
	PriorityClasses      map[string]*schedulingv1.PriorityClass
	NodeList             []string
	defaultPriorityClass *schedulingv1.PriorityClass
	defaultPriority      int32
	CSINodesStatus       map[string]*schedulingapi.CSINodeStatusInfo
	HyperNodesInfo       *schedulingapi.HyperNodesInfo
	// InUseNodesInShard cached the nodes that are immediatly available for current shard (desiredNodes of this shard - inUseNodes in other shards)
	InUseNodesInShard sets.Set[string]

	// nodesWithUnassignedNumaPods tracks nodes that may hold NUMA pre-occupation entries so
	// cleanup paths avoid scanning all nodes. It may contain nodes whose UnassignedNumaPods is
	// empty (e.g. cleared by RefreshNumaSchedulerInfoByCrd); pruneUnassignedNumaPods drops them
	// at the start of each session.
	nodesWithUnassignedNumaPods sets.Set[string]

	NamespaceCollection map[string]*schedulingapi.NamespaceCollection

	errTasks                      workqueue.TypedRateLimitingInterface[string]
	nodeQueue                     workqueue.TypedRateLimitingInterface[schedulercache.QueueObjectWrapper]
	nodeInitialEventTracker       *schedulercache.InitialEventAsyncHandlerTracker
	DeletedJobs                   workqueue.TypedRateLimitingInterface[string]
	hyperNodesQueue               workqueue.TypedRateLimitingInterface[schedulercache.QueueObjectWrapper]
	hyperNodesInitialEventTracker *schedulercache.InitialEventAsyncHandlerTracker

	informerFactory   informers.SharedInformerFactory
	vcInformerFactory vcinformer.SharedInformerFactory

	registeredHandlers map[string]cache.ResourceEventHandlerRegistration

	BindFlowChannel chan *BindContext
	bindCache       []*BindContext
	batchNum        int

	// A map from image name to its imageState.
	imageStates map[string]*imageState

	nodeWorkers uint32

	// multiSchedulerInfo holds multi schedulers info without using node selector, please see the following link for more details.
	// https://github.com/volcano-sh/volcano/blob/master/docs/design/deploy-multi-volcano-schedulers-without-using-selector.md
	multiSchedulerInfo

	binderRegistry *BinderRegistry

	// unschedulableJobCache stores Jobs rejected in previous scheduling sessions
	// and removes cached records when matching informer events arrive or their
	// retry deadline expires.
	unschedulableJobCache *unschedulable.JobCache

	// sharedDRAManager is used in DRA plugin, contains resourceClaimTracker, resourceSliceLister and deviceClassLister
	sharedDRAManager fwk.SharedDRAManager

	shardUpdateCoordinator *ShardUpdateCoordinator

	// timeout on waiting for handlers handle initial resource synchronization before starting scheduling, 0 will skip waiting
	resourceSyncTimeout time.Duration
	// resourceClaimCache is a cache for ResourceClaims, used for DRA
	resourceClaimCache *assumecache.AssumeCache
}

type multiSchedulerInfo struct {
	schedulerPodName string
	c                *consistent.Consistent
}

type imageState struct {
	// Size of the image
	size int64
	// A set of node names for nodes having this image present
	nodes sets.Set[string]
}

type BindContextExtension interface{}

// BindNumaReservation is implemented by a BindContext extension whose NUMA resources are
// pre-occupied when the bind is submitted.
type BindNumaReservation interface {
	ReservedNumaSets() schedulingapi.ResNumaSets
}

type BindContext struct {
	TaskInfo *schedulingapi.TaskInfo
	// Extensions stores extra bind context information of each plugin
	Extensions map[string]BindContextExtension
}

// DefaultBinder with kube client and event recorder
type DefaultBinder struct {
	kubeclient kubernetes.Interface
	recorder   record.EventRecorder
}

// Bind will send bind request to api server
func (db *DefaultBinder) Bind(kubeClient kubernetes.Interface, tasks []*schedulingapi.TaskInfo) map[schedulingapi.TaskID]string {
	errMsg := make(map[schedulingapi.TaskID]string)
	for _, task := range tasks {
		p := task.Pod
		startTime := time.Now()
		// The apiserver overlays Binding annotations onto the Pod during bind.
		if err := db.kubeclient.CoreV1().Pods(p.Namespace).Bind(context.TODO(),
			&v1.Binding{
				ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: p.Name, UID: p.UID, Annotations: task.PodAnnotations},
				Target: v1.ObjectReference{
					Kind: "Node",
					Name: task.NodeName,
				},
			},
			metav1.CreateOptions{}); err != nil {
			klog.Errorf("Failed to bind pod <%v/%v> to node %s : %#v", p.Namespace, p.Name, task.NodeName, err)
			errMsg[task.UID] = err.Error()
		} else {
			metrics.UpdateSchedulingStageDuration(metrics.SchedulingStageBind, metrics.Duration(startTime))
			metrics.UpdateTaskScheduleDuration(metrics.TaskStageBound, metrics.Duration(p.CreationTimestamp.Time)) // update metrics as soon as pod is bound
		}
	}

	return errMsg
}

// NewDefaultBinder create binder with kube client and event recorder, support fake binder if passed fake client and fake event recorder
func NewDefaultBinder(kbclient kubernetes.Interface, record record.EventRecorder) *DefaultBinder {
	return &DefaultBinder{
		kubeclient: kbclient,
		recorder:   record,
	}
}

type defaultEvictor struct {
	kubeclient kubernetes.Interface
	recorder   record.EventRecorder
}

// Evict will send delete pod request to api server
func (de *defaultEvictor) Evict(p *v1.Pod, reason string) error {
	klog.V(3).Infof("Evicting pod %v/%v, because of %v", p.Namespace, p.Name, reason)

	evictMsg := fmt.Sprintf("Pod is evicted, because of %v", reason)
	annotations := map[string]string{}
	// record that we are evicting the pod
	de.recorder.AnnotatedEventf(p, annotations, v1.EventTypeWarning, "Evict", "%s", evictMsg)

	ctx := context.TODO()
	pods := de.kubeclient.CoreV1().Pods(p.Namespace)
	pod := p.DeepCopy()
	// An asynchronous bind can advance the resource version before eviction.
	// Refresh only on conflict and never follow a reused name to a new Pod.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if pod == nil {
			current, err := pods.Get(ctx, p.Name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			if current.UID != p.UID {
				// The original Pod is already gone.
				return nil
			}
			pod = current
		}
		podutil.UpdatePodCondition(&pod.Status, &v1.PodCondition{
			Type: v1.PodReady, Status: v1.ConditionFalse, Reason: "Evict", Message: evictMsg,
		})
		podutil.UpdatePodCondition(&pod.Status, &v1.PodCondition{
			Type: v1.DisruptionTarget, Status: v1.ConditionTrue,
			Reason:  v1.PodReasonPreemptionByScheduler,
			Message: fmt.Sprintf("%s: preempting to accommodate a higher priority pod", pod.Spec.SchedulerName),
		})
		_, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		if apierrors.IsConflict(err) {
			pod = nil
		}
		return err
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil || pod == nil {
		return err
	}
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &p.UID}}
	if err := pods.Delete(ctx, p.Name, opts); err != nil && !apierrors.IsNotFound(err) {
		klog.Errorf("Failed to evict pod <%v/%v>: %#v", p.Namespace, p.Name, err)
		return err
	}

	return nil
}

// defaultStatusUpdater is the default implementation of the StatusUpdater interface
type defaultStatusUpdater struct {
	kubeclient kubernetes.Interface
	vcclient   vcclient.Interface
}

// following the same logic as podutil.UpdatePodCondition
func podConditionHaveUpdate(status *v1.PodStatus, condition *v1.PodCondition) bool {
	lastTransitionTime := metav1.Now()
	// Try to find this pod condition.
	_, oldCondition := podutil.GetPodCondition(status, condition.Type)

	if oldCondition == nil {
		// We are adding new pod condition.
		return true
	}
	// We are updating an existing condition, so we need to check if it has changed.
	if condition.Status == oldCondition.Status {
		lastTransitionTime = oldCondition.LastTransitionTime
	}

	isEqual := condition.Status == oldCondition.Status &&
		condition.Reason == oldCondition.Reason &&
		condition.Message == oldCondition.Message &&
		condition.LastProbeTime.Equal(&oldCondition.LastProbeTime) &&
		lastTransitionTime.Equal(&oldCondition.LastTransitionTime)

	// Return true if one of the fields have changed.
	return !isEqual
}

func podNominatedNodeNameNeedUpdate(status *v1.PodStatus, nodeName string) bool {
	return status.NominatedNodeName != nodeName
}

// UpdatePodStatus will Update pod status
func (su *defaultStatusUpdater) UpdatePodStatus(pod *v1.Pod) (*v1.Pod, error) {
	return su.kubeclient.CoreV1().Pods(pod.Namespace).UpdateStatus(context.TODO(), pod, metav1.UpdateOptions{})
}

// UpdatePodGroup will Update PodGroup
func (su *defaultStatusUpdater) UpdatePodGroup(pg *schedulingapi.PodGroup) (*schedulingapi.PodGroup, error) {
	podgroup := &vcv1beta1.PodGroup{}
	if err := schedulingscheme.Scheme.Convert(&pg.PodGroup, podgroup, nil); err != nil {
		klog.Errorf("Error while converting PodGroup to v1alpha1.PodGroup with error: %v", err)
		return nil, err
	}

	updated, err := su.vcclient.SchedulingV1beta1().PodGroups(podgroup.Namespace).Update(context.TODO(), podgroup, metav1.UpdateOptions{})
	if err != nil {
		klog.Errorf("Error while updating PodGroup with error: %v", err)
		return nil, err
	}

	podGroupInfo := &schedulingapi.PodGroup{Version: schedulingapi.PodGroupVersionV1Beta1}
	if err := schedulingscheme.Scheme.Convert(updated, &podGroupInfo.PodGroup, nil); err != nil {
		klog.Errorf("Error while converting v1alpha.PodGroup to api.PodGroup with error: %v", err)
		return nil, err
	}

	return podGroupInfo, nil
}

// UpdateQueueStatus will update the status of queue
func (su *defaultStatusUpdater) UpdateQueueStatus(queue *schedulingapi.QueueInfo) error {
	if queue != nil && queue.NamespaceQueue != nil {
		newNamespaceQueue := &vcv1beta1.NamespaceQueue{}
		if err := schedulingscheme.Scheme.Convert(
			queue.NamespaceQueue,
			newNamespaceQueue,
			nil,
		); err != nil {
			return err
		}
		// NamespaceQueue status is scheduler-owned for runtime allocation data.
		newNamespaceQueue.Status.Allocated = queue.Queue.Status.Allocated
		newNamespaceQueue.Status.Reservation = vcv1beta1.Reservation{
			Nodes:    queue.Queue.Status.Reservation.Nodes,
			Resource: queue.Queue.Status.Reservation.Resource,
		}
		_, err := su.vcclient.SchedulingV1beta1().NamespaceQueues(newNamespaceQueue.Namespace).
			UpdateStatus(context.TODO(), newNamespaceQueue, metav1.UpdateOptions{})
		return err
	}

	// Cluster Queue status is persisted through the cluster-scoped Queue API.
	newQueue := &vcv1beta1.Queue{}
	if err := schedulingscheme.Scheme.Convert(queue.Queue, newQueue, nil); err != nil {
		klog.Errorf("error occurred in converting scheduling.Queue to v1beta1.Queue: %s", err.Error())
		return err
	}

	_, err := su.vcclient.SchedulingV1beta1().Queues().UpdateStatus(context.TODO(), newQueue, metav1.UpdateOptions{})
	if err != nil {
		klog.Errorf("error occurred in updating Queue <%s>: %s", newQueue.Name, err.Error())
		return err
	}
	return nil
}

type podgroupBinder struct {
	kubeclient kubernetes.Interface
	vcclient   vcclient.Interface
}

// Bind will add silo cluster annotation on pod and podgroup
func (pgb *podgroupBinder) Bind(job *schedulingapi.JobInfo, cluster string) (*schedulingapi.JobInfo, error) {
	if len(job.Tasks) == 0 {
		klog.V(4).Infof("Job pods have not been created yet")
		return job, nil
	}
	for _, task := range job.Tasks {
		pod := task.Pod
		pod.Annotations[batch.ForwardClusterKey] = cluster
		pod.ResourceVersion = ""
		_, err := pgb.kubeclient.CoreV1().Pods(pod.Namespace).UpdateStatus(context.TODO(), pod, metav1.UpdateOptions{})
		if err != nil {
			klog.Errorf("Error while update pod annotation with error: %v", err)
			return nil, err
		}
	}

	pg := job.PodGroup
	pg.Annotations[batch.ForwardClusterKey] = cluster
	podgroup := &vcv1beta1.PodGroup{}
	if err := schedulingscheme.Scheme.Convert(&pg.PodGroup, podgroup, nil); err != nil {
		klog.Errorf("Error while converting PodGroup to v1alpha1.PodGroup with error: %v", err)
		return nil, err
	}
	newPg, err := pgb.vcclient.SchedulingV1beta1().PodGroups(pg.Namespace).Update(context.TODO(), podgroup, metav1.UpdateOptions{})
	if err != nil {
		klog.Errorf("Error while update PodGroup annotation with error: %v", err)
		return nil, err
	}
	job.PodGroup.ResourceVersion = newPg.ResourceVersion
	klog.V(4).Infof("Bind PodGroup <%s> successfully", job.PodGroup.Name)
	return job, nil
}

// updateNodeSelectors parse and update node selector key value pairs to schedule cache
func (sc *SchedulerCache) updateNodeSelectors(nodeSelectors []string) {
	for _, nodeSelectorLabel := range nodeSelectors {
		nodeSelectorLabelLen := len(nodeSelectorLabel)
		if nodeSelectorLabelLen <= 0 {
			continue
		}
		// check input
		index := strings.Index(nodeSelectorLabel, ":")
		if index < 0 || index >= (nodeSelectorLabelLen-1) {
			continue
		}
		nodeSelectorLabelName := strings.TrimSpace(nodeSelectorLabel[:index])
		nodeSelectorLabelValue := strings.TrimSpace(nodeSelectorLabel[index+1:])
		key := nodeSelectorLabelName + ":" + nodeSelectorLabelValue
		sc.nodeSelectorLabels[key] = sets.Empty{}
	}
}

// setBatchBindParallel configure the parallel when binding tasks to apiserver
func (sc *SchedulerCache) setBatchBindParallel() {
	sc.BindFlowChannel = make(chan *BindContext, 5000)
	var batchNum int
	batchNum, err := strconv.Atoi(os.Getenv("BATCH_BIND_NUM"))
	if err == nil && batchNum > 0 {
		sc.batchNum = batchNum
	} else {
		sc.batchNum = 1
	}
}

// newDefaultAndRootQueue init default queue and root queue
func newDefaultAndRootQueue(vcClient vcclient.Interface, defaultQueue string) {
	namespaceQueueEnabled := utilfeature.DefaultFeatureGate.Enabled(features.NamespaceQueue)

	createIfNotExists := func(name string, reclaimable bool) error {
		existing, err := vcClient.SchedulingV1beta1().Queues().Get(context.TODO(), name, metav1.GetOptions{})
		if err == nil {
			klog.V(2).Infof("Queue %s already exists, skip creating.", name)
			// Upgrade path: a default Queue created before NamespaceQueue was enabled gets the
			// same wildcard as a newly-created one. Only an omitted field (nil) is filled in,
			// an explicit empty list or any configured value is preserved.
			if name == defaultQueue && namespaceQueueEnabled && existing.Spec.AllowedNamespaces == nil {
				updated := existing.DeepCopy()
				updated.Spec.AllowedNamespaces = []string{"*"}
				// Best effort: an existing Queue must never prevent the scheduler from starting.
				if _, err := vcClient.SchedulingV1beta1().Queues().Update(context.TODO(), updated, metav1.UpdateOptions{}); err != nil {
					klog.Errorf("failed to set allowedNamespaces of existing queue %s: %v", name, err)
				}
			}
			return nil
		}

		if !apierrors.IsNotFound(err) {
			// Other errors: network problems, permission problems, etc
			klog.Errorf("failed to get queue %s: %v", name, err)
		}

		// If queue does not exist, start to create it
		allowedNamespaces := []string(nil)
		if name == defaultQueue && namespaceQueueEnabled {
			// A newly-created default Queue is the default parent for NamespaceQueues.
			allowedNamespaces = []string{"*"}
		}

		newQueue := vcv1beta1.Queue{
			ObjectMeta: metav1.ObjectMeta{
				Name: name,
			},
			Spec: vcv1beta1.QueueSpec{
				Reclaimable:       &reclaimable,
				Weight:            1,
				AllowedNamespaces: allowedNamespaces,
			},
		}

		return retry.OnError(wait.Backoff{
			Steps:    60,
			Duration: time.Second,
			Factor:   1,
			Jitter:   0.1,
		}, func(err error) bool {
			return true
		}, func() error {
			klog.V(2).Infof("Start to create queue %s", name)
			_, err := vcClient.SchedulingV1beta1().Queues().Create(context.TODO(), &newQueue, metav1.CreateOptions{})
			if err == nil {
				klog.V(2).Infof("Successfully created queue %s", name)
				return nil
			}
			// If this queue has just been created by others and already exists, skip creating it.
			if apierrors.IsAlreadyExists(err) {
				klog.V(2).Infof("Queue %s already exists, skip creating.", name)
				return nil
			}
			klog.Errorf("Failed to create queue %s: %v, will retry", name, err)
			return err
		})
	}

	if err := createIfNotExists("root", false); err != nil {
		klog.Fatalf("failed to init root queue: %v", err)
	}

	if err := createIfNotExists(defaultQueue, true); err != nil {
		klog.Fatalf("failed to init default queue: %v", err)
	}
}

func newSchedulerCache(config *rest.Config, schedulerNames []string, defaultQueue string, nodeSelectors []string, nodeWorkers uint32, resyncPeriod time.Duration, resourceSyncTimeout time.Duration, cacheOptions ...Option) *SchedulerCache {
	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		panic(fmt.Sprintf("failed init kubeClient, with err: %v", err))
	}
	vcClient, err := vcclient.NewForConfig(config)
	if err != nil {
		panic(fmt.Sprintf("failed init vcClient, with err: %v", err))
	}
	eventClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		panic(fmt.Sprintf("failed init eventClient, with err: %v", err))
	}

	// create default queue and root queue
	klog.Infof("Creating default queue and root queue")
	newDefaultAndRootQueue(vcClient, defaultQueue)

	errTaskRateLimiter := workqueue.NewTypedMaxOfRateLimiter[string](
		workqueue.NewTypedItemExponentialFailureRateLimiter[string](5*time.Millisecond, 1000*time.Second),
		&workqueue.TypedBucketRateLimiter[string]{Limiter: rate.NewLimiter(rate.Limit(100), 1000)},
	)
	deletedJobsRateLimiter := workqueue.NewTypedMaxOfRateLimiter[string](
		workqueue.NewTypedItemExponentialFailureRateLimiter[string](5*time.Millisecond, 1000*time.Second),
		&workqueue.TypedBucketRateLimiter[string]{Limiter: rate.NewLimiter(rate.Limit(100), 1000)},
	)

	sc := &SchedulerCache{
		Jobs:                make(map[schedulingapi.JobID]*schedulingapi.JobInfo),
		Nodes:               make(map[string]*schedulingapi.NodeInfo),
		Queues:              make(map[schedulingapi.QueueID]*schedulingapi.QueueInfo),
		PriorityClasses:     make(map[string]*schedulingv1.PriorityClass),
		errTasks:            workqueue.NewTypedRateLimitingQueue[string](errTaskRateLimiter),
		nodeQueue:           workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[schedulercache.QueueObjectWrapper]()),
		DeletedJobs:         workqueue.NewTypedRateLimitingQueue[string](deletedJobsRateLimiter),
		hyperNodesQueue:     workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[schedulercache.QueueObjectWrapper]()),
		kubeClient:          kubeClient,
		vcClient:            vcClient,
		restConfig:          config,
		defaultQueue:        defaultQueue,
		schedulerNames:      schedulerNames,
		nodeSelectorLabels:  make(map[string]sets.Empty),
		NamespaceCollection: make(map[string]*schedulingapi.NamespaceCollection),
		CSINodesStatus:      make(map[string]*schedulingapi.CSINodeStatusInfo),
		imageStates:         make(map[string]*imageState),
		InUseNodesInShard:   sets.Set[string]{},
		NodeShards:          make(map[string]*schedulingapi.NodeShardInfo),

		NodeList:            []string{},
		nodeWorkers:         nodeWorkers,
		resourceSyncTimeout: resourceSyncTimeout,
	}
	for _, option := range cacheOptions {
		option(sc)
	}

	if options.ServerOpts.ShardingMode == util.HardShardingMode || options.ServerOpts.ShardingMode == util.SoftShardingMode {
		sc.shardUpdateCoordinator = NewShardUpdateCoordinator()
	}

	sc.resyncPeriod = resyncPeriod
	sc.schedulerPodName, sc.c = getMultiSchedulerInfo()

	if len(nodeSelectors) > 0 {
		sc.updateNodeSelectors(nodeSelectors)
	}
	// Prepare event clients.
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&corev1.EventSinkImpl{Interface: eventClient.CoreV1().Events("")})
	sc.Recorder = broadcaster.NewRecorder(scheme.Scheme, v1.EventSource{Component: util.GenerateComponentName(sc.schedulerNames)})

	// set concurrency configuration when binding
	sc.setBatchBindParallel()
	if bindMethodMap == nil {
		klog.V(3).Info("no registered bind method, new a default one")
		bindMethodMap = NewDefaultBinder(sc.kubeClient, sc.Recorder)
	}
	sc.Binder = GetBindMethod()

	sc.Evictor = &defaultEvictor{
		kubeclient: sc.kubeClient,
		recorder:   sc.Recorder,
	}

	sc.StatusUpdater = &defaultStatusUpdater{
		kubeclient: sc.kubeClient,
		vcclient:   sc.vcClient,
	}

	sc.PodGroupBinder = &podgroupBinder{
		kubeclient: sc.kubeClient,
		vcclient:   sc.vcClient,
	}

	sc.binderRegistry = NewBinderRegistry()

	// add all events handlers
	sc.addEventHandler()
	sc.HyperNodesInfo = schedulingapi.NewHyperNodesInfo(sc.nodeInformer.Lister())
	return sc
}

func (sc *SchedulerCache) addEventHandler() {
	handlers := make(map[string]cache.ResourceEventHandlerRegistration, 10)
	var handlerRegistration cache.ResourceEventHandlerRegistration
	informerFactory := informers.NewSharedInformerFactory(sc.kubeClient, sc.resyncPeriod)
	sc.informerFactory = informerFactory

	// explicitly register informers to the factory, otherwise resources listers cannot get anything
	// even with no error returned.
	// `Namespace` informer is used by `InterPodAffinity` plugin,
	// `SelectorSpread` and `PodTopologySpread` plugins uses the following four so far.
	informerFactory.Core().V1().Namespaces().Informer()
	informerFactory.Core().V1().Services().Informer()
	if utilfeature.DefaultFeatureGate.Enabled(features.WorkLoadSupport) {
		informerFactory.Core().V1().ReplicationControllers().Informer()
		informerFactory.Apps().V1().ReplicaSets().Informer()
		informerFactory.Apps().V1().StatefulSets().Informer()
	}

	// `PodDisruptionBudgets` informer is used by `Pdb` plugin
	if utilfeature.DefaultFeatureGate.Enabled(features.PodDisruptionBudgetsSupport) {
		informerFactory.Policy().V1().PodDisruptionBudgets().Informer()
	}

	// create informer for node information
	sc.nodeInformer = informerFactory.Core().V1().Nodes()
	handlerRegistration, _ = sc.nodeInformer.Informer().AddEventHandler(
		cache.FilteringResourceEventHandler{
			FilterFunc: func(obj interface{}) bool {
				switch t := obj.(type) {
				case *v1.Node:
					return true
				case cache.DeletedFinalStateUnknown:
					var ok bool
					_, ok = t.Obj.(*v1.Node)
					if !ok {
						klog.Errorf("Cannot convert to *v1.Node: %v", t.Obj)
						return false
					}
					return true
				default:
					return false
				}
			},
			Handler: cache.ResourceEventHandlerDetailedFuncs{
				AddFunc:    sc.AddNode,
				UpdateFunc: sc.UpdateNode,
				DeleteFunc: sc.DeleteNode,
			},
		},
	)
	//real node sync is handled in queue instead of event handler, use tracker to track the handling status in node queue
	sc.nodeInitialEventTracker = schedulercache.NewQueueHandlerTracker(handlerRegistration)
	handlers["node"] = schedulercache.NewInitialEventHandlerRegistration(handlerRegistration, sc.nodeInitialEventTracker)

	sc.pvcInformer = informerFactory.Core().V1().PersistentVolumeClaims()
	sc.registerHintEventHandler(handlers, "pvc", sc.pvcInformer.Informer(), fwk.PersistentVolumeClaim)
	sc.pvInformer = informerFactory.Core().V1().PersistentVolumes()
	sc.registerHintEventHandler(handlers, "pv", sc.pvInformer.Informer(), fwk.PersistentVolume)
	sc.scInformer = informerFactory.Storage().V1().StorageClasses()
	sc.registerHintEventHandler(handlers, "storageClass", sc.scInformer.Informer(), fwk.StorageClass)
	sc.vaInformer = informerFactory.Storage().V1().VolumeAttachments()
	sc.registerHintEventHandler(handlers, "volumeAttachment", sc.vaInformer.Informer(), fwk.VolumeAttachment)
	sc.csiNodeInformer = informerFactory.Storage().V1().CSINodes()
	handlerRegistration, _ = sc.csiNodeInformer.Informer().AddEventHandler(
		cache.ResourceEventHandlerDetailedFuncs{
			AddFunc: func(obj interface{}, isInInitialList bool) {
				sc.AddOrUpdateCSINode(obj, isInInitialList)
				if sc.unschedulableJobCache != nil {
					sc.unschedulableJobCache.OnEvent(fwk.ClusterEvent{Resource: fwk.CSINode, ActionType: fwk.Add}, nil, obj)
				}
			},
			UpdateFunc: func(oldObj, newObj interface{}) {
				sc.UpdateCSINode(oldObj, newObj)
				if sc.unschedulableJobCache != nil {
					sc.unschedulableJobCache.OnEvent(fwk.ClusterEvent{Resource: fwk.CSINode, ActionType: fwk.Update}, oldObj, newObj)
				}
			},
			DeleteFunc: func(obj interface{}) {
				sc.DeleteCSINode(obj)
				if sc.unschedulableJobCache != nil {
					sc.unschedulableJobCache.OnEvent(fwk.ClusterEvent{Resource: fwk.CSINode, ActionType: fwk.Delete}, obj, nil)
				}
			},
		},
	)
	handlers["csiNode"] = handlerRegistration

	if options.ServerOpts != nil && options.ServerOpts.EnableCSIStorage {
		sc.csiDriverInformer = informerFactory.Storage().V1().CSIDrivers()
		sc.registerHintEventHandler(handlers, "csiDriver", sc.csiDriverInformer.Informer(), fwk.CSIDriver)
		sc.csiStorageCapacityInformer = informerFactory.Storage().V1().CSIStorageCapacities()
		sc.registerHintEventHandler(handlers, "csiStorageCapacity", sc.csiStorageCapacityInformer.Informer(), fwk.CSIStorageCapacity)
	}

	sc.podInformer = informerFactory.Core().V1().Pods()
	// create informer for pod information
	handlerRegistration, _ = sc.podInformer.Informer().AddEventHandler(
		cache.FilteringResourceEventHandler{
			FilterFunc: func(obj interface{}) bool {
				switch v := obj.(type) {
				case *v1.Pod:
					if !responsibleForPod(v, sc.schedulerNames, sc.schedulerPodName, sc.c) {
						if len(v.Spec.NodeName) == 0 {
							return false
						}
						if !responsibleForNode(v.Spec.NodeName, sc.schedulerPodName, sc.c) {
							return false
						}
					}
					return true
				case cache.DeletedFinalStateUnknown:
					if _, ok := v.Obj.(*v1.Pod); ok {
						// The carried object may be stale, always pass to clean up stale obj in event handlers.
						return true
					}
					klog.Errorf("Cannot convert object %T to *v1.Pod", v.Obj)
					return false
				default:
					return false
				}
			},
			Handler: cache.ResourceEventHandlerFuncs{
				AddFunc:    sc.AddPod,
				UpdateFunc: sc.UpdatePod,
				DeleteFunc: sc.DeletePod,
			},
		})

	handlers["pod"] = handlerRegistration

	if options.ServerOpts != nil && options.ServerOpts.EnablePriorityClass && utilfeature.DefaultFeatureGate.Enabled(features.PriorityClass) {
		sc.pcInformer = informerFactory.Scheduling().V1().PriorityClasses()
		handlerRegistration, _ = sc.pcInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    sc.AddPriorityClass,
			UpdateFunc: sc.UpdatePriorityClass,
			DeleteFunc: sc.DeletePriorityClass,
		})
		handlers["pc"] = handlerRegistration
	}

	sc.quotaInformer = informerFactory.Core().V1().ResourceQuotas()
	handlerRegistration, _ = sc.quotaInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    sc.AddResourceQuota,
		UpdateFunc: sc.UpdateResourceQuota,
		DeleteFunc: sc.DeleteResourceQuota,
	})
	handlers["quota"] = handlerRegistration

	vcinformers := vcinformer.NewSharedInformerFactory(sc.vcClient, sc.resyncPeriod)
	sc.vcInformerFactory = vcinformers

	// create informer for PodGroup(v1beta1) information
	sc.podGroupInformerV1beta1 = vcinformers.Scheduling().V1beta1().PodGroups()
	handlerRegistration, _ = sc.podGroupInformerV1beta1.Informer().AddEventHandler(
		cache.FilteringResourceEventHandler{
			FilterFunc: func(obj interface{}) bool {
				var pg *vcv1beta1.PodGroup
				switch v := obj.(type) {
				case *vcv1beta1.PodGroup:
					pg = v
				case cache.DeletedFinalStateUnknown:
					var ok bool
					pg, ok = v.Obj.(*vcv1beta1.PodGroup)
					if !ok {
						klog.Errorf("Cannot convert to podgroup: %v", v.Obj)
						return false
					}
				default:
					return false
				}

				return responsibleForPodGroup(pg, sc.schedulerPodName, sc.c)
			},
			Handler: cache.ResourceEventHandlerFuncs{
				AddFunc:    sc.AddPodGroupV1beta1,
				UpdateFunc: sc.UpdatePodGroupV1beta1,
				DeleteFunc: sc.DeletePodGroupV1beta1,
			},
		})
	handlers["podgroup"] = handlerRegistration

	// create informer(v1beta1) for Queue information
	sc.queueInformerV1beta1 = vcinformers.Scheduling().V1beta1().Queues()
	handlerRegistration, _ = sc.queueInformerV1beta1.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    sc.AddQueueV1beta1,
		UpdateFunc: sc.UpdateQueueV1beta1,
		DeleteFunc: sc.DeleteQueueV1beta1,
	})
	handlers["queue"] = handlerRegistration

	if utilfeature.DefaultFeatureGate.Enabled(features.NamespaceQueue) {
		sc.namespaceQueueInformerV1beta1 = vcinformers.Scheduling().V1beta1().NamespaceQueues()
		handlerRegistration, _ = sc.namespaceQueueInformerV1beta1.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    sc.AddNamespaceQueueV1beta1,
			UpdateFunc: sc.UpdateNamespaceQueueV1beta1,
			DeleteFunc: sc.DeleteNamespaceQueueV1beta1,
		})
		handlers["namespacequeue"] = handlerRegistration
	}

	if utilfeature.DefaultFeatureGate.Enabled(features.ResourceTopology) {
		sc.cpuInformer = vcinformers.Nodeinfo().V1alpha1().Numatopologies()
		handlerRegistration, _ = sc.cpuInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    sc.AddNumaInfoV1alpha1,
			UpdateFunc: sc.UpdateNumaInfoV1alpha1,
			DeleteFunc: sc.DeleteNumaInfoV1alpha1,
		})
		handlers["cpu"] = handlerRegistration
	}

	sc.hyperNodeInformer = sc.vcInformerFactory.Topology().V1alpha1().HyperNodes()
	handlerRegistration, _ = sc.hyperNodeInformer.Informer().AddEventHandler(cache.ResourceEventHandlerDetailedFuncs{
		AddFunc:    sc.AddHyperNode,
		UpdateFunc: sc.UpdateHyperNode,
		DeleteFunc: sc.DeleteHyperNode,
	})
	//real hypernode sync is handled in queue instead of event handler, use tracker to track the handling status in hypenode queue
	sc.hyperNodesInitialEventTracker = schedulercache.NewQueueHandlerTracker(handlerRegistration)
	handlers["hypernode"] = schedulercache.NewInitialEventHandlerRegistration(handlerRegistration, sc.hyperNodesInitialEventTracker)

	if options.ServerOpts.ShardingMode == util.HardShardingMode || options.ServerOpts.ShardingMode == util.SoftShardingMode {
		sc.nodeShardInformer = sc.vcInformerFactory.Shard().V1alpha1().NodeShards()
		handlerRegistration, _ = sc.nodeShardInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
			AddFunc:    sc.AddNodeShard,
			UpdateFunc: sc.UpdateNodeShard,
			DeleteFunc: sc.DeleteNodeShard,
		})
		handlers["nodeShard"] = handlerRegistration
	}

	if utilfeature.DefaultFeatureGate.Enabled(kubefeatures.DynamicResourceAllocation) {
		ctx := context.TODO()
		logger := klog.FromContext(ctx)
		resourceClaimInformer := informerFactory.Resource().V1().ResourceClaims().Informer()
		sc.registerHintEventHandler(handlers, "resourceClaim", resourceClaimInformer, fwk.ResourceClaim)
		sc.resourceClaimCache = assumecache.NewAssumeCache(logger, resourceClaimInformer, "ResourceClaim", "", nil)
		deviceClassInformer := informerFactory.Resource().V1().DeviceClasses().Informer()
		sc.registerHintEventHandler(handlers, "deviceClass", deviceClassInformer, fwk.DeviceClass)
		resourceSliceTrackerOpts := resourceslicetracker.Options{
			EnableDeviceTaintRules: utilfeature.DefaultFeatureGate.Enabled(kubefeatures.DRADeviceTaintRules),
			SliceInformer:          informerFactory.Resource().V1().ResourceSlices(),
			KubeClient:             sc.kubeClient,
		}
		// If device taints are disabled, the additional informers are not needed and
		// the tracker turns into a simple wrapper around the slice informer.
		if resourceSliceTrackerOpts.EnableDeviceTaintRules {
			// The v1 DeviceTaintRule API needs a Kubernetes 1.37+ cluster.
			resourceSliceTrackerOpts.TaintInformer = informerFactory.Resource().V1().DeviceTaintRules()
		}
		resourceSliceTracker, err := resourceslicetracker.StartTracker(ctx, resourceSliceTrackerOpts)
		if err != nil {
			klog.V(3).Infof("couldn't start resource slice tracker: %v", err)
		} else {
			// The tracker also reports slice changes caused by DeviceTaintRules.
			sc.registerHintEventHandler(handlers, "resourceSlice", resourceSliceTracker, fwk.ResourceSlice)
		}
		sc.sharedDRAManager = dynamicresources.NewDRAManager(ctx, sc.resourceClaimCache, resourceSliceTracker, informerFactory)
	}
	sc.registeredHandlers = handlers
}

// eventHandlerRegistrar is implemented by informers and the ResourceSlice tracker.
type eventHandlerRegistrar interface {
	AddEventHandler(handler cache.ResourceEventHandler) (cache.ResourceEventHandlerRegistration, error)
}

// registerHintEventHandler forwards events to the unschedulable Job
// cache when the cache is enabled.
func (sc *SchedulerCache) registerHintEventHandler(
	handlers map[string]cache.ResourceEventHandlerRegistration,
	name string,
	source eventHandlerRegistrar,
	resource fwk.EventResource,
) {
	if sc.unschedulableJobCache == nil {
		return
	}

	handlerRegistration, _ := source.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			sc.unschedulableJobCache.OnEvent(fwk.ClusterEvent{Resource: resource, ActionType: fwk.Add}, nil, obj)
		},
		UpdateFunc: func(oldObj, newObj interface{}) {
			sc.unschedulableJobCache.OnEvent(fwk.ClusterEvent{Resource: resource, ActionType: fwk.Update}, oldObj, newObj)
		},
		DeleteFunc: func(obj interface{}) {
			sc.unschedulableJobCache.OnEvent(fwk.ClusterEvent{Resource: resource, ActionType: fwk.Delete}, obj, nil)
		},
	})
	handlers[name] = handlerRegistration
}

// Run  starts the schedulerCache
func (sc *SchedulerCache) Run(stopCh <-chan struct{}) {
	sc.informerFactory.Start(stopCh)
	sc.vcInformerFactory.Start(stopCh)
	sc.WaitForCacheSync(stopCh)
	for i := 0; i < int(sc.nodeWorkers); i++ {
		go wait.Until(sc.runNodeWorker, 0, stopCh)
	}

	// Sync hyperNode.
	go wait.Until(sc.processSyncHyperNode, 0, stopCh)

	// Re-sync error tasks.
	go wait.Until(sc.processResyncTask, 0, stopCh)

	// Cleanup jobs.
	go wait.Until(sc.processCleanupJob, 0, stopCh)

	go wait.Until(sc.processBindTask, time.Millisecond*20, stopCh)

	// Get metrics data
	klog.V(3).Infof("Start metrics collection, metricsConf is %v", sc.metricsConf)
	interval, err := time.ParseDuration(sc.metricsConf["interval"])
	if err != nil || interval <= 0 {
		interval = defaultMetricsInternal
	}
	klog.V(3).Infof("The interval for querying metrics data is %v", interval)
	go wait.Until(sc.GetMetricsData, interval, stopCh)
	if sc.resourceSyncTimeout > 0 {
		klog.V(3).Info("scheduler wait for handlers sync")
		sc.WaitForHandlerSync(stopCh)
		klog.V(3).Info("scheduler finished handlers sync")
	} else {
		klog.V(3).Info("skip waiting for handlers sync")
	}
}

// WaitForCacheSync sync the cache with the api server
func (sc *SchedulerCache) WaitForCacheSync(stopCh <-chan struct{}) {
	sc.informerFactory.WaitForCacheSync(stopCh)
	sc.vcInformerFactory.WaitForCacheSync(stopCh)
}

func (sc *SchedulerCache) WaitForHandlerSync(stopCh <-chan struct{}) {
	err := wait.PollUntilContextTimeout(wait.ContextForChannel(stopCh), handlerSyncPollPeriod, sc.resourceSyncTimeout, true, func(c context.Context) (done bool, err error) {
		for _, handler := range sc.registeredHandlers {
			if !handler.HasSynced() {
				return false, nil
			}
		}
		return true, nil
	})
	if err != nil {
		klog.Errorf("Error in waiting event handlers syncing: %v", err)
		for name, handler := range sc.registeredHandlers {
			if !handler.HasSynced() {
				klog.Errorf("%s handler synchronization is not completed", name)
			}
		}
	}
}

// findJobAndTask returns job and the task info
func (sc *SchedulerCache) findJobAndTask(taskInfo *schedulingapi.TaskInfo) (*schedulingapi.JobInfo, *schedulingapi.TaskInfo, error) {
	job, found := sc.Jobs[taskInfo.Job]
	if !found {
		return nil, nil, fmt.Errorf("failed to find Job %v for Task %v",
			taskInfo.Job, taskInfo.UID)
	}

	task, found := job.Tasks[taskInfo.UID]
	if !found {
		return nil, nil, fmt.Errorf("failed to find task in status %v by id %v",
			taskInfo.Status, taskInfo.UID)
	}

	return job, task, nil
}

// Evict will evict the pod.
//
// If error occurs both task and job are guaranteed to be in the original state.
func (sc *SchedulerCache) Evict(taskInfo *schedulingapi.TaskInfo, reason string) error {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	job, task, err := sc.findJobAndTask(taskInfo)
	if err != nil {
		return err
	}

	node, found := sc.Nodes[task.NodeName]
	if !found {
		return fmt.Errorf("failed to evict Task %v from host %v, host does not exist",
			task.UID, task.NodeName)
	}

	// Check PodGroup and prepare for event recording BEFORE any state changes.
	// This ensures we don't start eviction if PodGroup is nil or conversion fails.
	if job.PodGroup == nil {
		return fmt.Errorf("cannot evict Task %v: PodGroup of Job <%s/%s> is nil",
			task.UID, job.Namespace, job.Name)
	}
	podgroup := &vcv1beta1.PodGroup{}
	if err = schedulingscheme.Scheme.Convert(&job.PodGroup.PodGroup, podgroup, nil); err != nil {
		klog.Errorf("Error while converting PodGroup to v1beta1.PodGroup with error: %v", err)
		return err
	}

	if task.OccupiesTopologyDomain() {
		job.TaskPlacementGeneration++
	}
	job.UpdateTaskStatus(task, schedulingapi.Releasing)

	// Add new task to node.
	node.UpdateTask(task)

	p := task.Pod

	go func() {
		err := sc.Evictor.Evict(p, reason)
		if err != nil {
			sc.resyncTask(task)
		}
	}()

	sc.Recorder.Eventf(podgroup, v1.EventTypeNormal, "Evict", "%s", reason)
	return nil
}

// Bind binds task to the target host.
func (sc *SchedulerCache) Bind(ctx context.Context, bindContexts []*BindContext, preBinders map[string]PreBinder) {
	readyToBindTasks := make([]*schedulingapi.TaskInfo, len(bindContexts))
	for index := range readyToBindTasks {
		readyToBindTasks[index] = bindContexts[index].TaskInfo
	}
	tmp := time.Now()
	errMsg := sc.Binder.Bind(sc.kubeClient, readyToBindTasks)
	if len(errMsg) == 0 {
		klog.V(3).Infof("bind ok, latency %v", time.Since(tmp))
	} else {
		klog.V(3).Infof("There are %d tasks in total and %d binds failed, latency %v", len(readyToBindTasks), len(errMsg), time.Since(tmp))
	}

	for _, bindContext := range bindContexts {
		if reason, ok := errMsg[bindContext.TaskInfo.UID]; !ok {
			sc.Recorder.Eventf(bindContext.TaskInfo.Pod, v1.EventTypeNormal, "Scheduled", "Successfully assigned %v/%v to %v", bindContext.TaskInfo.Namespace, bindContext.TaskInfo.Name, bindContext.TaskInfo.NodeName)
		} else {
			unschedulableMsg := fmt.Sprintf("failed to bind to node %s: %s", bindContext.TaskInfo.NodeName, reason)
			if err := sc.taskUnschedulable(bindContext.TaskInfo, schedulingapi.PodReasonSchedulerError, unschedulableMsg, ""); err != nil {
				klog.ErrorS(err, "Failed to update pod status when bind task error", "task", bindContext.TaskInfo.Name)
			}

			for _, preBinder := range preBinders {
				if preBinder != nil {
					preBinder.PreBindRollBack(ctx, bindContext)
				}
			}

			klog.V(2).Infof("resyncTask task %s", bindContext.TaskInfo.Name)
			sc.resyncTask(bindContext.TaskInfo)
		}
	}
}

// BindPodGroup binds job to silo cluster
func (sc *SchedulerCache) BindPodGroup(job *schedulingapi.JobInfo, cluster string) error {
	if _, err := sc.PodGroupBinder.Bind(job, cluster); err != nil {
		klog.Errorf("Bind job <%s> to cluster <%s> failed: %v", job.Name, cluster, err)
		return err
	}
	return nil
}

// Client returns the kubernetes clientSet
func (sc *SchedulerCache) Client() kubernetes.Interface {
	return sc.kubeClient
}

// VCClient returns the volcano clientSet
func (sc *SchedulerCache) VCClient() vcclient.Interface {
	return sc.vcClient
}

// ClientConfig returns the rest config
func (sc *SchedulerCache) ClientConfig() *rest.Config {
	return sc.restConfig
}

// SharedInformerFactory returns the scheduler SharedInformerFactory
func (sc *SchedulerCache) SharedInformerFactory() informers.SharedInformerFactory {
	return sc.informerFactory
}

// SetSharedInformerFactory sets the scheduler SharedInformerFactory for unit test
func (sc *SchedulerCache) SetSharedInformerFactory(factory informers.SharedInformerFactory) {
	sc.informerFactory = factory
}

// reserveBindNumaResources runs before the bind context is exposed to the bind goroutine, so a
// later bind failure is always reconciled against an existing entry.
// Assumes that lock is already acquired.
func (sc *SchedulerCache) reserveBindNumaResources(node *schedulingapi.NodeInfo, task *schedulingapi.TaskInfo, bindCtx *BindContext) {
	if task.Pod == nil {
		return
	}
	for _, ext := range bindCtx.Extensions {
		reservation, ok := ext.(BindNumaReservation)
		if !ok {
			continue
		}
		resSets := reservation.ReservedNumaSets()
		if len(resSets) == 0 {
			continue
		}
		if node.UnassignedNumaPods == nil {
			node.UnassignedNumaPods = make(map[schedulingapi.PodMeta]schedulingapi.ResNumaSets)
		}
		if sc.nodesWithUnassignedNumaPods == nil {
			sc.nodesWithUnassignedNumaPods = sets.New[string]()
		}
		sc.nodesWithUnassignedNumaPods.Insert(node.Name)
		podMeta := schedulingapi.PodMeta{UID: task.Pod.UID, Name: task.Pod.Name, Namespace: task.Pod.Namespace}
		node.UnassignedNumaPods[podMeta] = resSets
		klog.V(3).Infof("reserved resources %v for pod %v on node %s before bind", resSets, podMeta, node.Name)
	}
}

// EventRecorder returns the Event Recorder
func (sc *SchedulerCache) EventRecorder() record.EventRecorder {
	return sc.Recorder
}

// taskUnschedulable updates pod status of pending task
func (sc *SchedulerCache) taskUnschedulable(task *schedulingapi.TaskInfo, reason, message, nominatedNodeName string) error {
	pod := task.Pod

	condition := &v1.PodCondition{
		Type:    v1.PodScheduled,
		Status:  v1.ConditionFalse,
		Reason:  reason, // Add more reasons in order to distinguish more specific scenario of pending tasks
		Message: message,
	}

	updateCond := podConditionHaveUpdate(&pod.Status, condition)

	// only update pod's nominatedNodeName when nominatedNodeName is not empty
	// consider this situation:
	// 1. at session 1, the pod A preempt another lower priority pod B, and we updated A's nominatedNodeName
	// 2. at session 2, the pod B is still terminating, so the pod A is still pipelined, but it preempt none, so
	// the nominatedNodeName is empty, but we should not override the A's nominatedNodeName to empty
	updateNomiNode := len(nominatedNodeName) > 0 && podNominatedNodeNameNeedUpdate(&pod.Status, nominatedNodeName)

	if updateCond || updateNomiNode {
		pod = pod.DeepCopy()

		if updateCond && podutil.UpdatePodCondition(&pod.Status, condition) {
			klog.V(3).Infof("Updating pod condition for %s/%s to (%s==%s)", pod.Namespace, pod.Name, condition.Type, condition.Status)
		}

		// if nominatedNode field changed, we should update it to the pod status, for k8s
		// autoscaler will check this field and ignore this pod when scale up.
		if updateNomiNode {
			klog.V(3).Infof("Updating pod nominatedNodeName for %s/%s from (%s) to (%s)", pod.Namespace, pod.Name, pod.Status.NominatedNodeName, nominatedNodeName)
			pod.Status.NominatedNodeName = nominatedNodeName
		}

		// The reason field in 'Events' should be "FailedScheduling", there is not constants defined for this in
		// k8s core, so using the same string here.
		// The reason field in PodCondition can be "Unschedulable"
		sc.Recorder.Eventf(pod, v1.EventTypeWarning, "FailedScheduling", "%s", message)
		updatedPod, err := sc.StatusUpdater.UpdatePodStatus(pod)
		if err != nil {
			return err
		}

		// Sync pod to cache so the next Snapshot sees NominatedNodeName aligned
		// with NominatedHyperNode, without waiting on the pod-status informer.
		if updateNomiNode && updatedPod != nil {
			sc.syncTaskPodToCache(task, updatedPod)
		}
	} else {
		klog.V(4).Infof("task unscheduleable %s/%s, message: %s, skip by no condition update", pod.Namespace, pod.Name, message)
	}

	return nil
}

// syncTaskPodToCache swaps the cache task's Pod pointer to updatedPod
// synchronously, avoiding the pod-status informer round-trip.
func (sc *SchedulerCache) syncTaskPodToCache(task *schedulingapi.TaskInfo, updatedPod *v1.Pod) {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()
	jobInCache, ok := sc.Jobs[task.Job]
	if !ok {
		return
	}
	taskInCache, ok := jobInCache.Tasks[task.UID]
	if !ok {
		return
	}
	taskInCache.Pod = updatedPod
}

func (sc *SchedulerCache) deleteJob(job *schedulingapi.JobInfo) {
	klog.V(3).Infof("Try to delete Job <%v:%v/%v>", job.UID, job.Namespace, job.Name)

	key := sc.generateDeletedJobsKey(job)
	sc.DeletedJobs.Add(key)
}

func (sc *SchedulerCache) processCleanupJob() {
	jobKey, shutdown := sc.DeletedJobs.Get()
	if shutdown {
		return
	}

	klog.V(5).Infof("the length of deletedJobs is %d", sc.DeletedJobs.Len())

	defer sc.DeletedJobs.Done(jobKey)

	jobUID, jobPgUID, err := sc.parseDeletedJobsKey(jobKey)
	if err != nil {
		klog.Errorf("Failed to get job for process cleanup job, jobKey: %s, err: %v", jobKey, err)
		sc.DeletedJobs.Forget(jobKey)
		return
	}

	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	currJob, found := sc.Jobs[schedulingapi.JobID(jobUID)]
	if !found {
		klog.V(3).Infof("Failed to find Job <%v>, ignore it", jobUID)
		sc.DeletedJobs.Forget(jobKey)
		return
	}

	if schedulingapi.JobTerminated(currJob) {
		newPgVersion := string(currJob.PgUID)
		oldPgVersion := jobPgUID
		klog.V(5).Infof("Just add pguid:%v, try to delete pguid:%v", newPgVersion, oldPgVersion)
		if oldPgVersion == newPgVersion {
			delete(sc.Jobs, currJob.UID)
			metrics.DeleteJobMetrics(currJob.Name, string(currJob.Queue), currJob.Namespace)
			klog.V(3).Infof("Job <%v:%v/%v> was deleted.", currJob.UID, currJob.Namespace, currJob.Name)
		}
		sc.DeletedJobs.Forget(jobKey)
	} else {
		// Retry
		klog.V(3).Infof("Retry to delete Job <%v:%v/%v>", currJob.UID, currJob.Namespace, currJob.Name)
		sc.DeletedJobs.AddRateLimited(jobKey)
	}
}

func (sc *SchedulerCache) IsJobTerminated(jobId schedulingapi.JobID) bool {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()
	job, exists := sc.Jobs[jobId]
	if !exists || job == nil {
		return true
	}
	return schedulingapi.JobTerminated(job)
}

func (sc *SchedulerCache) generateDeletedJobsKey(job *schedulingapi.JobInfo) string {
	// Job UID is namespace + / +name, for example: theNs/theJob
	// Job PgUID is derived from the Job PgUID, for example: d336abea-4f14-42c7-8a6b-092959a31407
	// In the example above, the key ultimately becomes: theNs/theJob/d336abea-4f14-42c7-8a6b-092959a31407
	return fmt.Sprintf("%s/%s", job.UID, job.PgUID)
}

func (sc *SchedulerCache) parseDeletedJobsKey(key string) (jobUID string, jobPgUID string, err error) {
	i := strings.LastIndex(key, "/")
	if i == -1 {
		return "", "", fmt.Errorf("failed to split task key %s", key)
	}

	jobUID = key[:i]
	jobPgUID = key[i+1:]
	return jobUID, jobPgUID, nil
}

func (sc *SchedulerCache) resyncTask(task *schedulingapi.TaskInfo) {
	key := sc.generateErrTaskKey(task)
	sc.errTasks.Add(key)
}

func (sc *SchedulerCache) retryResyncTask(task *schedulingapi.TaskInfo) {
	klog.V(5).Infof("Retry to resync task <%s:%s/%s>", task.UID, task.Namespace, task.Name)
	key := sc.generateErrTaskKey(task)
	sc.errTasks.AddRateLimited(key)
}

func (sc *SchedulerCache) generateErrTaskKey(task *schedulingapi.TaskInfo) string {
	// Job UID is namespace + / +name, for example: theNs/theJob
	// Task UID is derived from the Pod UID, for example: d336abea-4f14-42c7-8a6b-092959a31407
	// In the example above, the key ultimately becomes: theNs/theJob/d336abea-4f14-42c7-8a6b-092959a31407
	return fmt.Sprintf("%s/%s", task.Job, task.UID)
}

func (sc *SchedulerCache) parseErrTaskKey(key string) (*schedulingapi.TaskInfo, error) {
	i := strings.LastIndex(key, "/")
	if i == -1 {
		return nil, fmt.Errorf("failed to split task key %s", key)
	}

	jobUID := key[:i]
	taskUID := key[i+1:]

	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	job, found := sc.Jobs[schedulingapi.JobID(jobUID)]
	if !found {
		return nil, fmt.Errorf("failed to find job %s", jobUID)
	}

	task, found := job.Tasks[schedulingapi.TaskID(taskUID)]
	if !found {
		return nil, fmt.Errorf("failed to find task %s", taskUID)
	}

	return task, nil
}

func (sc *SchedulerCache) processResyncTask() {
	taskKey, shutdown := sc.errTasks.Get()
	if shutdown {
		return
	}

	klog.V(5).Infof("the length of errTasks is %d", sc.errTasks.Len())

	defer sc.errTasks.Done(taskKey)

	task, err := sc.parseErrTaskKey(taskKey)
	if err != nil {
		klog.ErrorS(err, "Failed to get task for sync task", "taskKey", taskKey)
		sc.errTasks.Forget(taskKey)
		return
	}

	reSynced := false
	if err := sc.syncTask(task); err != nil {
		klog.ErrorS(err, "Failed to sync task, retry it", "namespace", task.Namespace, "name", task.Name)
		sc.retryResyncTask(task)
		reSynced = true
	} else {
		klog.V(4).Infof("Successfully synced task <%s/%s>", task.Namespace, task.Name)
		sc.errTasks.Forget(taskKey)
	}

	// execute custom bind err handler call back func if exists.
	if task.CustomBindErrHandler != nil && !task.CustomBindErrHandlerSucceeded {
		err := task.CustomBindErrHandler()
		if err != nil {
			klog.ErrorS(err, "Failed to execute custom bind err handler, retry it.")
		} else {
			task.CustomBindErrHandlerSucceeded = true
		}
		if !task.CustomBindErrHandlerSucceeded && !reSynced {
			sc.resyncTask(task)
		}
	}
}

func (sc *SchedulerCache) runNodeWorker() {
	for sc.processSyncNode() {
	}
}

func (sc *SchedulerCache) processSyncNode() bool {
	nodeWrapper, shutdown := sc.nodeQueue.Get()
	if shutdown {
		return false
	}
	defer sc.nodeQueue.Done(nodeWrapper)

	klog.V(5).Infof("started sync node %s", nodeWrapper.Object)
	err := sc.SyncNode(nodeWrapper.Object)
	if nodeWrapper.IsInInitialList {
		sc.nodeInitialEventTracker.Done(nodeWrapper.Object)
	}
	if err == nil {
		sc.nodeQueue.Forget(nodeWrapper)
		return true
	}

	klog.Errorf("Failed to sync node <%s>, retry it.", nodeWrapper.Object)
	sc.nodeQueue.AddRateLimited(nodeWrapper)
	return true
}

func (sc *SchedulerCache) processSyncHyperNode() {
	worker := func() bool {
		hnWrapper, shutdown := sc.hyperNodesQueue.Get()
		if shutdown {
			return false
		}
		defer sc.hyperNodesQueue.Done(hnWrapper)

		klog.V(5).Infof("started sync hyperNode %s", hnWrapper.Object)
		err := sc.SyncHyperNode(hnWrapper.Object)
		if hnWrapper.IsInInitialList {
			sc.hyperNodesInitialEventTracker.Done(hnWrapper.Object)
		}
		if err == nil {
			sc.hyperNodesQueue.Forget(hnWrapper)
			return true
		}

		klog.ErrorS(err, "Failed to sync hyperNode, retry it.", "name", hnWrapper.Object)
		sc.hyperNodesQueue.AddRateLimited(hnWrapper)
		return true
	}
	for worker() {
	}
}

// AddBindTask add task to be bind to a cache which consumes by go runtime
func (sc *SchedulerCache) AddBindTask(bindContext *BindContext) error {
	klog.V(5).Infof("add bind task %v/%v", bindContext.TaskInfo.Namespace, bindContext.TaskInfo.Name)
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()
	job, task, err := sc.findJobAndTask(bindContext.TaskInfo)
	if err != nil {
		return err
	}

	node, found := sc.Nodes[bindContext.TaskInfo.NodeName]
	if !found {
		return fmt.Errorf("failed to bind Task %v to host %v, host does not exist",
			task.UID, bindContext.TaskInfo.NodeName)
	}

	originalStatus := task.Status
	previousNode, previouslyOccupied := task.NodeName, task.OccupiesTopologyDomain()
	job.UpdateTaskStatus(task, schedulingapi.Binding)

	err = bindContext.TaskInfo.SetPodResourceDecision()
	if err != nil {
		job.UpdateTaskStatus(task, originalStatus)
		return fmt.Errorf("set task %v/%v resource decision failed, err %v", task.Namespace, task.Name, err)
	}
	task.NumaInfo = bindContext.TaskInfo.NumaInfo.Clone()

	// Add task to the node.
	if err := node.AddTask(task); err != nil {
		// After failing to update task to a node we need to revert task status from Releasing,
		// otherwise task might be stuck in the Releasing state indefinitely.
		job.UpdateTaskStatus(task, originalStatus)
		return err
	}

	// Must run before the bind goroutine can observe the task.
	sc.reserveBindNumaResources(node, task, bindContext)

	sc.BindFlowChannel <- bindContext
	if previousNode != task.NodeName || previouslyOccupied != task.OccupiesTopologyDomain() {
		job.TaskPlacementGeneration++
	}

	return nil
}

func (sc *SchedulerCache) processBindTask() {
	for {
		select {
		case bindContext, ok := <-sc.BindFlowChannel:
			if !ok {
				return
			}

			sc.bindCache = append(sc.bindCache, bindContext)
			if len(sc.bindCache) == sc.batchNum {
				sc.BindTask()
			}
		default:
		}

		if len(sc.BindFlowChannel) == 0 {
			break
		}
	}

	if len(sc.bindCache) == 0 {
		return
	}
	sc.BindTask()
}

// executePreBind executes PreBind for one bindContext
func (sc *SchedulerCache) executePreBind(ctx context.Context, bindContext *BindContext, preBinders map[string]PreBinder) error {
	executedPreBinders := make([]PreBinder, 0, len(preBinders))
	for _, preBinder := range preBinders {
		if preBinder == nil {
			continue
		}

		// Record the PreBinder before running it: a failed PreBind may be partially done and
		// still holds what was reserved during allocation, so it has to be rolled back as well.
		executedPreBinders = append(executedPreBinders, preBinder)

		start := time.Now()
		if err := preBinder.PreBind(ctx, bindContext); err != nil {
			for i := len(executedPreBinders) - 1; i >= 0; i-- {
				executedPreBinders[i].PreBindRollBack(ctx, bindContext)
			}
			return err
		}
		metrics.UpdateSchedulingStageDuration(metrics.SchedulingStagePreBind, time.Since(start))
		if bindContext.TaskInfo != nil && bindContext.TaskInfo.Pod != nil {
			metrics.UpdateTaskScheduleDuration(metrics.TaskStagePreBound, metrics.Duration(bindContext.TaskInfo.Pod.CreationTimestamp.Time))
		}
	}

	return nil
}

// executePreBinds executes PreBind for a list of bindContexts
func (sc *SchedulerCache) executePreBinds(ctx context.Context, bindContexts []*BindContext, preBinders map[string]PreBinder) []*BindContext {
	logger := klog.FromContext(ctx)
	successfulBindContexts := make([]*BindContext, 0, len(bindContexts))

	for _, bindContext := range bindContexts {
		if err := sc.executePreBind(ctx, bindContext, preBinders); err != nil {
			reason := fmt.Sprintf("execute preBind for pod %s failed: %v, resync the task", klog.KObj(bindContext.TaskInfo.Pod), err)
			klog.Error(reason)
			sc.resyncTask(bindContext.TaskInfo)
			if updateErr := sc.taskUnschedulable(bindContext.TaskInfo, schedulingapi.PodReasonSchedulerError, reason, ""); updateErr != nil {
				logger.Error(updateErr, "Failed to update pod status", "pod", klog.KObj(bindContext.TaskInfo.Pod))
			}
			continue
		}
		successfulBindContexts = append(successfulBindContexts, bindContext)
	}

	return successfulBindContexts
}

// BindTask do k8s binding with a goroutine
func (sc *SchedulerCache) BindTask() {
	klog.V(5).Infof("batch bind task count %d", sc.batchNum)
	tmpBindCache := make([]*BindContext, len(sc.bindCache))
	copy(tmpBindCache, sc.bindCache)

	// Currently, bindContexts only contain 1 element.
	go func(bindContexts []*BindContext) {
		logger := klog.Background()
		ctx := klog.NewContext(context.Background(), logger)
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		preBinders := sc.binderRegistry.getRegisteredPreBinders()
		successfulPreBindContexts := sc.executePreBinds(cancelCtx, bindContexts, preBinders)
		sc.Bind(ctx, successfulPreBindContexts, preBinders)
	}(tmpBindCache)

	// The slice here needs to point to a new underlying array, otherwise bindCache may not be able to trigger garbage collection immediately
	// if it is not expanded, causing memory leaks.
	sc.bindCache = make([]*BindContext, 0)
}

// keepNumaReservation drops only states known to no longer need a reservation; Unknown and
// future states are kept to avoid releasing one too early.
func keepNumaReservation(status schedulingapi.TaskStatus) bool {
	switch status {
	case schedulingapi.Pending, schedulingapi.Pipelined, schedulingapi.Succeeded, schedulingapi.Failed:
		return false
	default:
		return true
	}
}

// pruneUnassignedNumaPods drops entries with no live task on the same node; safety net for
// missed events and stale resyncs.
// Assumes that lock is already acquired.
func (sc *SchedulerCache) pruneUnassignedNumaPods() {
	for nodeName := range sc.nodesWithUnassignedNumaPods {
		node := sc.Nodes[nodeName]
		if node == nil {
			delete(sc.nodesWithUnassignedNumaPods, nodeName)
			continue
		}
		for podMeta := range node.UnassignedNumaPods {
			// A task that may still hold the reservation must be on the entry's node,
			// and non-terminated tasks on a node live in node.Tasks.
			task, found := node.Tasks[podMeta.PodKey()]
			if found && task.UID == schedulingapi.TaskID(podMeta.UID) &&
				task.NodeName == node.Name && keepNumaReservation(task.Status) {
				continue
			}
			delete(node.UnassignedNumaPods, podMeta)
			klog.V(3).Infof("pruned unassigned numa pod %v from node %s: no in-flight task for this node in cache", podMeta, node.Name)
		}
		if len(node.UnassignedNumaPods) == 0 {
			delete(sc.nodesWithUnassignedNumaPods, nodeName)
		}
	}
}

// Snapshot returns the complete snapshot of the cluster from cache
func (sc *SchedulerCache) Snapshot() *schedulingapi.ClusterInfo {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	snapshot := &schedulingapi.ClusterInfo{
		Nodes:                make(map[string]*schedulingapi.NodeInfo),
		HyperNodes:           make(map[string]*schedulingapi.HyperNodeInfo),
		HyperNodesSetByTier:  make(map[int]sets.Set[string]),
		HyperNodeTierNameMap: make(schedulingapi.HyperNodeTierNameMap),
		RealNodesSet:         make(map[string]sets.Set[string]),
		Jobs:                 make(map[schedulingapi.JobID]*schedulingapi.JobInfo),
		Queues:               make(map[schedulingapi.QueueID]*schedulingapi.QueueInfo),
		NamespaceInfo:        make(map[schedulingapi.NamespaceName]*schedulingapi.NamespaceInfo),
		RevocableNodes:       make(map[string]*schedulingapi.NodeInfo),
		NodeList:             make([]string, len(sc.NodeList)),
		CSINodesStatus:       make(map[string]*schedulingapi.CSINodeStatusInfo),
		NodesInShard:         sets.Set[string]{},
	}

	copy(snapshot.NodeList, sc.NodeList)
	snapshot.NodesInShard = sc.InUseNodesInShard.Clone()
	// Must run before Refresh uses the entries to compute NUMA resources.
	sc.pruneUnassignedNumaPods()
	for _, value := range sc.Nodes {
		value.RefreshNumaSchedulerInfoByCrd()
	}

	for _, value := range sc.CSINodesStatus {
		snapshot.CSINodesStatus[value.CSINodeName] = value.Clone()
	}

	for _, value := range sc.Nodes {
		if !value.Ready() {
			continue
		}

		snapshot.Nodes[value.Name] = value.Clone()

		if value.RevocableZone != "" {
			snapshot.RevocableNodes[value.Name] = snapshot.Nodes[value.Name]
		}
	}

	// Snapshot hyperNodes.
	sc.HyperNodesInfo.Lock()
	snapshot.HyperNodes = sc.HyperNodesInfo.HyperNodes()
	snapshot.HyperNodesSetByTier = sc.HyperNodesInfo.HyperNodesSetByTier()
	snapshot.HyperNodeTierNameMap = sc.HyperNodesInfo.HyperNodeTierNameMap()
	snapshot.RealNodesSet = sc.HyperNodesInfo.RealNodesSet()
	snapshot.HyperNodesReadyToSchedule = sc.HyperNodesInfo.Ready()
	snapshot.HyperNodeGeneration = sc.HyperNodesInfo.Generation()
	sc.HyperNodesInfo.Unlock()

	for _, value := range sc.Queues {
		snapshot.Queues[value.UID] = value.Clone()
	}

	var cloneJobLock sync.Mutex
	var wg sync.WaitGroup

	cloneJob := func(value *schedulingapi.JobInfo) {
		defer wg.Done()
		if value.PodGroup != nil {
			value.Priority = sc.defaultPriority

			priName := value.PodGroup.Spec.PriorityClassName
			if priorityClass, found := sc.PriorityClasses[priName]; found {
				value.Priority = priorityClass.Value
			}

			klog.V(4).Infof("The priority of job <%s/%s> is <%s/%d>",
				value.Namespace, value.Name, priName, value.Priority)
		}

		clonedJob := value.Clone()

		cloneJobLock.Lock()
		snapshot.Jobs[value.UID] = clonedJob
		cloneJobLock.Unlock()
	}

	for _, value := range sc.NamespaceCollection {
		info := value.Snapshot()
		snapshot.NamespaceInfo[info.Name] = info
	}

	for _, value := range sc.Jobs {
		// If no scheduling spec, does not handle it.
		if value.PodGroup == nil {
			klog.V(4).Infof("The scheduling spec of Job <%v:%s/%s> is nil, ignore it.",
				value.UID, value.Namespace, value.Name)

			continue
		}

		if _, found := snapshot.Queues[value.Queue]; !found {
			klog.V(3).Infof("The Queue <%v> of Job <%v/%v> does not exist, ignore it.",
				value.Queue, value.Namespace, value.Name)
			continue
		}

		wg.Add(1)
		go cloneJob(value)
	}
	wg.Wait()

	klog.V(3).InfoS("SnapShot for scheduling", "jobNum", len(snapshot.Jobs), "QueueNum",
		len(snapshot.Queues), "NodeNum", len(snapshot.Nodes))
	if klog.V(4).Enabled() {
		klog.InfoS("HyperNode snapShot for scheduling", "tiers", snapshot.HyperNodesSetByTier, "realNodesSet", snapshot.RealNodesSet, "hyperNodesReadyToSchedule", snapshot.HyperNodesReadyToSchedule)
	}
	return snapshot
}

func (sc *SchedulerCache) SharedDRAManager() fwk.SharedDRAManager {
	return sc.sharedDRAManager
}

// String returns information about the cache in a string format
func (sc *SchedulerCache) String() string {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()
	var b strings.Builder

	b.WriteString("Cache:\n")

	if len(sc.Nodes) > 0 {
		b.WriteString("Nodes:\n")
		for _, n := range sc.Nodes {
			fmt.Fprintf(&b, "\t %s: idle(%v) used(%v) allocatable(%v) pods(%d)\n",
				n.Name, n.Idle, n.Used, n.Allocatable, len(n.Tasks))

			i := 0
			for _, p := range n.Tasks {
				fmt.Fprintf(&b, "\t\t %d: %v\n", i, p)
				i++
			}
		}
	}

	if len(sc.Jobs) > 0 {
		b.WriteString("Jobs:\n")
		for _, job := range sc.Jobs {
			fmt.Fprintf(&b, "\t %s\n", job)
		}
	}

	if len(sc.NamespaceCollection) > 0 {
		b.WriteString("Namespaces:\n")
		for _, ns := range sc.NamespaceCollection {
			info := ns.Snapshot()
			fmt.Fprintf(&b, "\t Namespace(%s)\n", info.Name)
		}
	}

	if len(sc.NodeList) > 0 {
		fmt.Fprintf(&b, "NodeList: %v\n", sc.NodeList)
	}

	return b.String()
}

// RecordJobStatusEvent records related events according to job status.
func (sc *SchedulerCache) RecordJobStatusEvent(job *schedulingapi.JobInfo, updatePG bool) {
	pgUnschedulable := job.PodGroup != nil &&
		(job.PodGroup.Status.Phase == scheduling.PodGroupUnknown ||
			job.PodGroup.Status.Phase == scheduling.PodGroupPending ||
			job.PodGroup.Status.Phase == scheduling.PodGroupInqueue)

	fitErrStr := job.FitError()
	// If pending or unschedulable, record unschedulable event.
	if pgUnschedulable {
		msg := fmt.Sprintf("%v/%v tasks in gang unschedulable: %v",
			len(job.TaskStatusIndex[schedulingapi.Pending]),
			len(job.Tasks),
			fitErrStr)
		// TODO: should we skip pod unschedulable event if pod group is unschedulable due to gates to avoid printing too many messages?
		sc.recordPodGroupEvent(job.PodGroup, v1.EventTypeWarning, string(scheduling.PodGroupUnschedulableType), msg)
	} else if updatePG {
		sc.recordPodGroupEvent(job.PodGroup, v1.EventTypeNormal, string(scheduling.PodGroupScheduled), string(scheduling.PodGroupReady))
	}

	baseErrorMessage := fitErrStr
	if baseErrorMessage == "" {
		baseErrorMessage = schedulingapi.AllNodeUnavailableMsg
	}
	// Update podCondition for tasks Allocated and Pending before job discarded
	for _, status := range []schedulingapi.TaskStatus{schedulingapi.Allocated, schedulingapi.Pending, schedulingapi.Pipelined} {
		statusTasks := job.TaskStatusIndex[status]
		taskInfos := make([]*schedulingapi.TaskInfo, 0, len(statusTasks))
		for _, task := range statusTasks {
			taskInfos = append(taskInfos, task)
		}

		workqueue.ParallelizeUntil(context.TODO(), options.GetTaskUpdaterWorkerNum(), len(taskInfos), func(index int) {
			taskInfo := taskInfos[index]

			// The pod of a scheduling gated task is given
			// the ScheduleGated condition by the api-server. Do not change it.
			if taskInfo.SchGated {
				return
			}

			reason, msg, nominatedNodeName := job.TaskSchedulingReason(taskInfo.UID)
			if len(msg) == 0 {
				msg = baseErrorMessage
			}

			if err := sc.taskUnschedulable(taskInfo, reason, msg, nominatedNodeName); err != nil {
				klog.ErrorS(err, "Failed to update unschedulable task status", "task", klog.KRef(taskInfo.Namespace, taskInfo.Name),
					"reason", reason, "message", msg)
			}
		})
	}
}

// UpdateJobStatus update the status of job and its tasks.
func (sc *SchedulerCache) UpdateJobStatus(job *schedulingapi.JobInfo, updatePGStatus, updatePGAnnotations, updateJobInfo bool) (*schedulingapi.JobInfo, error) {
	if updatePGStatus || updatePGAnnotations {
		if updatePGAnnotations {
			sc.updateJobAnnotations(job)
		}
		pg, err := sc.StatusUpdater.UpdatePodGroup(job.PodGroup)
		if err != nil {
			return nil, err
		}
		job.PodGroup = pg
	}
	if updateJobInfo {
		sc.updateJobInfo(job)
	}
	sc.RecordJobStatusEvent(job, updatePGStatus)

	return job, nil
}

func (sc *SchedulerCache) updateJobAnnotations(job *schedulingapi.JobInfo) {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	if jobInCache, ok := sc.Jobs[job.UID]; ok {
		if jobInCache.PodGroup == nil {
			klog.Warningf("Failed to update job annotations: PodGroup is nil for job %s/%s", jobInCache.Namespace, jobInCache.Name)
			return
		}

		if job.PodGroup == nil {
			klog.Warningf("Failed to update job annotations: PodGroup is nil for job %s/%s", job.Namespace, job.Name)
			return
		}

		if jobInCache.PodGroup.GetAnnotations() == nil {
			jobInCache.PodGroup.SetAnnotations(map[string]string{})
		}
		jobInCache.PodGroup.GetAnnotations()[schedulingapi.JobAllocatedHyperNode] = job.PodGroup.GetAnnotations()[schedulingapi.JobAllocatedHyperNode]
	}
}

func (sc *SchedulerCache) updateJobInfo(job *schedulingapi.JobInfo) {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	if jobInCache, ok := sc.Jobs[job.UID]; ok {
		placementCurrent := jobInCache.TaskPlacementGeneration == job.TaskPlacementGeneration
		if placementCurrent {
			jobInCache.AllocatedHyperNode = job.AllocatedHyperNode
			jobInCache.AllocatedHyperNodeGeneration = job.AllocatedHyperNodeGeneration
			jobInCache.AllocatedHyperNodeDirty = job.AllocatedHyperNodeDirty
			jobInCache.AllocatedTaskPlacementGeneration = job.AllocatedTaskPlacementGeneration
		}
		for subJobID, subJobInCache := range jobInCache.SubJobs {
			if subJob, found := job.SubJobs[subJobID]; found {
				if placementCurrent {
					subJobInCache.AllocatedHyperNode = subJob.AllocatedHyperNode
				}
				subJobInCache.NominatedHyperNode = subJob.NominatedHyperNode
			}
		}
	}
}

// UpdateQueueStatus update the status of queue.
func (sc *SchedulerCache) UpdateQueueStatus(queue *schedulingapi.QueueInfo) error {
	return sc.StatusUpdater.UpdateQueueStatus(queue)
}

func (sc *SchedulerCache) recordPodGroupEvent(podGroup *schedulingapi.PodGroup, eventType, reason, msg string) {
	if podGroup == nil {
		return
	}

	pg := &vcv1beta1.PodGroup{}
	if err := schedulingscheme.Scheme.Convert(&podGroup.PodGroup, pg, nil); err != nil {
		klog.Errorf("Error while converting PodGroup to v1alpha1.PodGroup with error: %v", err)
		return
	}
	sc.Recorder.Eventf(pg, eventType, reason, "%s", msg)
}

func (sc *SchedulerCache) SetMetricsConf(conf map[string]string) {
	sc.metricsConf = conf
}

func (sc *SchedulerCache) GetMetricsConf() map[string]string {
	return sc.metricsConf
}

func (sc *SchedulerCache) GetMetricsData() {
	metricsType := sc.metricsConf["type"]
	if len(metricsType) == 0 {
		klog.V(3).Infof("The metrics type is not set in the volcano scheduler configmap file. " +
			"As a result, the CPU and memory load information of the node is not collected.")
		return
	}

	client, err := source.NewMetricsClient(sc.restConfig, sc.metricsConf)
	if err != nil {
		klog.Errorf("Error creating client: %v\n", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*60)
	defer cancel()
	nodeMetricsMap := make(map[string]*source.NodeMetrics, len(sc.NodeList))
	sc.Mutex.Lock()

	for _, nodeName := range sc.NodeList {
		nodeMetricsMap[nodeName] = &source.NodeMetrics{}
	}
	sc.Mutex.Unlock()

	err = client.NodesMetricsAvg(ctx, nodeMetricsMap)
	if err != nil {
		klog.Errorf("Error getting node metrics: %v\n", err)
		return
	}

	sc.setMetricsData(nodeMetricsMap)
}

func (sc *SchedulerCache) setMetricsData(usageInfo map[string]*source.NodeMetrics) {
	sc.Mutex.Lock()
	defer sc.Mutex.Unlock()

	for nodeName, nodeMetric := range usageInfo {
		nodeUsage := &schedulingapi.NodeUsage{
			CPUUsageAvg: make(map[string]float64),
			MEMUsageAvg: make(map[string]float64),
		}
		nodeUsage.MetricsTime = nodeMetric.MetricsTime
		nodeUsage.CPUUsageAvg[source.NODE_METRICS_PERIOD] = nodeMetric.CPU
		nodeUsage.MEMUsageAvg[source.NODE_METRICS_PERIOD] = nodeMetric.Memory

		nodeInfo, ok := sc.Nodes[nodeName]
		if !ok {
			klog.Errorf("The information about node %s cannot be found in the cache.", nodeName)
			continue
		}
		klog.V(5).Infof("node: %s, ResourceUsage: %+v => %+v", nodeName, *nodeInfo.ResourceUsage, nodeUsage)
		nodeInfo.ResourceUsage = nodeUsage
	}
}

// createImageStateSummary returns a summarizing snapshot of the given image's state.
func (sc *SchedulerCache) createImageStateSummary(state *imageState) *fwk.ImageStateSummary {
	return &fwk.ImageStateSummary{
		Size:     state.size,
		NumNodes: len(state.nodes),
	}
}

func (sc *SchedulerCache) RegisterBinder(name string, binder interface{}) {
	if sc.binderRegistry == nil {
		sc.binderRegistry = NewBinderRegistry()
	}
	sc.binderRegistry.Register(name, binder)
}

func (sc *SchedulerCache) OnSessionOpen() {
	if sc.shardUpdateCoordinator != nil {
		sc.shardUpdateCoordinator.IsSessionRunning.Store(true)
	}
}

func (sc *SchedulerCache) OnSessionClose() {
	if sc.shardUpdateCoordinator != nil {
		sc.shardUpdateCoordinator.IsSessionRunning.Store(false)
		sc.notifySessionEnd()
	}
}

func resolvePodClaimName(pod *v1.Pod, podClaim v1.PodResourceClaim) string {
	if podClaim.ResourceClaimName != nil {
		return *podClaim.ResourceClaimName
	}
	for _, status := range pod.Status.ResourceClaimStatuses {
		if status.Name == podClaim.Name && status.ResourceClaimName != nil {
			return *status.ResourceClaimName
		}
	}
	return ""
}

type pendingDRAResourceClaimError struct {
	err error
}

func (e *pendingDRAResourceClaimError) Error() string {
	return e.err.Error()
}

func isPendingDRAResourceClaimError(err error) bool {
	_, ok := err.(*pendingDRAResourceClaimError)
	return ok
}

func addDRAResource(dst map[string]*schedulingapi.DRAResource, deviceClass string, count int64, capacity map[string]resource.Quantity) {
	if dst[deviceClass] == nil {
		dst[deviceClass] = &schedulingapi.DRAResource{}
		if len(capacity) > 0 {
			dst[deviceClass].Capacity = make(map[string]resource.Quantity)
		}
	}
	dst[deviceClass].Count = schedulingapi.SaturatingAdd(dst[deviceClass].Count, count)
	for dim, reqQty := range capacity {
		// Add the capacity contributed by count devices.
		total := reqQty.DeepCopy()
		total.Mul(count)
		capQty := dst[deviceClass].Capacity[dim]
		capQty.Add(total)
		dst[deviceClass].Capacity[dim] = capQty
	}
}

// buildDRACapacity builds a map of DRA consumable capacity dimensions from CapacityRequirements.
// It returns nil when consumableCapacityEnabled is false or there is no request. Shared by the
// Exactly and FirstAvailable paths.
func buildDRACapacity(req *resourcev1.CapacityRequirements, consumableCapacityEnabled bool) map[string]resource.Quantity {
	if !consumableCapacityEnabled || req == nil || len(req.Requests) == 0 {
		return nil
	}
	capacity := make(map[string]resource.Quantity, len(req.Requests))
	for dim, reqQty := range req.Requests {
		capacity[string(dim)] = reqQty.DeepCopy()
	}
	return capacity
}

// draCapacityEqual reports whether two DRA consumable capacity dimension maps are fully identical:
// the dimension name sets are the same and every dimension has an equal quantity. Used to validate
// consistency across FirstAvailable subrequests.
func draCapacityEqual(a, b map[string]resource.Quantity) bool {
	if len(a) != len(b) {
		return false
	}
	for dim, qa := range a {
		qb, ok := b[dim]
		if !ok || qa.Cmp(qb) != 0 {
			return false
		}
	}
	return true
}

// resolveFirstAvailableDRA resolves a DRA quota request over the FirstAvailable priority list.
// FirstAvailable is a prioritized list, so the scheduling phase cannot predict which subrequest
// will eventually be selected. This imposes an artificial constraint: all subrequests must have
// the same non-empty DeviceClassName and the same Count (0 is treated as the default 1), and must
// not use AllocationMode=All (whose count is indeterminate). When DRAConsumableCapacity is enabled,
// the Capacity dimensions of all subrequests must also be fully identical.
// When the constraints hold, it returns the normalized deviceClass, count and capacity;
// skip=true means the constraints are not satisfied and the caller should skip quota tracking
// for this request.
func resolveFirstAvailableDRA(claimKey, reqName string, subRequests []resourcev1.DeviceSubRequest, consumableCapacityEnabled bool) (deviceClass string, count int64, capacity map[string]resource.Quantity, skip bool) {
	if len(subRequests) == 0 {
		return "", 0, nil, true
	}

	// Use the first subrequest as the baseline
	base := subRequests[0]
	if base.AllocationMode == resourcev1.DeviceAllocationModeAll {
		klog.Warningf("ResourceClaim %s request %s uses FirstAvailable with AllocationMode=All; DRA quota tracking is skipped", claimKey, reqName)
		return "", 0, nil, true
	}
	baseDeviceClass := base.DeviceClassName
	if baseDeviceClass == "" {
		klog.Warningf("ResourceClaim %s request %s uses FirstAvailable with empty DeviceClassName; DRA quota tracking is skipped", claimKey, reqName)
		return "", 0, nil, true
	}
	baseCount := base.Count
	if baseCount == 0 {
		baseCount = 1
	}
	baseCapacity := buildDRACapacity(base.Capacity, consumableCapacityEnabled)

	// Verify that the remaining subrequests match the baseline
	for i := 1; i < len(subRequests); i++ {
		sub := subRequests[i]
		if sub.AllocationMode == resourcev1.DeviceAllocationModeAll {
			klog.Warningf("ResourceClaim %s request %s uses FirstAvailable with AllocationMode=All in subrequest %d; DRA quota tracking is skipped", claimKey, reqName, i)
			return "", 0, nil, true
		}
		if sub.DeviceClassName != baseDeviceClass {
			klog.Warningf("ResourceClaim %s request %s uses FirstAvailable with inconsistent DeviceClassName (%s vs %s); DRA quota tracking is skipped", claimKey, reqName, sub.DeviceClassName, baseDeviceClass)
			return "", 0, nil, true
		}
		subCount := sub.Count
		if subCount == 0 {
			subCount = 1
		}
		if subCount != baseCount {
			klog.Warningf("ResourceClaim %s request %s uses FirstAvailable with inconsistent Count (%d vs %d); DRA quota tracking is skipped", claimKey, reqName, subCount, baseCount)
			return "", 0, nil, true
		}
		if consumableCapacityEnabled && !draCapacityEqual(baseCapacity, buildDRACapacity(sub.Capacity, consumableCapacityEnabled)) {
			klog.Warningf("ResourceClaim %s request %s uses FirstAvailable with inconsistent Capacity; DRA quota tracking is skipped", claimKey, reqName)
			return "", 0, nil, true
		}
	}

	return baseDeviceClass, baseCount, baseCapacity, false
}

// buildTaskDRAInfo builds aggregated and per-claim DRA resource requests from Pod ResourceClaims.
func (sc *SchedulerCache) buildTaskDRAInfo(pod *v1.Pod) (map[string]*schedulingapi.DRAResource, map[string]map[string]*schedulingapi.DRAResource, []string, error) {
	if !utilfeature.DefaultFeatureGate.Enabled(kubefeatures.DynamicResourceAllocation) || len(pod.Spec.ResourceClaims) == 0 || sc.resourceClaimCache == nil {
		return nil, nil, nil, nil
	}

	result := make(map[string]*schedulingapi.DRAResource)
	claimResources := make(map[string]map[string]*schedulingapi.DRAResource)
	consumableCapacityEnabled := utilfeature.DefaultFeatureGate.Enabled(kubefeatures.DRAConsumableCapacity)

	for _, podClaim := range pod.Spec.ResourceClaims {
		templateClaim := podClaim.ResourceClaimTemplateName != nil
		claimName := resolvePodClaimName(pod, podClaim)
		if claimName == "" {
			if templateClaim {
				return nil, nil, nil, &pendingDRAResourceClaimError{
					err: fmt.Errorf("ResourceClaim for pod claim %s in pod %s/%s is not resolved yet", podClaim.Name, pod.Namespace, pod.Name),
				}
			}
			return nil, nil, nil, fmt.Errorf("failed to resolve ResourceClaim name for pod claim %s in pod %s/%s", podClaim.Name, pod.Namespace, pod.Name)
		}
		claimKey := pod.Namespace + "/" + claimName
		if _, exists := claimResources[claimKey]; exists {
			continue
		}

		obj, err := sc.resourceClaimCache.Get(claimKey)
		if err != nil || obj == nil {
			if templateClaim {
				if err != nil {
					return nil, nil, nil, &pendingDRAResourceClaimError{
						err: fmt.Errorf("ResourceClaim %s for pod %s/%s is not synced yet: %w", claimKey, pod.Namespace, pod.Name, err),
					}
				}
				return nil, nil, nil, &pendingDRAResourceClaimError{
					err: fmt.Errorf("ResourceClaim %s for pod %s/%s is not synced yet", claimKey, pod.Namespace, pod.Name),
				}
			}
			if err != nil {
				return nil, nil, nil, fmt.Errorf("failed to get ResourceClaim %s: %w", claimKey, err)
			}
			return nil, nil, nil, fmt.Errorf("failed to get ResourceClaim %s: cache returned nil object", claimKey)
		}
		claim, ok := obj.(*resourcev1.ResourceClaim)
		if !ok {
			return nil, nil, nil, fmt.Errorf("ResourceClaim cache entry %s has unexpected type %T", claimKey, obj)
		}

		perClaim := make(map[string]*schedulingapi.DRAResource)
		for _, req := range claim.Spec.Devices.Requests {
			var deviceClass string
			var count int64
			var capacity map[string]resource.Quantity
			if req.FirstAvailable != nil {
				var skip bool
				deviceClass, count, capacity, skip = resolveFirstAvailableDRA(claimKey, req.Name, req.FirstAvailable, consumableCapacityEnabled)
				if skip {
					continue
				}
			} else {
				// Check Exactly field
				if req.Exactly == nil {
					continue
				}
				if req.Exactly.AllocationMode == resourcev1.DeviceAllocationModeAll {
					klog.Warningf("ResourceClaim %s uses allocationMode=All; DRA quota tracking is skipped for request %s", claimKey, req.Name)
					continue
				}
				deviceClass = req.Exactly.DeviceClassName
				if deviceClass == "" {
					continue
				}

				count = req.Exactly.Count
				// If AllocationMode is ExactCount and this field is not specified, the default is one.
				if count == 0 {
					count = 1
				}

				capacity = buildDRACapacity(req.Exactly.Capacity, consumableCapacityEnabled)
			}
			addDRAResource(perClaim, deviceClass, count, capacity)
			addDRAResource(result, deviceClass, count, capacity)
		}
		if len(perClaim) > 0 {
			claimResources[claimKey] = perClaim
		}
	}

	if len(claimResources) == 0 {
		return nil, nil, nil, nil
	}
	claimKeys := make([]string, 0, len(claimResources))
	for claimKey := range claimResources {
		claimKeys = append(claimKeys, claimKey)
	}
	sort.Strings(claimKeys)

	if len(result) == 0 {
		result = nil
	}
	return result, claimResources, claimKeys, nil
}
