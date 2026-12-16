/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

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

package controllers

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	kmmv1beta1 "github.com/rh-ecosystem-edge/kernel-module-management/api/v1beta1"
	"go.uber.org/mock/gomock"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	"github.com/ROCm/gpu-operator/internal/conditions"
	"github.com/ROCm/gpu-operator/internal/controllers/workermgr"
	"github.com/ROCm/gpu-operator/internal/test"
	"github.com/ROCm/gpu-operator/internal/validator"
)

const (
	testReadyLabel  = "gpu.operator.amd.com/test.dc.vfio.ready"
	testDriverLabel = "gpu.operator.amd.com/test.dc.driver"
	testBootIDKey   = "gpu.operator.amd.com/test.dc.vfio.boot"
	testKMMLabel    = "kmm.node.kubernetes.io/test.dc.ready"
)

// lifecycleClient is an in-memory API server for the objects the VFIO lifecycle uses.
type lifecycleClient struct {
	client.Client
	configs    map[string]*amdv1alpha1.DeviceConfig
	nodes      map[string]*v1.Node
	pods       map[string]*v1.Pod
	modules    map[string]*kmmv1beta1.Module
	nmcs       map[string]*kmmv1beta1.NodeModulesConfig
	createErr  error
	patchErr   error
	podCreates []string
}

type lifecycleStatusWriter struct {
	client.SubResourceWriter
	client *lifecycleClient
}

func (w lifecycleStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, _ ...client.SubResourcePatchOption) error {
	return w.client.Patch(ctx, obj, patch)
}

func (c *lifecycleClient) Status() client.SubResourceWriter { return lifecycleStatusWriter{client: c} }

func getFixture[T any, P interface {
	*T
	client.Object
	DeepCopyInto(*T)
}](items map[string]P, name string, out P) error {
	item, ok := items[name]
	if !ok {
		return k8serrors.NewNotFound(schema.GroupResource{Resource: "fixture"}, name)
	}
	item.DeepCopyInto(out)
	return nil
}

func (c *lifecycleClient) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	switch out := obj.(type) {
	case *amdv1alpha1.DeviceConfig:
		return getFixture(c.configs, key.Name, out)
	case *v1.Node:
		return getFixture(c.nodes, key.Name, out)
	case *v1.Pod:
		return getFixture(c.pods, key.Name, out)
	case *kmmv1beta1.Module:
		return getFixture(c.modules, key.Name, out)
	}
	return k8serrors.NewNotFound(schema.GroupResource{Resource: "fixture"}, key.Name)
}

func (c *lifecycleClient) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := (&client.ListOptions{}).ApplyOptions(opts)
	matches := func(obj client.Object) bool {
		return options.LabelSelector == nil || options.LabelSelector.Matches(labels.Set(obj.GetLabels()))
	}
	switch out := list.(type) {
	case *amdv1alpha1.DeviceConfigList:
		for _, item := range c.configs {
			out.Items = append(out.Items, *item.DeepCopy())
		}
	case *v1.NodeList:
		for _, item := range c.nodes {
			if matches(item) {
				out.Items = append(out.Items, *item.DeepCopy())
			}
		}
	case *v1.PodList:
		for _, item := range c.pods {
			if matches(item) {
				out.Items = append(out.Items, *item.DeepCopy())
			}
		}
	case *kmmv1beta1.NodeModulesConfigList:
		for _, item := range c.nmcs {
			out.Items = append(out.Items, *item.DeepCopy())
		}
	default:
		return fmt.Errorf("unexpected list %T", list)
	}
	return nil
}

func (c *lifecycleClient) Create(_ context.Context, obj client.Object, _ ...client.CreateOption) error {
	if c.createErr != nil {
		return c.createErr
	}
	pod := obj.(*v1.Pod)
	c.pods[pod.Name] = pod.DeepCopy()
	c.podCreates = append(c.podCreates, pod.Labels[utils.WorkerActionLabelKey])
	return nil
}

func (c *lifecycleClient) Delete(_ context.Context, obj client.Object, _ ...client.DeleteOption) error {
	switch obj.(type) {
	case *v1.Pod:
		delete(c.pods, obj.GetName())
	case *kmmv1beta1.Module:
		delete(c.modules, obj.GetName())
	default:
		return fmt.Errorf("unexpected delete %T", obj)
	}
	return nil
}

func (c *lifecycleClient) Patch(_ context.Context, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
	if c.patchErr != nil {
		return c.patchErr
	}
	switch obj := obj.(type) {
	case *amdv1alpha1.DeviceConfig:
		c.configs[obj.Name] = obj.DeepCopy()
		if obj.DeletionTimestamp != nil && len(obj.Finalizers) == 0 {
			delete(c.configs, obj.Name)
		}
	case *v1.Node:
		data, err := patch.Data(obj)
		if err != nil {
			return err
		}
		if !strings.Contains(string(data), "resourceVersion") {
			return fmt.Errorf("node patch is not safe against a stale cache: %s", data)
		}
		c.nodes[obj.Name] = obj.DeepCopy()
	case *v1.Pod:
		c.pods[obj.Name] = obj.DeepCopy()
	case *kmmv1beta1.Module:
		c.modules[obj.Name] = obj.DeepCopy()
	default:
		return fmt.Errorf("unexpected patch %T", obj)
	}
	return nil
}

type lifecycleNoopUpgradeMgr struct{ upgradeMgrAPI }

func (lifecycleNoopUpgradeMgr) HandleDelete(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

type lifecycleNoopRemediationMgr struct{ remediationMgrAPI }

func (lifecycleNoopRemediationMgr) HandleDelete(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

// lifecycle runs the node work of DeviceConfig test/dc against a fake cluster.
type lifecycle struct {
	*lifecycleClient
	t      *testing.T
	config *amdv1alpha1.DeviceConfig
	helper *deviceConfigReconcilerHelper
}

func newLifecycle(t *testing.T, driverType string, nodes ...*v1.Node) *lifecycle {
	t.Helper()
	scheme, err := test.TestScheme()
	if err != nil {
		t.Fatal(err)
	}
	config := &amdv1alpha1.DeviceConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "dc", UID: "dc-uid", Finalizers: []string{deviceConfigFinalizer}},
		Spec: amdv1alpha1.DeviceConfigSpec{
			Selector: map[string]string{"selected": "true"},
			Driver:   amdv1alpha1.DriverSpec{DriverType: driverType, Enable: ptr.To(true)},
		},
	}
	cli := &lifecycleClient{
		configs: map[string]*amdv1alpha1.DeviceConfig{"dc": config},
		nodes:   map[string]*v1.Node{},
		pods:    map[string]*v1.Pod{},
		modules: map[string]*kmmv1beta1.Module{},
		nmcs:    map[string]*kmmv1beta1.NodeModulesConfig{},
	}
	for _, node := range nodes {
		cli.nodes[node.Name] = node
	}
	return &lifecycle{lifecycleClient: cli, t: t, config: config, helper: &deviceConfigReconcilerHelper{
		client:                cli,
		kmmWatchEnabled:       true,
		nodeAssignments:       map[string]string{},
		conditionUpdater:      conditions.NewDeviceConfigConditionMgr(),
		validator:             validator.NewValidator(),
		kmmPostProcessor:      workermgr.NewWorkerMgr(cli, scheme),
		upgradeMgrHandler:     lifecycleNoopUpgradeMgr{},
		remediationMgrHandler: lifecycleNoopRemediationMgr{},
	}}
}

// testNode returns a node selected by test/dc with the given extra labels.
func testNode(name string, keys ...string) *v1.Node {
	node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, ResourceVersion: "1", Labels: map[string]string{"selected": "true"}, Annotations: map[string]string{}}}
	node.Status.NodeInfo.BootID = "boot-1"
	for _, key := range keys {
		node.Labels[key] = ""
	}
	return node
}

// boundNode returns a node whose devices test/dc has bound.
func boundNode(name string) *v1.Node {
	node := testNode(name, testReadyLabel, testDriverLabel)
	node.Annotations[testBootIDKey] = "boot-1"
	return node
}

func (l *lifecycle) selected() *v1.NodeList {
	nodes := &v1.NodeList{}
	_ = l.List(context.Background(), nodes, client.MatchingLabels(l.config.Spec.Selector))
	return nodes
}

// run does one reconcile worth of node work on a live DeviceConfig.
func (l *lifecycle) run() bool {
	l.t.Helper()
	cleanup, err := l.helper.cleanupNodes(context.Background(), l.config, l.selected())
	if err != nil {
		l.t.Fatal(err)
	}
	load, err := l.helper.loadVFIO(context.Background(), l.config, l.selected())
	if err != nil {
		l.t.Fatal(err)
	}
	return cleanup != "" || load
}

// settle runs reconciles until nothing changes, letting every worker pod succeed.
func (l *lifecycle) settle() {
	l.t.Helper()
	for range 20 {
		if !l.run() {
			return
		}
		for _, pod := range l.pods {
			pod.Status.Phase = v1.PodSucceeded
		}
	}
	l.t.Fatalf("node work did not finish, created %v", l.podCreates)
}

func (l *lifecycle) addWorker(node, action string, phase v1.PodPhase) *v1.Pod {
	l.t.Helper()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test", Name: "worker-dc-" + node, UID: types.UID("pod-" + node),
			Labels:      map[string]string{utils.WorkerActionLabelKey: action},
			Annotations: map[string]string{workermgr.VFIOBootIDAnnotation: "boot-1"},
			OwnerReferences: []metav1.OwnerReference{{
				Kind: utils.KindDeviceConfig, Name: l.config.Name, UID: l.config.UID, Controller: ptr.To(true),
			}},
		},
		Spec:   v1.PodSpec{NodeName: node},
		Status: v1.PodStatus{Phase: phase},
	}
	l.pods[pod.Name] = pod
	return pod
}

// setKMM records the KMM module state on a node. An empty image means absent.
func (l *lifecycle) setKMM(node, specImage, statusImage string) {
	nmc := &kmmv1beta1.NodeModulesConfig{ObjectMeta: metav1.ObjectMeta{Name: node}}
	item := kmmv1beta1.ModuleItem{Namespace: "test", Name: "dc"}
	if specImage != "" {
		nmc.Spec.Modules = []kmmv1beta1.NodeModuleSpec{{ModuleItem: item, Config: kmmv1beta1.ModuleConfig{ContainerImage: specImage}}}
	}
	if statusImage != "" {
		nmc.Status.Modules = []kmmv1beta1.NodeModuleStatus{{ModuleItem: item, Config: kmmv1beta1.ModuleConfig{ContainerImage: statusImage}}}
	}
	l.nmcs[node] = nmc
}

func (l *lifecycle) wantCreated(actions ...string) {
	l.t.Helper()
	if strings.Join(l.podCreates, ",") != strings.Join(actions, ",") {
		l.t.Fatalf("created workers %v, want %v", l.podCreates, actions)
	}
}

func (l *lifecycle) wantLabels(node string, want map[string]bool) {
	l.t.Helper()
	for key, present := range want {
		if _, ok := l.nodes[node].Labels[key]; ok != present {
			l.t.Fatalf("label %s on %s present=%v, want %v", key, node, ok, present)
		}
	}
}

func (l *lifecycle) delete() { l.config.DeletionTimestamp = ptr.To(metav1.Now()) }

// reconcile runs the real reconcile loop, which is only complete enough here for a DeviceConfig being deleted.
func (l *lifecycle) reconcile() (ctrl.Result, error) {
	reconciler := &DeviceConfigReconciler{Client: l.lifecycleClient, helper: l.helper}
	reconciler.once.Do(func() {})
	return reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "dc"}})
}

func TestVFIOLoad(t *testing.T) {
	t.Run("binds and records the boot", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
		l.settle()
		l.wantCreated(utils.LoadVFIOAction)
		l.wantLabels("a", map[string]bool{testReadyLabel: true, testDriverLabel: true})
		if got := l.nodes["a"].Annotations[testBootIDKey]; got != "boot-1" {
			t.Fatalf("recorded boot %q", got)
		}
		if len(l.pods) != 0 {
			t.Fatal("finished worker was not removed")
		}
	})
	t.Run("keeps the worker until the node shows its result", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
		l.addWorker("a", utils.LoadVFIOAction, v1.PodSucceeded)
		l.patchErr = k8serrors.NewConflict(schema.GroupResource{Resource: "nodes"}, "a", errors.New("stale"))
		if !l.run() || len(l.pods) != 1 {
			t.Fatal("worker removed before the node recorded its result")
		}
		l.wantCreated()
	})
	t.Run("rebinds after a reboot while the operator was down", func(t *testing.T) {
		node := boundNode("a")
		node.Status.NodeInfo.BootID = "boot-2"
		l := newLifecycle(t, utils.DriverTypePFPassthrough, node)
		l.run()
		l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: true})
		l.settle()
		l.wantCreated(utils.LoadVFIOAction)
		if got := l.nodes["a"].Annotations[testBootIDKey]; got != "boot-2" {
			t.Fatalf("recorded boot %q", got)
		}
	})
	t.Run("ignores a success from before a reboot", func(t *testing.T) {
		node := testNode("a", testDriverLabel)
		node.Status.NodeInfo.BootID = "boot-2"
		l := newLifecycle(t, utils.DriverTypePFPassthrough, node)
		l.addWorker("a", utils.LoadVFIOAction, v1.PodSucceeded)
		l.run()
		l.wantLabels("a", map[string]bool{testReadyLabel: false})
		if len(l.pods) != 0 {
			t.Fatal("stale worker kept")
		}
	})
	t.Run("upgrade keeps the label and confirms it once", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testReadyLabel, testDriverLabel))
		l.run()
		l.wantLabels("a", map[string]bool{testReadyLabel: true})
		l.settle()
		l.wantCreated(utils.LoadVFIOAction)
		l.wantLabels("a", map[string]bool{testReadyLabel: true})
	})
	for _, phase := range []v1.PodPhase{v1.PodFailed, v1.PodUnknown} {
		t.Run("replaces a "+string(phase)+" worker", func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
			l.addWorker("a", utils.LoadVFIOAction, phase)
			l.run()
			l.run()
			l.wantCreated(utils.LoadVFIOAction)
		})
	}
	t.Run("does not replace a failed worker at once", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
		l.addWorker("a", utils.LoadVFIOAction, v1.PodFailed).CreationTimestamp = metav1.Now()
		if !l.run() || len(l.pods) != 1 {
			t.Fatal("failed worker replaced without a delay")
		}
	})
	t.Run("one finished node does not hide a pending one", func(t *testing.T) {
		for range 10 { // the nodes are listed in random order
			l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel), boundNode("b"))
			if !l.run() {
				t.Fatal("no retry while loading is pending")
			}
		}
	})
	t.Run("re-enable replaces an unload worker", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
		l.addWorker("a", utils.UnloadVFIOAction, v1.PodSucceeded)
		l.settle()
		l.wantCreated(utils.LoadVFIOAction)
		l.wantLabels("a", map[string]bool{testReadyLabel: true})
	})
}

func TestVFIOLoadWaitsForKMM(t *testing.T) {
	for _, tt := range []struct {
		name         string
		label        bool
		spec, status string
		kmmWorker    bool
		want         []string
	}{
		{name: "not loaded", spec: "gim"},
		{name: "label without state", label: true},
		{name: "unloading", label: true, status: "gim"},
		{name: "reselected during unload", label: true, spec: "gim"},
		{name: "different module version", label: true, spec: "gim:2", status: "gim:1"},
		{name: "reselected before the unload worker finished", label: true, spec: "gim", status: "gim", kmmWorker: true},
		{name: "cordoned, so KMM dropped its label", spec: "gim", status: "gim"},
		{name: "loaded", label: true, spec: "gim", status: "gim", want: []string{utils.LoadVFIOAction}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := testNode("a", testDriverLabel)
			if tt.label {
				node.Labels[testKMMLabel] = ""
			}
			l := newLifecycle(t, utils.DriverTypeVFPassthrough, node)
			l.setKMM("a", tt.spec, tt.status)
			if tt.kmmWorker {
				l.pods["kmm"] = &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: "kmm", Labels: map[string]string{kmmModuleNameLabel: "dc", kmmWorkerComponentLabel: kmmWorkerComponent}},
					Spec:       v1.PodSpec{NodeName: "a"},
				}
			}
			if !l.run() {
				t.Fatal("no retry while loading is pending")
			}
			l.wantCreated(tt.want...)
		})
	}
	t.Run("one bad node does not block another", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, testNode("a", testDriverLabel), testNode("b", testDriverLabel, testKMMLabel))
		l.setKMM("b", "gim", "gim")
		l.run()
		l.wantCreated(utils.LoadVFIOAction)
		if l.pods["worker-dc-b"] == nil {
			t.Fatal("healthy node was not bound")
		}
	})
	t.Run("losing KMM readiness keeps the binding", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, boundNode("a"))
		l.run()
		l.wantLabels("a", map[string]bool{testReadyLabel: true})
	})
}

// With only the driver label left, the desired state decides between loading and cleaning up.
func TestDriverLabelAloneNeverLoadsUnwantedNode(t *testing.T) {
	for _, watch := range []bool{false, true} {
		for _, driverType := range []string{utils.DriverTypePFPassthrough, utils.DriverTypeVFPassthrough} {
			for name, change := range map[string]func(*lifecycle){
				"deleting":     func(l *lifecycle) { l.delete() },
				"disabled":     func(l *lifecycle) { l.config.Spec.Driver.Enable = ptr.To(false) },
				"not selected": func(l *lifecycle) { delete(l.nodes["a"].Labels, "selected") },
			} {
				t.Run(fmt.Sprintf("kmm %v %s %s", watch, driverType, name), func(t *testing.T) {
					l := newLifecycle(t, driverType, testNode("a", testDriverLabel, testKMMLabel))
					change(l)
					l.helper.kmmWatchEnabled = watch // without KMM the user loads GIM, so every driver type uses a worker
					for range 10 {
						if _, err := l.helper.cleanupNodes(context.Background(), l.config, l.selected()); err != nil {
							t.Fatal(err)
						}
						if l.config.DeletionTimestamp == nil {
							l.run()
						}
						for _, pod := range l.pods {
							pod.Status.Phase = v1.PodSucceeded
						}
					}
					if watch && driverType == utils.DriverTypeVFPassthrough && name != "disabled" {
						l.wantCreated() // KMM unloads GIM, and with it the VFs
					} else {
						l.wantCreated(utils.UnloadVFIOAction)
					}
					l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: false})
				})
			}
		}
	}
}

func TestVFIOCleanup(t *testing.T) {
	drop := func(l *lifecycle, node string) { delete(l.nodes[node].Labels, "selected") }

	t.Run("dropped node is unbound and others are untouched", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"), boundNode("b"))
		drop(l, "a")
		l.settle()
		l.wantCreated(utils.UnloadVFIOAction)
		l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: false})
		l.wantLabels("b", map[string]bool{testReadyLabel: true, testDriverLabel: true})
		if len(l.pods) != 0 {
			t.Fatal("finished worker was not removed")
		}
	})
	t.Run("keeps the driver label until unload succeeds", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"))
		drop(l, "a")
		l.createErr = errors.New("quota")
		l.run()
		if _, err := l.helper.cleanupNodes(context.Background(), l.config, l.selected()); err == nil {
			t.Fatal("worker creation failure was hidden")
		}
		l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: true})
		l.createErr = nil // also the state a restarted operator finds
		l.run()
		l.wantCreated(utils.UnloadVFIOAction)
		for _, phase := range []v1.PodPhase{v1.PodPending, v1.PodRunning} {
			l.pods["worker-dc-a"].Status.Phase = phase
			l.run()
			l.wantLabels("a", map[string]bool{testDriverLabel: true})
		}
		l.pods["worker-dc-a"].Status.Phase = v1.PodFailed
		l.run()
		l.run()
		l.wantLabels("a", map[string]bool{testDriverLabel: true})
		l.wantCreated(utils.UnloadVFIOAction, utils.UnloadVFIOAction)
		l.settle()
		l.wantLabels("a", map[string]bool{testDriverLabel: false})
	})
	t.Run("replaces a load worker, even one without a driver label", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a"))
		drop(l, "a")
		l.addWorker("a", utils.LoadVFIOAction, v1.PodRunning)
		l.settle()
		l.wantCreated(utils.UnloadVFIOAction)
	})
	t.Run("ignores the worker of a replaced config", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a"))
		drop(l, "a")
		l.addWorker("a", utils.LoadVFIOAction, v1.PodRunning)
		l.config.UID = "replacement"
		if l.run() || len(l.pods) != 1 {
			t.Fatal("acted on a worker it does not own")
		}
	})
	t.Run("a legacy binding does not keep its worker", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testReadyLabel, testDriverLabel))
		drop(l, "a")
		l.addWorker("a", utils.LoadVFIOAction, v1.PodRunning)
		l.run()
		l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: true})
	})
	t.Run("VF waits while KMM reports the module in use", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, testNode("a", testDriverLabel))
		drop(l, "a")
		l.setKMM("a", "", "")
		l.nmcs["a"].Labels = map[string]string{"beta.kmm.node.kubernetes.io/test.dc.module-in-use": ""}
		l.run()
		l.wantLabels("a", map[string]bool{testDriverLabel: true})
	})
	t.Run("leaves a Module of someone else alone", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, testNode("a"))
		l.modules["dc"] = &kmmv1beta1.Module{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "dc"}}
		l.config.Spec.Selector = map[string]string{"selected": "none"}
		l.run()
		if l.modules["dc"].Spec.Selector != nil {
			t.Fatal("changed a Module it does not own")
		}
	})
	t.Run("deleted node needs no cleanup", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough)
		l.addWorker("gone", utils.UnloadVFIOAction, v1.PodRunning)
		if l.run() {
			t.Fatal("cleanup waits for a node that does not exist")
		}
	})
	t.Run("VF waits for KMM instead of unbinding", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, boundNode("a"), boundNode("b"))
		drop(l, "a")
		l.setKMM("a", "", "gim")
		l.run()
		l.run()
		l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: true})
		l.nodes["a"].Spec.Unschedulable = true // a cordon does not count as unloaded
		l.run()
		l.wantLabels("a", map[string]bool{testDriverLabel: true})
		delete(l.nmcs, "a")
		l.settle()
		l.wantCreated()
		l.wantLabels("a", map[string]bool{testDriverLabel: false})
	})
	t.Run("selecting nothing makes KMM unload", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, boundNode("a"))
		module := &kmmv1beta1.Module{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "dc"}}
		module.Spec.Selector = map[string]string{"selected": "true"}
		scheme, _ := test.TestScheme()
		if err := controllerutil.SetControllerReference(l.config, module, scheme); err != nil {
			t.Fatal(err)
		}
		l.modules["dc"] = module
		l.config.Spec.Selector = map[string]string{"selected": "none"}
		l.run()
		if got := l.modules["dc"].Spec.Selector["selected"]; got != "none" {
			t.Fatalf("module still selects %q", got)
		}
	})
	t.Run("disabled VF unbinds while GIM stays loaded", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough, boundNode("a"))
		l.config.Spec.Driver.Enable = ptr.To(false)
		l.setKMM("a", "gim", "gim")
		l.settle()
		l.wantCreated(utils.UnloadVFIOAction)
		l.wantLabels("a", map[string]bool{testDriverLabel: false})
	})
	t.Run("dropped container node only loses its label", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeContainer, testNode("a", testDriverLabel))
		drop(l, "a")
		l.settle()
		l.wantCreated()
		l.wantLabels("a", map[string]bool{testDriverLabel: false})
	})
}

func TestVFIOCleanupLeavesLegacyBindings(t *testing.T) {
	for name, change := range map[string]func(*lifecycle){
		"disabled": func(l *lifecycle) { l.config.Spec.Driver.Enable = ptr.To(false) },
		"dropped":  func(l *lifecycle) { delete(l.nodes["a"].Labels, "selected") },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testReadyLabel, testDriverLabel))
			change(l)
			l.settle()
			l.wantCreated()
			l.wantLabels("a", map[string]bool{testReadyLabel: true, testDriverLabel: true})

			l.delete()
			for range 2 {
				if _, err := l.helper.cleanupNodes(context.Background(), l.config, nil); err != nil {
					t.Fatal(err)
				}
			}
			l.wantCreated(utils.UnloadVFIOAction)
		})
	}
}

func TestVFIOCleanupRespectsOtherDeviceConfig(t *testing.T) {
	const otherDriverLabel = "gpu.operator.amd.com/test.other.driver"
	for _, tt := range []struct {
		name       string
		label      bool
		disabled   bool
		deleting   bool
		unselected bool
		driverType string
		wantUnload bool
	}{
		{name: "disabled container driver", disabled: true, driverType: utils.DriverTypeContainer, wantUnload: true},
		{name: "active", label: true},
		{name: "disabled, devices bound by the user", disabled: true},
		{name: "waiting to take over", wantUnload: true},
		{name: "deleting", label: true, deleting: true, wantUnload: true},
		{name: "not selecting the node", label: true, unselected: true, wantUnload: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := boundNode("a")
			delete(node.Labels, "selected")
			if tt.label {
				node.Labels[otherDriverLabel] = utils.DriverTypePFPassthrough
			}
			if !tt.unselected {
				node.Labels["other"] = "true"
			}
			l := newLifecycle(t, utils.DriverTypePFPassthrough, node)
			other := l.config.DeepCopy()
			other.Name, other.UID = "other", "other-uid"
			other.Spec.Selector = map[string]string{"other": "true"}
			other.Spec.Driver.Enable = ptr.To(!tt.disabled)
			if tt.driverType != "" {
				other.Spec.Driver.DriverType = tt.driverType
			}
			if tt.deleting {
				other.DeletionTimestamp = ptr.To(metav1.Now())
			}
			l.configs["other"] = other
			l.settle()
			if tt.wantUnload {
				l.wantCreated(utils.UnloadVFIOAction)
			} else {
				l.wantCreated()
			}
			l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: false, otherDriverLabel: tt.label})
		})
	}
}

func TestDeviceConfigDeleteCleanupAllowsSameNameReplacement(t *testing.T) {
	for phase, watch := range map[v1.PodPhase]bool{v1.PodPending: true, v1.PodFailed: false} {
		t.Run(fmt.Sprintf("%s, KMM watch %v", phase, watch), func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
			l.helper.kmmWatchEnabled = watch
			l.addWorker("a", utils.LoadVFIOAction, phase)
			l.delete()
			for i := 0; l.configs["dc"] != nil; i++ {
				if i > 10 {
					t.Fatal("DeviceConfig was not finalized")
				}
				_, driver := l.nodes["a"].Labels[testDriverLabel]
				result, err := l.reconcile()
				if err != nil {
					t.Fatal(err)
				}
				if l.configs["dc"] != nil && result.RequeueAfter == 0 {
					t.Fatal("no retry while deletion is pending")
				}
				if l.configs["dc"] == nil && (driver || len(l.pods) != 0) {
					t.Fatal("finalized before cleanup finished")
				}
				for _, pod := range l.pods {
					if pod.Labels[utils.WorkerActionLabelKey] == utils.UnloadVFIOAction {
						pod.Status.Phase = v1.PodSucceeded
					}
				}
			}
			l.wantCreated(utils.UnloadVFIOAction)

			replacement := newLifecycle(t, utils.DriverTypePFPassthrough).config
			replacement.UID = "replacement"
			l.config, l.configs["dc"] = replacement, replacement
			l.podCreates = nil
			l.settle()
			l.wantCreated(utils.LoadVFIOAction)
		})
	}
}

func TestDeviceConfigDeleteIgnoresLoaderThatNeverStarted(t *testing.T) {
	l := newLifecycle(t, utils.DriverTypeContainer, testNode("a", testDriverLabel))
	l.pods["kmm"] = &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "kmm", Labels: map[string]string{kmmModuleNameLabel: "dc", kmmWorkerComponentLabel: kmmWorkerComponent}},
		Spec:       v1.PodSpec{NodeName: "a"},
		Status:     v1.PodStatus{Phase: v1.PodPending},
	}
	l.delete()
	for range 3 {
		if _, err := l.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if l.configs["dc"] != nil {
		t.Fatal("DeviceConfig was not finalized")
	}
}

func TestDeviceConfigDeleteCleansUpWithoutModule(t *testing.T) {
	l := newLifecycle(t, utils.DriverTypeVFPassthrough, boundNode("a"))
	l.delete()
	for range 5 {
		if l.configs["dc"] == nil {
			break
		}
		if _, err := l.reconcile(); err != nil {
			t.Fatal(err)
		}
	}
	if l.configs["dc"] != nil {
		t.Fatal("DeviceConfig was not finalized")
	}
	l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: false})
}

func TestPendingNodeWorkIsRetriedAndReported(t *testing.T) {
	for _, tt := range []struct {
		cleanup string
		load    bool
	}{{"", false}, {"pending", false}, {"", true}} {
		t.Run(fmt.Sprintf("cleanup %q load %v", tt.cleanup, tt.load), func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"))
			m := NewMockdeviceConfigReconcilerHelperAPI(gomock.NewController(t))
			e, any := m.EXPECT(), gomock.Any()
			e.getRequestedDeviceConfig(any, any).Return(l.config, nil)
			e.validateNodeAssignments(any, any).Return(nil)
			e.cleanupNodes(any, any, any).Return(tt.cleanup, nil)
			e.validateDeviceConfig(any, any).Return(nil)
			e.updateNodeAssignments(any, any, any).AnyTimes()
			e.setFinalizer(any, any).Return(nil)
			e.handleBuildConfigMap(any, any, any).Return(nil)
			e.handleModuleUpgrade(any, any, any, any).Return(ctrl.Result{}, nil)
			e.loadVFIO(any, any, any).Return(tt.load, nil).After(e.handleKMMModule(any, any, any).Return(nil))
			e.handleDevicePlugin(any, any, any).Return(nil)
			e.handleDeviceClass(any, any).Return(nil)
			e.handleDRADriver(any, any, any).Return(nil)
			e.handleKMMVersionLabel(any, any, any).Return(nil)
			e.handleNodeLabeller(any, any, any).Return(nil)
			e.handleMetricsExporter(any, any).Return(nil)
			e.handleTestRunner(any, any, any).Return(nil)
			e.handleConfigManager(any, any).Return(nil)
			e.handleRemediationWorkflow(any, any, any, any).Return(ctrl.Result{}, nil)
			e.shouldReconcile(any, any, any).DoAndReturn(l.helper.shouldReconcile).AnyTimes()
			e.buildDeviceConfigStatus(any, any, any, tt.cleanup).Return(nil)
			e.updateDeviceConfigStatus(any, any).Return(nil)
			reconciler := &DeviceConfigReconciler{Client: l.lifecycleClient, helper: m}
			reconciler.once.Do(func() {})
			result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "dc"}})
			if err != nil || (result.RequeueAfter > 0) != (tt.cleanup != "" || tt.load) {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
	for driverType, want := range map[string]metav1.ConditionStatus{
		utils.DriverTypePFPassthrough: metav1.ConditionFalse,
		utils.DriverTypeContainer:     metav1.ConditionTrue,
	} {
		l := newLifecycle(t, driverType, boundNode("a"))
		if err := l.helper.buildDeviceConfigStatus(context.Background(), l.config, &v1.NodeList{}, "pending"); err != nil {
			t.Fatal(err)
		}
		if got := l.helper.conditionUpdater.GetReadyCondition(l.config); got.Status != want {
			t.Fatalf("%s: ready %s, want %s", driverType, got.Status, want)
		}
	}
}

func TestDeviceConfigDeleteWaitsForKMM(t *testing.T) {
	for _, tt := range []struct {
		name       string
		driverType string
		disabled   bool
		wantPods   []string
	}{
		{name: "vf", driverType: utils.DriverTypeVFPassthrough},
		{name: "disabled vf", driverType: utils.DriverTypeVFPassthrough, disabled: true, wantPods: []string{utils.UnloadVFIOAction}},
		{name: "container", driverType: utils.DriverTypeContainer},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLifecycle(t, tt.driverType, boundNode("a"))
			if tt.driverType == utils.DriverTypeContainer {
				l.nodes["a"] = testNode("a", testDriverLabel)
			}
			l.config.Spec.Driver.Enable = ptr.To(!tt.disabled)
			l.modules["dc"] = &kmmv1beta1.Module{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "dc"}}
			l.setKMM("a", "gim", "gim")
			l.delete()
			reconcile := func() {
				t.Helper()
				for range 10 {
					if _, err := l.reconcile(); err != nil {
						t.Fatal(err)
					}
					for _, pod := range l.pods {
						pod.Status.Phase = v1.PodSucceeded
					}
				}
			}
			reconcile()
			if l.modules["dc"] != nil {
				t.Fatal("module was not deleted")
			}
			if l.configs["dc"] == nil {
				t.Fatal("finalized while the module is still loaded")
			}
			delete(l.nmcs, "a")
			reconcile()
			if l.configs["dc"] != nil {
				t.Fatal("DeviceConfig was not finalized")
			}
			l.wantCreated(tt.wantPods...)
			l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: false})
		})
	}
}

func TestNodeAssignmentsRebuild(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name  string
		setup func(l *lifecycle)
		want  bool
	}{
		{name: "nothing on the node", setup: func(*lifecycle) {}},
		{name: "driver label", setup: func(l *lifecycle) { l.nodes["a"].Labels[testDriverLabel] = "" }, want: true},
		{name: "cleanup pending outside the selector", setup: func(l *lifecycle) {
			l.nodes["a"].Labels = map[string]string{testDriverLabel: ""}
		}, want: true},
		{name: "deleting", setup: func(l *lifecycle) {
			l.nodes["a"].Labels[testDriverLabel] = ""
			l.delete()
		}, want: true},
		{name: "worker pod", setup: func(l *lifecycle) { l.addWorker("a", utils.UnloadVFIOAction, v1.PodRunning) }, want: true},
		{name: "worker pod of a replaced config", setup: func(l *lifecycle) {
			l.addWorker("a", utils.UnloadVFIOAction, v1.PodRunning)
			l.config.UID = "replacement"
		}},
		{name: "module still loaded", setup: func(l *lifecycle) { l.setKMM("a", "", "gim") }, want: true},
		{name: "module of a user-managed KMM", setup: func(l *lifecycle) {
			l.setKMM("a", "", "gim")
			l.helper.kmmWatchEnabled = false
		}},
		{name: "legacy binding in use", setup: func(l *lifecycle) { l.nodes["a"].Labels[testReadyLabel] = "" }, want: true},
		{name: "legacy binding of a disabled config", setup: func(l *lifecycle) {
			l.nodes["a"].Labels[testReadyLabel] = ""
			l.config.Spec.Driver.Enable = ptr.To(false)
		}},
		{name: "ready label only", setup: func(l *lifecycle) {
			l.nodes["a"].Labels[testReadyLabel] = ""
			l.nodes["a"].Annotations[testBootIDKey] = "boot-1"
		}, want: true},
		{name: "disabled config cleaning up another node", setup: func(l *lifecycle) {
			l.config.Spec.Driver.Enable = ptr.To(false)
			l.config.Status.NodeModuleStatus = map[string]amdv1alpha1.ModuleStatus{"a": {}}
			l.helper.conditionUpdater.SetReadyCondition(l.config, metav1.ConditionFalse, conditions.VFIOCleanupPending, "")
		}, want: true},
		{name: "abandoned legacy binding", setup: func(l *lifecycle) {
			l.nodes["a"].Labels = map[string]string{testReadyLabel: "", testDriverLabel: ""}
		}},
		{name: "ready config with its driver disabled", setup: func(l *lifecycle) {
			l.config.Spec.Driver.Enable = ptr.To(false)
			l.config.Status.NodeModuleStatus = map[string]amdv1alpha1.ModuleStatus{"a": {}}
			l.helper.conditionUpdater.SetReadyCondition(l.config, metav1.ConditionTrue, conditions.ReadyStatus, "")
		}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a"))
			tt.setup(l)
			if err := l.helper.buildNodeAssignments(ctx, &amdv1alpha1.DeviceConfigList{Items: []amdv1alpha1.DeviceConfig{*l.config}}); err != nil {
				t.Fatal(err)
			}
			err := l.helper.validateNodeAssignments("test/other", &v1.NodeList{Items: []v1.Node{*l.nodes["a"]}})
			if (err != nil) != tt.want {
				t.Fatalf("claimed = %v, want %v", err != nil, tt.want)
			}
		})
	}

	const otherDriverLabel = "gpu.operator.amd.com/test.other.driver"
	ready := func(l *lifecycle, config *amdv1alpha1.DeviceConfig) {
		l.helper.conditionUpdater.SetReadyCondition(config, metav1.ConditionTrue, conditions.ReadyStatus, "")
	}
	for _, tt := range []struct {
		name  string
		setup func(l *lifecycle, node *v1.Node, other *amdv1alpha1.DeviceConfig)
		want  string
	}{
		{name: "selecting config over stale labels", want: "test/other", setup: func(l *lifecycle, node *v1.Node, _ *amdv1alpha1.DeviceConfig) {
			delete(node.Labels, "selected")
			node.Labels[otherDriverLabel] = ""
		}},
		{name: "pending cleanup over a config that only KMM acted for", want: "test/dc", setup: func(l *lifecycle, node *v1.Node, _ *amdv1alpha1.DeviceConfig) {
			delete(node.Labels, "selected")
			delete(node.Labels, testReadyLabel)
			l.nmcs["a"] = &kmmv1beta1.NodeModulesConfig{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: kmmv1beta1.NodeModulesConfigSpec{
				Modules: []kmmv1beta1.NodeModuleSpec{{ModuleItem: kmmv1beta1.ModuleItem{Namespace: "test", Name: "other"}}},
			}}
		}},
		{name: "ready config over an abandoned legacy binding", want: "test/other", setup: func(l *lifecycle, node *v1.Node, other *amdv1alpha1.DeviceConfig) {
			delete(node.Annotations, testBootIDKey)
			node.Labels[otherDriverLabel] = ""
			node.Labels["gpu.operator.amd.com/test.other.vfio.ready"] = ""
			ready(l, other)
		}},
		{name: "ready legacy owner over the stale driver label of a former one", want: "test/other", setup: func(l *lifecycle, node *v1.Node, other *amdv1alpha1.DeviceConfig) {
			delete(node.Labels, testReadyLabel)
			delete(node.Annotations, testBootIDKey)
			node.Labels[otherDriverLabel] = ""
			node.Labels["gpu.operator.amd.com/test.other.vfio.ready"] = ""
			ready(l, other)
		}},
		{name: "ready config over another with the same evidence", want: "test/other", setup: func(l *lifecycle, node *v1.Node, other *amdv1alpha1.DeviceConfig) {
			node.Labels[otherDriverLabel] = ""
			ready(l, other)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for range 20 { // ownership must not depend on map order
				node := boundNode("a")
				node.Labels["other"] = "true"
				l := newLifecycle(t, utils.DriverTypePFPassthrough, node)
				other := l.config.DeepCopy()
				other.Name, other.UID, other.Spec.Selector = "other", "other-uid", map[string]string{"other": "true"}
				tt.setup(l, node, other)
				if err := l.helper.buildNodeAssignments(ctx, &amdv1alpha1.DeviceConfigList{Items: []amdv1alpha1.DeviceConfig{*l.config, *other}}); err != nil {
					t.Fatal(err)
				}
				if got := l.helper.nodeAssignments["a"]; got != tt.want {
					t.Fatalf("node assigned to %q, want %q", got, tt.want)
				}
			}
		})
	}
}

func TestNodeAssignmentsKept(t *testing.T) {
	for name, change := range map[string]func(*lifecycle){
		"newly claimed": func(*lifecycle) {},
		"disabled":      func(l *lifecycle) { l.config.Spec.Driver.Enable = ptr.To(false) },
		"deleting":      func(l *lifecycle) { l.delete() },
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a"))
			l.helper.nodeAssignments["a"] = "test/dc"
			change(l)
			selected := l.selected()
			if l.config.DeletionTimestamp != nil {
				selected = nil
			}
			if _, err := l.helper.cleanupNodes(context.Background(), l.config, selected); err != nil {
				t.Fatal(err)
			}
			if l.helper.nodeAssignments["a"] != "test/dc" {
				t.Fatal("node was released")
			}
		})
	}
}

// cleanup must not wait for a valid spec, and only a valid DeviceConfig may claim nodes.
func TestReconcileNodeWorkOrder(t *testing.T) {
	for _, tt := range []struct {
		name          string
		conflict      error
		invalid       []string
		wantErr       bool
		wantRequeue   bool
		expectCleanup bool
		expectClaim   bool
	}{
		{name: "valid", wantRequeue: true, expectCleanup: true, expectClaim: true},
		{name: "invalid spec", invalid: []string{"bad"}, wantErr: true, expectCleanup: true},
		{name: "node conflict", conflict: errors.New("taken"), wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newLifecycle(t, utils.DriverTypePFPassthrough) // no nodes, so reconciling stops after node work
			helper := NewMockdeviceConfigReconcilerHelperAPI(gomock.NewController(t))
			helper.EXPECT().getRequestedDeviceConfig(gomock.Any(), gomock.Any()).Return(l.config, nil)
			helper.EXPECT().setCondition(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
			calls := []any{helper.EXPECT().validateNodeAssignments("test/dc", gomock.Any()).Return(tt.conflict)}
			if tt.expectCleanup {
				calls = append(calls,
					helper.EXPECT().cleanupNodes(gomock.Any(), l.config, gomock.Any()).Return("pending", nil),
					helper.EXPECT().validateDeviceConfig(gomock.Any(), l.config).Return(tt.invalid))
			}
			if tt.expectClaim {
				calls = append(calls, helper.EXPECT().updateNodeAssignments("test/dc", gomock.Any(), false))
			}
			gomock.InOrder(calls...)
			reconciler := &DeviceConfigReconciler{Client: l.lifecycleClient, helper: helper}
			reconciler.once.Do(func() {})
			result, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "test", Name: "dc"}})
			if (err != nil) != tt.wantErr || (result.RequeueAfter > 0) != tt.wantRequeue {
				t.Fatalf("result %+v, err %v", result, err)
			}
		})
	}
}

func TestNodeAssignmentsRelease(t *testing.T) {
	l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"), boundNode("b"))
	l.helper.nodeAssignments = map[string]string{"a": "test/dc", "b": "test/dc", "gone": "test/dc", "c": "test/other"}
	delete(l.nodes["a"].Labels, "selected")
	l.run()
	if l.helper.nodeAssignments["a"] != "test/dc" {
		t.Fatal("node released before its cleanup finished")
	}
	l.settle()
	want := map[string]string{"b": "test/dc", "c": "test/other"}
	if fmt.Sprint(l.helper.nodeAssignments) != fmt.Sprint(want) {
		t.Fatalf("assignments %v, want %v", l.helper.nodeAssignments, want)
	}
}

func TestNodeWorkStatusNamesNode(t *testing.T) {
	ready := func(l *lifecycle) metav1.Condition {
		return *l.helper.conditionUpdater.GetReadyCondition(l.configs["dc"])
	}
	// failUnload leaves node a with a failed unload worker, the state a busy IOMMU group causes
	failUnload := func(l *lifecycle) {
		t.Helper()
		for range 3 {
			if _, err := l.helper.cleanupNodes(context.Background(), l.config, l.selected()); err != nil {
				t.Fatal(err)
			}
		}
		l.wantCreated(utils.UnloadVFIOAction)
		l.pods["worker-dc-a"].Status.Phase = v1.PodFailed
	}
	wantMessage := func(t *testing.T, cond metav1.Condition, reason string, parts ...string) {
		t.Helper()
		if cond.Reason != reason {
			t.Fatalf("reason %q, want %q (message %q)", cond.Reason, reason, cond.Message)
		}
		for _, part := range parts {
			if !strings.Contains(cond.Message, part) {
				t.Fatalf("message %q does not contain %q", cond.Message, part)
			}
		}
	}

	t.Run("dropped node with a failed worker", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"), boundNode("b"))
		delete(l.nodes["a"].Labels, "selected")
		failUnload(l)
		cleanup, err := l.helper.cleanupNodes(context.Background(), l.config, l.selected())
		if err != nil {
			t.Fatal(err)
		}
		if err := l.helper.buildDeviceConfigStatus(context.Background(), l.config, &v1.NodeList{}, cleanup); err != nil {
			t.Fatal(err)
		}
		wantMessage(t, *l.helper.conditionUpdater.GetReadyCondition(l.config), conditions.VFIOCleanupPending, "node a", "test/worker-dc-a failed")
	})
	t.Run("no selected nodes", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"))
		delete(l.nodes["a"].Labels, "selected")
		failUnload(l)
		if _, err := l.reconcile(); err != nil {
			t.Fatal(err)
		}
		wantMessage(t, ready(l), conditions.VFIOCleanupPending, "node a", "test/worker-dc-a failed")
	})
	t.Run("deleting", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"))
		l.delete()
		failUnload(l)
		if res, err := l.reconcile(); err != nil || res.RequeueAfter == 0 {
			t.Fatalf("result %+v, err %v", res, err)
		}
		wantMessage(t, ready(l), conditions.VFIOCleanupPending, "node a", "test/worker-dc-a failed")
		if msg := ready(l).Message; strings.HasPrefix(msg, errCleanupPending.Error()) {
			t.Fatalf("message %q repeats the error", msg)
		}
	})
	t.Run("deleting while KMM still tracks a deleted node", func(t *testing.T) {
		l := newLifecycle(t, utils.DriverTypeVFPassthrough)
		l.setKMM("gone", "gim", "gim")
		l.delete()
		if _, err := l.reconcile(); err != nil {
			t.Fatal(err)
		}
		if l.configs["dc"] == nil {
			t.Fatal("finalized while KMM still tracks the module")
		}
		wantMessage(t, ready(l), conditions.VFIOCleanupPending, "KMM has not unloaded the driver on node gone")
		delete(l.nmcs, "gone")
		if _, err := l.reconcile(); err != nil {
			t.Fatal(err)
		}
		if l.configs["dc"] != nil {
			t.Fatal("DeviceConfig was not finalized")
		}
	})
	t.Run("failed load worker", func(t *testing.T) {
		for name, tt := range map[string]struct {
			nodeBoot, podBoot string
			want              bool
		}{
			"current boot":        {nodeBoot: "boot-1", podBoot: "boot-1", want: true},
			"earlier boot":        {nodeBoot: "boot-2", podBoot: "boot-1"},
			"node boot not known": {nodeBoot: "", podBoot: "boot-1", want: true},
		} {
			t.Run(name, func(t *testing.T) {
				l := newLifecycle(t, utils.DriverTypePFPassthrough, testNode("a", testDriverLabel))
				l.nodes["a"].Status.NodeInfo.BootID = tt.nodeBoot
				l.addWorker("a", utils.LoadVFIOAction, v1.PodFailed).Annotations[workermgr.VFIOBootIDAnnotation] = tt.podBoot
				l.addWorker("b", utils.UnloadVFIOAction, v1.PodFailed) // not selected, so not a load failure
				message, err := l.helper.getFailedWorker(context.Background(), l.config, l.selected())
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(message, "test/worker-dc-a failed on node a"); got != tt.want {
					t.Fatalf("message %q, want reported %v", message, tt.want)
				}
			})
		}
	})
}

func TestVFIOCleanupResumesAfterRestart(t *testing.T) {
	l := newLifecycle(t, utils.DriverTypePFPassthrough, boundNode("a"))
	delete(l.nodes["a"].Labels, "selected")
	l.run()
	l.run()
	l.wantCreated(utils.UnloadVFIOAction)

	// a restarted operator starts with no memory, only the cluster state
	restarted := *l.helper
	restarted.nodeAssignments = map[string]string{}
	restarted.conditionUpdater = conditions.NewDeviceConfigConditionMgr()
	l.helper = &restarted
	configs, err := l.helper.listDeviceConfigs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := l.helper.buildNodeAssignments(context.Background(), configs); err != nil {
		t.Fatal(err)
	}
	if got := l.helper.nodeAssignments["a"]; got != "test/dc" {
		t.Fatalf("node a assigned to %q after restart", got)
	}
	l.settle()
	l.wantCreated(utils.UnloadVFIOAction) // the existing worker is reused
	l.wantLabels("a", map[string]bool{testReadyLabel: false, testDriverLabel: false})
	if _, ok := l.helper.nodeAssignments["a"]; ok {
		t.Fatal("node a still assigned after cleanup")
	}
}
