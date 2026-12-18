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
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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
