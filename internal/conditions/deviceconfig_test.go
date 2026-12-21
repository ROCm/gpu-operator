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
	"testing"

	amdv1alpha1 "github.com/ROCm/gpu-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestUpdateReadyFromStatus(t *testing.T) {
	enabled, disabled := true, false
	ready := amdv1alpha1.DeploymentStatus{DesiredNumber: 2, AvailableNumber: 2}
	partial := amdv1alpha1.DeploymentStatus{DesiredNumber: 2, AvailableNumber: 1}
	none := amdv1alpha1.DeploymentStatus{}

	tests := []struct {
		name          string
		driverManaged bool
		devicePlugin  *bool
		drivers       amdv1alpha1.DeploymentStatus
		dp            amdv1alpha1.DeploymentStatus
		errorTrue     bool
		wantStatus    metav1.ConditionStatus
		wantReason    string
	}{
		{"all ready", true, &enabled, ready, ready, false, metav1.ConditionTrue, ReadyStatus},
		{"driver building", true, &enabled, partial, ready, false, metav1.ConditionFalse, DriverNotReady},
		{"driver not scheduled yet", true, &enabled, none, ready, false, metav1.ConditionFalse, DriverNotReady},
		{"driver not managed", false, &enabled, none, ready, false, metav1.ConditionTrue, ReadyStatus},
		{"device plugin starting", true, &enabled, ready, partial, false, metav1.ConditionFalse, DevicePluginNotReady},
		{"device plugin disabled", true, &disabled, ready, none, false, metav1.ConditionTrue, ReadyStatus},
		{"nothing managed", false, &disabled, none, none, false, metav1.ConditionTrue, ReadyStatus},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dc := &amdv1alpha1.DeviceConfig{}
			dc.Spec.DevicePlugin.EnableDevicePlugin = tt.devicePlugin
			dc.Status.Drivers, dc.Status.DevicePlugin = tt.drivers, tt.dp
			UpdateReadyFromStatus(dc, tt.driverManaged)
			got := findCondition(dc.Status.Conditions, ConditionTypeReady)
			if got == nil || got.Status != tt.wantStatus || got.Reason != tt.wantReason {
				t.Fatalf("got %+v, want status=%s reason=%s", got, tt.wantStatus, tt.wantReason)
			}
		})
	}
}

func TestUpdateReadyFromStatusKeepsReadyOnError(t *testing.T) {
	dc := &amdv1alpha1.DeviceConfig{}
	dc.Status.Conditions = []metav1.Condition{
		{Type: ConditionTypeError, Status: metav1.ConditionTrue, Reason: ValidationError},
		{Type: ConditionTypeReady, Status: metav1.ConditionFalse, Reason: ValidationError},
	}
	UpdateReadyFromStatus(dc, false)
	got := findCondition(dc.Status.Conditions, ConditionTypeReady)
	if got.Status != metav1.ConditionFalse || got.Reason != ValidationError {
		t.Fatalf("Ready must not be changed while Error=True, got %+v", got)
	}
}

func TestUpdateReadyFromStatusKeepsTransitionTime(t *testing.T) {
	dc := &amdv1alpha1.DeviceConfig{}
	UpdateReadyFromStatus(dc, false)
	first := findCondition(dc.Status.Conditions, ConditionTypeReady).LastTransitionTime
	UpdateReadyFromStatus(dc, false)
	if got := findCondition(dc.Status.Conditions, ConditionTypeReady).LastTransitionTime; !got.Equal(&first) {
		t.Fatalf("LastTransitionTime changed without a status transition: %v -> %v", first, got)
	}
}
