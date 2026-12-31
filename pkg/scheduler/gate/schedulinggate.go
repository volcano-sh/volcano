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

package gate

import (
	"sync"
	"sync/atomic"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
)

const (
	// DefaultWorkerNum is the default number of async gate removal workers.
	DefaultWorkerNum = 5

	// bufferPerWorker is the channel buffer size per worker.
	bufferPerWorker = 200
)

// SchGateManager handles asynchronous removal of Volcano scheduling gates from pods.
// When the SchedulingGatesQueueAdmission feature is enabled, pods opt in via the
// scheduling.volcano.sh/queue-allocation-gate annotation. The webhook injects a scheduling
// gate at creation time, and this manager removes it asynchronously after the queue capacity
// check passes, allowing cluster autoscalers to see the Unschedulable condition only when
// it reflects genuine cluster resource shortage rather than queue limits.
type SchGateManager struct {
	kubeClient   kubernetes.Interface
	opCh         chan gateRemovalOp
	workersWg    sync.WaitGroup
	stopCh       chan struct{}
	workerNum    int
	shutdownOnce sync.Once
	stopped      atomic.Bool
}

type gateRemovalOp struct {
	namespace        string
	name             string
	policySync       bool
	expectedUID      types.UID
	expectedRevision string
}

// NewSchGateManager creates a new gate manager with the given client and worker count.
func NewSchGateManager(kubeClient kubernetes.Interface, workerNum int) *SchGateManager {
	if workerNum < 1 {
		workerNum = DefaultWorkerNum
	}
	return &SchGateManager{
		kubeClient: kubeClient,
		stopCh:     make(chan struct{}),
		workerNum:  workerNum,
	}
}

// Start launches the async gate removal workers.
func (m *SchGateManager) Start() {
	channelSize := m.workerNum * bufferPerWorker
	m.opCh = make(chan gateRemovalOp, channelSize)

	for i := 0; i < m.workerNum; i++ {
		m.workersWg.Add(1)
		go m.worker()
	}
	klog.V(3).Infof("Started %d async workers for gate removal", m.workerNum)
}

// Stop shuts down all workers and waits for them to finish.
func (m *SchGateManager) Stop() {
	m.shutdownOnce.Do(func() {
		m.stopped.Store(true)
		close(m.stopCh)
		m.workersWg.Wait()
		klog.V(3).Infof("Async gate removal workers shut down")
	})
}

func (m *SchGateManager) worker() {
	defer m.workersWg.Done()
	for {
		select {
		case <-m.stopCh:
			klog.V(4).Infof("Scheduling gate operation worker shutting down")
			return
		case op := <-m.opCh:
			var err error
			if op.policySync {
				err = cache.RemoveVolcanoPolicySyncGate(m.kubeClient, op.namespace, op.name, op.expectedUID, op.expectedRevision)
			} else {
				err = cache.RemoveVolcanoSchGate(m.kubeClient, op.namespace, op.name)
			}
			if err != nil {
				klog.Errorf("Failed to remove gate from %s/%s: %v", op.namespace, op.name, err)
			} else {
				klog.V(3).Infof("Removed Volcano scheduling gate from pod %s/%s", op.namespace, op.name)
			}
		}
	}
}

// Enqueue queues an async gate removal for the given task.
// Returns true if the operation was enqueued, false if the channel is full or the task
// does not have only the Volcano scheduling gate.
func (m *SchGateManager) Enqueue(task *api.TaskInfo) bool {
	if !api.HasOnlyVolcanoSchedulingGate(task.Pod) {
		return false
	}
	op := gateRemovalOp{
		namespace: task.Namespace,
		name:      task.Name,
	}
	return m.enqueue(op)
}

// EnqueuePolicySync queues removal of the policy synchronization gate after
// the scheduler has observed the required PodGroup policy revision.
func (m *SchGateManager) EnqueuePolicySync(task *api.TaskInfo) bool {
	if task == nil || !api.HasPodGroupPolicySyncGate(task.Pod) {
		return false
	}
	revision := api.PodGroupPolicyRequiredRevision(task.Pod)
	if revision == "" {
		return false
	}
	return m.enqueue(gateRemovalOp{
		namespace:        task.Namespace,
		name:             task.Name,
		policySync:       true,
		expectedUID:      task.Pod.UID,
		expectedRevision: revision,
	})
}

func (m *SchGateManager) enqueue(op gateRemovalOp) bool {
	if m.opCh == nil || m.stopped.Load() {
		return false
	}
	select {
	case <-m.stopCh:
		return false
	case m.opCh <- op:
		klog.V(3).Infof("Queued gate removal for %s/%s", op.namespace, op.name)
		return true
	default:
		klog.Warningf("Gate operation queue full, skipping gate removal for %s/%s", op.namespace, op.name)
		return false
	}
}
