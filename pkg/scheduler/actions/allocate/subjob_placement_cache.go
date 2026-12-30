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

package allocate

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"sort"

	"github.com/google/btree"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/klog/v2"

	schedulingv1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	tasktopology "volcano.sh/volcano/pkg/scheduler/plugins/task-topology"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const (
	maxSubJobPlacementClasses = 32
	maxSubJobPlacementDomains = 4096
)

type subJobPlacementKey string

type subJobPlacementStatus uint8

const (
	placementUnknown subJobPlacementStatus = iota
	placementReusableFit
)

type hyperNodePlacementCacheEntry struct {
	resourceFit bool
	status      subJobPlacementStatus
	baseScore   float64
}

// A score bucket keeps historical successes separately so a large same-score
// set does not need to be enumerated on every subsequent SubJob.
type placementScoreBucket struct {
	fit          []string
	fitIndex     map[string]int
	unknown      []string
	unknownIndex map[string]int
}

func newPlacementScoreBucket() *placementScoreBucket {
	return &placementScoreBucket{fitIndex: make(map[string]int), unknownIndex: make(map[string]int)}
}

func (bucket *placementScoreBucket) addFit(name string) {
	bucket.fitIndex[name] = len(bucket.fit)
	bucket.fit = append(bucket.fit, name)
}

func (bucket *placementScoreBucket) removeFit(name string) {
	index, found := bucket.fitIndex[name]
	if !found {
		return
	}
	last := len(bucket.fit) - 1
	bucket.fit[index] = bucket.fit[last]
	bucket.fitIndex[bucket.fit[index]] = index
	bucket.fit = bucket.fit[:last]
	delete(bucket.fitIndex, name)
}

func (bucket *placementScoreBucket) addUnknown(name string) {
	bucket.unknownIndex[name] = len(bucket.unknown)
	bucket.unknown = append(bucket.unknown, name)
}

func (bucket *placementScoreBucket) removeUnknown(name string) {
	index, found := bucket.unknownIndex[name]
	if !found {
		return
	}
	last := len(bucket.unknown) - 1
	bucket.unknown[index] = bucket.unknown[last]
	bucket.unknownIndex[bucket.unknown[index]] = index
	bucket.unknown = bucket.unknown[:last]
	delete(bucket.unknownIndex, name)
}

type subJobGradientCache struct {
	entries      map[string]*hyperNodePlacementCacheEntry
	scoreBuckets map[float64]*placementScoreBucket
	scores       *btree.BTreeG[float64]
}

func newSubJobGradientCache() *subJobGradientCache {
	return &subJobGradientCache{
		entries:      make(map[string]*hyperNodePlacementCacheEntry),
		scoreBuckets: make(map[float64]*placementScoreBucket),
		scores:       btree.NewOrderedG[float64](8),
	}
}

func (gradient *subJobGradientCache) removeScore(name string, score float64) {
	bucket := gradient.scoreBuckets[score]
	if bucket == nil {
		return
	}
	if gradient.entries[name].status == placementReusableFit {
		bucket.removeFit(name)
	} else {
		bucket.removeUnknown(name)
	}
	if len(bucket.fit) == 0 && len(bucket.unknown) == 0 {
		delete(gradient.scoreBuckets, score)
		gradient.scores.Delete(score)
	}
}

func (gradient *subJobGradientCache) insertScore(name string, score float64) {
	bucket := gradient.scoreBuckets[score]
	if bucket == nil {
		bucket = newPlacementScoreBucket()
		gradient.scoreBuckets[score] = bucket
		gradient.scores.ReplaceOrInsert(score)
	}
	if gradient.entries[name].status == placementReusableFit {
		bucket.addFit(name)
	} else {
		bucket.addUnknown(name)
	}
}

type subJobPlacementClassCache struct {
	gradients            []*subJobGradientCache
	dirty                sets.Set[string]
	minRes               *api.Resource
	valid                bool
	initializationFailed bool
}

type subJobPlacementCache struct {
	rootHyperNodeName string
	classes           map[subJobPlacementKey]*subJobPlacementClassCache
}

func newSubJobPlacementCache(root string) *subJobPlacementCache {
	return &subJobPlacementCache{
		rootHyperNodeName: root,
		classes:           make(map[subJobPlacementKey]*subJobPlacementClassCache),
	}
}

// placementCacheJobBypassReason checks conditions shared by every candidate
// root of this Job. Pod-level policies only bypass the SubJob carrying them.
func (alloc *Action) placementCacheJobBypassReason(job *api.JobInfo) string {
	if job == nil {
		return "invalid_context"
	}
	if alloc.session.RejectionTrackingEnabled() {
		return "rejection_tracking"
	}
	if len(job.Skip.Tasks) > 0 {
		return "skipped_tasks"
	}
	if queue := alloc.session.Queues[job.Queue]; queue != nil && queue.Queue != nil && queue.Queue.Annotations[schedulingv1.NodeGroupResourceLimitsAnnotationKey] != "" {
		return "queue_nodegroup_limit"
	}
	if job.PodGroup != nil {
		annotations := job.PodGroup.Annotations
		if annotations[tasktopology.JobAffinityAnnotations] != "" {
			return "task_topology_affinity"
		}
		if annotations[tasktopology.JobAntiAffinityAnnotations] != "" {
			return "task_topology_anti_affinity"
		}
		if annotations[tasktopology.TaskOrderAnnotations] != "" {
			return "task_topology_order"
		}
	}
	var missingTask, schedulingGate, draRequest, resourceClaim bool
	for _, task := range job.Tasks {
		if task == nil || task.Pod == nil {
			missingTask = true
			continue
		}
		schedulingGate = schedulingGate || task.SchGated
		draRequest = draRequest || len(task.DRAResreq) > 0
		resourceClaim = resourceClaim || len(task.ResourceClaimKeys) > 0 || len(task.Pod.Spec.ResourceClaims) > 0
	}
	switch {
	case missingTask:
		return "missing_task"
	case schedulingGate:
		return "scheduling_gate"
	case draRequest:
		return "dra_request"
	case resourceClaim:
		return "resource_claim"
	}
	return ""
}

// Check the admitted Pod objects, including admission webhook mutations.
// System-default soft spread is absent from Pod.Spec and remains in the real
// NodeOrder trial. A bypassed SubJob never learns a fit observation, but its
// successful placement still dirties every touched domain for other classes.
func placementCacheSubJobPolicyReason(subJob *api.SubJobInfo) string {
	if subJob == nil {
		return "subjob_state_or_key"
	}
	var topologySpread, podAffinity, podAntiAffinity bool
	for _, task := range subJob.Tasks {
		if task == nil || task.Pod == nil {
			return "subjob_state_or_key"
		}
		pod := task.Pod
		topologySpread = topologySpread || len(pod.Spec.TopologySpreadConstraints) > 0
		if affinity := pod.Spec.Affinity; affinity != nil {
			if affinity.PodAffinity != nil && (len(affinity.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 || len(affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0) {
				podAffinity = true
			}
			if affinity.PodAntiAffinity != nil && (len(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution) > 0 || len(affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) > 0) {
				podAntiAffinity = true
			}
		}
	}
	switch {
	case topologySpread:
		return "topology_spread"
	case podAffinity:
		return "pod_affinity"
	case podAntiAffinity:
		return "pod_anti_affinity"
	}
	return ""
}

// Keep the domain inputs and the Pod's node eligibility declarations here.
// Other Pod and Task fields are checked by the winning domain's real trial.
type placementTaskKey struct {
	Resreq       *api.Resource
	InitResreq   *api.Resource
	NodeSelector map[string]string
	NodeAffinity *corev1.NodeAffinity
	Tolerations  []corev1.Toleration
}

func (alloc *Action) placementKey(subJob *api.SubJobInfo, worksheet *SubJobWorksheet) (subJobPlacementKey, bool) {
	if subJob == nil || worksheet == nil || worksheet.tasks == nil || subJob.NominatedHyperNode != "" || subJob.AllocatedHyperNode != "" {
		return "", false
	}
	hard, _ := subJob.IsHardTopologyMode()
	if !hard || len(subJob.Tasks) == 0 || int(subJob.MinAvailable) != len(subJob.Tasks) || worksheet.tasks.Len() != len(subJob.Tasks) {
		return "", false
	}
	key := struct {
		MinAvailable int32
		Topology     any
		Tasks        []placementTaskKey
	}{MinAvailable: subJob.MinAvailable, Topology: subJob.NetworkTopology}
	preview := worksheet.tasks.Clone()
	for !preview.Empty() {
		task := preview.Pop().(*api.TaskInfo)
		if task == nil || task.Pod == nil || task.Status != api.Pending || task.NodeName != "" || task.Pod.Spec.NodeName != "" || task.Pod.Status.NominatedNodeName != "" || task.BestEffort || task.SchGated || len(task.DRAResreq) > 0 || len(task.ResourceClaimKeys) > 0 || task.InitResreq == nil || task.Resreq == nil {
			return "", false
		}
		spec := &task.Pod.Spec
		var nodeAffinity *corev1.NodeAffinity
		if spec.Affinity != nil {
			nodeAffinity = placementNodeAffinity(spec.Affinity.NodeAffinity)
		}
		nodeSelector := spec.NodeSelector
		if len(nodeSelector) == 0 {
			nodeSelector = nil
		}
		key.Tasks = append(key.Tasks, placementTaskKey{
			Resreq: task.Resreq, InitResreq: task.InitResreq,
			NodeSelector: nodeSelector, NodeAffinity: nodeAffinity,
			Tolerations: placementTolerations(spec.Tolerations),
		})
	}
	encoded, err := json.Marshal(key)
	if err != nil {
		return "", false
	}
	return subJobPlacementKey(encoded), true
}

// placementNodeAffinity canonicalizes unordered selector clauses for the
// placement key. Work on a copy: the admitted Pod must remain unchanged for
// the real predicate and node-order trial.
func placementNodeAffinity(affinity *corev1.NodeAffinity) *corev1.NodeAffinity {
	if affinity == nil {
		return nil
	}
	ordered := affinity.DeepCopy()
	if required := ordered.RequiredDuringSchedulingIgnoredDuringExecution; required != nil {
		for i := range required.NodeSelectorTerms {
			orderNodeSelectorTerm(&required.NodeSelectorTerms[i])
		}
		slices.SortFunc(required.NodeSelectorTerms, compareNodeSelectorTerm)
	}
	for i := range ordered.PreferredDuringSchedulingIgnoredDuringExecution {
		orderNodeSelectorTerm(&ordered.PreferredDuringSchedulingIgnoredDuringExecution[i].Preference)
	}
	slices.SortFunc(ordered.PreferredDuringSchedulingIgnoredDuringExecution, func(a, b corev1.PreferredSchedulingTerm) int {
		if c := cmp.Compare(a.Weight, b.Weight); c != 0 {
			return c
		}
		return compareNodeSelectorTerm(a.Preference, b.Preference)
	})
	return ordered
}

func orderNodeSelectorTerm(term *corev1.NodeSelectorTerm) {
	orderNodeSelectorRequirements(term.MatchExpressions)
	orderNodeSelectorRequirements(term.MatchFields)
}

func orderNodeSelectorRequirements(requirements []corev1.NodeSelectorRequirement) {
	for i := range requirements {
		if requirements[i].Operator == corev1.NodeSelectorOpIn || requirements[i].Operator == corev1.NodeSelectorOpNotIn {
			slices.Sort(requirements[i].Values)
		}
	}
	slices.SortFunc(requirements, compareNodeSelectorRequirement)
}

func compareNodeSelectorTerm(a, b corev1.NodeSelectorTerm) int {
	if c := slices.CompareFunc(a.MatchExpressions, b.MatchExpressions, compareNodeSelectorRequirement); c != 0 {
		return c
	}
	return slices.CompareFunc(a.MatchFields, b.MatchFields, compareNodeSelectorRequirement)
}

func compareNodeSelectorRequirement(a, b corev1.NodeSelectorRequirement) int {
	if c := cmp.Compare(a.Key, b.Key); c != 0 {
		return c
	}
	if c := cmp.Compare(a.Operator, b.Operator); c != 0 {
		return c
	}
	return slices.Compare(a.Values, b.Values)
}

// Toleration order does not change scheduling semantics. Sort a copy so API
// list order does not create different placement classes.
func placementTolerations(tolerations []corev1.Toleration) []corev1.Toleration {
	if len(tolerations) == 0 {
		return nil
	}
	ordered := append([]corev1.Toleration(nil), tolerations...)
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if a.Key != b.Key {
			return a.Key < b.Key
		}
		if a.Operator != b.Operator {
			return a.Operator < b.Operator
		}
		if a.Value != b.Value {
			return a.Value < b.Value
		}
		if a.Effect != b.Effect {
			return a.Effect < b.Effect
		}
		if a.TolerationSeconds == nil || b.TolerationSeconds == nil {
			return a.TolerationSeconds == nil && b.TolerationSeconds != nil
		}
		return *a.TolerationSeconds < *b.TolerationSeconds
	})
	return ordered
}

func (class *subJobPlacementClassCache) initialize(ssn *framework.Session, subJob *api.SubJobInfo, gradients [][]*api.HyperNodeInfo, placementMetrics *placementMetricBuffer) error {
	class.minRes = subJob.GetMinResources()
	class.dirty = sets.New[string]()
	class.gradients = make([]*subJobGradientCache, 0, len(gradients))
	domainCount := 0
	scoredDomains := 0
	defer func() { placementMetrics.recordDomainWork("domain_score", "cache", scoredDomains) }()
	for _, hyperNodes := range gradients {
		domainCount += len(hyperNodes)
		if domainCount > maxSubJobPlacementDomains {
			return fmt.Errorf("placement cache domain limit exceeded")
		}
		gradient := newSubJobGradientCache()
		groups := make(map[string][]*api.NodeInfo, len(hyperNodes))
		for _, hyperNode := range hyperNodes {
			gradient.entries[hyperNode.Name] = &hyperNodePlacementCacheEntry{resourceFit: true}
			groups[hyperNode.Name] = ssn.RealNodesList[hyperNode.Name]
		}
		if len(groups) > 0 {
			// NTA adds a candidate-set tie breaker based on tasks already placed
			// from this SubJob. Complete Pending groups have none, so its score
			// is zero in both batch initialization and later single-domain refresh.
			scores, err := util.PrioritizeHyperNodes(groups, subJob, ssn.HyperNodeOrderMapFn)
			scoredDomains += len(groups)
			if err != nil {
				return err
			}
			for score, names := range scores {
				if math.IsNaN(score) || math.IsInf(score, 0) {
					return fmt.Errorf("non-finite HyperNode score")
				}
				for _, name := range names {
					gradient.entries[name].baseScore = score
					gradient.insertScore(name, score)
				}
			}
		}
		class.gradients = append(class.gradients, gradient)
	}
	class.valid = true
	return nil
}

func (class *subJobPlacementClassCache) markFit(gradientIndex int, name string) {
	if class.valid && gradientIndex < len(class.gradients) {
		gradient := class.gradients[gradientIndex]
		if entry := gradient.entries[name]; entry != nil && entry.resourceFit && entry.status == placementUnknown {
			bucket := gradient.scoreBuckets[entry.baseScore]
			bucket.removeUnknown(name)
			bucket.addFit(name)
			entry.status = placementReusableFit
		}
	}
}

func (class *subJobPlacementClassCache) markUnknown(gradientIndex int, name string) {
	if !class.valid || gradientIndex >= len(class.gradients) {
		return
	}
	gradient := class.gradients[gradientIndex]
	if entry := gradient.entries[name]; entry != nil && entry.resourceFit && entry.status == placementReusableFit {
		bucket := gradient.scoreBuckets[entry.baseScore]
		bucket.removeFit(name)
		bucket.addUnknown(name)
		entry.status = placementUnknown
	}
}

// The original path can observe several successful domains before it chooses
// one. Preserve those observations for later SubJobs in the same class.
func (class *subJobPlacementClassCache) markFitByName(name string) {
	for gradientIndex, gradient := range class.gradients {
		if _, found := gradient.entries[name]; found {
			class.markFit(gradientIndex, name)
		}
	}
}

func (cache *subJobPlacementCache) markDirty(ssn *framework.Session, stmt *framework.Statement) {
	for _, node := range stmt.TouchedNodeNames() {
		for _, domain := range ssn.HyperNodeIndex().DomainsForNode(node) {
			for _, class := range cache.classes {
				if class.valid {
					class.dirty.Insert(domain)
				}
			}
		}
	}
}

func (class *subJobPlacementClassCache) refresh(ssn *framework.Session, subJob *api.SubJobInfo, placementMetrics *placementMetricBuffer) error {
	refreshedDomains, scoredDomains := 0, 0
	defer func() {
		placementMetrics.recordDomainWork("domain_refresh", "cache", refreshedDomains)
		placementMetrics.recordDomainWork("domain_score", "cache", scoredDomains)
	}()
	// Keep the old index intact until every dirty domain has a valid score.
	// A failed refresh cannot safely use a domain's old score bucket.
	type refreshResult struct {
		gradient    *subJobGradientCache
		name        string
		resourceFit bool
		score       float64
	}
	updates := make([]refreshResult, 0, len(class.dirty)*len(class.gradients))
	for name := range class.dirty {
		for _, gradient := range class.gradients {
			entry := gradient.entries[name]
			if entry == nil {
				continue
			}
			refreshedDomains++
			update := refreshResult{gradient: gradient, name: name,
				resourceFit: class.minRes == nil || hyperNodeSatisfiesMinResource(ssn, name, class.minRes)}
			if !update.resourceFit {
				updates = append(updates, update)
				continue
			}
			scores, err := util.PrioritizeHyperNodes(map[string][]*api.NodeInfo{name: ssn.RealNodesList[name]}, subJob, ssn.HyperNodeOrderMapFn)
			scoredDomains++
			if err != nil {
				return fmt.Errorf("refresh HyperNode %s score: %w", name, err)
			}
			if len(scores) != 1 {
				return fmt.Errorf("refresh HyperNode %s returned %d scores", name, len(scores))
			}
			for score := range scores {
				if math.IsNaN(score) || math.IsInf(score, 0) {
					return fmt.Errorf("non-finite HyperNode score")
				}
				update.score = score
			}
			updates = append(updates, update)
		}
	}
	for _, update := range updates {
		entry := update.gradient.entries[update.name]
		if entry.resourceFit {
			update.gradient.removeScore(update.name, entry.baseScore)
		}
		entry.resourceFit = update.resourceFit
		entry.status = placementUnknown
		if update.resourceFit {
			entry.baseScore = update.score
			update.gradient.insertScore(update.name, update.score)
		}
	}
	class.dirty = sets.New[string]()
	return nil
}

func (alloc *Action) allocateForSubJob(subJob *api.SubJobInfo, worksheet *SubJobWorksheet, root *api.HyperNodeInfo, fitErrorBaseline string) (*framework.Statement, float64, error) {
	cache := alloc.placement.cache
	if cache == nil || root == nil || cache.rootHyperNodeName != root.Name {
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	if reason := placementCacheSubJobPolicyReason(subJob); reason != "" {
		alloc.recordSubJobCacheDecision("bypass", reason)
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	key, eligible := alloc.placementKey(subJob, worksheet)
	if !eligible {
		alloc.recordSubJobCacheDecision("bypass", "subjob_state_or_key")
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	class := cache.classes[key]
	if class != nil && class.initializationFailed {
		alloc.recordSubJobCacheDecision("bypass", "class_initialization_failed")
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	if class == nil {
		if len(cache.classes) >= maxSubJobPlacementClasses {
			alloc.recordSubJobCacheDecision("bypass", "class_limit")
			return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
		}
		class = &subJobPlacementClassCache{}
		alloc.placement.buildingClass = class
		stmt, score, err := alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
		alloc.placement.buildingClass = nil
		if class.initializationFailed {
			// Retain only a small marker for this key. Repeating a failed
			// all-domain score build for every peer SubJob cannot help this root.
			cache.classes[key] = &subJobPlacementClassCache{initializationFailed: true}
			alloc.recordSubJobCacheDecision("fallback", "class_initialization_failed")
		} else if err == nil && class.valid {
			// A no-fit trial still produced a reusable gradient and score index.
			// Domains without a successful observation remain Unknown.
			cache.classes[key] = class
			alloc.recordSubJobDomainWork("class_build", "cache", 1)
			alloc.recordSubJobCacheDecision("build", "class")
		}
		return stmt, score, err
	}
	if err := class.refresh(alloc.session, subJob, alloc.placement.metrics); err != nil {
		klog.ErrorS(err, "Cannot refresh SubJob placement cache; use original search for this SubJob",
			"job", subJob.Job, "subJob", subJob.UID, "rootHyperNode", root.Name)
		alloc.recordSubJobCacheDecision("fallback", "refresh_error")
		return alloc.allocateForSubJobOriginal(subJob, worksheet, root, fitErrorBaseline)
	}
	alloc.recordSubJobDomainWork("class_lookup", "cache", 1)
	stmt, score, handled, err := alloc.placeSubJobFromCache(class, subJob, worksheet, root)
	if err != nil {
		return nil, 0, err
	}
	if handled {
		return stmt, score, nil
	}
	return alloc.allocateForSubJobOriginalWithCache(subJob, worksheet, root, fitErrorBaseline, class)
}

// placeSubJobFromCache preserves gradient and score order, but stops at the
// first successful candidate within a score bucket. A historical fit is only
// a hint: the current Pods must still pass a real trial before it can win.
func (alloc *Action) placeSubJobFromCache(class *subJobPlacementClassCache, subJob *api.SubJobInfo, worksheet *SubJobWorksheet, root *api.HyperNodeInfo) (*framework.Statement, float64, bool, error) {
	historicalFits, domainTrials := 0, 0
	defer func() {
		alloc.recordSubJobDomainWork("historical_fit", "cache", historicalFits)
		alloc.recordSubJobDomainWork("domain_trial", "cache", domainTrials)
	}()
	ssn := alloc.session
	job := ssn.Jobs[subJob.Job]
	fitErrorsBefore := job.NodesFitErrors
	jobFitErrorBefore := job.JobFitErrors
	job.NodesFitErrors = make(map[api.TaskID]*api.FitErrors, len(fitErrorsBefore))
	for taskID, fitError := range fitErrorsBefore {
		job.NodesFitErrors[taskID] = fitError
	}
	defer func() {
		job.NodesFitErrors = fitErrorsBefore
		job.JobFitErrors = jobFitErrorBefore
	}()

	for gradientIndex, gradient := range class.gradients {
		var winnerStmt *framework.Statement
		var winnerWorksheet *SubJobWorksheet
		var winnerName string
		var winnerScore float64
		fallback := false
		var trialErr error
		gradient.scores.Descend(func(score float64) bool {
			bucket := gradient.scoreBuckets[score]
			historicalFits += len(bucket.fit)
			if len(bucket.fit) > 0 {
				name := bucket.fit[rand.Intn(len(bucket.fit))]
				trialWorksheet := worksheet.Clone()
				placementBefore := captureHyperNodePlacement(job, subJob)
				job.ResetSubJobFitErr(subJob.UID)
				alloc.recordSubJobDomainWork("winner_trial", "cache", 1)
				stmt, err := alloc.allocateResourcesForTasks(subJob, trialWorksheet.tasks, name)
				if err != nil {
					class.markUnknown(gradientIndex, name)
					trialErr = err
					restoreHyperNodePlacement(job, subJob, placementBefore)
					return false
				}
				if stmt == nil || len(stmt.Operations()) == 0 {
					restoreHyperNodePlacement(job, subJob, placementBefore)
					class.markUnknown(gradientIndex, name)
					alloc.recordSubJobDomainWork("winner_retry", "cache", 1)
					alloc.recordSubJobCacheDecision("fallback", "winner_retry_failed")
					fallback = true
					return false
				}
				winnerName, winnerScore = name, score
				winnerStmt, winnerWorksheet = stmt, trialWorksheet
				return false
			}
			// Unknown candidates have no reusable fit observation. Search from a
			// random start to retain some tie diversity without testing the
			// entire equal-score bucket after a successful trial.
			start := 0
			if len(bucket.unknown) > 1 {
				start = rand.Intn(len(bucket.unknown))
			}
			for i := 0; i < len(bucket.unknown); i++ {
				name := bucket.unknown[(start+i)%len(bucket.unknown)]
				trialWorksheet := worksheet.Clone()
				placementBefore := captureHyperNodePlacement(job, subJob)
				job.ResetSubJobFitErr(subJob.UID)
				domainTrials++
				stmt, err := alloc.allocateResourcesForTasks(subJob, trialWorksheet.tasks, name)
				if err != nil {
					trialErr = err
					restoreHyperNodePlacement(job, subJob, placementBefore)
					return false
				}
				if stmt != nil && len(stmt.Operations()) > 0 {
					class.markFit(gradientIndex, name)
					winnerName, winnerScore = name, score
					winnerStmt, winnerWorksheet = stmt, trialWorksheet
					return false
				}
				restoreHyperNodePlacement(job, subJob, placementBefore)
			}
			return true
		})
		if trialErr != nil {
			return nil, 0, true, trialErr
		}
		if fallback {
			return nil, 0, false, nil
		}
		if winnerName == "" {
			continue
		}
		newAllocatedHyperNode := ssn.HyperNodes.GetLCAHyperNode(subJob.AllocatedHyperNode, winnerName)
		subJob.AllocatedHyperNode = newAllocatedHyperNode
		updateJobAllocatedHyperNodeFromSubJob(ssn, job, subJob, newAllocatedHyperNode)
		worksheet.ShallowCopyFrom(winnerWorksheet)
		alloc.recorder.SaveSubJobDecision(subJob.Job, root.Name, subJob.UID, newAllocatedHyperNode)
		alloc.recordSubJobDomainWork("cache_hit", "cache", 1)
		alloc.recordSubJobCacheDecision("hit", "winner_succeeded")
		return winnerStmt, winnerScore, true, nil
	}
	// The original path owns complete failure diagnostics.
	alloc.recordSubJobCacheDecision("fallback", "no_candidate")
	return nil, 0, false, nil
}
