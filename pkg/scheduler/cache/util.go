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
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"
	"stathat.com/c/consistent"

	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/features"
	schedulingapi "volcano.sh/volcano/pkg/scheduler/api"
	commonutil "volcano.sh/volcano/pkg/util"
)

func resolveQueueReference(namespace, reference, defaultQueue string) (schedulingapi.QueueID, error) {
	if reference == "" {
		reference = defaultQueue
	}
	if commonutil.HasNamespaceQueuePrefix(reference) &&
		!utilfeature.DefaultFeatureGate.Enabled(features.NamespaceQueue) {
		return "", fmt.Errorf("NamespaceQueue feature is disabled")
	}
	if reference == "" {
		return "", nil
	}
	resolved, err := commonutil.ResolveWorkloadQueueReference(namespace, reference, "")
	if err != nil {
		return "", err
	}
	if resolved.Scope == commonutil.ClusterQueueReferenceScope {
		return schedulingapi.QueueID(resolved.Name), nil
	}
	return schedulingapi.NamespaceQueueID(resolved.Namespace, resolved.Name), nil
}

type hyperNodeEventSource string

const (
	hyperNodeEventSourceNode      hyperNodeEventSource = "node"
	hyperNodeEventSourceHyperNode hyperNodeEventSource = "hyperNode"
)

// responsibleForPod returns false at following conditions:
// 1. The current scheduler is not specified scheduler in Pod's spec.
// 2. The Job which the Pod belongs is not assigned to current scheduler based on the hash algorithm in multi-schedulers scenario
func responsibleForPod(pod *v1.Pod, schedulerNames []string, mySchedulerPodName string, c *consistent.Consistent) bool {
	if !slices.Contains(schedulerNames, pod.Spec.SchedulerName) {
		return false
	}
	if c != nil {
		var key string
		if len(pod.OwnerReferences) != 0 {
			key = pod.OwnerReferences[0].Name
		} else {
			key = pod.Name
		}
		schedulerPodName, err := c.Get(key)
		if err != nil {
			klog.Errorf("Failed to get scheduler by hash algorithm, err: %v", err)
		}
		if schedulerPodName != mySchedulerPodName {
			return false
		}
	}

	klog.V(4).Infof("schedulerPodName %v is responsible to Pod %v/%v", mySchedulerPodName, pod.Namespace, pod.Name)
	return true
}

// responsibleForNode returns true if the Node is assigned to current scheduler in multi-scheduler scenario
func responsibleForNode(nodeName string, mySchedulerPodName string, c *consistent.Consistent) bool {
	if c != nil {
		schedulerPodName, err := c.Get(nodeName)
		if err != nil {
			klog.Errorf("Failed to get scheduler by hash algorithm, err: %v", err)
		}
		if schedulerPodName != mySchedulerPodName {
			return false
		}
	}

	klog.V(4).Infof("schedulerPodName %v is responsible to Node %v", mySchedulerPodName, nodeName)
	return true
}

// responsibleForPodGroup returns true if Job which PodGroup belongs is assigned to current scheduler in multi-schedulers scenario
func responsibleForPodGroup(pg *scheduling.PodGroup, mySchedulerPodName string, c *consistent.Consistent) bool {
	if c != nil {
		var key string
		if len(pg.OwnerReferences) != 0 {
			key = pg.OwnerReferences[0].Name
		} else {
			key = pg.Name
		}
		schedulerPodName, err := c.Get(key)
		if err != nil {
			klog.Errorf("Failed to get scheduler by hash algorithm, err: %v", err)
		}
		if schedulerPodName != mySchedulerPodName {
			return false
		}
	}

	klog.V(4).Infof("schedulerPodName %v is responsible to PodGroup %v/%v", mySchedulerPodName, pg.Namespace, pg.Name)
	return true
}

// getMultiSchedulerInfo return the Pod name of current scheduler and the hash table for all schedulers
func getMultiSchedulerInfo() (schedulerPodName string, c *consistent.Consistent) {
	multiSchedulerEnable := os.Getenv("MULTI_SCHEDULER_ENABLE")
	mySchedulerPodName := os.Getenv("SCHEDULER_POD_NAME")
	c = nil
	if multiSchedulerEnable == "true" {
		klog.V(3).Infof("multiSchedulerEnable true")
		schedulerNumStr := os.Getenv("SCHEDULER_NUM")
		schedulerNum, err := strconv.Atoi(schedulerNumStr)
		if err != nil {
			schedulerNum = 1
		}
		index := strings.LastIndex(mySchedulerPodName, "-")
		baseName := mySchedulerPodName[0:index]
		c = consistent.New()
		for i := 0; i < schedulerNum; i++ {
			name := fmt.Sprintf("%s-%d", baseName, i)
			c.Add(name)
		}
	}
	return mySchedulerPodName, c
}

func getHyperNodeEventSource(source string) []string {
	parts := strings.Split(source, "/")
	if len(parts) != 2 {
		return nil
	}
	return parts
}

// RemoveVolcanoSchGate removes the Volcano scheduling gate from a pod by namespace and name.
// Returns nil if gate is successfully removed or already removed (idempotent).
func RemoveVolcanoSchGate(kubeClient kubernetes.Interface, namespace, name string) error {
	// We only need to specify the gate we want to remove.
	// The "$patch": "delete" directive tells the Strategic Merge Patcher
	// to find the gate with this name and remove it.
	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"schedulingGates": []map[string]interface{}{
				{
					"name":   scheduling.QueueAllocationGateKey,
					"$patch": "delete",
				},
			},
		},
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}

	_, err = kubeClient.CoreV1().Pods(namespace).Patch(
		context.Background(),
		name,
		types.StrategicMergePatchType,
		patchBytes,
		metav1.PatchOptions{})

	return err
}

// RemoveVolcanoPolicySyncGate removes the policy synchronization gate only
// when the Pod still represents the revision that caused the operation to be
// queued. This prevents a delayed worker from changing a replacement Pod or a
// Pod that has already moved to another policy revision.
func RemoveVolcanoPolicySyncGate(kubeClient kubernetes.Interface, namespace, name string, expectedUID types.UID, expectedRevision string) error {
	if expectedRevision == "" {
		return nil
	}
	pod, err := kubeClient.CoreV1().Pods(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if expectedUID != "" && pod.UID != expectedUID {
		return fmt.Errorf("pod %s/%s was replaced while removing policy sync gate", namespace, name)
	}
	if schedulingapi.PodGroupPolicyRequiredRevision(pod) != expectedRevision || !schedulingapi.HasPodGroupPolicySyncGate(pod) {
		return nil
	}

	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"schedulingGates": []map[string]interface{}{{
				"name":   scheduling.PodGroupPolicySyncGateKey,
				"$patch": "delete",
			}},
		},
	}
	if pod.ResourceVersion != "" {
		// The GET above is part of the safety check. Including its resource
		// version makes the gate removal fail instead of applying to a Pod that
		// changed after the check.
		patch["metadata"] = map[string]interface{}{
			"resourceVersion": pod.ResourceVersion,
		}
	}
	patchBytes, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = kubeClient.CoreV1().Pods(namespace).Patch(
		context.Background(), name, types.StrategicMergePatchType, patchBytes, metav1.PatchOptions{})
	return err
}
