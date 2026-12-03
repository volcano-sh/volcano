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

package util

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/metrics"
	"volcano.sh/volcano/pkg/util"
)

type PredicateHelper interface {
	PredicateNodes(task *api.TaskInfo, nodes []*api.NodeInfo, fn api.PredicateFn, enableErrorCache bool, nodesInShard sets.Set[string]) ([]*api.NodeInfo, *api.FitErrors)
	BatchPredicateNodes(task *api.TaskInfo, nodes []*api.NodeInfo, fn api.BatchPredicateFn) ([]*api.NodeInfo, *api.FitErrors)
}

type predicateHelper struct {
	taskPredicateErrorCache map[string]map[string]error
	feasibleNodeTarget      *int32
}

// PredicateNodes returns the specified number of nodes that fit a task
func (ph *predicateHelper) PredicateNodes(task *api.TaskInfo, nodes []*api.NodeInfo, fn api.PredicateFn, enableErrorCache bool, nodesInShard sets.Set[string]) ([]*api.NodeInfo, *api.FitErrors) {
	fe := api.NewFitErrors()

	// don't enable error cache if task's TaskRole is empty, because different pods with empty TaskRole will all
	// have the same taskGroupID, and one pod predicate failed, all other pods will also be failed
	// see issue: https://github.com/volcano-sh/volcano/issues/3527
	if len(task.TaskRole) == 0 {
		enableErrorCache = false
	}

	allNodes := len(nodes)
	if allNodes == 0 {
		return make([]*api.NodeInfo, 0), fe
	}
	numNodesToFind := CalculateNumOfFeasibleNodesToFind(int32(allNodes))
	if ph.feasibleNodeTarget != nil {
		numNodesToFind = min(*ph.feasibleNodeTarget, int32(allNodes))
	}

	//allocate enough space to avoid growing it
	predicateNodes := make([]*api.NodeInfo, numNodesToFind)

	numFoundNodes := int32(0)
	processedNodes := int32(0)

	var taskGroupid string
	var nodeErrorCache map[string]error
	var taskFailedBefore bool
	if enableErrorCache {
		taskGroupid = taskGroupID(task)
		nodeErrorCache, taskFailedBefore = ph.taskPredicateErrorCache[taskGroupid]
		if nodeErrorCache == nil {
			nodeErrorCache = map[string]error{}
		}
	}
	nodeErrors := make([]error, allNodes)

	startIndex := int(lastProcessedNodeIndex.Load())

	//create a context with cancellation
	ctx, cancel := context.WithCancel(context.Background())

	checkNode := func(index int) {
		// Check the nodes starting from where is left off in the previous scheduling cycle,
		// to make sure all nodes have the same chance of being examined across pods.
		node := nodes[(startIndex+index)%allNodes]
		atomic.AddInt32(&processedNodes, 1)
		klog.V(4).Infof("Considering Task <%v/%v> on node <%v>: <%v> vs. <%v>",
			task.Namespace, task.Name, node.Name, task.Resreq, node.Idle)

		// Check if the task had "predicate" failure before.
		// And then check if the task failed to predict on this node before.
		if enableErrorCache && taskFailedBefore {
			errC, ok := nodeErrorCache[node.Name]

			if ok {
				nodeErrors[index] = errC
				return
			}
		}

		if options.ServerOpts.ShardingMode == util.HardShardingMode && !nodesInShard.Has(node.Name) {
			err := fmt.Errorf("node isn't in scheduler node shard")
			klog.V(5).Infof("Predicates failed: node %s is not in scheduler shard", node.Name)
			nodeErrors[index] = err
			return
		}

		// TODO (k82cn): Enable eCache for performance improvement.
		if err := fn(task, node); err != nil {
			klog.V(5).InfoS("Predicate failed", "task", klog.KRef(task.Namespace, task.Name), "node", node.Name, "err", err)
			nodeErrors[index] = err
			return
		}

		//check if the number of found nodes is more than the numNodesTofind
		length := atomic.AddInt32(&numFoundNodes, 1)
		if length > numNodesToFind {
			cancel()
			atomic.AddInt32(&numFoundNodes, -1)
		} else {
			predicateNodes[length-1] = node
		}
	}

	//workqueue.ParallelizeUntil(context.TODO(), 16, len(nodes), checkNode)
	predicateStart := time.Now()
	workqueue.ParallelizeUntil(ctx, 16, allNodes, checkNode)
	metrics.UpdateSchedulingStageDuration(metrics.SchedulingStagePredicate, time.Since(predicateStart))

	predicateNodes = predicateNodes[:numFoundNodes]
	for i, nodeErr := range nodeErrors {
		if nodeErr == nil {
			continue
		}
		nodeName := nodes[(startIndex+i)%allNodes].Name
		if enableErrorCache {
			nodeErrorCache[nodeName] = nodeErr
		}
		fe.SetNodeError(nodeName, nodeErr)
	}
	if enableErrorCache && len(nodeErrorCache) > 0 {
		ph.taskPredicateErrorCache[taskGroupid] = nodeErrorCache
	}

	newIndex := int64((startIndex + int(processedNodes)) % allNodes)
	lastProcessedNodeIndex.Store(newIndex)

	return predicateNodes, fe
}

// BatchPredicateNodes returns the nodes that survive the batch predicate function,
// recording the per-node rejection statuses in the returned FitErrors.
func (ph *predicateHelper) BatchPredicateNodes(task *api.TaskInfo, nodes []*api.NodeInfo, fn api.BatchPredicateFn) ([]*api.NodeInfo, *api.FitErrors) {
	fe := api.NewFitErrors()

	survivors, statusByNode, err := fn(task, nodes)
	if err != nil {
		batchErr := fmt.Sprintf("batch predicate failed: %v", err)
		for _, node := range nodes {
			fe.SetNodeError(node.Name, api.NewFitError(task, node, batchErr))
		}
		return nil, fe
	}

	nodeByName := make(map[string]*api.NodeInfo, len(nodes))
	for _, node := range nodes {
		nodeByName[node.Name] = node
	}
	for nodeName, statuses := range statusByNode {
		if len(statuses) == 0 {
			continue
		}
		node, found := nodeByName[nodeName]
		if !found {
			klog.V(4).InfoS("Batch predicate reported unknown node", "node", nodeName)
			continue
		}
		fe.SetNodeError(nodeName, api.NewFitErrWithStatus(task, node, statuses...))
	}

	return survivors, fe
}

func taskGroupID(task *api.TaskInfo) string {
	return fmt.Sprintf("%s/%s", task.Job, task.TaskRole)
}

func NewPredicateHelper() PredicateHelper {
	return &predicateHelper{taskPredicateErrorCache: map[string]map[string]error{}}
}

// NewPredicateHelperWithFeasibleNodeTarget creates a helper with a fixed
// feasible-node target, capped by the candidate count on each call.
func NewPredicateHelperWithFeasibleNodeTarget(target int32) PredicateHelper {
	target = max(target, 0)
	return &predicateHelper{
		taskPredicateErrorCache: map[string]map[string]error{},
		feasibleNodeTarget:      &target,
	}
}

// GetPredicatedNodeByShard return predicateNodes by shard
func GetPredicatedNodeByShard(predicateNodes []*api.NodeInfo, nodesInShard sets.Set[string]) [2][]*api.NodeInfo {
	var candidateNodes [2][]*api.NodeInfo
	var candidateNodesInShard []*api.NodeInfo
	var candidateNodesInOtherShards []*api.NodeInfo
	shardingMode := options.ServerOpts.ShardingMode
	for _, node := range predicateNodes {
		if shardingMode == util.SoftShardingMode && nodesInShard != nil && !nodesInShard.Has(node.Name) {
			candidateNodesInOtherShards = append(candidateNodesInOtherShards, node)
		} else {
			candidateNodesInShard = append(candidateNodesInShard, node)
		}
	}
	candidateNodes[0] = candidateNodesInShard
	candidateNodes[1] = candidateNodesInOtherShards
	return candidateNodes
}
