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

package scheduler

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"

	"volcano.sh/volcano/cmd/scheduler/app/options"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/api/devices/ascend/hami"
	"volcano.sh/volcano/pkg/scheduler/api/devices/ascend/mindcluster/ascend310p/vnpu"
	deviceconfig "volcano.sh/volcano/pkg/scheduler/api/devices/config"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/gpushare"
	"volcano.sh/volcano/pkg/scheduler/api/devices/nvidia/vgpu"
	"volcano.sh/volcano/pkg/scheduler/cache"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	_ "volcano.sh/volcano/pkg/scheduler/plugins"
	"volcano.sh/volcano/pkg/scheduler/plugins/deviceshare"
	pkgutil "volcano.sh/volcano/pkg/util"
)

func TestMain(m *testing.M) {
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	options.Default()
	// Mirror cmd/scheduler/main.go so Scheduler.Run() -> runSchedulerSocket() finds -v.
	if flag.CommandLine.Lookup("v") == nil {
		klog.InitFlags(nil)
	}
	if socketDir, err := os.MkdirTemp("", "volcano-scheduler-test-*"); err == nil {
		_ = os.Setenv(pkgutil.SocketDirEnvName, socketDir)
		defer func() {
			_ = os.RemoveAll(socketDir)
		}()
	}
	return m.Run()
}

func resetDeviceShareState(t *testing.T) {
	t.Helper()

	origGPUSharing := gpushare.GpuSharingEnable
	origGPUNumber := gpushare.GpuNumberEnable
	origGPUShareNodeLock := gpushare.NodeLockEnable
	origVGPU := vgpu.VGPUEnable
	origVGPUNodeLock := vgpu.NodeLockEnable
	origVGPUPolicy := vgpu.SchedulePolicy
	origMindCluster := vnpu.AscendMindClusterVNPUEnable
	origHAMi := hami.AscendHAMiVNPUEnable
	origHAMiNodeLock := hami.NodeLockEnable
	origActionMap := conf.EnabledActionMap
	origRegistered := slices.Clone(api.RegisteredDevices)
	origIgnored := api.IgnoredDevicesList.List()

	gpushare.GpuSharingEnable = false
	gpushare.GpuNumberEnable = false
	gpushare.NodeLockEnable = false
	vgpu.VGPUEnable = false
	vgpu.NodeLockEnable = false
	vgpu.SchedulePolicy = ""
	vnpu.AscendMindClusterVNPUEnable = false
	hami.AscendHAMiVNPUEnable = false
	hami.NodeLockEnable = false
	api.RegisteredDevices = nil
	api.IgnoredDevicesList.Set(nil)

	t.Cleanup(func() {
		gpushare.GpuSharingEnable = origGPUSharing
		gpushare.GpuNumberEnable = origGPUNumber
		gpushare.NodeLockEnable = origGPUShareNodeLock
		vgpu.VGPUEnable = origVGPU
		vgpu.NodeLockEnable = origVGPUNodeLock
		vgpu.SchedulePolicy = origVGPUPolicy
		vnpu.AscendMindClusterVNPUEnable = origMindCluster
		hami.AscendHAMiVNPUEnable = origHAMi
		hami.NodeLockEnable = origHAMiNodeLock
		conf.EnabledActionMap = origActionMap
		api.RegisteredDevices = origRegistered
		api.IgnoredDevicesList.Set(origIgnored)
	})
}

func writeSchedulerConfFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "volcano-scheduler.conf")
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))
	return path
}

func buildAscendTestNode(name string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				"hami.io/node-register-Ascend310P": `[{"id":"dev-0","devmem":21527,"devcore":8,"type":"Ascend310P"}]`,
			},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceName("huawei.com/Ascend310P"): resource.MustParse("1"),
			},
		},
	}
}

func buildNvidiaVGPUTestNode(name string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Annotations: map[string]string{
				deviceconfig.VolcanoVGPURegister: "GPU-test-uuid,1,16384," + vgpu.NvidiaGPUDevice + ",true,hami-core:",
			},
		},
		Status: v1.NodeStatus{
			Allocatable: v1.ResourceList{
				v1.ResourceName(deviceconfig.VolcanoVGPUNumber): resource.MustParse("1"),
				v1.ResourceName(deviceconfig.VolcanoVGPUCores):  resource.MustParse("100"),
				v1.ResourceName(deviceconfig.VolcanoVGPUMemory): resource.MustParse("16384"),
			},
		},
	}
}

type recordingCache struct {
	*cache.SchedulerCache
	targetNodes []string
	onRun       func()
	syncErr     error
	snapshotCh  chan *api.ClusterInfo
	closedCh    chan struct{}
}

func (c *recordingCache) Run(stopCh <-chan struct{}) {
	if c.onRun != nil {
		c.onRun()
	}
	c.SchedulerCache.Run(stopCh)

	// NewDefaultMockSchedulerCache leaves resourceSyncTimeout=0 so SchedulerCache.Run
	// skips WaitForHandlerSync. Wait for node workers so the first snapshot sees synced nodes.
	ctx, cancel := context.WithTimeout(wait.ContextForChannel(stopCh), wait.ForeverTestTimeout)
	defer cancel()
	c.syncErr = wait.PollUntilContextCancel(ctx, 5*time.Millisecond, true, func(context.Context) (bool, error) {
		c.SchedulerCache.Mutex.Lock()
		defer c.SchedulerCache.Mutex.Unlock()
		for _, name := range c.targetNodes {
			if _, exists := c.SchedulerCache.Nodes[name]; !exists {
				return false, nil
			}
		}
		return true, nil
	})
}

func (c *recordingCache) Snapshot() *api.ClusterInfo {
	snap := c.SchedulerCache.Snapshot()
	select {
	case c.snapshotCh <- snap:
	default:
	}
	return snap
}

func (c *recordingCache) OnSessionClose() {
	c.SchedulerCache.OnSessionClose()
	select {
	case c.closedCh <- struct{}{}:
	default:
	}
}

type testPluginHooks struct {
	onInit func() error
}

type testProbePlugin struct {
	name  string
	hooks *testPluginHooks
}

func (p *testProbePlugin) Name() string { return p.name }
func (p *testProbePlugin) Init() error {
	if p.hooks != nil && p.hooks.onInit != nil {
		return p.hooks.onInit()
	}
	return nil
}
func (p *testProbePlugin) OnSessionOpen(*framework.Session)  {}
func (p *testProbePlugin) OnSessionClose(*framework.Session) {}

// TestScheduler_Run verifies through Scheduler.Run() that plugin initialization
// finishes before cache startup so DeviceShare flags and registrations are active
// when cached NodeInfo objects are populated and cloned into scheduling sessions.
func TestScheduler_Run(t *testing.T) {
	resetDeviceShareState(t)

	origEnableCacheDumper := options.ServerOpts.EnableCacheDumper
	options.ServerOpts.EnableCacheDumper = false
	t.Cleanup(func() {
		options.ServerOpts.EnableCacheDumper = origEnableCacheDumper
	})

	const (
		probeName      = "test-run-order-probe"
		ascendNodeName = "ascend-node"
		nvidiaNodeName = "nvidia-vgpu-node"
	)

	var events []string
	framework.RegisterPluginBuilder(probeName, func(framework.Arguments) framework.Plugin {
		return &testProbePlugin{
			name: probeName,
			hooks: &testPluginHooks{
				onInit: func() error {
					events = append(events, "init")
					return nil
				},
			},
		}
	})

	realCache := cache.NewDefaultMockSchedulerCache("volcano")
	_, err := realCache.Client().CoreV1().Nodes().Create(context.Background(), buildAscendTestNode(ascendNodeName), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = realCache.Client().CoreV1().Nodes().Create(context.Background(), buildNvidiaVGPUTestNode(nvidiaNodeName), metav1.CreateOptions{})
	require.NoError(t, err)

	require.False(t, hami.AscendHAMiVNPUEnable)
	require.False(t, vgpu.VGPUEnable)
	require.Empty(t, api.RegisteredDevices)

	var (
		hamiEnabledAtRun bool
		vgpuEnabledAtRun bool
		registeredAtRun  []string
		nodesAtRun       int
	)
	wrappedCache := &recordingCache{
		SchedulerCache: realCache,
		targetNodes:    []string{ascendNodeName, nvidiaNodeName},
		snapshotCh:     make(chan *api.ClusterInfo, 1),
		closedCh:       make(chan struct{}, 1),
		onRun: func() {
			events = append(events, "cache-run")
			hamiEnabledAtRun = hami.AscendHAMiVNPUEnable
			vgpuEnabledAtRun = vgpu.VGPUEnable
			registeredAtRun = slices.Clone(api.RegisteredDevices)

			realCache.Mutex.Lock()
			nodesAtRun = len(realCache.Nodes)
			realCache.Mutex.Unlock()
		},
	}

	enablePredicate := true
	rawConf, err := yaml.Marshal(&conf.SchedulerConfiguration{
		Actions: "allocate",
		Tiers: []conf.Tier{{
			Plugins: []conf.PluginOption{
				{Name: probeName},
				{
					Name:             deviceshare.PluginName,
					EnabledPredicate: &enablePredicate,
					Arguments: map[string]interface{}{
						deviceshare.AscendHAMiVNPUEnable: true,
						deviceshare.VGPUEnable:           true,
					},
				},
			},
		}},
	})
	require.NoError(t, err)

	sched := &Scheduler{
		cache:              wrappedCache,
		schedulerConf:      writeSchedulerConfFile(t, string(rawConf)),
		disableDefaultConf: true,
		schedulePeriod:     time.Hour,
	}

	stopCh := make(chan struct{})
	stopped := false
	stop := func() {
		if !stopped {
			close(stopCh)
			stopped = true
		}
		cache.ShutdownMockSchedulerCache(realCache)
	}
	t.Cleanup(stop)

	sched.Run(stopCh)

	var snap *api.ClusterInfo
	select {
	case snap = <-wrappedCache.snapshotCh:
	case <-time.After(wait.ForeverTestTimeout):
		require.FailNow(t, "timed out waiting for scheduling session snapshot")
	}
	select {
	case <-wrappedCache.closedCh:
	case <-time.After(wait.ForeverTestTimeout):
		require.FailNow(t, "timed out waiting for scheduling session to close")
	}
	stop()

	require.NoError(t, wrappedCache.syncErr, "cache workers must sync test nodes")
	assert.Equal(t, []string{"init", "cache-run"}, events)
	assert.True(t, hamiEnabledAtRun, "HAMi must be enabled before cache.Run()")
	assert.True(t, vgpuEnabledAtRun, "vGPU must be enabled before cache.Run()")
	assert.Contains(t, registeredAtRun, "Ascend310P")
	assert.Contains(t, registeredAtRun, vgpu.DeviceName)
	assert.Zero(t, nodesAtRun, "cache must have no nodes before cache.Run() starts")

	realCache.Mutex.Lock()
	cachedAscend := realCache.Nodes[ascendNodeName]
	cachedNvidia := realCache.Nodes[nvidiaNodeName]
	realCache.Mutex.Unlock()

	require.NotNil(t, cachedAscend)
	cachedAscendDevs, ok := cachedAscend.Others["Ascend310P"].(*hami.AscendDevices)
	require.True(t, ok, "cached Ascend node must contain Ascend310P devices")
	require.NotNil(t, cachedAscendDevs)

	clonedAscend := snap.Nodes[ascendNodeName]
	require.NotNil(t, clonedAscend)
	assert.NotSame(t, cachedAscend, clonedAscend)
	clonedAscendDevs, ok := clonedAscend.Others["Ascend310P"].(*hami.AscendDevices)
	require.True(t, ok, "cloned Ascend node must retain Ascend310P devices")
	require.NotNil(t, clonedAscendDevs)
	assert.NotSame(t, cachedAscendDevs, clonedAscendDevs)
	_, ok = clonedAscend.Others["Ascend310P"].(api.Devices)
	assert.True(t, ok)

	cachedGPUDevs, cachedGPUDev := requireNvidiaVGPUDevice(t, cachedNvidia, "cached")
	clonedNvidia := snap.Nodes[nvidiaNodeName]
	require.NotNil(t, clonedNvidia)
	assert.NotSame(t, cachedNvidia, clonedNvidia)
	clonedGPUDevs, clonedGPUDev := requireNvidiaVGPUDevice(t, clonedNvidia, "cloned")
	assert.NotSame(t, cachedGPUDevs, clonedGPUDevs)
	assert.NotSame(t, cachedGPUDev, clonedGPUDev)
}

func requireNvidiaVGPUDevice(t *testing.T, node *api.NodeInfo, role string) (*vgpu.GPUDevices, *vgpu.GPUDevice) {
	t.Helper()

	require.NotNil(t, node, "%s node must exist", role)
	devices, ok := node.Others[vgpu.DeviceName].(*vgpu.GPUDevices)
	require.True(t, ok, "%s node must contain NVIDIA vGPU devices", role)
	require.NotNil(t, devices)

	device, exists := devices.Device[0]
	require.True(t, exists, "%s NVIDIA vGPU devices must contain GPU 0", role)
	require.NotNil(t, device)
	assert.Equal(t, "GPU-test-uuid", device.UUID)
	assert.Equal(t, uint(1), device.Number)
	assert.Equal(t, uint(16384), device.Memory)
	assert.Equal(t, vgpu.NvidiaGPUDevice, device.Type)
	assert.True(t, device.Health)
	return devices, device
}

func TestScheduler_InitPlugins(t *testing.T) {
	const initTestPlugin = "test-init-plugins-probe"
	var hooks testPluginHooks
	framework.RegisterPluginBuilder(initTestPlugin, func(framework.Arguments) framework.Plugin {
		return &testProbePlugin{name: initTestPlugin, hooks: &hooks}
	})

	tests := []struct {
		name      string
		tiers     []conf.Tier
		initErr   error
		wantErr   bool
		wantCalls int
		check     func(t *testing.T)
	}{
		{
			name: "skips unknown plugins and initializes known PluginInitializer once",
			tiers: []conf.Tier{{
				Plugins: []conf.PluginOption{
					{Name: "non-existent-plugin"},
					{Name: initTestPlugin},
				},
			}},
			wantCalls: 1,
		},
		{
			name: "skips plugins without PluginInitializer",
			tiers: []conf.Tier{{
				Plugins: []conf.PluginOption{{Name: "binpack"}},
			}},
		},
		{
			name: "propagates PluginInitializer error",
			tiers: []conf.Tier{{
				Plugins: []conf.PluginOption{{Name: initTestPlugin}},
			}},
			initErr:   errors.New("init failed"),
			wantErr:   true,
			wantCalls: 1,
		},
		{
			name: "returns error on conflicting deviceshare arguments",
			tiers: []conf.Tier{{
				Plugins: []conf.PluginOption{{
					Name: deviceshare.PluginName,
					Arguments: map[string]interface{}{
						deviceshare.GPUSharingPredicate: true,
						deviceshare.GPUNumberPredicate:  true,
					},
				}},
			}},
			wantErr: true,
		},
		{
			name: "leaves HAMi disabled when configured false",
			tiers: []conf.Tier{{
				Plugins: []conf.PluginOption{{
					Name: deviceshare.PluginName,
					Arguments: map[string]interface{}{
						deviceshare.AscendHAMiVNPUEnable: false,
					},
				}},
			}},
			check: func(t *testing.T) {
				assert.False(t, hami.AscendHAMiVNPUEnable)
				ni := api.NewNodeInfo(buildAscendTestNode("disabled-node"))
				assert.Nil(t, ni.Others["Ascend310P"])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetDeviceShareState(t)

			calls := 0
			hooks = testPluginHooks{
				onInit: func() error {
					calls++
					return tt.initErr
				},
			}

			sched := &Scheduler{plugins: tt.tiers}
			err := sched.initPlugins()
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.wantCalls, calls)
			if tt.check != nil {
				tt.check(t)
			}
		})
	}
}

func TestOpenSession_FreshPluginInstances(t *testing.T) {
	const pluginName = "test-fresh-session-instance"
	var (
		constructed []*testProbePlugin
		initCalls   int
	)
	framework.RegisterPluginBuilder(pluginName, func(framework.Arguments) framework.Plugin {
		p := &testProbePlugin{
			name: pluginName,
			hooks: &testPluginHooks{
				onInit: func() error {
					initCalls++
					return nil
				},
			},
		}
		constructed = append(constructed, p)
		return p
	})

	sched := &Scheduler{
		plugins: []conf.Tier{{
			Plugins: []conf.PluginOption{{Name: pluginName}},
		}},
	}
	require.NoError(t, sched.initPlugins())
	require.Len(t, constructed, 1)
	assert.Equal(t, 1, initCalls)

	mockCache := &cache.SchedulerCache{
		Nodes:             map[string]*api.NodeInfo{},
		Jobs:              map[api.JobID]*api.JobInfo{},
		Queues:            map[api.QueueID]*api.QueueInfo{},
		HyperNodesInfo:    api.NewHyperNodesInfo(nil),
		InUseNodesInShard: sets.Set[string]{},
	}

	ssn1 := framework.OpenSession(mockCache, sched.plugins, nil)
	framework.CloseSession(ssn1)
	ssn2 := framework.OpenSession(mockCache, sched.plugins, nil)
	framework.CloseSession(ssn2)

	require.Len(t, constructed, 3)
	assert.NotSame(t, constructed[0], constructed[1])
	assert.NotSame(t, constructed[1], constructed[2])
	assert.Equal(t, 1, initCalls, "OpenSession must not invoke Init on per-session instances")
}

func TestScheduler_LoadSchedulerConf(t *testing.T) {
	initialConf := `
actions: "allocate"
tiers:
- plugins:
  - name: deviceshare
    enablePredicate: true
    arguments:
      deviceshare.AscendHAMiVNPUEnable: true
      deviceshare.SchedulePolicy: "binpack"
      deviceshare.ScheduleWeight: 10
`

	tests := []struct {
		name           string
		reloadedConf   string
		wantActionName string
		wantPlugins    []string
		wantPolicy     string
		wantWeight     int
	}{
		{
			name: "updates actions and session plugin settings",
			reloadedConf: `
actions: "enqueue"
tiers:
- plugins:
  - name: deviceshare
    enablePredicate: true
    arguments:
      deviceshare.AscendHAMiVNPUEnable: true
      deviceshare.SchedulePolicy: "spread"
      deviceshare.ScheduleWeight: 20
`,
			wantActionName: "enqueue",
			wantPlugins:    []string{"deviceshare"},
			wantPolicy:     "spread",
			wantWeight:     20,
		},
		{
			name: "updates plugin configuration when YAML changes",
			reloadedConf: `
actions: "allocate"
tiers:
- plugins:
  - name: binpack
`,
			wantActionName: "allocate",
			wantPlugins:    []string{"binpack"},
		},
		{
			name:           "retains active configuration when reloaded YAML is invalid",
			reloadedConf:   "actions: [invalid",
			wantActionName: "allocate",
			wantPlugins:    []string{"deviceshare"},
			wantPolicy:     "binpack",
			wantWeight:     10,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resetDeviceShareState(t)

			confPath := writeSchedulerConfFile(t, initialConf)
			sched := &Scheduler{
				schedulerConf: confPath,
			}
			sched.loadSchedulerConf()
			require.NoError(t, sched.initPlugins())

			require.NoError(t, os.WriteFile(confPath, []byte(tt.reloadedConf), 0644))
			sched.loadSchedulerConf()

			require.Len(t, sched.actions, 1)
			assert.Equal(t, tt.wantActionName, sched.actions[0].Name())

			require.Len(t, sched.plugins, 1)
			require.Len(t, sched.plugins[0].Plugins, len(tt.wantPlugins))
			for i, name := range tt.wantPlugins {
				assert.Equal(t, name, sched.plugins[0].Plugins[i].Name)
			}

			if tt.wantPolicy != "" || tt.wantWeight != 0 {
				args := framework.Arguments(sched.plugins[0].Plugins[0].Arguments)
				var policy string
				var weight int
				args.GetString(&policy, deviceshare.SchedulePolicyArgument)
				args.GetInt(&weight, deviceshare.ScheduleWeight)
				assert.Equal(t, tt.wantPolicy, policy)
				assert.Equal(t, tt.wantWeight, weight)
			}
		})
	}
}
