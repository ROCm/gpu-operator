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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	"github.com/ROCm/gpu-operator/internal/conditions"
)

func TestDeviceConfigReadiness(t *testing.T) {
	const (
		kmmLabel  = "kmm.node.kubernetes.io/ns.dc.ready"
		vfioLabel = "gpu.operator.amd.com/ns.dc.vfio.ready"
	)
	node := func(name string, keys ...string) v1.Node {
		n := v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
		for _, key := range keys {
			n.Labels[key] = ""
		}
		return n
	}
	both := node("node-a", kmmLabel, vfioLabel)
	for _, tt := range []struct {
		name       string
		driverType string
		disabled   bool
		noKMM      bool
		nodes      []v1.Node
		wantReason string
	}{
		{name: "container does not wait", driverType: utils.DriverTypeContainer, nodes: []v1.Node{node("node-a")}, wantReason: conditions.ReadyStatus},
		{name: "disabled does not wait", driverType: utils.DriverTypePFPassthrough, disabled: true, nodes: []v1.Node{node("node-a")}, wantReason: conditions.ReadyStatus},
		{name: "vf waits for KMM", driverType: utils.DriverTypeVFPassthrough, nodes: []v1.Node{both, node("node-b", vfioLabel)}, wantReason: conditions.KMMModulePending},
		{name: "vf waits for VFIO", driverType: utils.DriverTypeVFPassthrough, nodes: []v1.Node{both, node("node-b", kmmLabel)}, wantReason: conditions.VFIOBindingPending},
		{name: "vf ready", driverType: utils.DriverTypeVFPassthrough, nodes: []v1.Node{both}, wantReason: conditions.ReadyStatus},
		{name: "vf without KMM", driverType: utils.DriverTypeVFPassthrough, noKMM: true, nodes: []v1.Node{node("node-a", vfioLabel)}, wantReason: conditions.ReadyStatus},
		{name: "pf waits for VFIO", driverType: utils.DriverTypePFPassthrough, noKMM: true, nodes: []v1.Node{node("node-a")}, wantReason: conditions.VFIOBindingPending},
		{name: "pf ready", driverType: utils.DriverTypePFPassthrough, noKMM: true, nodes: []v1.Node{node("node-a", vfioLabel)}, wantReason: conditions.ReadyStatus},
	} {
		t.Run(tt.name, func(t *testing.T) {
			enabled := !tt.disabled
			devConfig := &amdv1alpha1.DeviceConfig{ObjectMeta: metav1.ObjectMeta{Name: "dc", Namespace: "ns"}}
			devConfig.Spec.Driver.DriverType = tt.driverType
			devConfig.Spec.Driver.Enable = &enabled
			ready, reason, _ := deviceConfigReadiness(devConfig, &v1.NodeList{Items: tt.nodes}, !tt.noKMM)
			if reason != tt.wantReason || ready != (tt.wantReason == conditions.ReadyStatus) {
				t.Fatalf("got ready=%v reason=%q, want %q", ready, reason, tt.wantReason)
			}
		})
	}
}

func TestDevicePluginReadiness(t *testing.T) {
	const onDeleteMessage = "device plugin is available on selected nodes; OnDelete Ready does not verify the desired image"
	nodes := func(resources ...string) *v1.NodeList {
		list := &v1.NodeList{}
		for i, name := range []string{"node-a", "node-b"} {
			node := v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
			if i < len(resources) && resources[i] != "" {
				node.Status.Allocatable = v1.ResourceList{v1.ResourceName(resources[i]): resource.MustParse("1")}
			}
			list.Items = append(list.Items, node)
		}
		return list
	}
	available := func(mutate func(*appsv1.DaemonSet)) *appsv1.DaemonSet {
		ds := &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Generation: 1},
			Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1, NumberAvailable: 2, UpdatedNumberScheduled: 2},
		}
		if mutate != nil {
			mutate(ds)
		}
		return ds
	}
	for _, tt := range []struct {
		name        string
		driverType  string
		disabled    bool
		single      bool
		nodes       *v1.NodeList
		plugin      *appsv1.DaemonSet
		wantReady   bool
		wantMessage string
	}{
		{name: "pf is not gated", driverType: utils.DriverTypePFPassthrough, nodes: nodes(), wantReady: true},
		{name: "disabled driver is not gated", driverType: utils.DriverTypeVFPassthrough, disabled: true, nodes: nodes(), wantReady: true},
		{name: "missing daemonset", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu", "amd.com/gpu")},
		{name: "no AMD resource", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu"), plugin: available(nil),
			wantMessage: "device plugin has not advertised an AMD resource on node node-b; check the device-plugin image and logs"},
		{name: "ready", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu", "amd.com/gpu"), plugin: available(nil), wantReady: true},
		{name: "partition resources", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/cpx_nps4", "amd.com/cpx_nps4"), plugin: available(nil), wantReady: true},
		{name: "single strategy needs amd.com/gpu", driverType: utils.DriverTypeVFPassthrough, single: true, nodes: nodes("amd.com/cpx_nps4", "amd.com/gpu"), plugin: available(nil),
			wantMessage: "device plugin has not advertised an AMD resource on node node-a; check the device-plugin image and logs"},
		{name: "generation not observed", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu", "amd.com/gpu"),
			plugin: available(func(ds *appsv1.DaemonSet) { ds.Generation = 2 })},
		{name: "rolling update", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu", "amd.com/gpu"),
			plugin: available(func(ds *appsv1.DaemonSet) { ds.Status.UpdatedNumberScheduled = 1 })},
		{name: "terminating", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu", "amd.com/gpu"),
			plugin: available(func(ds *appsv1.DaemonSet) { ds.DeletionTimestamp = ptr.To(metav1.Now()) })},
		{name: "OnDelete ready without updated pods", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu", "amd.com/gpu"),
			plugin: available(func(ds *appsv1.DaemonSet) {
				ds.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType
				ds.Status.UpdatedNumberScheduled = 0
			}), wantReady: true, wantMessage: onDeleteMessage},
		{name: "OnDelete waits for resources", driverType: utils.DriverTypeVFPassthrough, nodes: nodes("amd.com/gpu"),
			plugin: available(func(ds *appsv1.DaemonSet) { ds.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType })},
	} {
		t.Run(tt.name, func(t *testing.T) {
			devConfig := &amdv1alpha1.DeviceConfig{ObjectMeta: metav1.ObjectMeta{Name: "dc", Namespace: "ns"}}
			devConfig.Spec.Driver.DriverType = tt.driverType
			devConfig.Spec.Driver.Enable = ptr.To(!tt.disabled)
			devConfig.Spec.DevicePlugin.EnableDevicePlugin = ptr.To(true)
			if tt.single {
				devConfig.Spec.DevicePlugin.DevicePluginArguments = map[string]string{utils.ResourceNamingStrategyFlag: utils.SingleStrategy}
			}
			ready, reason, message := devicePluginReadiness(devConfig, tt.nodes, tt.plugin)
			wantReason := conditions.ReadyStatus
			if !tt.wantReady {
				wantReason = conditions.DevicePluginPending
			}
			if ready != tt.wantReady || reason != wantReason || tt.wantMessage != "" && message != tt.wantMessage {
				t.Fatalf("got ready=%v reason=%q message=%q", ready, reason, message)
			}
		})
	}
}

func TestDriverBlacklistIgnoredOnOpenShift(t *testing.T) {
	for _, tt := range []struct {
		openShift, blacklist, want bool
	}{{true, true, true}, {true, false, false}, {false, true, false}} {
		l := newLifecycle(t, utils.DriverTypeContainer)
		l.helper.isOpenShift = tt.openShift
		l.config.Spec.Driver.Blacklist = ptr.To(tt.blacklist)
		meta.SetStatusCondition(&l.config.Status.Conditions, metav1.Condition{Type: "DriverBlacklistIgnored", Status: metav1.ConditionTrue, Reason: "Stale"})
		if err := l.helper.buildDeviceConfigStatus(context.Background(), l.config, &v1.NodeList{}, ""); err != nil {
			t.Fatal(err)
		}
		if got := meta.IsStatusConditionTrue(l.config.Status.Conditions, "DriverBlacklistIgnored"); got != tt.want {
			t.Fatalf("openShift=%v blacklist=%v: condition %v, want %v", tt.openShift, tt.blacklist, got, tt.want)
		}
	}
}

func TestVFIOWorkerFailed(t *testing.T) {
	exit := func(code int32) v1.ContainerState {
		return v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: code}}
	}
	for _, tt := range []struct {
		name   string
		status v1.PodStatus
		want   bool
	}{
		{name: "pending", status: v1.PodStatus{Phase: v1.PodPending}},
		{name: "failed", status: v1.PodStatus{Phase: v1.PodFailed}, want: true},
		{name: "crash loop", status: v1.PodStatus{Phase: v1.PodRunning, ContainerStatuses: []v1.ContainerStatus{{LastTerminationState: exit(1)}}}, want: true},
		{name: "detector timeout", status: v1.PodStatus{Phase: v1.PodPending, InitContainerStatuses: []v1.ContainerStatus{{State: exit(124)}}}, want: true},
		{name: "detector done", status: v1.PodStatus{Phase: v1.PodPending, InitContainerStatuses: []v1.ContainerStatus{{State: exit(0)}}}},
		{name: "retried success", status: v1.PodStatus{Phase: v1.PodSucceeded, ContainerStatuses: []v1.ContainerStatus{{State: exit(0), LastTerminationState: exit(1)}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := vfioWorkerFailed(&v1.Pod{Status: tt.status}); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}
