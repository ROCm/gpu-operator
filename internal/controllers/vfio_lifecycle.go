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
	"maps"
	"reflect"
	"time"

	kmmv1beta1 "github.com/rh-ecosystem-edge/kernel-module-management/api/v1beta1"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	"github.com/ROCm/gpu-operator/internal/controllers/workermgr"
)

const (
	// nodeWorkRequeueAfter retries pending node work, because not every change it waits for produces an event
	nodeWorkRequeueAfter = 30 * time.Second

	kmmModuleNameLabel      = "kmm.node.kubernetes.io/module.name"
	kmmWorkerComponentLabel = "app.kubernetes.io/component"
	kmmWorkerComponent      = "worker"
)

// errCleanupPending reports that a DeviceConfig cannot be finalized yet.
var errCleanupPending = errors.New("waiting for node cleanup")

// nodeStates is what the cluster currently shows for one DeviceConfig.
type nodeStates struct {
	nodes   []v1.Node
	workers map[string]*v1.Pod // VFIO worker pods of this DeviceConfig by node
	kmm     map[string]*kmmNodeState
}

// kmmNodeState is the state of the DeviceConfig's KMM module on one node.
type kmmNodeState struct {
	loaded  bool // KMM reports that the desired module is loaded
	working bool // a KMM worker pod is loading or unloading the module
}

func vfioReadyLabel(devConfig *amdv1alpha1.DeviceConfig) string {
	return fmt.Sprintf(utils.VFIOMountReadyLabelTemplate, devConfig.Namespace, devConfig.Name)
}

// vfioBootIDAnnotation is keyed like the ready label, so that one DeviceConfig never acts on the boot ID of another.
func vfioBootIDAnnotation(devConfig *amdv1alpha1.DeviceConfig) string {
	return fmt.Sprintf(utils.VFIOBootIDAnnotationTemplate, devConfig.Namespace, devConfig.Name)
}

func (dcrh *deviceConfigReconcilerHelper) getNodeStates(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) (*nodeStates, error) {
	nodes := &v1.NodeList{}
	if err := dcrh.client.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("failed to list nodes: %w", err)
	}
	states := &nodeStates{nodes: nodes.Items, workers: map[string]*v1.Pod{}}

	pods := &v1.PodList{}
	if err := dcrh.client.List(ctx, pods, client.InNamespace(devConfig.Namespace), client.HasLabels{utils.WorkerActionLabelKey}); err != nil {
		return nil, fmt.Errorf("failed to list VFIO workers: %w", err)
	}
	for i := range pods.Items {
		if pod := &pods.Items[i]; metav1.IsControlledBy(pod, devConfig) {
			states.workers[pod.Spec.NodeName] = pod
		}
	}

	var err error
	states.kmm, err = dcrh.getKMMNodeStates(ctx, devConfig)
	return states, err
}

// getKMMNodeStates returns an entry for every node where KMM still tracks the DeviceConfig's module.
func (dcrh *deviceConfigReconcilerHelper) getKMMNodeStates(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) (map[string]*kmmNodeState, error) {
	states := map[string]*kmmNodeState{}
	if !dcrh.kmmWatchEnabled {
		return states, nil
	}
	get := func(node string) *kmmNodeState {
		if states[node] == nil {
			states[node] = &kmmNodeState{}
		}
		return states[node]
	}

	nmcs := &kmmv1beta1.NodeModulesConfigList{}
	if err := dcrh.client.List(ctx, nmcs); err != nil && !meta.IsNoMatchError(err) {
		return nil, fmt.Errorf("failed to list NodeModulesConfigs: %w", err)
	}
	for _, nmc := range nmcs.Items {
		var desired, actual *kmmv1beta1.ModuleConfig
		for i, module := range nmc.Spec.Modules {
			if module.Namespace == devConfig.Namespace && module.Name == devConfig.Name {
				desired = &nmc.Spec.Modules[i].Config
			}
		}
		for i, module := range nmc.Status.Modules {
			if module.Namespace == devConfig.Namespace && module.Name == devConfig.Name {
				actual = &nmc.Status.Modules[i].Config
			}
		}
		inUse := false
		for _, suffix := range []string{"module-configured", "module-in-use"} {
			_, ok := nmc.Labels[fmt.Sprintf("beta.kmm.node.kubernetes.io/%s.%s.%s", devConfig.Namespace, devConfig.Name, suffix)]
			inUse = inUse || ok
		}
		if desired != nil || actual != nil || inUse {
			get(nmc.Name).loaded = desired != nil && actual != nil && reflect.DeepEqual(desired, actual)
		}
	}

	// KMM can drop its in-use label while a loader is still running, so look at its pods too
	pods := &v1.PodList{}
	if err := dcrh.client.List(ctx, pods, client.InNamespace(devConfig.Namespace), client.MatchingLabels{
		kmmModuleNameLabel:      devConfig.Name,
		kmmWorkerComponentLabel: kmmWorkerComponent,
	}); err != nil {
		return nil, fmt.Errorf("failed to list KMM workers: %w", err)
	}
	for _, pod := range pods.Items {
		// a pod that never started has not touched the module, and KMM may leave it behind
		if pod.Status.Phase != v1.PodPending || states[pod.Spec.NodeName] != nil {
			get(pod.Spec.NodeName).working = true
		}
	}
	return states, nil
}

// patchNode applies a change based on the observed node. Reading the node again after a conflict is left to the next reconcile.
func (dcrh *deviceConfigReconcilerHelper) patchNode(ctx context.Context, node *v1.Node, mutate func(*v1.Node)) error {
	before := node.DeepCopy()
	if node.Labels == nil {
		node.Labels = map[string]string{}
	}
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	mutate(node)
	err := dcrh.client.Patch(ctx, node, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if k8serrors.IsConflict(err) || k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to update VFIO state on node %s: %w", node.Name, err)
	}
	return nil
}

func (dcrh *deviceConfigReconcilerHelper) deleteWorkerPod(ctx context.Context, pod *v1.Pod) error {
	if pod.DeletionTimestamp != nil {
		return nil
	}
	err := dcrh.client.Delete(ctx, pod, &client.DeleteOptions{
		GracePeriodSeconds: &workermgr.WorkerPodGracePeriod,
		Preconditions:      &metav1.Preconditions{UID: &pod.UID},
	})
	if err != nil && !k8serrors.IsNotFound(err) && !k8serrors.IsConflict(err) {
		return fmt.Errorf("failed to delete worker pod %s: %w", pod.Name, err)
	}
	return nil
}

// retryWorkerPod replaces a failed worker, but not at once: the kubelet may keep rejecting it.
func (dcrh *deviceConfigReconcilerHelper) retryWorkerPod(ctx context.Context, pod *v1.Pod) error {
	if time.Since(pod.CreationTimestamp.Time) < nodeWorkRequeueAfter {
		return nil
	}
	return dcrh.deleteWorkerPod(ctx, pod)
}

// loadVFIO binds devices on the selected nodes of an enabled passthrough DeviceConfig.
// It reports whether work is still pending on any of them.
func (dcrh *deviceConfigReconcilerHelper) loadVFIO(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, selected *v1.NodeList) (bool, error) {
	if !isVFIOConfig(devConfig) || !isDriverEnabled(devConfig) {
		return false, nil
	}
	states, err := dcrh.getNodeStates(ctx, devConfig)
	if err != nil {
		return false, err
	}
	wanted := nodeNames(selected)
	pending := false
	var errs []error
	for i := range states.nodes {
		node := &states.nodes[i]
		if !wanted[node.Name] {
			continue
		}
		nodePending, err := dcrh.loadVFIOOnNode(ctx, devConfig, node, states)
		pending = pending || nodePending
		errs = append(errs, err)
	}
	return pending, errors.Join(errs...)
}

func (dcrh *deviceConfigReconcilerHelper) loadVFIOOnNode(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, node *v1.Node, states *nodeStates) (bool, error) {
	readyLabel, bootAnnotation := vfioReadyLabel(devConfig), vfioBootIDAnnotation(devConfig)
	bootID := node.Status.NodeInfo.BootID
	if bootID == "" {
		return true, nil
	}
	boundBootID := node.Annotations[bootAnnotation]
	_, ready := node.Labels[readyLabel]
	bound := ready && boundBootID == bootID

	// a reboot undoes the binding
	// older releases recorded no boot ID: keep their label and confirm it with a load worker, which skips bound devices
	if ready && boundBootID != "" && !bound {
		return true, dcrh.patchNode(ctx, node, func(n *v1.Node) {
			delete(n.Labels, readyLabel)
			delete(n.Annotations, bootAnnotation)
		})
	}

	if pod := states.workers[node.Name]; pod != nil {
		// the node is updated before its worker is deleted, so a stale cache cannot start the same work again
		if pod.Labels[utils.WorkerActionLabelKey] == utils.LoadVFIOAction &&
			pod.Annotations[workermgr.VFIOBootIDAnnotation] == bootID && !bound {
			switch pod.Status.Phase {
			case v1.PodSucceeded:
				return true, dcrh.patchNode(ctx, node, func(n *v1.Node) {
					n.Labels[readyLabel] = ""
					n.Annotations[bootAnnotation] = bootID
				})
			case v1.PodFailed, v1.PodUnknown:
				return true, dcrh.retryWorkerPod(ctx, pod)
			default:
				return true, nil
			}
		}
		return true, dcrh.deleteWorkerPod(ctx, pod)
	}
	if bound {
		return false, nil
	}

	if dcrh.shouldUseKMMOperatorLevel(devConfig) {
		// KMM keeps its ready label until an unload has finished, so the label alone is not enough
		_, kmmReady := node.Labels[fmt.Sprintf(utils.KMMModuleReadyLabelTemplate, devConfig.Namespace, devConfig.Name)]
		kmm := states.kmm[node.Name]
		if !kmmReady || kmm == nil || !kmm.loaded || kmm.working {
			return true, nil
		}
	}
	if err := dcrh.kmmPostProcessor.Work(ctx, devConfig, node); err != nil {
		return true, fmt.Errorf("failed to create VFIO worker on node %s: %w", node.Name, err)
	}
	return true, nil
}

func failedUnloadWorker(pod *v1.Pod) bool {
	return pod != nil && pod.Labels[utils.WorkerActionLabelKey] == utils.UnloadVFIOAction && vfioWorkerFailed(pod)
}

// cleanupMessage says where cleanup waits, naming a failed unload worker so users find its logs.
func cleanupMessage(node string, pod *v1.Pod) string {
	if failedUnloadWorker(pod) {
		return fmt.Sprintf("VFIO cleanup is waiting on node %s: worker pod %s/%s failed and is retried, see its logs", node, pod.Namespace, pod.Name)
	}
	return fmt.Sprintf("VFIO cleanup is pending on node %s, which this DeviceConfig no longer uses", node)
}

// cleanupNodes reverts what the DeviceConfig did on nodes it no longer wants: all of them when it is
// deleted or its driver is disabled, otherwise those outside its selector.
// It returns why cleanup is still pending, preferring a node with a failed worker, or "" when it is done.
func (dcrh *deviceConfigReconcilerHelper) cleanupNodes(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, selected *v1.NodeList) (string, error) {
	deleting := devConfig.GetDeletionTimestamp() != nil
	wanted := map[string]bool{}
	if !deleting && isDriverEnabled(devConfig) {
		wanted = nodeNames(selected)
		if len(wanted) == 0 {
			if err := dcrh.releaseModuleNodes(ctx, devConfig); err != nil {
				return "", err
			}
		}
	}
	states, err := dcrh.getNodeStates(ctx, devConfig)
	if err != nil {
		return "", err
	}
	message, failed := "", false
	var errs []error
	claimed := nodeNames(selected)
	for i := range states.nodes {
		node := &states.nodes[i]
		if hasNodeWork(devConfig, node, states) {
			claimed[node.Name] = true
		}
		if wanted[node.Name] {
			continue
		}
		// read the worker before cleanupNode retries it
		pod := states.workers[node.Name]
		nodePending, err := dcrh.cleanupNode(ctx, devConfig, node, states)
		if nodePending && (message == "" || !failed && failedUnloadWorker(pod)) {
			message, failed = cleanupMessage(node.Name, pod), failedUnloadWorker(pod)
		}
		errs = append(errs, err)
	}
	if !deleting {
		dcrh.releaseNodeAssignments(devConfig, claimed)
	}
	return message, errors.Join(errs...)
}

// releaseNodeAssignments gives up the nodes that a DeviceConfig neither selects nor has work on.
func (dcrh *deviceConfigReconcilerHelper) releaseNodeAssignments(devConfig *amdv1alpha1.DeviceConfig, claimed map[string]bool) {
	name := types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name}.String()
	for node, owner := range dcrh.nodeAssignments {
		if owner == name && !claimed[node] {
			delete(dcrh.nodeAssignments, node)
		}
	}
}

// hasNodeWork reports whether a DeviceConfig has work on a node that another one must not disturb.
func hasNodeWork(devConfig *amdv1alpha1.DeviceConfig, node *v1.Node, states *nodeStates) bool {
	if states.workers[node.Name] != nil || states.kmm[node.Name] != nil {
		return true
	}
	if isLegacyBinding(devConfig, node) {
		// its DeviceConfig will not touch it, unless it still wants the node
		return isDriverEnabled(devConfig) && labels.SelectorFromSet(devConfig.Spec.Selector).Matches(labels.Set(node.Labels))
	}
	return utils.HasNodeLabelKey(*node, utils.GetDriverTypeNodeLabel(devConfig)) || utils.HasNodeLabelKey(*node, vfioReadyLabel(devConfig))
}

// nodeWorkRank ranks the evidence that a DeviceConfig owns a node it has work on, strongest first.
func nodeWorkRank(devConfig *amdv1alpha1.DeviceConfig, node *v1.Node, states *nodeStates) int {
	driver := utils.HasNodeLabelKey(*node, utils.GetDriverTypeNodeLabel(devConfig))
	ready := utils.HasNodeLabelKey(*node, vfioReadyLabel(devConfig))
	switch {
	case driver && labels.SelectorFromSet(devConfig.Spec.Selector).Matches(labels.Set(node.Labels)):
		return 0
	case driver || ready || states.workers[node.Name] != nil:
		return 1
	default:
		// KMM follows the selector of a Module even while its DeviceConfig waits for the node
		return 2
	}
}

// cleanupNode keeps the driver label on the node until cleanup is done, so that it is resumed after an operator restart.
func (dcrh *deviceConfigReconcilerHelper) cleanupNode(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, node *v1.Node, states *nodeStates) (bool, error) {
	readyLabel, bootAnnotation, driverLabel := vfioReadyLabel(devConfig), vfioBootIDAnnotation(devConfig), utils.GetDriverTypeNodeLabel(devConfig)
	_, ready := node.Labels[readyLabel]
	_, driver := node.Labels[driverLabel]
	pod := states.workers[node.Name]

	if isLegacyBinding(devConfig, node) && pod == nil {
		return false, nil
	}
	loading := pod != nil && pod.Labels[utils.WorkerActionLabelKey] == utils.LoadVFIOAction
	if ready || loading && !driver {
		return true, dcrh.patchNode(ctx, node, func(n *v1.Node) {
			delete(n.Labels, readyLabel)
			delete(n.Annotations, bootAnnotation)
			n.Labels[driverLabel] = devConfig.Spec.Driver.DriverType
		})
	}
	if !driver {
		if pod != nil {
			return true, dcrh.deleteWorkerPod(ctx, pod)
		}
		return false, nil
	}
	if loading {
		return true, dcrh.deleteWorkerPod(ctx, pod)
	}
	if pod != nil && (pod.Status.Phase == v1.PodFailed || pod.Status.Phase == v1.PodUnknown) {
		return true, dcrh.retryWorkerPod(ctx, pod)
	}

	if dcrh.shouldUseKMMOperatorLevel(devConfig) {
		// KMM unloads the module, and with it the VFs
		if states.kmm[node.Name] != nil {
			return true, nil
		}
	} else if isVFIOConfig(devConfig) {
		used, err := dcrh.nodeUsedByOtherDeviceConfig(ctx, devConfig, node)
		if err != nil {
			return true, err
		}
		if !used {
			if pod == nil {
				if err := dcrh.kmmPostProcessor.Cleanup(ctx, devConfig, node); err != nil {
					return true, fmt.Errorf("failed to create VFIO cleanup worker on node %s: %w", node.Name, err)
				}
				return true, nil
			}
			if pod.Status.Phase != v1.PodSucceeded || pod.DeletionTimestamp != nil {
				return true, nil
			}
		}
	}
	return true, dcrh.patchNode(ctx, node, func(n *v1.Node) {
		delete(n.Labels, driverLabel)
	})
}

// isLegacyBinding reports a binding that an older release left on a node its DeviceConfig does not want.
// Those releases never cleaned it up, so its devices may be in use. It is only removed with the DeviceConfig.
func isLegacyBinding(devConfig *amdv1alpha1.DeviceConfig, node *v1.Node) bool {
	_, ready := node.Labels[vfioReadyLabel(devConfig)]
	return ready && node.Annotations[vfioBootIDAnnotation(devConfig)] == "" && devConfig.GetDeletionTimestamp() == nil
}

// nodeUsedByOtherDeviceConfig reports whether unbinding devices would take them from another DeviceConfig.
// Selecting the node is not enough: a DeviceConfig also selects a node while it waits to take it over.
func (dcrh *deviceConfigReconcilerHelper) nodeUsedByOtherDeviceConfig(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, node *v1.Node) (bool, error) {
	configs, err := dcrh.listDeviceConfigs(ctx)
	if err != nil {
		return false, err
	}
	for i := range configs.Items {
		other := &configs.Items[i]
		if other.Namespace == devConfig.Namespace && other.Name == devConfig.Name ||
			other.GetDeletionTimestamp() != nil ||
			!labels.SelectorFromSet(other.Spec.Selector).Matches(labels.Set(node.Labels)) {
			continue
		}
		// with the driver disabled users bind passthrough devices themselves and there is no driver label
		if utils.HasNodeLabelKey(*node, utils.GetDriverTypeNodeLabel(other)) || isVFIOConfig(other) && !isDriverEnabled(other) {
			return true, nil
		}
	}
	return false, nil
}

// releaseModuleNodes makes KMM unload a module whose DeviceConfig selects no nodes any more.
// The regular module update cannot do this because it needs nodes to build kernel mappings.
func (dcrh *deviceConfigReconcilerHelper) releaseModuleNodes(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	if !dcrh.shouldUseKMMOperatorLevel(devConfig) || len(devConfig.Spec.Selector) == 0 {
		return nil
	}
	module, err := dcrh.getDeviceConfigOwnedKMMModule(ctx, devConfig)
	if err != nil || module == nil {
		return err
	}
	if !metav1.IsControlledBy(module, devConfig) || maps.Equal(module.Spec.Selector, devConfig.Spec.Selector) {
		return nil
	}
	before := module.DeepCopy()
	module.Spec.Selector = maps.Clone(devConfig.Spec.Selector)
	if err := dcrh.client.Patch(ctx, module, client.MergeFrom(before)); err != nil {
		return fmt.Errorf("failed to update KMM Module selector: %w", err)
	}
	return nil
}

func nodeNames(nodes *v1.NodeList) map[string]bool {
	names := map[string]bool{}
	if nodes != nil {
		for _, node := range nodes.Items {
			names[node.Name] = true
		}
	}
	return names
}
