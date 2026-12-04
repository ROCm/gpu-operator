/*
Copyright 2022.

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

package controllers

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"strings"
	"sync"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	kmmv1beta1 "github.com/rh-ecosystem-edge/kernel-module-management/api/v1beta1"
	kmmLabels "github.com/rh-ecosystem-edge/kernel-module-management/pkg/labels"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	utils "github.com/ROCm/gpu-operator/internal"
	"github.com/ROCm/gpu-operator/internal/conditions"
	"github.com/ROCm/gpu-operator/internal/configmanager"
	"github.com/ROCm/gpu-operator/internal/controllers/watchers"
	"github.com/ROCm/gpu-operator/internal/controllers/workermgr"
	"github.com/ROCm/gpu-operator/internal/kmmmodule"
	"github.com/ROCm/gpu-operator/internal/metricsexporter"
	"github.com/ROCm/gpu-operator/internal/nodelabeller"
	"github.com/ROCm/gpu-operator/internal/plugin"
	"github.com/ROCm/gpu-operator/internal/testrunner"
	"github.com/ROCm/gpu-operator/internal/validator"
)

const (
	DeviceConfigReconcilerName = "DriverAndPluginReconciler"
	deviceConfigFinalizer      = "amd.node.kubernetes.io/deviceconfig-finalizer"
	testRunnerNodeLabelPrefix  = "testrunner.amd.com"
	deviceClassName            = "gpu.amd.com"
	// deviceClassExtendedResourceName maps classic amd.com/gpu (resources.limits)
	// requests onto DRA devices. Mirrors the default of
	// helm-charts-k8s' draDriver.deviceClass.extendedResourceName Helm value.
	deviceClassExtendedResourceName = "amd.com/gpu"
)

var draAPIVersionPriority = []string{"v1", "v1beta2", "v1beta1"}

// ModuleReconciler reconciles a Module object
type DeviceConfigReconciler struct {
	client.Client
	once                  sync.Once
	initErr               error
	kmmWatchEnabled       bool
	helper                deviceConfigReconcilerHelperAPI
	podEventHandler       watchers.PodEventHandlerAPI
	nodeEventHandler      watchers.NodeEventHandlerAPI
	daemonsetEventHandler watchers.DaemonsetEventHandlerAPI
}

func NewDeviceConfigReconciler(
	k8sConfig *rest.Config,
	client client.Client,
	apiReader client.Reader,
	kmmHandler kmmmodule.KMMModuleAPI,
	dpHandler plugin.DevicePluginAPI,
	nlHandler nodelabeller.NodeLabeller,
	metricsHandler metricsexporter.MetricsExporter,
	testrunnerHandler testrunner.TestRunner,
	configmanagerHandler configmanager.ConfigManager,
	workerMgr workermgr.WorkerMgrAPI,
	isOpenShift bool,
	kmmWatchEnabled bool) *DeviceConfigReconciler {
	upgradeMgrHandler := newUpgradeMgrHandler(client, k8sConfig)
	remediationMgrHandler := newRemediationMgrHandler(client, apiReader, k8sConfig, isOpenShift)
	helper := newDeviceConfigReconcilerHelper(client, kmmHandler, dpHandler, nlHandler, upgradeMgrHandler, remediationMgrHandler, metricsHandler, testrunnerHandler, configmanagerHandler, workerMgr, isOpenShift, kmmWatchEnabled)
	podEventHandler := watchers.NewPodEventHandler(client)
	nodeEventHandler := watchers.NewNodeEventHandler(client, workerMgr)
	daemonsetEventHandler := watchers.NewDaemonsetEventHandler(client)
	return &DeviceConfigReconciler{
		Client:                client,
		kmmWatchEnabled:       kmmWatchEnabled,
		helper:                helper,
		podEventHandler:       podEventHandler,
		nodeEventHandler:      nodeEventHandler,
		daemonsetEventHandler: daemonsetEventHandler,
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *DeviceConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		Named(DeviceConfigReconcilerName).
		// just reconcile the spec change or deletion
		For(&amdv1alpha1.DeviceConfig{}, builder.WithPredicates(watchers.SpecChangedOrDeletionPredicate{})).
		Owns(&v1.Service{}, builder.WithPredicates(watchers.SpecChangedOrDeletionPredicate{})).
		Watches(&amdv1alpha1.DeviceConfig{},
			handler.EnqueueRequestsFromMapFunc(r.findDeviceConfigsForLabelCleanup),
			builder.WithPredicates(watchers.DeviceConfigSelectorChangedPredicate{}))

	// Conditionally add KMM watches only if KMM watch is enabled
	if r.kmmWatchEnabled {
		controllerBuilder = controllerBuilder.
			Owns(&kmmv1beta1.Module{}).
			Watches( // watch NMC for upgrademgr
				&kmmv1beta1.NodeModulesConfig{},
				handler.EnqueueRequestsFromMapFunc(r.helper.findDeviceConfigsForNMC),
				builder.WithPredicates(predicate.ResourceVersionChangedPredicate{}),
			)
	}

	return controllerBuilder.
		Watches( // watch for owned daemonset, only update status
			&appsv1.DaemonSet{},
			r.daemonsetEventHandler,
			builder.WithPredicates(watchers.DaemonsetPredicate{}),
		).
		Watches( // watch for KMM build/sign/install related secrets event, reconcile corresponding DeviceConfig
			&v1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.helper.findDeviceConfigsForSecret),
		).
		Watches(&v1.Node{}, // watch for Node resource to get latest kernel mapping for KMM CR
			r.nodeEventHandler,
			builder.WithPredicates(watchers.NodePredicate{}),
		).
		Watches( // watch pod event to auto-clean unknown status builder pod and cleanup post-process worker pod
			&v1.Pod{},
			r.podEventHandler,
			builder.WithPredicates(watchers.PodLabelPredicate{}),
		).Complete(r)
}

// A config's selector determines which nodes other configs must preserve. When
// it changes or disappears, enqueue NFD configs even if no Node event occurs.
// Nodes are cluster-scoped: an NFD config's stale-node query can reach nodes
// selected by a config in any namespace. Namespace filtering here would miss
// cleanup when such a config releases a node. Enqueueing does not grant ownership;
// handleNodeLabeller still checks the node against every other config's selector.
func (r *DeviceConfigReconciler) findDeviceConfigsForLabelCleanup(ctx context.Context, obj client.Object) []reconcile.Request {
	configs := &amdv1alpha1.DeviceConfigList{}
	if err := r.List(ctx, configs); err != nil {
		log.FromContext(ctx).Error(err, "failed to list DeviceConfigs for label cleanup")
		return nil
	}
	requests := []reconcile.Request{}
	for _, config := range configs.Items {
		if config.Namespace == obj.GetNamespace() && config.Name == obj.GetName() {
			continue
		}
		_, gpu := config.Spec.Selector[utils.NodeFeatureLabelAmdGpu]
		_, vgpu := config.Spec.Selector[utils.NodeFeatureLabelAmdVGpu]
		if (gpu || vgpu) && config.Spec.DevicePlugin.EnableNodeLabeller != nil && *config.Spec.DevicePlugin.EnableNodeLabeller {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: config.Namespace, Name: config.Name}})
		}
	}
	return requests
}

func (r *DeviceConfigReconciler) init(ctx context.Context) {
	// List existing Device Configs
	deviceConfigList, err := r.helper.listDeviceConfigs(ctx)
	if err != nil {
		r.initErr = err
		return
	}
	r.initErr = r.helper.buildNodeAssignments(ctx, deviceConfigList)
}

//+kubebuilder:rbac:groups=amd.com,resources=deviceconfigs,verbs=get;list;watch;create;patch;update
//+kubebuilder:rbac:groups=amd.com,resources=deviceconfigs/status,verbs=get;patch;update
//+kubebuilder:rbac:groups=amd.com,resources=deviceconfigs/finalizers,verbs=update
//+kubebuilder:rbac:groups=amd.com,resources=remediationworkflowstatuses,verbs=get;list;watch;create;patch;update
//+kubebuilder:rbac:groups=amd.com,resources=remediationworkflowstatuses/status,verbs=get;patch;update
//+kubebuilder:rbac:groups=amd.com,resources=remediationworkflowstatuses/finalizers,verbs=update
//+kubebuilder:rbac:groups=kmm.sigs.x-k8s.io,resources=modules,verbs=get;list;watch;create;patch;update;delete
//+kubebuilder:rbac:groups=kmm.sigs.x-k8s.io,resources=modules/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=kmm.sigs.x-k8s.io,resources=modules/finalizers,verbs=get;update;watch
//+kubebuilder:rbac:groups=kmm.sigs.x-k8s.io,resources=nodemodulesconfigs,verbs=get;list;watch
//+kubebuilder:rbac:groups=kmm.sigs.x-k8s.io,resources=nodemodulesconfigs/status,verbs=get;list;watch
//+kubebuilder:rbac:groups=kmm.sigs.x-k8s.io,resources=nodemodulesconfigs/finalizers,verbs=get;update;watch
//+kubebuilder:rbac:groups=nfd.openshift.io,resources=nodefeaturediscoveries,verbs=list;get;delete
//+kubebuilder:rbac:groups=nfd.openshift.io,resources=nodefeaturediscoveries/status,verbs=get;update
//+kubebuilder:rbac:groups=nfd.openshift.io,resources=nodefeaturediscoveries/finalizers,verbs=get;update
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=create;delete;get;list;patch;watch;create
//+kubebuilder:rbac:groups=core,resources=nodes,verbs=get;patch;list;watch
//+kubebuilder:rbac:groups=core,resources=nodes/status,verbs=get;update;watch
//+kubebuilder:rbac:groups=core,resources=nodes/finalizers,verbs=get;update;watch
//+kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=create;delete;get;list;patch;watch
//+kubebuilder:rbac:groups=apps,resources=daemonsets/status,verbs=create;delete;get;list;patch;watch
//+kubebuilder:rbac:groups=apps,resources=daemonsets/finalizers,verbs=create;get;update;watch
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=create;delete;get;list;patch;watch;update
//+kubebuilder:rbac:groups=core,resources=services,verbs=create;delete;get;list;patch;watch
//+kubebuilder:rbac:groups=core,resources=services/finalizers,verbs=create;get;update;watch
//+kubebuilder:rbac:groups=core,resources=pods,verbs=delete;get;list;watch;create
//+kubebuilder:rbac:groups=core,resources=pods/status,verbs=delete;get;list;watch
//+kubebuilder:rbac:groups=core,resources=pods/finalizers,verbs=delete;get;list;watch
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=create;delete;get;list;patch;watch
//+kubebuilder:rbac:groups=core,resources=pods/eviction,verbs=delete;get;list;create
//+kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;delete
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=resource.k8s.io,resources=deviceclasses,verbs=create
//+kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,resourceNames=privileged,verbs=use

func (r *DeviceConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	res := ctrl.Result{}

	logger := log.FromContext(ctx)

	r.once.Do(func() {
		r.init(ctx)
	})
	if r.initErr != nil {
		return res, r.initErr
	}

	devConfig, err := r.helper.getRequestedDeviceConfig(ctx, req.NamespacedName)
	if err != nil {
		if k8serrors.IsNotFound(err) || strings.Contains(err.Error(), "not found") {
			logger.Info("DeviceConfig CR deleted")
			r.helper.updateNodeAssignments(req.String(), nil, true)
			return ctrl.Result{}, nil
		}
		return res, fmt.Errorf("failed to get the requested %s CR: %v", req.NamespacedName, err)
	}

	nodes, err := kmmmodule.GetK8SNodes(ctx, r.Client, labels.SelectorFromSet(labels.Set(devConfig.Spec.Selector)))
	if err != nil {
		return res, fmt.Errorf("failed to list Node for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	if devConfig.GetDeletionTimestamp() != nil {
		// Reset the upgrade states
		if _, err := r.helper.handleModuleUpgrade(ctx, devConfig, nodes, true); err != nil {
			logger.Error(err, fmt.Sprintf("upgrade manager delete device config error: %v", err))
		}
		if _, err := r.helper.handleRemediationWorkflow(ctx, devConfig, nodes, true); err != nil {
			logger.Error(err, fmt.Sprintf("remediation manager delete device config error: %v", err))
		}
		// DeviceConfig is being deleted
		err = r.helper.finalizeDeviceConfig(ctx, devConfig, nodes)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to finalize DeviceConfig %s: %v", req.NamespacedName, err)
		}
		return ctrl.Result{}, nil
	}

	// Verify that the DeviceConfig does not select nodes covered by other DeviceConfigs
	err = r.helper.validateNodeAssignments(req.String(), nodes)
	if err != nil {
		if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeError, devConfig, metav1.ConditionTrue, conditions.ValidationError, fmt.Sprintf("Validation failed: %v", err)); errSet != nil {
			logger.Error(fmt.Errorf("failed to set error condition: %v", errSet), "")
		}
		if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.ReadyStatus, ""); errSet != nil {
			logger.Error(fmt.Errorf("failed to set ready condition: %v", errSet), "")
		}
		return res, err
	}

	// Validate device config
	result := r.helper.validateDeviceConfig(ctx, devConfig)
	if len(result) != 0 {
		// Update status Conditions here
		if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeError, devConfig, metav1.ConditionTrue, conditions.ValidationError, fmt.Sprintf("Validation failed: %v", result)); errSet != nil {
			logger.Error(fmt.Errorf("failed to set error condition: %v", errSet), "")
		}
		if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.ReadyStatus, ""); errSet != nil {
			logger.Error(fmt.Errorf("failed to set ready condition: %v", errSet), "")
		}
		return res, fmt.Errorf("validation failed for DeviceConfig %s: %v", req.NamespacedName, result)
	}
	if reservationHelper, ok := r.helper.(interface {
		reserveNodeAssignments(context.Context, *amdv1alpha1.DeviceConfig, *v1.NodeList) error
	}); ok {
		if err := reservationHelper.reserveNodeAssignments(ctx, devConfig, nodes); err != nil {
			return res, fmt.Errorf("failed to persist node assignments for DeviceConfig %s: %w", req.NamespacedName, err)
		}
	}
	if len(nodes.Items) > 0 && devConfig.Spec.Driver.DriverType == utils.DriverTypeVFPassthrough &&
		((r.kmmWatchEnabled && utils.ShouldUseKMM(devConfig)) || hasUnselectedKMMReservation(devConfig, nodes) || hasKMMRetirementPending(devConfig)) {
		if vfioHelper, ok := r.helper.(vfioWorkerReconciler); ok {
			hasCleanup, err := vfioHelper.hasVFIOCleanup(ctx, devConfig, nodes)
			if err != nil {
				return res, err
			}
			if hasCleanup {
				if err := r.helper.setFinalizer(ctx, devConfig); err != nil {
					return res, err
				}
				if err := vfioHelper.ensureVFIOWorkers(ctx, devConfig, nodes); err != nil {
					return res, fmt.Errorf("failed to stage VFIO cleanup before KMM selector update: %w", err)
				}
				if err := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.VFIOCleanupPending, "waiting for VFIO cleanup before updating the KMM Module selector"); err != nil {
					return res, err
				}
				r.helper.updateNodeAssignments(req.String(), nodeListForReservations(devConfig.Status.NodeReservations), false)
				return res, nil
			}
		}
	}

	if len(nodes.Items) == 0 && isDisabledPF(devConfig) {
		if err := r.helper.setFinalizer(ctx, devConfig); err != nil {
			return res, err
		}
		if vfioHelper, ok := r.helper.(vfioWorkerReconciler); ok {
			if err := vfioHelper.ensureVFIOWorkers(ctx, devConfig, nodes); err != nil {
				return res, err
			}
		}
		if err := r.helper.buildDeviceConfigStatus(ctx, devConfig, nodes); err != nil {
			return res, err
		}
		if err := r.helper.updateDeviceConfigStatus(ctx, devConfig); err != nil {
			return res, err
		}
		r.helper.updateNodeAssignments(req.String(), nodeListForReservations(devConfig.Status.NodeReservations), false)
		return res, nil
	}
	if len(nodes.Items) == 0 {
		if vfioHelper, ok := r.helper.(vfioWorkerReconciler); ok && isVFIOConfig(devConfig) {
			hasCleanup, err := vfioHelper.hasVFIOCleanup(ctx, devConfig, nodes)
			if err != nil {
				return res, err
			}
			if len(devConfig.Status.NodeReservations) > 0 || hasCleanup {
				if err := r.helper.setFinalizer(ctx, devConfig); err != nil {
					return res, err
				}
				if err := vfioHelper.ensureVFIOWorkers(ctx, devConfig, nodes); err != nil {
					return res, err
				}
				if devConfig.Spec.Driver.DriverType == utils.DriverTypeVFPassthrough &&
					((r.kmmWatchEnabled && utils.ShouldUseKMM(devConfig)) || hasUnselectedKMMReservation(devConfig, nodes) || hasKMMRetirementPending(devConfig)) {
					hasCleanup, err = vfioHelper.hasVFIOCleanup(ctx, devConfig, nodes)
					if err != nil {
						return res, err
					}
					if !hasCleanup {
						if reservationHelper, ok := r.helper.(kmmNodeReservationReconciler); ok {
							_, retry, err := reservationHelper.reconcileKMMNodeReservations(ctx, devConfig, nodes)
							if err != nil {
								if conditionErr := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.KMMModulePending, "waiting to confirm that KMM no longer manages previously selected nodes"); conditionErr != nil {
									logger.Error(conditionErr, "failed to set KMM reservation pending condition")
								}
								return res, err
							}
							if retry {
								res.RequeueAfter = nodeReservationRequeueAfter
							}
						}
					}
				}
				if err := r.helper.buildDeviceConfigStatus(ctx, devConfig, nodes); err != nil {
					return res, err
				}
				if err := r.helper.updateDeviceConfigStatus(ctx, devConfig); err != nil {
					return res, err
				}
				r.helper.updateNodeAssignments(req.String(), nodeListForReservations(devConfig.Status.NodeReservations), false)
				return res, nil
			}
		}
		reservationReleasePending := false
		reservationReleaseRetry := false
		if reservationHelper, ok := r.helper.(kmmNodeReservationReconciler); ok {
			var err error
			reservationReleasePending, reservationReleaseRetry, err = reservationHelper.reconcileKMMNodeReservations(ctx, devConfig, nodes)
			if err != nil {
				if conditionErr := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.KMMModulePending, "waiting to confirm that KMM no longer manages previously selected nodes"); conditionErr != nil {
					logger.Error(conditionErr, "failed to set KMM reservation pending condition")
				}
				return res, err
			}
		}
		msg := fmt.Sprintf("no nodes found matching selector %s; verify node labels or check that NFD has labeled the GPU nodes", labels.Set(devConfig.Spec.Selector).String())
		if reservationReleasePending {
			msg += "; KMM cleanup is pending for previously selected nodes"
			if reservationReleaseRetry {
				res.RequeueAfter = nodeReservationRequeueAfter
			} else {
				if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.KMMModulePending, msg); errSet != nil {
					logger.Error(errSet, "failed to set KMM reservation pending condition")
				}
				return res, nil
			}
		}
		if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeError, devConfig, metav1.ConditionTrue, conditions.NoMatchingNodes, msg); errSet != nil {
			logger.Error(fmt.Errorf("failed to set error condition: %v", errSet), "")
		}
		if errSet := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.NoMatchingNodes, msg); errSet != nil {
			logger.Error(fmt.Errorf("failed to set ready condition: %v", errSet), "")
		}
		return res, nil
	}

	err = r.helper.setFinalizer(ctx, devConfig)
	if err != nil {
		return res, fmt.Errorf("failed to set finalizer for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start build configmap reconciliation")
	err = r.helper.handleBuildConfigMap(ctx, devConfig, nodes)
	if err != nil {
		return res, fmt.Errorf("failed to handle build ConfigMap for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start module install/upgrade reconciliation")
	res, err = r.helper.handleModuleUpgrade(ctx, devConfig, nodes, false)
	if err != nil {
		return res, fmt.Errorf("failed to fetch nodes for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start KMM reconciliation")
	if err = r.helper.handleKMMModule(ctx, devConfig, nodes); err != nil {
		return res, fmt.Errorf("failed to handle KMM module for DeviceConfig %s: %v", req.NamespacedName, err)
	}
	reservationReleaseRetry := false
	if reservationHelper, ok := r.helper.(kmmNodeReservationReconciler); ok {
		_, reservationReleaseRetry, err = reservationHelper.reconcileKMMNodeReservations(ctx, devConfig, nodes)
		if err != nil {
			if conditionErr := r.helper.setCondition(ctx, conditions.ConditionTypeReady, devConfig, metav1.ConditionFalse, conditions.KMMModulePending, "waiting to confirm that KMM no longer manages previously selected nodes"); conditionErr != nil {
				logger.Error(conditionErr, "failed to set KMM reservation pending condition")
			}
			return res, fmt.Errorf("failed to release stale node reservations for DeviceConfig %s: %w", req.NamespacedName, err)
		}
		if reservationReleaseRetry && (res.RequeueAfter == 0 || res.RequeueAfter > nodeReservationRequeueAfter) {
			res.RequeueAfter = nodeReservationRequeueAfter
		}
	}
	if vfioHelper, ok := r.helper.(vfioWorkerReconciler); ok {
		if err = vfioHelper.ensureVFIOWorkers(ctx, devConfig, nodes); err != nil {
			return res, fmt.Errorf("failed to handle VFIO workers for DeviceConfig %s: %v", req.NamespacedName, err)
		}
	}

	logger.Info("start device-plugin reconciliation")
	if err = r.helper.handleDevicePlugin(ctx, devConfig, nodes); err != nil {
		return res, fmt.Errorf("failed to handle device-plugin for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start DeviceClass reconciliation")
	if err = r.helper.handleDeviceClass(ctx, devConfig); err != nil {
		return res, fmt.Errorf("failed to handle DeviceClass for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start dra-driver reconciliation")
	if err = r.helper.handleDRADriver(ctx, devConfig, nodes); err != nil {
		return res, fmt.Errorf("failed to handle dra-driver for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start kmm mod version label reconciliation")
	err = r.helper.handleKMMVersionLabel(ctx, devConfig, nodes)
	if err != nil {
		return res, fmt.Errorf("failed to handle kmm mod version label for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start node labeller reconciliation")
	err = r.helper.handleNodeLabeller(ctx, devConfig, nodes)
	if err != nil {
		return res, fmt.Errorf("failed to handle node labeller for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start metrics exporter reconciliation", "enable", devConfig.Spec.MetricsExporter.Enable)
	if err := r.helper.handleMetricsExporter(ctx, devConfig); err != nil {
		return res, fmt.Errorf("failed to handle metrics exporter for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start test runner reconciliation", "enable", devConfig.Spec.TestRunner.Enable)
	if err := r.helper.handleTestRunner(ctx, devConfig, nodes); err != nil {
		return res, fmt.Errorf("failed to handle test runner for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start config manager reconciliation", "enable", devConfig.Spec.ConfigManager.Enable)
	if err := r.helper.handleConfigManager(ctx, devConfig); err != nil {
		return res, fmt.Errorf("failed to handle config manager for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	logger.Info("start remediation workflow reconciliation")
	remediationRes, err := r.helper.handleRemediationWorkflow(ctx, devConfig, nodes, false)
	// Upgrade manager and Remediation manager both can decide whether a requeue is needed on the overall reconcile loop.
	// So we need to reconcile if any one or both of them require it and if one of them needs a requeue faster than the other in the future,
	// it should be honoured.
	finalRes := r.helper.shouldReconcile(ctx, res, remediationRes)

	if err != nil {
		return finalRes, fmt.Errorf("failed to handle remediation workflow for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	err = r.helper.buildDeviceConfigStatus(ctx, devConfig, nodes)
	if err != nil {
		return finalRes, fmt.Errorf("failed to build status for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	err = r.helper.updateDeviceConfigStatus(ctx, devConfig)
	if err != nil {
		return finalRes, fmt.Errorf("failed to update status for DeviceConfig %s: %v", req.NamespacedName, err)
	}

	// Update nodeAssignments after DeviceConfig status update.
	r.helper.updateNodeAssignments(req.String(), nodeListForReservations(devConfig.Status.NodeReservations), false)

	return finalRes, nil
}

//go:generate mockgen -source=device_config_reconciler.go -package=controllers -destination=mock_device_config_reconciler.go deviceConfigReconcilerHelperAPI
type deviceConfigReconcilerHelperAPI interface {
	getRequestedDeviceConfig(ctx context.Context, namespacedName types.NamespacedName) (*amdv1alpha1.DeviceConfig, error)
	listDeviceConfigs(ctx context.Context) (*amdv1alpha1.DeviceConfigList, error)
	buildNodeAssignments(ctx context.Context, deviceConfigList *amdv1alpha1.DeviceConfigList) error
	validateNodeAssignments(namespacedName string, nodes *v1.NodeList) error
	updateNodeAssignments(namespacedName string, nodes *v1.NodeList, isFinalizer bool)
	getDeviceConfigOwnedKMMModule(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) (*kmmv1beta1.Module, error)
	buildDeviceConfigStatus(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	updateDeviceConfigStatus(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error
	finalizeDeviceConfig(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	findDeviceConfigsForSecret(ctx context.Context, secret client.Object) []reconcile.Request
	findDeviceConfigsForNMC(ctx context.Context, nmc client.Object) []reconcile.Request
	setFinalizer(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error
	handleKMMModule(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleDevicePlugin(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleDeviceClass(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error
	handleDRADriver(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleKMMVersionLabel(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleBuildConfigMap(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleNodeLabeller(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleMetricsExporter(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error
	handleTestRunner(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	handleConfigManager(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error
	handleRemediationWorkflow(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, delete bool) (ctrl.Result, error)
	setCondition(ctx context.Context, condition string, devConfig *amdv1alpha1.DeviceConfig, status metav1.ConditionStatus, reason string, message string) error
	deleteCondition(ctx context.Context, condition string, devConfig *amdv1alpha1.DeviceConfig) error
	validateDeviceConfig(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) []string
	handleModuleUpgrade(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, delete bool) (ctrl.Result, error)
	shouldReconcile(ctx context.Context, ugpgradeRes, remediationRes ctrl.Result) ctrl.Result
}

type vfioWorkerReconciler interface {
	ensureVFIOWorkers(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error
	hasVFIOCleanup(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) (bool, error)
}

type deviceConfigReconcilerHelper struct {
	client              client.Client
	kmmWatchEnabled     bool
	isOpenShift         bool
	kmmHandler          kmmmodule.KMMModuleAPI
	devicePluginHandler plugin.DevicePluginAPI
	nlHandler           nodelabeller.NodeLabeller
	metricsHandler      metricsexporter.MetricsExporter
	testrunnerHandler   testrunner.TestRunner

	configmanagerHandler  configmanager.ConfigManager
	nodeAssignments       map[string]map[string]struct{}
	conditionUpdater      conditions.ConditionUpdater
	validator             validator.ValidatorAPI
	kmmPostProcessor      workermgr.WorkerMgrAPI
	upgradeMgrHandler     upgradeMgrAPI
	remediationMgrHandler remediationMgrAPI
	namespace             string
}

func newDeviceConfigReconcilerHelper(client client.Client,
	kmmHandler kmmmodule.KMMModuleAPI,
	dpHandler plugin.DevicePluginAPI,
	nlHandler nodelabeller.NodeLabeller,
	upgradeMgrHandler upgradeMgrAPI,
	remediationMgrHandler remediationMgrAPI,
	metricsHandler metricsexporter.MetricsExporter,
	testrunnerHandler testrunner.TestRunner,
	configmanagerHandler configmanager.ConfigManager,
	workerMgr workermgr.WorkerMgrAPI,
	isOpenShift bool,
	kmmWatchEnabled bool) deviceConfigReconcilerHelperAPI {
	conditionUpdater := conditions.NewDeviceConfigConditionMgr()
	validator := validator.NewValidator()
	return &deviceConfigReconcilerHelper{
		client:                client,
		kmmWatchEnabled:       kmmWatchEnabled,
		isOpenShift:           isOpenShift,
		kmmHandler:            kmmHandler,
		devicePluginHandler:   dpHandler,
		nlHandler:             nlHandler,
		metricsHandler:        metricsHandler,
		testrunnerHandler:     testrunnerHandler,
		configmanagerHandler:  configmanagerHandler,
		nodeAssignments:       make(map[string]map[string]struct{}),
		conditionUpdater:      conditionUpdater,
		validator:             validator,
		kmmPostProcessor:      workerMgr,
		upgradeMgrHandler:     upgradeMgrHandler,
		remediationMgrHandler: remediationMgrHandler,
		namespace:             os.Getenv("OPERATOR_NAMESPACE"),
	}
}

// shouldUseKMMOperatorLevel checks both operator-level and device-level KMM settings
func (dcrh *deviceConfigReconcilerHelper) shouldUseKMMOperatorLevel(devConfig *amdv1alpha1.DeviceConfig) bool {
	if !dcrh.kmmWatchEnabled {
		return false // Operator-level: KMM watch is disabled globally
	}
	return utils.ShouldUseKMM(devConfig) // Device-level: check driver type
}

func (dcrh *deviceConfigReconcilerHelper) shouldReconcile(ctx context.Context, ugpgradeRes, remediationRes ctrl.Result) ctrl.Result {
	var finalRes ctrl.Result
	switch {
	case ugpgradeRes.RequeueAfter > 0 && remediationRes.RequeueAfter > 0:
		if ugpgradeRes.RequeueAfter < remediationRes.RequeueAfter {
			finalRes = ugpgradeRes
		} else {
			finalRes = remediationRes
		}

	case ugpgradeRes.RequeueAfter > 0:
		finalRes = ugpgradeRes

	case remediationRes.RequeueAfter > 0:
		finalRes = remediationRes

	default:
		finalRes = ctrl.Result{}
	}

	return finalRes
}

func (dcrh *deviceConfigReconcilerHelper) listDeviceConfigs(ctx context.Context) (*amdv1alpha1.DeviceConfigList, error) {
	devConfigList := amdv1alpha1.DeviceConfigList{}

	if err := dcrh.client.List(ctx, &devConfigList); err != nil {
		return nil, fmt.Errorf("failed to list DeviceConfigs: %v", err)
	}

	return &devConfigList, nil
}

func (dcrh *deviceConfigReconcilerHelper) getRequestedDeviceConfig(ctx context.Context, namespacedName types.NamespacedName) (*amdv1alpha1.DeviceConfig, error) {
	devConfig := amdv1alpha1.DeviceConfig{}

	if err := dcrh.client.Get(ctx, namespacedName, &devConfig); err != nil {
		return nil, fmt.Errorf("failed to get DeviceConfig %s: %v", namespacedName, err)
	}
	return &devConfig, nil
}

// findDeviceConfigsForSecret when a secret changed, only trigger reconcile for related DeviceConfig
func (drch *deviceConfigReconcilerHelper) findDeviceConfigsForSecret(ctx context.Context, secret client.Object) []reconcile.Request {
	reqs := []reconcile.Request{}
	logger := log.FromContext(ctx)
	secretObj, ok := secret.(*v1.Secret)
	if !ok {
		logger.Error(fmt.Errorf("failed to convert object %+v to Secret", secret), "")
		return reqs
	}
	if secretObj.Namespace != drch.namespace {
		return reqs
	}
	deviceConfigList, err := drch.listDeviceConfigs(ctx)
	if err != nil || deviceConfigList == nil {
		logger.Error(err, "failed to list deviceconfigs")
		return reqs
	}
	for _, dcfg := range deviceConfigList.Items {
		if dcfg.Namespace == drch.namespace &&
			drch.hasSecretReference(secretObj.Name, dcfg) {
			reqs = append(reqs, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Namespace: dcfg.Namespace,
					Name:      dcfg.Name,
				},
			})
		}
	}

	return reqs
}

func (dcrh *deviceConfigReconcilerHelper) hasSecretReference(secretName string, dcfg amdv1alpha1.DeviceConfig) bool {
	// Check global secrets
	for _, secret := range dcfg.Spec.CommonConfig.ImageRegistrySecrets {
		if secret.Name == secretName {
			return true
		}
	}
	// Check utils container image registry secret under CommonConfig
	if dcfg.Spec.CommonConfig.UtilsContainer.ImageRegistrySecret != nil &&
		dcfg.Spec.CommonConfig.UtilsContainer.ImageRegistrySecret.Name == secretName {
		return true
	}

	// these secrets are KMM driver build/sign/install related secrets
	// wrong configuration of them is hard to debug unless dumping logs
	// when their secrets are corrected up and a secret event kicks in
	// reconcile the corresponding deviceconfigs CRs who have references
	if dcfg.Spec.Driver.ImageRegistrySecret != nil && dcfg.Spec.Driver.ImageRegistrySecret.Name == secretName {
		return true
	}
	if dcfg.Spec.Driver.ImageSign.KeySecret != nil && dcfg.Spec.Driver.ImageSign.KeySecret.Name == secretName {
		return true
	}
	if dcfg.Spec.Driver.ImageSign.CertSecret != nil && dcfg.Spec.Driver.ImageSign.CertSecret.Name == secretName {
		return true
	}

	// Check component-specific secrets
	if dcfg.Spec.DevicePlugin.ImageRegistrySecret != nil && dcfg.Spec.DevicePlugin.ImageRegistrySecret.Name == secretName {
		return true
	}
	if dcfg.Spec.MetricsExporter.ImageRegistrySecret != nil && dcfg.Spec.MetricsExporter.ImageRegistrySecret.Name == secretName {
		return true
	}
	// Check MetricsExporter RBAC secret
	if dcfg.Spec.MetricsExporter.RbacConfig.Secret != nil &&
		dcfg.Spec.MetricsExporter.RbacConfig.Secret.Name == secretName {
		return true
	}
	if dcfg.Spec.TestRunner.ImageRegistrySecret != nil && dcfg.Spec.TestRunner.ImageRegistrySecret.Name == secretName {
		return true
	}
	// Check TestRunner logs export secrets
	for _, secret := range dcfg.Spec.TestRunner.LogsLocation.LogsExportSecrets {
		if secret != nil && secret.Name == secretName {
			return true
		}
	}
	if dcfg.Spec.ConfigManager.ImageRegistrySecret != nil && dcfg.Spec.ConfigManager.ImageRegistrySecret.Name == secretName {
		return true
	}
	if dcfg.Spec.DRADriver.ImageRegistrySecret != nil && dcfg.Spec.DRADriver.ImageRegistrySecret.Name == secretName {
		return true
	}

	return false
}

func (dcrh *deviceConfigReconcilerHelper) buildDeviceConfigStatus(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	var kmmModuleObj *kmmv1beta1.Module
	var devicePluginObj *appsv1.DaemonSet
	// fetch DeviceConfig-owned custom resource
	// then retrieve its status and put it to DeviceConfig's status fields
	if dcrh.shouldUseKMMOperatorLevel(devConfig) {
		var err error
		kmmModuleObj, err = dcrh.getDeviceConfigOwnedKMMModule(ctx, devConfig)
		if err != nil {
			return fmt.Errorf("failed to fetch owned kmm module for DeviceConfig %+v: %+v",
				types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name}, err)
		}
		if kmmModuleObj != nil {
			devConfig.Status.Drivers = amdv1alpha1.DeploymentStatus{
				NodesMatchingSelectorNumber: kmmModuleObj.Status.ModuleLoader.NodesMatchingSelectorNumber,
				DesiredNumber:               kmmModuleObj.Status.ModuleLoader.DesiredNumber,
				AvailableNumber:             kmmModuleObj.Status.ModuleLoader.AvailableNumber,
			}
		}
	}
	if devConfig.Spec.Driver.DriverType == utils.DriverTypeVFPassthrough && devConfig.Spec.DevicePlugin.IsEnabled() {
		devicePlugin := &appsv1.DaemonSet{}
		err := dcrh.client.Get(ctx, types.NamespacedName{
			Namespace: devConfig.Namespace,
			Name:      devConfig.Name + utils.DevicePluginNameSuffix,
		}, devicePlugin)
		if err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to fetch owned device-plugin daemonset for DeviceConfig %+v: %+v",
				types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name}, err)
		}
		if err == nil {
			devicePluginObj = devicePlugin
		}
	}

	// fetch latest node modules config, push their status back to DeviceConfig's status fields
	if err := dcrh.buildDeviceConfigNodeStatus(ctx, devConfig, nodes); err != nil {
		return err
	}

	// Successfully processed the config
	devConfig.Status.ObservedGeneration = devConfig.Generation
	statusNodes := nodes
	disabledVFIO := isVFIOConfig(devConfig) && devConfig.Spec.Driver.Enable != nil && !*devConfig.Spec.Driver.Enable
	if isDisabledPF(devConfig) || disabledVFIO {
		var err error
		statusNodes, err = dcrh.vfioCleanupNodes(ctx, devConfig, nodes)
		if err != nil {
			return err
		}
	}
	if failedNode, err := dcrh.getFailedWorkerNode(ctx, devConfig, statusNodes); err != nil {
		return err
	} else if failedNode != "" {
		message := fmt.Sprintf("VFIO worker failed on node %s", failedNode)
		dcrh.conditionUpdater.SetErrorCondition(devConfig, metav1.ConditionTrue, conditions.VFIOWorkerFailed, message)
		dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.VFIOWorkerFailed, message)
		return nil
	}
	if isDisabledPF(devConfig) || disabledVFIO {
		complete, err := dcrh.vfioCleanupComplete(ctx, devConfig, statusNodes)
		if err != nil {
			return err
		}
		dcrh.conditionUpdater.DeleteErrorCondition(devConfig)
		if !complete {
			dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.VFIOCleanupPending, "VFIO cleanup is still in progress")
		} else if devConfig.Spec.Driver.DriverType == utils.DriverTypeVFPassthrough && hasUnselectedKMMReservation(devConfig, nodes) {
			dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.KMMModulePending, "waiting for KMM to stop managing previously selected nodes")
		} else {
			dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionTrue, conditions.ReadyStatus, "")
		}
		return nil
	}
	for _, reservation := range devConfig.Status.NodeReservations {
		if reservation.VFIOCleanupPending {
			dcrh.conditionUpdater.DeleteErrorCondition(devConfig)
			dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.VFIOCleanupPending, "VFIO cleanup is still in progress")
			return nil
		}
	}
	if !isVFIOConfig(devConfig) {
		selected := make(map[string]struct{}, len(nodes.Items))
		for _, node := range nodes.Items {
			selected[node.Name] = struct{}{}
		}
		for node := range devConfig.Status.NodeReservations {
			if _, ok := selected[node]; !ok {
				dcrh.conditionUpdater.DeleteErrorCondition(devConfig)
				dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.KMMModulePending, "waiting for KMM to stop managing previously selected nodes")
				return nil
			}
		}
	}
	if devConfig.Spec.Driver.DriverType == utils.DriverTypeVFPassthrough && hasUnselectedKMMReservation(devConfig, nodes) {
		dcrh.conditionUpdater.DeleteErrorCondition(devConfig)
		dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.KMMModulePending, "waiting for KMM to stop managing previously selected nodes")
		return nil
	}
	if len(nodes.Items) == 0 && isVFIOConfig(devConfig) && (devConfig.Spec.Driver.Enable == nil || *devConfig.Spec.Driver.Enable) {
		message := fmt.Sprintf("no nodes found matching selector %s; verify node labels or check that NFD has labeled the GPU nodes", labels.Set(devConfig.Spec.Selector).String())
		dcrh.conditionUpdater.SetErrorCondition(devConfig, metav1.ConditionTrue, conditions.NoMatchingNodes, message)
		dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, conditions.NoMatchingNodes, message)
		return nil
	}

	ready, reason, message := deviceConfigReadiness(devConfig, nodes, kmmModuleObj, dcrh.shouldUseKMMOperatorLevel(devConfig), devicePluginObj)
	dcrh.conditionUpdater.DeleteErrorCondition(devConfig)
	if ready {
		dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionTrue, conditions.ReadyStatus, message)
	} else {
		dcrh.conditionUpdater.SetReadyCondition(devConfig, metav1.ConditionFalse, reason, message)
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) getFailedWorkerNode(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) (string, error) {
	if devConfig.Spec.Driver.DriverType != utils.DriverTypeVFPassthrough && devConfig.Spec.Driver.DriverType != utils.DriverTypePFPassthrough {
		return "", nil
	}
	for _, node := range nodes.Items {
		pod, err := dcrh.kmmPostProcessor.GetWorkerPod(ctx, devConfig, &node)
		if k8serrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", fmt.Errorf("failed to fetch VFIO worker pod on node %s: %w", node.Name, err)
		}
		if pod.Status.Phase == v1.PodFailed || pod.Status.Phase == v1.PodUnknown {
			return node.Name, nil
		}
	}
	return "", nil
}

func (dcrh *deviceConfigReconcilerHelper) updateDeviceConfigStatus(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	// get the latest version of object right before update
	// to avoid issue "the object has been modified; please apply your changes to the latest version and try again"
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latestObj, err := dcrh.getRequestedDeviceConfig(ctx, types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name})
		if err != nil {
			return err
		}
		originalObj := latestObj.DeepCopy()
		devConfig.Status.DeepCopyInto(&latestObj.Status)
		if err := dcrh.client.Status().Patch(ctx, latestObj, client.MergeFrom(originalObj)); err != nil {
			return err
		}
		return nil
	})
}

func (dcrh *deviceConfigReconcilerHelper) getDeviceConfigOwnedKMMModule(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) (*kmmv1beta1.Module, error) {
	if !dcrh.kmmWatchEnabled {
		return nil, nil
	}
	module := kmmv1beta1.Module{}
	namespacedName := types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name}
	if err := dcrh.client.Get(ctx, namespacedName, &module); err != nil {
		if k8serrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get KMM Module %s: %v", namespacedName, err)
	}
	return &module, nil
}

func (dcrh *deviceConfigReconcilerHelper) buildDeviceConfigNodeStatus(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)
	previousUpgradeTimes := make(map[string]string)
	previousBootIds := make(map[string]string)
	previousNodeStatuses := devConfig.Status.NodeModuleStatus
	// Persist the UpgradeStartTime
	for nodeName, moduleStatus := range devConfig.Status.NodeModuleStatus {
		previousUpgradeTimes[nodeName] = moduleStatus.UpgradeStartTime
		previousBootIds[nodeName] = moduleStatus.BootId
	}
	devConfig.Status.NodeModuleStatus = map[string]amdv1alpha1.ModuleStatus{}

	// for each node, fetch its status of modules configured by given DeviceConfig
	for _, node := range nodes.Items {
		// if there is no module configured for given node
		// the info under that node name will have only status and upgrade start time
		// then it will be clear to see which node didn't get module configured

		upgradeStartTime := dcrh.upgradeMgrHandler.GetNodeUpgradeStartTime(node.Name)
		//If operator restarted during Upgrade, then fetch previous known upgrade start time since the internal maps would have been cleared
		if upgradeStartTime == "" {
			upgradeStartTime = previousUpgradeTimes[node.Name]
		}
		bootId := dcrh.upgradeMgrHandler.GetNodeBootId(node.Name)
		//If operator restarted during Upgrade, then fetch previous known bootId since the internal maps would have been cleared
		if bootId == "" {
			bootId = previousBootIds[node.Name]
		}
		devConfig.Status.NodeModuleStatus[node.Name] = amdv1alpha1.ModuleStatus{Status: dcrh.upgradeMgrHandler.GetNodeStatus(node.Name), UpgradeStartTime: upgradeStartTime, BootId: bootId}

		if !dcrh.kmmWatchEnabled {
			// Skip NMC lookup if KMM watch is disabled
			continue
		}

		nmc := kmmv1beta1.NodeModulesConfig{}
		err := dcrh.client.Get(ctx, types.NamespacedName{Name: node.Name}, &nmc)
		if err != nil {
			if !k8serrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
				logger.Error(err, fmt.Sprintf("failed to fetch NMC for node %+v", node.Name))
			}
			continue
		}
		if nmc.Status.Modules != nil {
			for _, module := range nmc.Status.Modules {
				// if there is any module was configured by given DeviceConfig
				// push their status back to DeviceConfig
				if module.Namespace == devConfig.Namespace &&
					module.Name == devConfig.Name {
					// if the DeviceConfig is not managing drivers, remove the driver status information
					// need to remove this redundant info to unblock a known issue https://github.com/ROCm/gpu-operator/issues/403
					// the driver management is disabled but there is probability that dirver status get stuck in Install-In-Progress
					nodeStatus := amdv1alpha1.UpgradeStateEmpty
					if dcrh.shouldUseKMMOperatorLevel(devConfig) {
						// only assign node driver status value when DeviceConfig is managing drivers
						nodeStatus = dcrh.upgradeMgrHandler.GetNodeStatus(node.Name)
					}
					devConfig.Status.NodeModuleStatus[node.Name] = amdv1alpha1.ModuleStatus{
						ContainerImage:     module.Config.ContainerImage,
						KernelVersion:      module.Config.KernelVersion,
						LastTransitionTime: module.LastTransitionTime.String(),
						Status:             nodeStatus,
						UpgradeStartTime:   upgradeStartTime,
						BootId:             bootId,
					}
				}
			}
		}
	}
	for nodeName, moduleStatus := range previousNodeStatuses {
		if reservation, ok := dcrh.nodeReservation(devConfig, nodeName); ok && reservation.VFIOCleanupPending {
			if _, exists := devConfig.Status.NodeModuleStatus[nodeName]; !exists {
				devConfig.Status.NodeModuleStatus[nodeName] = moduleStatus
			}
		}
	}
	return nil
}

func (dcrh *deviceConfigReconcilerHelper) setFinalizer(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	if controllerutil.ContainsFinalizer(devConfig, deviceConfigFinalizer) {
		return nil
	}

	devConfigCopy := devConfig.DeepCopy()
	controllerutil.AddFinalizer(devConfig, deviceConfigFinalizer)
	return dcrh.client.Patch(ctx, devConfig, client.MergeFrom(devConfigCopy))
}

func (dcrh *deviceConfigReconcilerHelper) finalizeMetricsExporter(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	logger := log.FromContext(ctx)

	// Handle ServiceMonitor deletion
	serviceMonitor := &monitoringv1.ServiceMonitor{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: devConfig.Namespace,
			Name:      devConfig.Name + "-" + metricsexporter.ExporterName,
		},
	}
	if err := dcrh.client.Get(ctx, client.ObjectKeyFromObject(serviceMonitor), serviceMonitor); err != nil {
		if !k8serrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return fmt.Errorf("failed to get ServiceMonitor %s: %v", serviceMonitor.Name, err)
		}
	} else {
		logger.Info("deleting ServiceMonitor", "ServiceMonitor", serviceMonitor.Name)
		if err := dcrh.client.Delete(ctx, serviceMonitor); err != nil {
			return fmt.Errorf("failed to delete ServiceMonitor %s: %v", serviceMonitor.Name, err)
		}
	}

	// Handle Service deletion
	metricsSvc := v1.Service{}
	svcName := types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-" + metricsexporter.ExporterName,
	}

	if err := dcrh.client.Get(ctx, svcName, &metricsSvc); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get metrics exporter service %s: %v", svcName, err)
		}
	} else {
		logger.Info("deleting metrics exporter service", "service", svcName)
		if err := dcrh.client.Delete(ctx, &metricsSvc); err != nil {
			return fmt.Errorf("failed to delete metrics exporter service %s: %v", svcName, err)
		}
	}

	// Handle DaemonSet deletion
	metricsDS := appsv1.DaemonSet{}
	dsName := types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-" + metricsexporter.ExporterName,
	}

	if err := dcrh.client.Get(ctx, dsName, &metricsDS); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get metrics exporter daemonset %s: %v", dsName, err)
		}
	} else {
		logger.Info("deleting metrics exporter daemonset", "daemonset", dsName)
		if err := dcrh.client.Delete(ctx, &metricsDS); err != nil {
			return fmt.Errorf("failed to delete metrics exporter daemonset %s: %v", dsName, err)
		}
	}

	// Handle Secret deletion
	metricsSecret := v1.Secret{}
	secretName := types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-" + metricsexporter.ExporterName,
	}
	if err := dcrh.client.Get(ctx, secretName, &metricsSecret); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get metrics exporter secret %s: %v", secretName, err)
		}
	} else {
		logger.Info("deleting metrics exporter secret", "secret", secretName)
		if err := dcrh.client.Delete(ctx, &metricsSecret); err != nil {
			return fmt.Errorf("failed to delete metrics exporter secret %s: %v", secretName, err)
		}
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) finalizeTestRunner(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)

	trDS := appsv1.DaemonSet{}
	dsName := types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-" + testrunner.TestRunnerName,
	}

	if err := dcrh.client.Get(ctx, dsName, &trDS); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get test runner daemonset %s: %v", dsName, err)
		}
	} else {
		logger.Info("deleting test runner daemonset", "daemonset", dsName)
		if err := dcrh.client.Delete(ctx, &trDS); err != nil {
			return fmt.Errorf("failed to delete test runner daemonset %s: %v", dsName, err)
		}
	}

	// clean up test running node label in case test runner gets disabled during test run
	for _, node := range nodes.Items {
		// add retry logic here
		// in case Node resource is being updated by multiple clients concurrently
		if retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			updated := false
			nodeObj := &v1.Node{}
			if err := dcrh.client.Get(ctx, client.ObjectKey{Name: node.Name}, nodeObj); err != nil {
				return err
			}
			nodeObjCopy := nodeObj.DeepCopy()

			for k := range nodeObjCopy.Labels {
				if strings.HasPrefix(k, testRunnerNodeLabelPrefix) {
					delete(nodeObj.Labels, k)
					updated = true
				}
			}

			// use PATCH instead of UPDATE
			// to minimize the resource usage, compared to update the whole Node resource
			if updated {
				logger.Info(fmt.Sprintf("removing test runner labels in %v", nodeObj.Name))
				return dcrh.client.Patch(ctx, nodeObj, client.MergeFrom(nodeObjCopy))
			}

			return nil
		}); retryErr != nil {
			logger.Error(retryErr, fmt.Sprintf("failed to remove test runner labels from node %+v", node.Name))
		}
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) finalizeConfigManager(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	logger := log.FromContext(ctx)

	trDS := appsv1.DaemonSet{}
	dsName := types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-" + configmanager.ConfigManagerName,
	}

	if err := dcrh.client.Get(ctx, dsName, &trDS); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get config manager daemonset %s: %v", dsName, err)
		}
	} else {
		logger.Info("deleting config manager daemonset", "daemonset", dsName)
		if err := dcrh.client.Delete(ctx, &trDS); err != nil {
			return fmt.Errorf("failed to delete config manager daemonset %s: %v", dsName, err)
		}
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) finalizeDeviceConfig(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)

	// finalize config manager before metrics exporter
	if err := dcrh.finalizeConfigManager(ctx, devConfig); err != nil {
		return err
	}

	// finalize test runner before metrics exporter
	if err := dcrh.finalizeTestRunner(ctx, devConfig, nodes); err != nil {
		return err
	}

	// finalize metrics exporter and metrics service
	// this should be removed firstly
	// because the exporter is using processes that could occupy the gpu driver
	if err := dcrh.finalizeMetricsExporter(ctx, devConfig); err != nil {
		return err
	}

	// finalize device plugin
	devPl := appsv1.DaemonSet{}
	namespacedName := types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-device-plugin",
	}
	if err := dcrh.client.Get(ctx, namespacedName, &devPl); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get device-plugin daemonset %s: %v", namespacedName, err)
		}
	} else {
		logger.Info("deleting device-plugin daemonset", "daemonset", namespacedName)
		if err := dcrh.client.Delete(ctx, &devPl); err != nil {
			return fmt.Errorf("failed to delete device-plugin daemonset %s: %v", namespacedName, err)
		}
	}

	// finalize DRA driver
	draDS := appsv1.DaemonSet{}
	namespacedName = types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + utils.DRADriverNameSuffix,
	}
	if err := dcrh.client.Get(ctx, namespacedName, &draDS); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get dra-driver daemonset %s: %v", namespacedName, err)
		}
	} else {
		logger.Info("deleting dra-driver daemonset", "daemonset", namespacedName)
		if err := dcrh.client.Delete(ctx, &draDS); err != nil {
			return fmt.Errorf("failed to delete dra-driver daemonset %s: %v", namespacedName, err)
		}
	}

	// finalize node labeller
	nlDS := appsv1.DaemonSet{}
	namespacedName = types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name + "-node-labeller",
	}

	if err := dcrh.client.Get(ctx, namespacedName, &nlDS); err != nil {
		if !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to get nodelabeller daemonset %s: %v", namespacedName, err)
		}
	} else {
		logger.Info("deleting nodelabeller daemonset", "daemonset", namespacedName)
		if err := dcrh.client.Delete(ctx, &nlDS); err != nil {
			return fmt.Errorf("failed to delete nodelabeller daemonset %s: %v", namespacedName, err)
		}
	}

	// finalize KMM CR of managing out-of-tree kernel module
	if isVFIOConfig(devConfig) {
		var err error
		cleanupNodes, err := dcrh.vfioCleanupNodes(ctx, devConfig, nodes)
		if err != nil {
			return err
		}
		// When KMM owns the GIM lifecycle, VF devices disappear with GIM and do not need pre-delete unbinding.
		cleanupBeforeKMMDelete := devConfig.Spec.Driver.DriverType == utils.DriverTypePFPassthrough || !dcrh.kmmWatchEnabled
		if cleanupBeforeKMMDelete {
			for _, node := range cleanupNodes.Items {
				if err := dcrh.checkNodeReservationOwner(ctx, devConfig, node.Name); err != nil {
					return err
				}
			}
			if err := dcrh.ensureVFIOCleanup(ctx, devConfig, cleanupNodes); err != nil {
				return err
			}
			complete, err := dcrh.vfioCleanupComplete(ctx, devConfig, cleanupNodes)
			if err != nil {
				return err
			}
			if !complete {
				return errors.New("waiting for VFIO cleanup")
			}
		}
		byName := make(map[string]v1.Node, len(nodes.Items)+len(cleanupNodes.Items))
		for _, node := range nodes.Items {
			byName[node.Name] = node
		}
		for _, node := range cleanupNodes.Items {
			byName[node.Name] = node
		}
		nodes = &v1.NodeList{}
		for _, node := range byName {
			nodes.Items = append(nodes.Items, node)
		}
	}
	if err := utils.UpdateDriverTypeNodeLabel(ctx, dcrh.client, devConfig, nodes, true); err != nil {
		return fmt.Errorf("failed to remove driver type node label: %+v", err)
	}

	if !dcrh.kmmWatchEnabled {
		// A persisted selector update can overlap another config even when
		// assignment validation rejected it. Deletion bypasses that validation,
		// so recheck ownership before removing shared labeller labels. Preserve
		// KMM version labels: an independent KMM operator may still use them.
		if err := dcrh.updateNodeLabelsIf(ctx, devConfig, nodes, false, func(node *v1.Node) (bool, error) {
			selected, err := dcrh.nodeSelectedByOtherDeviceConfig(ctx, devConfig, node)
			return !selected, err
		}); err != nil {
			return err
		}
		// When KMM watch is disabled, skip KMM Module deletion and leave any existing KMM resources orphaned
		if isVFIOConfig(devConfig) {
			if err := dcrh.deleteVFIOCleanupMarkers(ctx, devConfig, nodes); err != nil {
				return err
			}
		}
		devConfigCopy := devConfig.DeepCopy()
		controllerutil.RemoveFinalizer(devConfig, deviceConfigFinalizer)
		return dcrh.client.Patch(ctx, devConfig, client.MergeFrom(devConfigCopy))
	}

	mod := kmmv1beta1.Module{}
	namespacedName = types.NamespacedName{
		Namespace: devConfig.Namespace,
		Name:      devConfig.Name,
	}
	if err := dcrh.client.Get(ctx, namespacedName, &mod); err != nil {
		if k8serrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			// if KMM module CR is not found
			if dcrh.shouldUseKMMOperatorLevel(devConfig) {
				// when KMM was trigger
				switch devConfig.Spec.Driver.DriverType {
				case utils.DriverTypeVFPassthrough:
					// for vf-passthrough, revert the vfio related work
					if !dcrh.checkPostProcessFinalizeCondition(ctx, devConfig, nodes, true) {
						return errors.New("waiting for post-process finalize condition")
					}
				default:
					logger.Info("module already deleted, removing finalizer", "module", namespacedName)
				}
			} else if isVFIOConfig(devConfig) {
				if err := dcrh.deleteVFIOCleanupMarkers(ctx, devConfig, nodes); err != nil {
					return err
				}
			} else {
				// driver disabled mode won't have KMM CR created
				// but it still requires the removal of node labels
				if err := dcrh.updateNodeLabels(ctx, devConfig, nodes, true); err != nil {
					logger.Error(err, "failed to update node labels")
				}
			}
			devConfigCopy := devConfig.DeepCopy()
			controllerutil.RemoveFinalizer(devConfig, deviceConfigFinalizer)
			return dcrh.client.Patch(ctx, devConfig, client.MergeFrom(devConfigCopy))
		}
		// other types of error occurred
		return fmt.Errorf("failed to get the requested Module %s: %v", namespacedName, err)
	}

	// if KMM module CR is found
	logger.Info("deleting KMM Module", "module", namespacedName)
	if err := dcrh.client.Delete(ctx, &mod); err != nil {
		return fmt.Errorf("failed to delete the requested Module: %s: %v", namespacedName, err)
	}
	if err := dcrh.updateNodeLabels(ctx, devConfig, nodes, true); err != nil {
		logger.Error(err, "failed to update node labels")
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) checkPostProcessFinalizeCondition(ctx context.Context,
	devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, forceCleanup bool) bool {
	// forceCleanup:
	// when finalizing vf-passthrough, vf devices will disappear when gim driver was unloaded no need to unbind them
	logger := log.FromContext(ctx)
	for _, node := range nodes.Items {
		vfioReadyLabel := dcrh.kmmPostProcessor.GetWorkReadyLabel(types.NamespacedName{
			Namespace: devConfig.Namespace,
			Name:      devConfig.Name,
		})
		if _, ok := node.Labels[vfioReadyLabel]; ok {
			logger.Info(fmt.Sprintf("post-process label still exist on node %+v", node.Name))
			if forceCleanup {
				nodeCopy := node.DeepCopy()
				delete(node.Labels, vfioReadyLabel)
				if err := dcrh.client.Patch(ctx, &node, client.MergeFrom(nodeCopy)); err != nil && !k8serrors.IsNotFound(err) {
					logger.Error(err, "failed to remove vfio ready label from node", "node", node.Name)
				}
			}
			return false
		}

		pod, err := dcrh.kmmPostProcessor.GetWorkerPod(ctx, devConfig, &node)
		if err == nil {
			logger.Info(fmt.Sprintf("post-process worker pod %+v still exist on node %+v", pod.Name, node.Name))
			if forceCleanup {
				if err := dcrh.client.Delete(ctx, pod, &client.DeleteOptions{GracePeriodSeconds: &workermgr.WorkerPodGracePeriod}); err != nil && !k8serrors.IsNotFound(err) {
					logger.Error(err, "failed to delete existing worker pod")
				}
			}
			return false
		}
		if !k8serrors.IsNotFound(err) {
			logger.Error(err, fmt.Sprintf("failed to get post-process worker pod on node %+v", node.Name))
			return false
		}
	}
	return true
}

// findDeviceConfigsForNMC when a NMC changed, only trigger reconcile for related DeviceConfig
func (drch *deviceConfigReconcilerHelper) findDeviceConfigsForNMC(ctx context.Context, nmc client.Object) []reconcile.Request {
	reqs := []reconcile.Request{}

	if !drch.kmmWatchEnabled {
		return reqs
	}

	logger := log.FromContext(ctx)
	nmcObj, ok := nmc.(*kmmv1beta1.NodeModulesConfig)
	if !ok {
		logger.Error(fmt.Errorf("failed to convert object %+v to NodeModulesConfig", nmc), "")
		return reqs
	}
	reconcileDeviceConfig := func(moduleConfig kmmv1beta1.ModuleConfig, nsn types.NamespacedName) {
		switch moduleConfig.Modprobe.ModuleName {
		// only reconcile for the kernel module whose name is amdgpu or gim
		case kmmmodule.ContainerDriverModuleName,
			kmmmodule.VFPassthroughDriverModuleName:
			reqs = append(reqs, reconcile.Request{
				NamespacedName: nsn,
			})
		}
	}
	// reconcile for all the detected DeviceConfig in both NMC Spec and Status
	// the external function EnqueueRequestsFromMapFunc is already deduplicating the reconcile request to the same DeviceConfig
	for _, module := range nmcObj.Spec.Modules {
		reconcileDeviceConfig(module.Config, types.NamespacedName{
			Namespace: module.Namespace,
			Name:      module.Name,
		})
	}
	for _, module := range nmcObj.Status.Modules {
		reconcileDeviceConfig(module.Config, types.NamespacedName{
			Namespace: module.Namespace,
			Name:      module.Name,
		})
	}
	return reqs
}

func (dcrh *deviceConfigReconcilerHelper) handleBuildConfigMap(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)
	if !dcrh.shouldUseKMMOperatorLevel(devConfig) {
		if !dcrh.kmmWatchEnabled && devConfig.Spec.Driver.Enable != nil && *devConfig.Spec.Driver.Enable {
			logger.Info("KMM watch is disabled but DeviceConfig requests driver installation - drivers will not be installed",
				"namespace", devConfig.Namespace, "name", devConfig.Name)
		}
		return nil
	}
	if nodes == nil || len(nodes.Items) == 0 {
		return fmt.Errorf("no nodes found for the label selector %s", kmmmodule.MapToLabelSelector(devConfig.Spec.Selector))
	}

	savedCMName := map[string]bool{}
	buildOK := true
	for _, node := range nodes.Items {
		osName, err := kmmmodule.GetOSName(node, devConfig)
		if err != nil {
			return fmt.Errorf("invalid node %s, err: %v", node.Name, err)
		}
		cmName := kmmmodule.GetCMName(osName, devConfig)
		if savedCMName[cmName] {
			// already saved a docker file for the OS-Version combo
			continue
		}

		buildDockerfileCM := &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: devConfig.Namespace,
				Name:      cmName,
			},
		}

		opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, buildDockerfileCM, func() error {
			return dcrh.kmmHandler.SetBuildConfigMapAsDesired(buildDockerfileCM, devConfig)
		})

		if err == nil {
			logger.Info("Reconciled KMM build dockerfile ConfigMap", "name", buildDockerfileCM.Name, "result", opRes)
		} else {
			buildOK = false
			logger.Error(err, "error reconciling KMM build dockerfile ConfigMap", "name", buildDockerfileCM.Name, "result", opRes)
		}

		savedCMName[cmName] = true
	}

	if !buildOK {
		return errors.New("error reconciling KMM build dockerfile ConfigMap")
	}
	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleKMMModule(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)

	// add or remove the driver type node label as driver management changes
	cleanupDriverLabel := devConfig.Spec.Driver.Enable != nil && !*devConfig.Spec.Driver.Enable && !isDisabledPF(devConfig) && !isVFIOConfig(devConfig)
	if err := utils.UpdateDriverTypeNodeLabel(ctx, dcrh.client, devConfig, nodes, cleanupDriverLabel); err != nil {
		return err
	}

	if dcrh.shouldUseKMMOperatorLevel(devConfig) {
		// the newly created KMM Module will always has the same namespace and name as its parent DeviceConfig
		kmmMod := &kmmv1beta1.Module{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: devConfig.Namespace,
				Name:      devConfig.Name,
			},
		}
		opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, kmmMod, func() error {
			return dcrh.kmmHandler.SetKMMModuleAsDesired(ctx, kmmMod, devConfig, nodes)
		})

		if err == nil {
			logger.Info("Reconciled KMM Module", "name", kmmMod.Name, "result", opRes)
		}
		return err
	}
	if !dcrh.kmmWatchEnabled && devConfig.Spec.Driver.Enable != nil && *devConfig.Spec.Driver.Enable {
		logger.Info("KMM watch is disabled but DeviceConfig requests driver installation - drivers will not be installed",
			"namespace", devConfig.Namespace, "name", devConfig.Name)
	}
	// if driver mode switched from enable to disable or KMM watch is disabled
	// we won't delete the existing KMM module

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleDevicePlugin(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + utils.DevicePluginNameSuffix},
	}

	if !devConfig.Spec.DevicePlugin.IsEnabled() {
		if err := dcrh.client.Delete(ctx, ds); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete device-plugin daemonset: %v", err)
		}
		return nil
	}

	opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, ds, func() error {
		return dcrh.devicePluginHandler.SetDevicePluginAsDesired(ds, devConfig)
	})
	if err != nil {
		return err
	}
	logger.Info("Reconciled device-plugin", "namespace", ds.Namespace, "name", ds.Name, "result", opRes)

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleDRADriver(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + utils.DRADriverNameSuffix},
	}

	if !devConfig.Spec.DRADriver.IsEnabled() {
		if err := dcrh.client.Delete(ctx, ds); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete dra-driver daemonset: %v", err)
		}
		return nil
	}

	opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, ds, func() error {
		return dcrh.devicePluginHandler.SetDRADriverAsDesired(ds, devConfig)
	})
	if err != nil {
		return err
	}
	logger.Info("Reconciled dra-driver", "namespace", ds.Namespace, "name", ds.Name, "result", opRes)

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleDeviceClass(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	if !dcrh.isOpenShift {
		return nil
	}
	if !devConfig.Spec.DRADriver.IsEnabled() {
		return nil
	}

	apiVersion := discoverDRAAPIVersion()
	log.FromContext(ctx).Info("Discovered DRA API version", "apiVersion", apiVersion)

	if !utils.ShouldUseAutoPartition(devConfig) {
		return dcrh.applyDeviceClass(ctx, apiVersion, deviceClassName,
			"device.driver == '"+deviceClassName+"'", deviceClassExtendedResourceName)
	}

	// When AutoPartition is enabled, gpu.amd.com's device pool includes fractional
	// partition devices (cpx/dpx/qpx) alongside whole GPUs (spx), all matched by
	// the same selector. A classic amd.com/gpu request (no selector of its own --
	// it's translated by the apiserver from resources.limits, not authored as a
	// ResourceClaim) must not be able to resolve to a partition fraction left over
	// from another claim, so extendedResourceName moves to a second,
	// spx-constrained class instead of staying on the general one. Mirrors
	// helm-charts-k8s/templates/dra-driver-deviceclass.yaml.
	if err := dcrh.applyDeviceClass(ctx, apiVersion, deviceClassName,
		"device.driver == '"+deviceClassName+"'", ""); err != nil {
		return err
	}
	spxExpr := "device.driver == '" + deviceClassName + "' && " +
		"(!has(device.attributes[\"" + deviceClassName + "\"].computePartition) || " +
		"device.attributes[\"" + deviceClassName + "\"].computePartition == \"spx\")"
	return dcrh.applyDeviceClass(ctx, apiVersion, deviceClassName+"-spx", spxExpr, deviceClassExtendedResourceName)
}

// applyDeviceClass creates a DeviceClass named name with the given CEL selector
// expression, setting extendedResourceName when non-empty. A no-op if the
// DeviceClass already exists -- this does not reconcile drift on an existing one.
func (dcrh *deviceConfigReconcilerHelper) applyDeviceClass(ctx context.Context, apiVersion, name, selectorExpr, extendedResourceName string) error {
	dc := &unstructured.Unstructured{}
	dc.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "resource.k8s.io",
		Version: apiVersion,
		Kind:    "DeviceClass",
	})
	dc.SetName(name)
	dc.SetLabels(map[string]string{
		"app.kubernetes.io/component": "amd-gpu",
		"app.kubernetes.io/part-of":   "amd-gpu",
	})
	spec := map[string]interface{}{
		"selectors": []interface{}{
			map[string]interface{}{
				"cel": map[string]interface{}{
					"expression": selectorExpr,
				},
			},
		},
	}
	if extendedResourceName != "" {
		spec["extendedResourceName"] = extendedResourceName
	}
	dc.Object["spec"] = spec

	if err := dcrh.client.Create(ctx, dc); err != nil {
		if k8serrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("failed to create DeviceClass %s: %v", name, err)
	}

	log.FromContext(ctx).Info("Created DeviceClass", "name", name, "apiVersion", apiVersion)
	return nil
}

// discoverDRAAPIVersion probes the API server to find the highest available
// version of the resource.k8s.io group (v1 > v1beta2 > v1beta1). This is
// needed because OpenShift 4.20 / K8s 1.33 only serves v1beta2 while
// OpenShift 4.21 / K8s 1.34+ serves the GA v1 API.
func discoverDRAAPIVersion() string {
	config, err := rest.InClusterConfig()
	if err != nil {
		return draAPIVersionPriority[0]
	}
	dc, err := discovery.NewDiscoveryClientForConfig(config)
	if err != nil {
		return draAPIVersionPriority[0]
	}
	for _, version := range draAPIVersionPriority {
		_, err := dc.ServerResourcesForGroupVersion("resource.k8s.io/" + version)
		if err == nil {
			return version
		}
	}
	return draAPIVersionPriority[0]
}

func (dcrh *deviceConfigReconcilerHelper) handleKMMVersionLabel(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	// label corresponding node with given kmod version
	// so that KMM could manage the upgrade by watching the node's version label change
	if dcrh.shouldUseKMMOperatorLevel(devConfig) {
		err := dcrh.kmmHandler.SetNodeVersionLabelAsDesired(ctx, devConfig, nodes)
		if err != nil {
			return fmt.Errorf("failed to update node version label for DeviceConfig %s/%s: %v", devConfig.Namespace, devConfig.Name, err)
		}
	}
	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleNodeLabeller(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)

	if devConfig.Spec.DevicePlugin.EnableNodeLabeller == nil || !*devConfig.Spec.DevicePlugin.EnableNodeLabeller {
		// deleting existing node labeller daemonset if it exists
		existingDS := &appsv1.DaemonSet{}
		existingDSMetadata := types.NamespacedName{
			Namespace: devConfig.Namespace,
			Name:      devConfig.Name + utils.NodeLabellerNameSuffix,
		}
		if err := dcrh.client.Get(ctx, existingDSMetadata, existingDS); err == nil {
			logger.Info("disabling node labeller, deleting existing node labeller daemonset", "daemonset", existingDSMetadata.Name)
			if err := dcrh.client.Delete(ctx, existingDS); err != nil {
				return fmt.Errorf("failed to delete existing node labeller daemonset %s: %v", existingDSMetadata.Name, err)
			}
		}
		// clean up node labeller's label when node labeller is disabled
		// if no label need to be removed, updateNodeLabels won't send request
		if err := dcrh.updateNodeLabels(ctx, devConfig, nodes, false); err != nil {
			return fmt.Errorf("remove disabled node labeller labels: %w", err)
		}
		logger.Info("skip handling node labeller as it is disabled", "namespace", devConfig.Namespace, "name", devConfig.Name)
		return nil
	}

	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + utils.NodeLabellerNameSuffix},
	}
	opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, ds, func() error {
		return dcrh.nlHandler.SetNodeLabellerAsDesired(ds, devConfig)
	})

	if err != nil {
		return err
	}

	logger.Info("Reconciled node labeller", "namespace", ds.Namespace, "name", ds.Name, "result", opRes)

	// Missing discovery labels only identify stale nodes when this DeviceConfig
	// uses AMD NFD discovery for selection. With a custom selector, a healthy GPU
	// node may never have these labels. Explicit disablement still cleans up above.
	_, selectsGPU := devConfig.Spec.Selector[utils.NodeFeatureLabelAmdGpu]
	_, selectsVGPU := devConfig.Spec.Selector[utils.NodeFeatureLabelAmdVGpu]
	if !selectsGPU && !selectsVGPU {
		return nil
	}

	// todo: temp. cleanup labels set by node-labeller
	// not required once label cleanup is added in node-labeller
	labelSelector, err := func() (labels.Selector, error) {
		// nodes without gpu, kmm, dev-plugin
		sel := []string{
			"! " + utils.NodeFeatureLabelAmdGpu,
			"! " + utils.NodeFeatureLabelAmdVGpu,
		}

		if devConfig.Spec.Driver.Enable != nil && *devConfig.Spec.Driver.Enable {
			sel = append(sel,
				"! "+kmmLabels.GetKernelModuleReadyNodeLabel(devConfig.Namespace, devConfig.Name),
				"! "+kmmLabels.GetDevicePluginNodeLabel(devConfig.Namespace, devConfig.Name),
			)
		}

		for k, v := range devConfig.Spec.Selector {
			if k == utils.NodeFeatureLabelAmdGpu ||
				k == utils.NodeFeatureLabelAmdVGpu { // skip
				continue
			}
			sel = append(sel, fmt.Sprintf("%s=%s", k, v))
		}
		selector, err := labels.Parse(strings.Join(sel, ","))
		if err != nil {
			return nil, err
		}
		return selector, nil
	}()
	if err != nil {
		return err
	}

	its, err := kmmmodule.GetK8SNodes(ctx, dcrh.client, labelSelector)
	if err != nil {
		logger.Info("failed to get node list ", err)
		return nil
	}
	logger.Info(fmt.Sprintf("select (%v) found %v nodes", labelSelector, len(its.Items)))

	if len(its.Items) == 0 {
		return nil
	}

	// Recheck both hardware-discovery and ownership selectors against the node
	// fetched inside each update attempt. Config selectors must also be refreshed
	// on retries, rather than captured before a concurrent config change.
	return dcrh.updateNodeLabelsIf(ctx, devConfig, its, false, func(node *v1.Node) (bool, error) {
		if !labelSelector.Matches(labels.Set(node.Labels)) {
			return false, nil
		}
		selected, err := dcrh.nodeSelectedByOtherDeviceConfig(ctx, devConfig, node)
		return !selected, err
	})
}

func (dcrh *deviceConfigReconcilerHelper) nodeSelectedByOtherDeviceConfig(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, node *v1.Node) (bool, error) {
	configs, err := dcrh.listDeviceConfigs(ctx)
	if err != nil {
		return false, err
	}
	for _, config := range configs.Items {
		if config.Namespace == devConfig.Namespace && config.Name == devConfig.Name {
			continue
		}
		if labels.SelectorFromSet(config.Spec.Selector).Matches(labels.Set(node.Labels)) {
			return true, nil
		}
	}
	return false, nil
}

func (dcrh *deviceConfigReconcilerHelper) handleModuleUpgrade(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, delete bool) (ctrl.Result, error) {
	if delete {
		return dcrh.upgradeMgrHandler.HandleDelete(ctx, devConfig, nodes)
	}
	return dcrh.upgradeMgrHandler.HandleUpgrade(ctx, devConfig, nodes)
}

func (dcrh *deviceConfigReconcilerHelper) handleMetricsExporter(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	logger := log.FromContext(ctx)
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + utils.MetricsExporterNameSuffix},
	}

	// delete if disabled
	if devConfig.Spec.MetricsExporter.Enable == nil || !*devConfig.Spec.MetricsExporter.Enable {
		return dcrh.finalizeMetricsExporter(ctx, devConfig)
	}

	if devConfig.Spec.MetricsExporter.RbacConfig.StaticAuthorization != nil && devConfig.Spec.MetricsExporter.RbacConfig.StaticAuthorization.Enable {
		secret := &v1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: devConfig.Namespace,
				Name:      devConfig.Name + "-" + metricsexporter.StaticAuthSecretName,
			},
		}
		opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, secret, func() error {
			return dcrh.metricsHandler.SetStaticAuthSecretAsDesired(secret, devConfig)
		})
		if err != nil {
			return err
		}
		logger.Info("Reconciled static auth secret", "namespace", secret.Namespace, "name", secret.Name, "result", opRes)
	}

	opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, ds, func() error {
		return dcrh.metricsHandler.SetMetricsExporterAsDesired(ds, devConfig)
	})
	if err != nil {
		return err
	}
	logger.Info("Reconciled metrics exporter", "namespace", ds.Namespace, "name", ds.Name, "result", opRes)

	svc := &v1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + "-" + metricsexporter.ExporterName},
	}
	opRes, err = controllerutil.CreateOrPatch(ctx, dcrh.client, svc, func() error {
		return dcrh.metricsHandler.SetMetricsServiceAsDesired(svc, devConfig)
	})

	if err != nil {
		return err
	}
	logger.Info("Reconciled metrics service", "namespace", svc.Namespace, "name", svc.Name, "result", opRes)

	if utils.IsPrometheusServiceMonitorEnable(devConfig) {
		// Create or update the ServiceMonitor resource
		sm := &monitoringv1.ServiceMonitor{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: devConfig.Namespace,
				Name:      devConfig.Name + "-" + metricsexporter.ExporterName,
			},
		}

		opRes, err = controllerutil.CreateOrPatch(ctx, dcrh.client, sm, func() error {
			return dcrh.metricsHandler.SetServiceMonitorAsDesired(sm, devConfig)
		})

		if err != nil {
			return err
		}
		logger.Info("Reconciled ServiceMonitor", "namespace", sm.Namespace, "name", sm.Name, "result", opRes)
	} else {
		// Delete any existing ServiceMonitor if the feature is disabled
		sm := &monitoringv1.ServiceMonitor{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: devConfig.Namespace,
				Name:      devConfig.Name + "-" + metricsexporter.ExporterName,
			},
		}

		err = dcrh.client.Get(ctx, client.ObjectKeyFromObject(sm), sm)
		if err == nil {
			// ServiceMonitor exists but the feature is disabled, delete it
			logger.Info("ServiceMonitor feature is disabled, removing existing ServiceMonitor",
				"namespace", sm.Namespace, "name", sm.Name)
			if err := dcrh.client.Delete(ctx, sm); err != nil && !k8serrors.IsNotFound(err) {
				return fmt.Errorf("failed to delete ServiceMonitor: %v", err)
			}
		} else if !k8serrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			// Some other error occurred
			return fmt.Errorf("failed to get ServiceMonitor: %v", err)
		}
		// If error is IsNotFound or NoMatch (CRD not available), then there's nothing to delete
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleTestRunner(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	logger := log.FromContext(ctx)
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + utils.TestRunnerNameSuffix},
	}

	// delete if disabled
	// if metrics exporter is disabled, disable the test runner as well
	// because the test runner's auto unhealthy GPU watch functionality is depending on metrics exporter
	if (devConfig.Spec.TestRunner.Enable == nil || !*devConfig.Spec.TestRunner.Enable) ||
		(devConfig.Spec.MetricsExporter.Enable == nil || !*devConfig.Spec.MetricsExporter.Enable) {
		return dcrh.finalizeTestRunner(ctx, devConfig, nodes)
	}

	opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, ds, func() error {
		return dcrh.testrunnerHandler.SetTestRunnerAsDesired(ds, devConfig)
	})
	if err != nil {
		return err
	}
	logger.Info("Reconciled test runner", "namespace", ds.Namespace, "name", ds.Name, "result", opRes)

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) handleRemediationWorkflow(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, delete bool) (ctrl.Result, error) {
	if delete {
		return dcrh.remediationMgrHandler.HandleDelete(ctx, devConfig, nodes)
	}
	return dcrh.remediationMgrHandler.HandleRemediation(ctx, devConfig, nodes)
}

func (dcrh *deviceConfigReconcilerHelper) handleConfigManager(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) error {
	logger := log.FromContext(ctx)
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: devConfig.Namespace, Name: devConfig.Name + "-" + configmanager.ConfigManagerName},
	}

	// delete if disabled
	if devConfig.Spec.ConfigManager.Enable == nil || !*devConfig.Spec.ConfigManager.Enable {
		return dcrh.finalizeConfigManager(ctx, devConfig)
	}

	if err := configmanager.EnsureDefaultDCMConfigMap(ctx, dcrh.client, devConfig); err != nil {
		return fmt.Errorf("ensure default DCM ConfigMap: %w", err)
	}

	opRes, err := controllerutil.CreateOrPatch(ctx, dcrh.client, ds, func() error {
		return dcrh.configmanagerHandler.SetConfigManagerAsDesired(ds, devConfig)
	})
	if err != nil {
		return err
	}
	logger.Info("Reconciled config manager", "namespace", ds.Namespace, "name", ds.Name, "result", opRes)

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) updateNodeLabels(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, isFinalizer bool) error {
	return dcrh.updateNodeLabelsIf(ctx, devConfig, nodes, isFinalizer, nil)
}

func (dcrh *deviceConfigReconcilerHelper) updateNodeLabelsIf(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList, isFinalizer bool, shouldClean func(*v1.Node) (bool, error)) error {
	logger := log.FromContext(ctx)
	labelKey, _ := kmmmodule.GetVersionLabelKV(devConfig)

	var cleanupErrors []error
	for _, node := range nodes.Items {
		// add retry logic here
		// in case Node resource is being updated by multiple clients concurrently
		if retryErr := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			updated := false
			nodeObj := &v1.Node{}
			if err := dcrh.client.Get(ctx, client.ObjectKey{Name: node.Name}, nodeObj); err != nil {
				return err
			}
			if shouldClean != nil {
				allowed, err := shouldClean(nodeObj)
				if err != nil {
					return err
				}
				if !allowed {
					// End this node's retry attempt; the outer loop continues.
					return nil
				}
			}
			nodeObjCopy := nodeObj.DeepCopy()

			if isFinalizer {
				if _, ok := nodeObj.Labels[labelKey]; ok {
					delete(nodeObj.Labels, labelKey)
					updated = true
				}
			}

			// search for all existing node labeller labels and remove them
			// NOTE: don't try to remove all labels with prefix amd.com and beta.amd.com
			// users may want to self-define labels under amd.com domain like amd.com/gpu:true
			if utils.RemoveOldNodeLabels(nodeObj) {
				updated = true
			}

			// use PATCH instead of UPDATE
			// to minimize the resource usage, compared to update the whole Node resource
			if updated {
				logger.Info(fmt.Sprintf("updating node-labeller labels in %v", nodeObj.Name))
				patch := client.MergeFrom(nodeObjCopy)
				if shouldClean != nil {
					// Guarded cleanup depends on selectors checked above. A
					// concurrent Node update must trigger another eligibility check.
					patch = client.MergeFromWithOptions(nodeObjCopy, client.MergeFromWithOptimisticLock{})
				}
				// Unguarded disable/delete cleanup retains its unconditional merge
				// patch, avoiding conflicts on unrelated Node status updates.
				return dcrh.client.Patch(ctx, nodeObj, patch)
			}

			return nil
		}); retryErr != nil {
			logger.Error(retryErr, fmt.Sprintf("failed to remove labels from node %+v", node.Name))
			cleanupErrors = append(cleanupErrors, fmt.Errorf("clean up node %s: %w", node.Name, retryErr))
		}
	}
	return errors.Join(cleanupErrors...)
}

func (dcrh *deviceConfigReconcilerHelper) validateNodeAssignments(namespacedName string, nodes *v1.NodeList) error {
	for _, node := range nodes.Items {
		owners := dcrh.nodeAssignments[node.Name]
		if len(owners) > 1 {
			conflicts := make([]string, 0, len(owners))
			for owner := range owners {
				conflicts = append(conflicts, owner)
			}
			sort.Strings(conflicts)
			return fmt.Errorf("node %s has conflicting persisted DeviceConfig assignments %v", node.Name, conflicts)
		}
		for owner := range owners {
			if owner != namespacedName {
				return fmt.Errorf("node %s already assigned to DeviceConfig %s, cannot re-assign to %s", node.Name, owner, namespacedName)
			}
		}
	}
	return nil
}

func (dcrh *deviceConfigReconcilerHelper) buildNodeAssignments(ctx context.Context, deviceConfigList *amdv1alpha1.DeviceConfigList) error {
	if deviceConfigList == nil {
		return nil
	}

	logger := log.FromContext(ctx)

	for _, devConfig := range deviceConfigList.Items {
		namespacedName := types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name}
		for _, node := range nodeReservationNames(&devConfig) {
			owners := dcrh.nodeAssignments[node]
			if owners == nil {
				owners = make(map[string]struct{})
				dcrh.nodeAssignments[node] = owners
			}
			owners[namespacedName.String()] = struct{}{}
			if len(owners) > 1 {
				logger.Error(fmt.Errorf("conflicting DeviceConfig reservations for node %s", node), "node assignment conflict detected during initialization", "DeviceConfig", namespacedName)
			}
		}
	}

	return nil
}

func (dcrh *deviceConfigReconcilerHelper) updateNodeAssignments(namespacedName string, nodes *v1.NodeList, isFinalizer bool) {
	if isFinalizer {
		if nodes != nil {
			for _, node := range nodes.Items {
				dcrh.removeNodeAssignment(node.Name, namespacedName)
			}
		} else {
			for node := range dcrh.nodeAssignments {
				dcrh.removeNodeAssignment(node, namespacedName)
			}
		}
		return
	}

	for node := range dcrh.nodeAssignments {
		dcrh.removeNodeAssignment(node, namespacedName)
	}
	for _, node := range nodes.Items {
		owners := dcrh.nodeAssignments[node.Name]
		if owners == nil {
			owners = make(map[string]struct{})
			dcrh.nodeAssignments[node.Name] = owners
		}
		owners[namespacedName] = struct{}{}
	}
}

func (dcrh *deviceConfigReconcilerHelper) removeNodeAssignment(node, namespacedName string) {
	owners := dcrh.nodeAssignments[node]
	delete(owners, namespacedName)
	if len(owners) == 0 {
		delete(dcrh.nodeAssignments, node)
	}
}

func nodeReservationNames(devConfig *amdv1alpha1.DeviceConfig) []string {
	nodes := make([]string, 0)
	if devConfig.Status.NodeReservationsInitialized {
		for node := range devConfig.Status.NodeReservations {
			nodes = append(nodes, node)
		}
	} else {
		for node := range devConfig.Status.NodeModuleStatus {
			nodes = append(nodes, node)
		}
	}
	sort.Strings(nodes)
	return nodes
}

func nodeListForReservations(reservations map[string]amdv1alpha1.NodeReservationStatus) *v1.NodeList {
	nodes := make([]v1.Node, 0, len(reservations))
	for name := range reservations {
		nodes = append(nodes, v1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].Name < nodes[j].Name })
	return &v1.NodeList{Items: nodes}
}

func (dcrh *deviceConfigReconcilerHelper) reserveNodeAssignments(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig, nodes *v1.NodeList) error {
	legacyCleanupNodes := map[string]struct{}{}
	if !devConfig.Status.NodeReservationsInitialized && isVFIOConfig(devConfig) {
		cleanup, err := dcrh.vfioCleanupNodes(ctx, devConfig, nodes)
		if err != nil {
			return fmt.Errorf("migrating legacy VFIO cleanup reservations: %w", err)
		}
		for _, node := range cleanup.Items {
			legacyCleanupNodes[node.Name] = struct{}{}
		}
	}

	reservations := make(map[string]amdv1alpha1.NodeReservationStatus)
	if devConfig.Status.NodeReservationsInitialized {
		for node, status := range devConfig.Status.NodeReservations {
			if status.KMMOwnership == "" {
				status.KMMOwnership = dcrh.kmmOwnershipForLegacyReservation(devConfig, node)
			}
			if dcrh.shouldUseKMMOperatorLevel(devConfig) || moduleStatusShowsKMM(devConfig.Status.NodeModuleStatus[node]) {
				status.KMMOwnership = amdv1alpha1.KMMOwnershipManaged
			}
			reservations[node] = status
		}
	} else {
		for node := range devConfig.Status.NodeModuleStatus {
			reservations[node] = amdv1alpha1.NodeReservationStatus{
				KMMOwnership: dcrh.kmmOwnershipForLegacyReservation(devConfig, node),
			}
		}
	}
	for node := range legacyCleanupNodes {
		status, ok := reservations[node]
		if !ok {
			status.KMMOwnership = dcrh.kmmOwnershipForLegacyReservation(devConfig, node)
		}
		status.VFIOCleanupPending = true
		reservations[node] = status
	}

	for _, node := range nodes.Items {
		if status, ok := reservations[node.Name]; ok {
			if status.KMMOwnership == "" {
				status.KMMOwnership = amdv1alpha1.KMMOwnershipUnknown
			}
			if dcrh.shouldUseKMMOperatorLevel(devConfig) || moduleStatusShowsKMM(devConfig.Status.NodeModuleStatus[node.Name]) {
				status.KMMOwnership = amdv1alpha1.KMMOwnershipManaged
			}
			reservations[node.Name] = status
		} else {
			reservations[node.Name] = amdv1alpha1.NodeReservationStatus{
				KMMOwnership: dcrh.kmmOwnershipForNewReservation(devConfig, node.Name),
			}
		}
	}
	observedNodes := make(map[string]v1.Node, len(nodes.Items))
	for _, node := range nodes.Items {
		observedNodes[node.Name] = node
	}
	for nodeName, status := range reservations {
		node, ok := observedNodes[nodeName]
		if !ok {
			current := &v1.Node{}
			err := dcrh.client.Get(ctx, types.NamespacedName{Name: nodeName}, current)
			if k8serrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return fmt.Errorf("refreshing selector labels for reserved node %s: %w", nodeName, err)
			}
			node = *current
		}
		status.KMMNodeLabels = maps.Clone(node.Labels)
		status.KMMNodeLabelsCaptured = true
		reservations[nodeName] = status
	}

	changed := !devConfig.Status.NodeReservationsInitialized || !nodeReservationsEqual(devConfig.Status.NodeReservations, reservations)
	devConfig.Status.NodeReservations = reservations
	devConfig.Status.NodeReservationsInitialized = true
	if changed {
		if err := dcrh.updateDeviceConfigStatus(ctx, devConfig); err != nil {
			return fmt.Errorf("persisting node reservations: %w", err)
		}
	}
	dcrh.updateNodeAssignments(types.NamespacedName{Namespace: devConfig.Namespace, Name: devConfig.Name}.String(), nodeListForReservations(reservations), false)
	return nil
}

func (dcrh *deviceConfigReconcilerHelper) setCondition(ctx context.Context, condition string, devConfig *amdv1alpha1.DeviceConfig, status metav1.ConditionStatus, reason string, message string) error {
	switch condition {
	case conditions.ConditionTypeReady:
		dcrh.conditionUpdater.SetReadyCondition(devConfig, status, reason, message)
		return dcrh.updateDeviceConfigStatus(ctx, devConfig)
	case conditions.ConditionTypeError:
		dcrh.conditionUpdater.SetErrorCondition(devConfig, status, reason, message)
		return dcrh.updateDeviceConfigStatus(ctx, devConfig)
	}
	return fmt.Errorf("condition %s not supported", condition)
}

func (dcrh *deviceConfigReconcilerHelper) deleteCondition(ctx context.Context, condition string, devConfig *amdv1alpha1.DeviceConfig) error {
	switch condition {
	case conditions.ConditionTypeReady:
		dcrh.conditionUpdater.DeleteReadyCondition(devConfig)
		return dcrh.updateDeviceConfigStatus(ctx, devConfig)
	case conditions.ConditionTypeError:
		dcrh.conditionUpdater.DeleteErrorCondition(devConfig)
		return dcrh.updateDeviceConfigStatus(ctx, devConfig)
	}
	return fmt.Errorf("condition %s not supported", condition)
}

func (dcrh *deviceConfigReconcilerHelper) validateDeviceConfig(ctx context.Context, devConfig *amdv1alpha1.DeviceConfig) []string {
	// Validate only if the spec has changed since the last successful validation
	if devConfig.Generation != devConfig.Status.ObservedGeneration {
		return dcrh.validator.ValidateDeviceConfigAll(ctx, dcrh.client, devConfig)
	}
	return nil
}
