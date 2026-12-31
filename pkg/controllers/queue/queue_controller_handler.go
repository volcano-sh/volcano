/*
Copyright 2019 The Volcano Authors.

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

package queue

import (
	"fmt"

	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	busv1alpha1 "volcano.sh/apis/pkg/apis/bus/v1alpha1"
	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/controllers/apis"
	"volcano.sh/volcano/pkg/controllers/metrics"
	controllerutil "volcano.sh/volcano/pkg/util"
)

func (c *queuecontroller) enqueue(req *apis.Request) {
	c.queue.Add(req)
}

func (c *queuecontroller) addQueue(obj interface{}) {
	queue := obj.(*schedulingv1beta1.Queue)

	req := &apis.Request{
		QueueName: queue.Name,

		Event:  busv1alpha1.OutOfSyncEvent,
		Action: busv1alpha1.SyncQueueAction,
	}

	c.enqueue(req)
}

func (c *queuecontroller) deleteQueue(obj interface{}) {
	queue, ok := obj.(*schedulingv1beta1.Queue)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("Couldn't get object from tombstone %#v.", obj)
			return
		}
		queue, ok = tombstone.Obj.(*schedulingv1beta1.Queue)
		if !ok {
			klog.Errorf("Tombstone contained object that is not a Queue: %#v.", obj)
			return
		}
	}

	metrics.DeleteQueueMetrics(queue.Name)
	c.pgMutex.Lock()
	defer c.pgMutex.Unlock()
	delete(c.podGroups, queue.Name)
}

func (c *queuecontroller) updateQueue(oldObj, newObj interface{}) {
	oldQueue := oldObj.(*schedulingv1beta1.Queue)
	newQueue := newObj.(*schedulingv1beta1.Queue)

	if oldQueue.Spec.Parent != newQueue.Spec.Parent {
		c.addQueue(newObj)
	}
}

func (c *queuecontroller) addPodGroup(obj interface{}) {
	pg := obj.(*schedulingv1beta1.PodGroup)
	if controllerutil.HasNamespaceQueuePrefix(pg.Spec.Queue) {
		return
	}
	key, _ := cache.MetaNamespaceKeyFunc(obj)

	c.pgMutex.Lock()
	defer c.pgMutex.Unlock()

	if c.podGroups[pg.Spec.Queue] == nil {
		c.podGroups[pg.Spec.Queue] = make(map[string]struct{})
	}
	c.podGroups[pg.Spec.Queue][key] = struct{}{}

	req := &apis.Request{
		QueueName: pg.Spec.Queue,

		Event:  busv1alpha1.OutOfSyncEvent,
		Action: busv1alpha1.SyncQueueAction,
	}

	c.enqueue(req)
}

func (c *queuecontroller) updatePodGroup(old, new interface{}) {
	oldPG := old.(*schedulingv1beta1.PodGroup)
	newPG := new.(*schedulingv1beta1.PodGroup)

	// Note: we have no use case update PodGroup.Spec.Queue
	// So do not consider it here.
	if oldPG.Spec.Queue != newPG.Spec.Queue {
		c.deletePodGroup(oldPG)
		c.addPodGroup(newPG)
		return
	}

	if oldPG.Status.Phase != newPG.Status.Phase {
		c.addPodGroup(newPG)
	}
}

func (c *queuecontroller) deletePodGroup(obj interface{}) {
	pg, ok := obj.(*schedulingv1beta1.PodGroup)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			klog.Errorf("Couldn't get object from tombstone %#v.", obj)
			return
		}
		pg, ok = tombstone.Obj.(*schedulingv1beta1.PodGroup)
		if !ok {
			klog.Errorf("Tombstone contained object that is not a PodGroup: %#v.", obj)
			return
		}
	}
	if controllerutil.HasNamespaceQueuePrefix(pg.Spec.Queue) {
		return
	}

	key, _ := cache.DeletionHandlingMetaNamespaceKeyFunc(obj)

	c.pgMutex.Lock()
	defer c.pgMutex.Unlock()

	delete(c.podGroups[pg.Spec.Queue], key)

	req := &apis.Request{
		QueueName: pg.Spec.Queue,

		Event:  busv1alpha1.OutOfSyncEvent,
		Action: busv1alpha1.SyncQueueAction,
	}

	c.enqueue(req)
}

func (c *queuecontroller) addCommand(obj interface{}) {
	cmd, ok := obj.(*busv1alpha1.Command)
	if !ok {
		klog.Errorf("Obj %v is not command.", obj)
		return
	}

	c.commandQueue.Add(cmd)
}

// reconcilePodGroups makes the PodGroup cache of a queue match the
// PodGroups known to the informer, and returns the current PodGroup keys of
// the queue.
//
// Deleting a queue drops its cache entry. If the queue is recreated under the
// same name, no event is emitted for the PodGroups that kept running.
func (c *queuecontroller) reconcilePodGroups(queueName string) ([]string, error) {
	// Serialize the informer snapshot with PodGroup event handlers so that an
	// older snapshot cannot overwrite a more recent event.
	c.pgMutex.Lock()
	defer c.pgMutex.Unlock()

	objs, err := c.pgInformer.Informer().GetIndexer().ByIndex(podGroupQueueIndex, queueName)
	if err != nil {
		return nil, fmt.Errorf("failed to list PodGroups of queue %s: %w", queueName, err)
	}

	current := make(map[string]struct{}, len(objs))
	podGroups := make([]string, 0, len(objs))
	for _, obj := range objs {
		key, err := cache.MetaNamespaceKeyFunc(obj)
		if err != nil {
			return nil, fmt.Errorf("failed to get PodGroup key for queue %s: %w", queueName, err)
		}
		current[key] = struct{}{}
		podGroups = append(podGroups, key)
	}
	if len(current) == 0 {
		delete(c.podGroups, queueName)
		return nil, nil
	}
	c.podGroups[queueName] = current
	return podGroups, nil
}

func (c *queuecontroller) recordEventsForQueue(name, eventType, reason, message string) {
	queue, err := c.queueLister.Get(name)
	if err != nil {
		klog.Errorf("Get queue %s failed for %v.", name, err)
		return
	}

	c.recorder.Event(queue, eventType, reason, message)
}
