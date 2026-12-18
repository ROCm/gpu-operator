/*
Copyright 2024.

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

/*
Copyright (c) Advanced Micro Devices, Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the \"License\");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an \"AS IS\" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package watchers

import (
	"context"
	"reflect"
	"strings"

	kmmv1beta1 "github.com/rh-ecosystem-edge/kernel-module-management/api/v1beta1"
	v1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	workqueue "k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	"github.com/ROCm/gpu-operator/internal/kmmmodule"
)

type NodePredicate struct {
	predicate.Funcs
}

// nodeResourcesChanged reports a change in the AMD resources the device plugin advertises.
func nodeResourcesChanged(oldNode, newNode *v1.Node) bool {
	return !apiequality.Semantic.DeepEqual(amdResources(oldNode.Status.Allocatable), amdResources(newNode.Status.Allocatable)) ||
		!apiequality.Semantic.DeepEqual(amdResources(oldNode.Status.Capacity), amdResources(newNode.Status.Capacity))
}

// amdResources keeps the amd.com/ entries, so other resources changing does not reconcile every DeviceConfig.
func amdResources(resources v1.ResourceList) v1.ResourceList {
	amd := v1.ResourceList{}
	for name, quantity := range resources {
		if strings.HasPrefix(string(name), "amd.com/") {
			amd[name] = quantity
		}
	}
	return amd
}

func (NodePredicate) Create(e event.CreateEvent) bool {
	return true
}

func (NodePredicate) Update(e event.UpdateEvent) bool {
	oldNode, okOld := e.ObjectOld.(*v1.Node)
	newNode, okNew := e.ObjectNew.(*v1.Node)
	if !okOld || !okNew {
		return false
	}

	// send the event to node event handler if Node has the following update
	// 1. kernel upgrade
	// 2. spec change like podCIDR or taints
	// 3. bootID for tracking node reboot
	// 4. node labels change, which may affect the DeviceConfigs node selector
	// 5. allocatable or capacity change, which VF passthrough readiness checks
	if oldNode.Status.NodeInfo.KernelVersion != newNode.Status.NodeInfo.KernelVersion ||
		oldNode.Generation != newNode.Generation ||
		oldNode.Status.NodeInfo.BootID != newNode.Status.NodeInfo.BootID ||
		!reflect.DeepEqual(oldNode.Labels, newNode.Labels) ||
		nodeResourcesChanged(oldNode, newNode) {
		return true
	}

	return false
}

func (NodePredicate) Generic(e event.GenericEvent) bool {
	return true
}

func (NodePredicate) Delete(e event.DeleteEvent) bool {
	return true
}

//go:generate mockgen -source=node.go -package=watchers -destination=mock_node.go NodeEventHandlerAPI
type NodeEventHandlerAPI interface {
	Create(ctx context.Context, evt event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request])
	Update(ctx context.Context, evt event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request])
	Delete(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request])
	Generic(ctx context.Context, evt event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request])
}

func NewNodeEventHandler(client client.Client) NodeEventHandlerAPI {
	return &NodeEventHandler{client: client}
}

type NodeEventHandler struct {
	client client.Client
}

// Create handle create event
func (h *NodeEventHandler) Create(ctx context.Context, evt event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// if a Node was created, the kernel mapping may be updated
	// any DeviceConfig would be possible to manage this new Node
	// trigger the reconcile on all existing DeviceConfigs
	h.reconcileAllDeviceConfigs(ctx, q)
}

// Create handle generic event
func (h *NodeEventHandler) Generic(ctx context.Context, evt event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	h.reconcileRelatedDeviceConfig(ctx, evt.Object, q)
}

// Delete handle delete event
func (h *NodeEventHandler) Delete(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	// if a Node was deleted
	// trigger the reconcile when there exists a DeviceConfig managing the node
	h.reconcileRelatedDeviceConfig(ctx, evt.Object, q)
}

// Update handle update event
func (h *NodeEventHandler) Update(ctx context.Context, evt event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldNode, okOld := evt.ObjectOld.(*v1.Node)
	newNode, okNew := evt.ObjectNew.(*v1.Node)
	if !okOld || !okNew {
		return
	}

	// send the event to node event handler if Node has the following update
	// 1. kernel upgrade
	// 2. spec change like podCIDR or taints
	// 3. bootID for tracking node reboot
	// 4. node labels change, which may affect the DeviceConfigs node selector
	// 5. allocatable or capacity change, which VF passthrough readiness checks
	if oldNode.Status.NodeInfo.KernelVersion != newNode.Status.NodeInfo.KernelVersion ||
		oldNode.Generation != newNode.Generation ||
		oldNode.Status.NodeInfo.BootID != newNode.Status.NodeInfo.BootID ||
		!reflect.DeepEqual(oldNode.Labels, newNode.Labels) ||
		nodeResourcesChanged(oldNode, newNode) {
		h.reconcileAllDeviceConfigs(ctx, q)
	}
}

func (h *NodeEventHandler) reconcileAllDeviceConfigs(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	logger := log.FromContext(ctx)
	devConfigList := &amdv1alpha1.DeviceConfigList{}
	err := h.client.List(ctx, devConfigList)
	if err != nil {
		logger.Error(err, "failed to list deviceconfigs")
	}
	for _, dcfg := range devConfigList.Items {
		q.Add(reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: dcfg.Namespace,
				Name:      dcfg.Name,
			},
		})
	}
}

func (h *NodeEventHandler) reconcileRelatedDeviceConfig(ctx context.Context, obj client.Object, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	logger := log.FromContext(ctx)
	nmc := &kmmv1beta1.NodeModulesConfig{}
	err := h.client.Get(ctx, types.NamespacedName{Name: obj.GetName()}, nmc)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			logger.Error(err, "failed to get NMC for node")
		}
		return
	}
	foundDeviceConfig := false
	for _, module := range nmc.Spec.Modules {
		switch module.Config.Modprobe.ModuleName {
		case kmmmodule.ContainerDriverModuleName,
			kmmmodule.VFPassthroughDriverModuleName:
			q.Add(reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: module.Namespace,
					Name:      module.Name,
				},
			})
			foundDeviceConfig = true
		}
		// once amdgpu related kernel module was found on this NMC
		// no need to continue for loop
		if foundDeviceConfig {
			break
		}
	}
}
