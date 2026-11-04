/*
Copyright 2026.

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

package v1

import (
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

func ptr[T any](v T) *T {
	return &v
}

func TestGetPostRenderStrategy(t *testing.T) {
	tests := []struct {
		name     string
		strategy string
		want     string
	}{
		{name: "unset", strategy: "", want: PostRenderStrategyNoHooks},
		{name: "combined", strategy: PostRenderStrategyCombined, want: PostRenderStrategyCombined},
		{name: "separate", strategy: PostRenderStrategySeparate, want: PostRenderStrategySeparate},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := ArmadaChartSpec{PostRenderStrategy: tt.strategy}
			if got := spec.GetPostRenderStrategy(); got != tt.want {
				t.Errorf("GetPostRenderStrategy() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetForceConflicts(t *testing.T) {
	tests := []struct {
		name  string
		value *bool
		want  bool
	}{
		{name: "unset", value: nil, want: true},
		{name: "true", value: ptr(true), want: true},
		{name: "false", value: ptr(false), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := ArmadaChartSpec{ForceConflicts: tt.value}
			if got := spec.GetForceConflicts(); got != tt.want {
				t.Errorf("GetForceConflicts() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetServerSideApply(t *testing.T) {
	tests := []struct {
		name        string
		value       *bool
		wantInstall bool
		wantUpgrade string
	}{
		{name: "unset", value: nil, wantInstall: true, wantUpgrade: "auto"},
		{name: "true", value: ptr(true), wantInstall: true, wantUpgrade: "true"},
		{name: "false", value: ptr(false), wantInstall: false, wantUpgrade: "false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := ArmadaChartSpec{ServerSideApply: tt.value}
			if got := spec.GetInstallServerSideApply(); got != tt.wantInstall {
				t.Errorf("GetInstallServerSideApply() = %v, want %v", got, tt.wantInstall)
			}
			if got := spec.GetUpgradeServerSideApply(); got != tt.wantUpgrade {
				t.Errorf("GetUpgradeServerSideApply() = %q, want %q", got, tt.wantUpgrade)
			}
		})
	}
}

func TestGetMaxHistory(t *testing.T) {
	tests := []struct {
		name  string
		value *int
		want  int
	}{
		{name: "unset", value: nil, want: DefaultMaxHistory},
		{name: "zero means unlimited", value: ptr(0), want: 0},
		{name: "explicit", value: ptr(3), want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upgrade := ArmadaChartUpgrade{MaxHistory: tt.value}
			if got := upgrade.GetMaxHistory(); got != tt.want {
				t.Errorf("GetMaxHistory() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestExplicitZeroValuesSurviveConversion guards against explicit false and 0
// being dropped on the way to the API server, where the CRD defaults would
// then turn them back into true and 10. armada-go parses documents with
// sigs.k8s.io/yaml and converts them with runtime.DefaultUnstructuredConverter.
func TestExplicitZeroValuesSurviveConversion(t *testing.T) {
	doc := []byte(`
force_conflicts: false
server_side_apply: false
upgrade:
  max_history: 0
`)
	var spec ArmadaChartSpec
	if err := yaml.Unmarshal(doc, &spec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&ArmadaChart{Spec: spec})
	if err != nil {
		t.Fatalf("ToUnstructured: %v", err)
	}
	data := obj["data"].(map[string]interface{})

	if v, ok := data["force_conflicts"]; !ok || v != false {
		t.Errorf("force_conflicts = %v (present %v), want false", v, ok)
	}
	if v, ok := data["server_side_apply"]; !ok || v != false {
		t.Errorf("server_side_apply = %v (present %v), want false", v, ok)
	}
	upgrade := data["upgrade"].(map[string]interface{})
	if v, ok := upgrade["max_history"]; !ok || v != int64(0) {
		t.Errorf("upgrade.max_history = %v (%T, present %v), want 0", v, v, ok)
	}
}

func TestPostRenderersRoundTrip(t *testing.T) {
	doc := []byte(`
post_render_strategy: separate
post_renderers:
  - kustomize:
      patches:
        - target:
            kind: Deployment
            labelSelector: application=keystone
            annotationSelector: example.com/patch=true
          patch: |
            - op: add
              path: /spec/replicas
              value: 3
`)
	var spec ArmadaChartSpec
	if err := yaml.Unmarshal(doc, &spec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if spec.GetPostRenderStrategy() != PostRenderStrategySeparate {
		t.Errorf("strategy = %q, want %q", spec.GetPostRenderStrategy(), PostRenderStrategySeparate)
	}
	if len(spec.PostRenderers) != 1 || spec.PostRenderers[0].Kustomize == nil ||
		len(spec.PostRenderers[0].Kustomize.Patches) != 1 {
		t.Fatalf("unexpected post_renderers: %+v", spec.PostRenderers)
	}
	patch := spec.PostRenderers[0].Kustomize.Patches[0]
	if patch.Target == nil || patch.Target.Kind != "Deployment" ||
		patch.Target.LabelSelector != "application=keystone" ||
		patch.Target.AnnotationSelector != "example.com/patch=true" {
		t.Errorf("unexpected target: %+v", patch.Target)
	}
	if patch.Patch == "" {
		t.Error("patch text is empty")
	}

	out, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back ArmadaChartSpec
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("unmarshal round trip: %v", err)
	}
	got := back.PostRenderers[0].Kustomize.Patches[0]
	if got.Patch != patch.Patch || got.Target == nil || *got.Target != *patch.Target {
		t.Errorf("round trip changed patch: got %+v, want %+v", got, patch)
	}
}
