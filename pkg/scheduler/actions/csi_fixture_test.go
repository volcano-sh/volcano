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

package actions_test

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	v1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ksmetrics "k8s.io/kubernetes/pkg/scheduler/metrics"
	"k8s.io/utils/ptr"
	scheduling "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/actions/preempt"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/drf"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/unschedulable"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const csiTestDriver = "test.csi.example.com"
const csiTestNamespace = "csi-test"

func TestMain(m *testing.M) { ksmetrics.Register(); os.Exit(m.Run()) }

type csiFixture struct {
	sc     *cache.SchedulerCache
	ssn    *framework.Session
	ev     *util.FakeEvictor
	binder *util.FakeBinder
}
type csiSetup struct {
	count         *int32
	pods          []*v1.Pod
	min           int32
	action        string
	args          map[string]interface{}
	va            bool
	missingDriver bool
	syncNodes     []string
	jobCache      *unschedulable.JobCache
	useDRF        bool
	configure     func(*testing.T, *cache.SchedulerCache)
}

func csiPod(name, claim string, running bool, cpu string) *v1.Pod {
	phase, node, pg, prio := v1.PodPending, "", "target", int32(100)
	if running {
		phase, node, pg, prio = v1.PodRunning, "n1", "victims", 10
	}
	req := v1.ResourceList{}
	if cpu != "" {
		req = api.BuildResourceList(cpu, "1Mi")
	}
	p := util.BuildPodWithPriority(csiTestNamespace, name, node, phase, req, pg, map[string]string{scheduling.PodPreemptable: "true"}, nil, &prio)
	p.Spec.SchedulerName = "volcano"
	p.Spec.PriorityClassName = "high"
	if running {
		p.Spec.PriorityClassName = "low"
	}
	if claim != "" {
		p.Spec.Volumes = []v1.Volume{{Name: "data", VolumeSource: v1.VolumeSource{PersistentVolumeClaim: &v1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}}}
	}
	return p
}

func csiVolume(name string) (*v1.PersistentVolume, *v1.PersistentVolumeClaim) {
	cap := v1.ResourceList{v1.ResourceStorage: resource.MustParse("1Gi")}
	pv := util.BuildPV("pv-"+name, "audit", cap)
	pv.Spec.CSI = &v1.CSIPersistentVolumeSource{Driver: csiTestDriver, VolumeHandle: name}
	pv.Spec.AccessModes = []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce}
	pv.Spec.ClaimRef = &v1.ObjectReference{Namespace: csiTestNamespace, Name: name, UID: types.UID(name)}
	pv.Status.Phase = v1.VolumeBound
	pvc := util.BuildPVC(csiTestNamespace, name, cap, "audit")
	pvc.UID = types.UID(name)
	pvc.Spec.VolumeName = pv.Name
	pvc.Spec.AccessModes = []v1.PersistentVolumeAccessMode{v1.ReadWriteOnce}
	pvc.Status.Phase = v1.ClaimBound
	pvc.Annotations = map[string]string{"pv.kubernetes.io/bind-completed": "yes"}
	return pv, pvc
}

func newCSIFixture(t *testing.T, s csiSetup) *csiFixture {
	t.Helper()
	f := &csiFixture{ev: util.NewFakeEvictor(64), binder: util.NewFakeBinder(64)}
	f.sc = cache.NewCustomMockSchedulerCache("volcano", f.binder, f.ev, &util.FakeStatusUpdater{}, nil, nil)
	if s.jobCache != nil {
		cache.WithUnschedulableJobCache(s.jobCache)(f.sc)
	}
	ctx := context.Background()
	kc := f.sc.Client()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := kc.StorageV1().StorageClasses().Create(ctx, util.BuildStorageClass("audit", csiTestDriver, storagev1.VolumeBindingImmediate), metav1.CreateOptions{})
	must(err)
	_, err = kc.StorageV1().CSIDrivers().Create(ctx, &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: csiTestDriver}, Spec: storagev1.CSIDriverSpec{AttachRequired: ptr.To(s.va)}}, metav1.CreateOptions{})
	must(err)
	n := util.BuildNode("n1", api.BuildResourceList("20", "20Gi", api.ScalarResource{Name: "pods", Value: "100"}), nil)
	_, err = kc.CoreV1().Nodes().Create(ctx, n, metav1.CreateOptions{})
	must(err)
	cn := &storagev1.CSINode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	if !s.missingDriver {
		cn.Spec.Drivers = []storagev1.CSINodeDriver{{Name: csiTestDriver, NodeID: "n1", Allocatable: &storagev1.VolumeNodeResources{Count: s.count}}}
	}
	_, err = kc.StorageV1().CSINodes().Create(ctx, cn, metav1.CreateOptions{})
	must(err)
	seen := map[string]bool{}
	for _, p := range s.pods {
		for _, v := range p.Spec.Volumes {
			if v.PersistentVolumeClaim == nil {
				continue
			}
			name := v.PersistentVolumeClaim.ClaimName
			if seen[name] {
				continue
			}
			seen[name] = true
			pv, pvc := csiVolume(name)
			_, err = kc.CoreV1().PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{})
			must(err)
			_, err = kc.CoreV1().PersistentVolumeClaims(csiTestNamespace).Create(ctx, pvc, metav1.CreateOptions{})
			must(err)
		}
	}
	if s.va {
		pvName := "pv-a"
		_, err = kc.StorageV1().VolumeAttachments().Create(ctx, &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va-a"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: csiTestDriver, NodeName: "n1", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pvName}}, Status: storagev1.VolumeAttachmentStatus{Attached: true}}, metav1.CreateOptions{})
		must(err)
	}
	if s.configure != nil {
		s.configure(t, f.sc)
	}
	// Initialize before starting cache workers, which also read this pointer.
	ready := new(atomic.Bool)
	ready.Store(true)
	f.sc.HyperNodesInfo = api.NewHyperNodesInfoWithCache(nil, nil, nil, ready)
	stop := make(chan struct{})
	f.sc.Run(stop)
	f.sc.WaitForCacheSync(stop)
	must(f.sc.SyncNode("n1"))
	for _, name := range s.syncNodes {
		must(f.sc.SyncNode(name))
	}
	for _, p := range s.pods {
		f.sc.AddPod(p)
	}
	for _, q := range []string{"q", "victim-q"} {
		f.sc.AddQueueV1beta1(util.BuildQueue(q, 1, nil))
	}
	vq := "q"
	if strings.Contains(s.action, "reclaim") {
		vq = "victim-q"
	}
	min := s.min
	if min == 0 {
		min = 1
	}
	f.sc.AddPodGroupV1beta1(util.BuildPodGroupWithPrio("victims", csiTestNamespace, vq, 1, nil, scheduling.PodGroupRunning, "low"))
	f.sc.AddPodGroupV1beta1(util.BuildPodGroupWithPrio("target", csiTestNamespace, "q", min, nil, scheduling.PodGroupInqueue, "high"))
	f.sc.AddPriorityClass(util.BuildPriorityClass("high", 100))
	f.sc.AddPriorityClass(util.BuildPriorityClass("low", 10))
	for name, builder := range map[string]framework.PluginBuilder{"priority": priority.New, "gang": gang.New, "conformance": conformance.New, "predicates": predicates.New, "proportion": proportion.New, "drf": drf.New} {
		framework.RegisterPluginBuilder(name, builder)
	}
	predicates.ResetVolumeBindingPluginForTest()
	on, off := true, false
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: "conformance", EnabledPreemptable: &on, EnabledReclaimable: &on},
		{Name: "gang", EnabledJobReady: &on, EnabledJobPipelined: &on, EnabledJobStarving: &on, EnabledPreemptable: &off, EnabledReclaimable: &off},
		{Name: "priority", EnabledJobOrder: &on, EnabledTaskOrder: &on, EnabledPreemptable: &on, EnabledReclaimable: &on},
		{Name: "predicates", EnabledPredicate: &on, Arguments: s.args},
		{Name: "proportion", EnabledQueueOrder: &on, EnabledAllocatable: &on, EnabledOverused: &on, EnabledReclaimable: &on},
	}}}

	if s.useDRF {
		tiers[0].Plugins = append(tiers[0].Plugins, conf.PluginOption{Name: "drf", EnabledPreemptable: &on, EnabledJobOrder: &off})
	}
	for i := range tiers {
		for j := range tiers[i].Plugins {
			plugins.ApplyPluginConfDefaults(&tiers[i].Plugins[j])
		}
	}
	var opts []framework.SessionOption
	if s.jobCache != nil {
		opts = append(opts, framework.WithUnschedulableJobCache(s.jobCache))
	}
	f.ssn = framework.OpenSession(f.sc, tiers, []conf.Configuration{{Name: "preempt", Arguments: map[string]interface{}{preempt.EnableTopologyAwarePreemptionKey: s.action == "topology-preempt"}}}, opts...)
	t.Cleanup(func() {
		if f.ssn != nil {
			framework.CloseSession(f.ssn)
		}
		framework.CleanupPluginBuilders()
		close(stop)
		cache.ShutdownMockSchedulerCache(f.sc)
	})
	originalActions := conf.EnabledActionMap
	t.Cleanup(func() { conf.EnabledActionMap = originalActions })
	for _, p := range s.pods {
		if f.task(p.Name) == nil {
			t.Fatalf("missing cached task %s", p.Name)
		}
	}
	return f
}

func (f *csiFixture) task(name string) *api.TaskInfo {
	for _, j := range f.ssn.Jobs {
		for _, p := range j.Tasks {
			if p.Name == name {
				return p
			}
		}
	}
	return nil
}
func (f *csiFixture) run(a framework.Action) {
	conf.EnabledActionMap = map[string]bool{a.Name(): true}
	a.Initialize()
	a.Execute(f.ssn)
	a.UnInitialize()
}
func (f *csiFixture) countPlaced() int {
	n := 0
	for _, j := range f.ssn.Jobs {
		for _, p := range j.Tasks {
			if p.Status == api.Binding || p.Status == api.Allocated || p.Status == api.Pipelined {
				n++
			}
		}
	}
	return n
}
