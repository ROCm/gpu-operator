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

package conditions

import (
	"fmt"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Condition Type
const (
	ConditionTypeReady = "Ready"
	ConditionTypeError = "Error"
)

// Condition Reason
const (
	// ValidationError is the reason for all validation errors
	ValidationError = "ValidationError"
	// ErrorStatus is the generic error state
	ErrorStatus = "Error"
	// ReadyStatus represents operator in ready and healthy state
	ReadyStatus = "OperatorReady"
	// NoMatchingNodes indicates no cluster nodes match the DeviceConfig selector
	NoMatchingNodes = "NoMatchingNodes"
	// DriverNotReady indicates the driver is not yet built/loaded on all targeted nodes
	DriverNotReady = "DriverNotReady"
	// DevicePluginNotReady indicates the device plugin is not yet available on all targeted nodes
	DevicePluginNotReady = "DevicePluginNotReady"
)

// componentReady reports whether a workload is available on every node it targets.
// A workload that targets zero nodes is not considered ready.
func componentReady(s amdv1alpha1.DeploymentStatus) bool {
	return s.DesiredNumber > 0 && s.AvailableNumber >= s.DesiredNumber
}

// UpdateReadyFromStatus derives the Ready condition from the observed component status,
// so that Ready=True means the workloads are actually up, not just that a reconcile succeeded.
// driverManaged must be true when the operator manages the driver via KMM.
// If the Error condition is True, Ready is left untouched, because the error path owns it.
func UpdateReadyFromStatus(devConfig *amdv1alpha1.DeviceConfig, driverManaged bool) {
	if errCond := findCondition(devConfig.Status.Conditions, ConditionTypeError); errCond != nil && errCond.Status == metav1.ConditionTrue {
		return
	}
	status, reason, message := metav1.ConditionTrue, ReadyStatus, ""
	switch d, dp := devConfig.Status.Drivers, devConfig.Status.DevicePlugin; {
	case driverManaged && !componentReady(d):
		status, reason = metav1.ConditionFalse, DriverNotReady
		message = fmt.Sprintf("driver available on %d/%d nodes", d.AvailableNumber, d.DesiredNumber)
	case devConfig.Spec.DevicePlugin.IsEnabled() && !componentReady(dp):
		status, reason = metav1.ConditionFalse, DevicePluginNotReady
		message = fmt.Sprintf("device plugin available on %d/%d nodes", dp.AvailableNumber, dp.DesiredNumber)
	}
	setCondition(devConfig, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	})
}

type ConditionManager struct{}

func NewDeviceConfigConditionMgr() ConditionUpdater {
	return &ConditionManager{}
}

func (cm *ConditionManager) SetReadyCondition(cr any, status metav1.ConditionStatus, reason, message string) {
	devConfig := cr.(*amdv1alpha1.DeviceConfig)
	setCondition(devConfig, metav1.Condition{
		Type:               ConditionTypeReady,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	})
}

func (cm *ConditionManager) GetReadyCondition(cr any) *metav1.Condition {
	devConfig := cr.(*amdv1alpha1.DeviceConfig)
	return findCondition(devConfig.Status.Conditions, ConditionTypeReady)
}

func (cm *ConditionManager) SetErrorCondition(cr any, status metav1.ConditionStatus, reason string, message string) {
	devConfig := cr.(*amdv1alpha1.DeviceConfig)
	setCondition(devConfig, metav1.Condition{
		Type:               ConditionTypeError,
		Status:             status,
		LastTransitionTime: metav1.Now(),
		Reason:             reason,
		Message:            message,
	})
}

func (cm *ConditionManager) DeleteReadyCondition(cr any) {
	devConfig := cr.(*amdv1alpha1.DeviceConfig)
	deleteCondition(&devConfig.Status.Conditions, ConditionTypeReady)
}

func (cm *ConditionManager) DeleteErrorCondition(cr any) {
	devConfig := cr.(*amdv1alpha1.DeviceConfig)
	deleteCondition(&devConfig.Status.Conditions, ConditionTypeError)
}

func setCondition(devConfig *amdv1alpha1.DeviceConfig, newCondition metav1.Condition) {
	existingCondition := findCondition(devConfig.Status.Conditions, newCondition.Type)

	if existingCondition != nil {
		if existingCondition.Status == newCondition.Status {
			newCondition.LastTransitionTime = existingCondition.LastTransitionTime
		}
		*existingCondition = newCondition
	} else {
		devConfig.Status.Conditions = append(devConfig.Status.Conditions, newCondition)
	}
}

func findCondition(conditions []metav1.Condition, conditionType string) *metav1.Condition {
	for i := range conditions {
		if conditions[i].Type == conditionType {
			return &conditions[i]
		}
	}

	return nil
}

func deleteCondition(conditions *[]metav1.Condition, conditionType string) {
	var updatedConditions []metav1.Condition
	for _, condition := range *conditions {
		if condition.Type != conditionType {
			updatedConditions = append(updatedConditions, condition)
		}
	}
	*conditions = updatedConditions
}
