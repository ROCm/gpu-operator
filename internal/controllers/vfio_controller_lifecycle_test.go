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
	"strings"
	"testing"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	"github.com/ROCm/gpu-operator/internal/controllers/watchers"
	"github.com/ROCm/gpu-operator/internal/validator"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type lifecycleNoopUpgradeMgr struct{}

func (lifecycleNoopUpgradeMgr) HandleUpgrade(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

func (lifecycleNoopUpgradeMgr) HandleDelete(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

func (lifecycleNoopUpgradeMgr) GetNodeStatus(string) amdv1alpha1.UpgradeState { return "" }

func (lifecycleNoopUpgradeMgr) GetNodeUpgradeStartTime(string) string { return "" }

func (lifecycleNoopUpgradeMgr) GetNodeBootId(string) string { return "" }

type lifecycleNoopRemediationMgr struct{}

func (lifecycleNoopRemediationMgr) HandleRemediation(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

func (lifecycleNoopRemediationMgr) HandleDelete(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) (ctrl.Result, error) {
	return ctrl.Result{}, nil
}

func TestDeviceConfigDeleteCleanupAllowsSameNameReplacement(t *testing.T) {
	for _, initialWorkerPhase := range []v1.PodPhase{v1.PodPending, v1.PodFailed} {
		t.Run(string(initialWorkerPhase), func(t *testing.T) {
			ctx := context.Background()

			const readyLabel = "gpu.operator.amd.com/test.dc.vfio.ready"
			node := &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{
				"selected":                            "true",
				"gpu.operator.amd.com/test.dc.driver": utils.DriverTypeVFPassthrough,
				readyLabel:                            "",
			}}}
			node.Status.NodeInfo.BootID = "boot-1"

			helper, oldConfig, kubeClient, scheme := lifecycleFixture(t, utils.DriverTypeVFPassthrough, true, node)
			oldConfig.UID = types.UID("old-uid")
			oldConfig.Generation = 1
			oldConfig.Spec.Driver.Version = "9.3.0.K"
			oldConfig.Spec.Driver.VFIOConfig.DeviceIDs = []string{"74b5"}
			oldConfig.Status.NodeReservationsInitialized = true
			oldConfig.Status.NodeReservations = map[string]amdv1alpha1.NodeReservationStatus{
				node.Name: {VFIOBindingBootID: "boot-1"},
			}
			oldConfig.Status.ObservedGeneration = 1
			loadWorker := lifecyclePod(t, scheme, oldConfig, node.Name, utils.LoadVFIOAction, initialWorkerPhase)
			kubeClient.pods[client.ObjectKeyFromObject(loadWorker)] = loadWorker.DeepCopy()
			helper.kmmWatchEnabled = false
			helper.validator = validator.NewValidator()
			helper.upgradeMgrHandler = lifecycleNoopUpgradeMgr{}
			helper.remediationMgrHandler = lifecycleNoopRemediationMgr{}
			reconciler := &DeviceConfigReconciler{Client: kubeClient, helper: helper, kmmWatchEnabled: false}
			configKey := types.NamespacedName{Namespace: oldConfig.Namespace, Name: oldConfig.Name}
			reconcileConfig := func(key types.NamespacedName) error {
				_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: key})
				return err
			}

			if err := kubeClient.Delete(ctx, oldConfig); err != nil {
				t.Fatal(err)
			}
			if err := reconcileConfig(configKey); err == nil {
				t.Fatal("deletion completed while VFIO cleanup was still pending")
			}
			assertLifecycleReservationBlocksOtherConfig(t, ctx, helper, node)
			assertLifecycleFinalizerAndReservation(t, ctx, kubeClient, configKey, node.Name)
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(loadWorker), &v1.Pod{}); !apierrors.IsNotFound(err) {
				t.Fatalf("old %s load worker was not removed before cleanup: %v", initialWorkerPhase, err)
			}

			if err := reconcileConfig(configKey); err == nil {
				t.Fatal("deletion completed while the unload worker was pending")
			}
			unloadWorker := &v1.Pod{}
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: oldConfig.Namespace, Name: "worker-dc-node-a"}, unloadWorker); err != nil {
				t.Fatal(err)
			}
			if unloadWorker.Labels[utils.WorkerActionLabelKey] != utils.UnloadVFIOAction {
				t.Fatalf("worker action = %q, want %q", unloadWorker.Labels[utils.WorkerActionLabelKey], utils.UnloadVFIOAction)
			}
			if owner := metav1.GetControllerOf(unloadWorker); owner == nil || owner.UID != oldConfig.UID {
				t.Fatalf("cleanup worker owner = %+v, want old DeviceConfig UID %q", owner, oldConfig.UID)
			}
			assertLifecycleFinalizerAndReservation(t, ctx, kubeClient, configKey, node.Name)
			assertLifecycleReservationBlocksOtherConfig(t, ctx, helper, node)

			kubeClient.pods[client.ObjectKeyFromObject(unloadWorker)].Status.Phase = v1.PodSucceeded
			if err := reconcileConfig(configKey); err != nil {
				t.Fatalf("finalization failed after successful VFIO cleanup: %v", err)
			}
			removeFinalizedConfigFromFakeAPI(t, ctx, kubeClient, configKey)
			if err := reconcileConfig(configKey); err != nil {
				t.Fatalf("reconcile after DeviceConfig deletion failed: %v", err)
			}
			if err := helper.validateNodeAssignments("test/contender", &v1.NodeList{Items: []v1.Node{*node.DeepCopy()}}); err != nil {
				t.Fatalf("node reservation remained after old DeviceConfig deletion: %v", err)
			}

			replacement := oldConfig.DeepCopy()
			replacement.UID = types.UID("replacement-uid")
			replacement.Generation = 1
			replacement.Finalizers = nil
			replacement.DeletionTimestamp = nil
			replacement.Spec.Driver.DriverType = utils.DriverTypePFPassthrough
			replacement.Spec.Driver.Version = ""
			replacement.Status = amdv1alpha1.DeviceConfigStatus{}
			if err := kubeClient.Create(ctx, replacement); err != nil {
				t.Fatal(err)
			}
			if err := reconcileConfig(configKey); err != nil {
				t.Fatalf("replacement DeviceConfig could not claim the cleaned node: %v", err)
			}
			newWorker := &v1.Pod{}
			if err := kubeClient.Get(ctx, client.ObjectKey{Namespace: replacement.Namespace, Name: "worker-dc-node-a"}, newWorker); err != nil {
				t.Fatal(err)
			}
			if newWorker.Labels[utils.WorkerActionLabelKey] != utils.LoadVFIOAction {
				t.Fatalf("replacement worker action = %q, want %q", newWorker.Labels[utils.WorkerActionLabelKey], utils.LoadVFIOAction)
			}
			if owner := metav1.GetControllerOf(newWorker); owner == nil || owner.UID != replacement.UID {
				t.Fatalf("replacement worker owner = %+v, want new DeviceConfig UID %q", owner, replacement.UID)
			}

			queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
			defer queue.ShutDown()
			watchers.NewPodEventHandler(kubeClient).Delete(ctx, event.TypedDeleteEvent[client.Object]{Object: loadWorker}, queue)
			if queue.Len() != 0 {
				t.Fatal("stale worker delete event from the old DeviceConfig queued reconciliation for its replacement")
			}
			currentWorker := &v1.Pod{}
			if err := kubeClient.Get(ctx, client.ObjectKeyFromObject(newWorker), currentWorker); err != nil {
				t.Fatalf("stale event affected the replacement worker: %v", err)
			}
			if owner := metav1.GetControllerOf(currentWorker); owner == nil || owner.UID != replacement.UID {
				t.Fatalf("replacement worker owner changed after stale event: %+v", owner)
			}
		})
	}
}

func assertLifecycleReservationBlocksOtherConfig(t *testing.T, ctx context.Context, helper *deviceConfigReconcilerHelper, node *v1.Node) {
	t.Helper()
	contenderHelper, contender, contenderClient, _ := lifecycleFixture(t, utils.DriverTypePFPassthrough, true, node)
	contender.Name = "contender"
	contender.UID = types.UID("contender-uid")
	contenderClient.deviceConfig = contender
	contenderHelper.kmmWatchEnabled = false
	contenderHelper.validator = validator.NewValidator()
	contenderHelper.nodeAssignments = helper.nodeAssignments
	contenderReconciler := &DeviceConfigReconciler{Client: contenderClient, helper: contenderHelper, kmmWatchEnabled: false}
	contenderReconciler.once.Do(func() {})
	_, err := contenderReconciler.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: contender.Namespace, Name: contender.Name}})
	if err == nil || !strings.Contains(err.Error(), "already assigned") {
		t.Fatalf("contender reconcile error = %v, want node reservation conflict", err)
	}
}

func assertLifecycleFinalizerAndReservation(t *testing.T, ctx context.Context, kubeClient client.Client, key types.NamespacedName, nodeName string) {
	t.Helper()
	current := &amdv1alpha1.DeviceConfig{}
	if err := kubeClient.Get(ctx, key, current); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(current, deviceConfigFinalizer) {
		t.Fatal("DeviceConfig finalizer was removed before VFIO cleanup completed")
	}
	reservation, ok := current.Status.NodeReservations[nodeName]
	if !ok || !reservation.VFIOCleanupPending {
		t.Fatalf("node reservation during cleanup = %+v, present=%t; want cleanup pending", reservation, ok)
	}
}

func removeFinalizedConfigFromFakeAPI(t *testing.T, ctx context.Context, kubeClient client.Client, key types.NamespacedName) {
	t.Helper()
	current := &amdv1alpha1.DeviceConfig{}
	err := kubeClient.Get(ctx, key, current)
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if controllerutil.ContainsFinalizer(current, deviceConfigFinalizer) {
		t.Fatal("DeviceConfig finalizer remained after VFIO cleanup succeeded")
	}
	if err := kubeClient.Delete(ctx, current); err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("delete finalized DeviceConfig from fake API: %v", err)
	}
}
