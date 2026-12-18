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
	"fmt"

	v1 "k8s.io/api/core/v1"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	"github.com/ROCm/gpu-operator/internal/conditions"
)

func isVFIOConfig(devConfig *amdv1alpha1.DeviceConfig) bool {
	return devConfig.Spec.Driver.DriverType == utils.DriverTypeVFPassthrough ||
		devConfig.Spec.Driver.DriverType == utils.DriverTypePFPassthrough
}

func isDriverEnabled(devConfig *amdv1alpha1.DeviceConfig) bool {
	return devConfig.Spec.Driver.Enable != nil && *devConfig.Spec.Driver.Enable
}

// deviceConfigReadiness reports whether every selected node has finished passthrough setup.
func deviceConfigReadiness(devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, useKMM bool) (bool, string, string) {
	if !isVFIOConfig(devConfig) || !isDriverEnabled(devConfig) {
		return true, conditions.ReadyStatus, ""
	}
	kmmLabel := fmt.Sprintf(utils.KMMModuleReadyLabelTemplate, devConfig.Namespace, devConfig.Name)
	vfioLabel := fmt.Sprintf(utils.VFIOMountReadyLabelTemplate, devConfig.Namespace, devConfig.Name)
	for _, node := range nodes.Items {
		if useKMM && !utils.HasNodeLabelKey(node, kmmLabel) {
			return false, conditions.KMMModulePending, fmt.Sprintf("KMM module is not ready on node %s", node.Name)
		}
		if !utils.HasNodeLabelKey(node, vfioLabel) {
			return false, conditions.VFIOBindingPending, fmt.Sprintf("VFIO binding is not ready on node %s", node.Name)
		}
	}
	return true, conditions.ReadyStatus, ""
}

// vfioWorkerFailed reports whether a worker pod has failed, including one that is being retried in place.
func vfioWorkerFailed(pod *v1.Pod) bool {
	switch pod.Status.Phase {
	case v1.PodFailed, v1.PodUnknown:
		return true
	case v1.PodSucceeded:
		// a retried success keeps its failed last state
		return false
	}
	for _, statuses := range [][]v1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, status := range statuses {
			for _, state := range []v1.ContainerState{status.State, status.LastTerminationState} {
				if state.Terminated != nil && state.Terminated.ExitCode != 0 {
					return true
				}
			}
		}
	}
	return false
}
