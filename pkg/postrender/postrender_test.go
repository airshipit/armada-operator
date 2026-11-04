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

package postrender

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	armadav1 "opendev.org/airship/armada-operator/api/v1"
)

const manifests = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
  labels:
    component: api
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: api
          image: api:v1
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: worker
  labels:
    component: worker
spec:
  replicas: 1
  template:
    spec:
      containers:
        - name: worker
          image: worker:v1
`

const tolerationPatch = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: ignored
spec:
  template:
    spec:
      tolerations:
        - key: example.com/dedicated
          operator: Exists
`

const replicasJSONPatch = `- op: replace
  path: /spec/replicas
  value: 3
`

func spec(strategy string, patches ...armadav1.KustomizePatch) *armadav1.ArmadaChartSpec {
	return &armadav1.ArmadaChartSpec{
		PostRenderStrategy: strategy,
		PostRenderers: []armadav1.PostRenderer{
			{Kustomize: &armadav1.KustomizePostRenderer{Patches: patches}},
		},
	}
}

// render runs the post-renderer for s on manifests and returns the output
// objects by name.
func render(t *testing.T, s *armadav1.ArmadaChartSpec) map[string]*unstructured.Unstructured {
	t.Helper()
	pr, err := New(s)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	out, err := pr.Run(bytes.NewBufferString(manifests))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	objs := map[string]*unstructured.Unstructured{}
	for _, doc := range strings.Split(out.String(), "\n---\n") {
		data, err := yaml.YAMLToJSON([]byte(doc))
		if err != nil {
			t.Fatalf("convert output: %v", err)
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(data); err != nil {
			t.Fatalf("unmarshal output: %v", err)
		}
		objs[u.GetName()] = u
	}
	if len(objs) != 2 {
		t.Fatalf("expected 2 objects, got %d:\n%s", len(objs), out.String())
	}
	return objs
}

func hasToleration(t *testing.T, u *unstructured.Unstructured) bool {
	t.Helper()
	tolerations, _, err := unstructured.NestedSlice(u.Object, "spec", "template", "spec", "tolerations")
	if err != nil {
		t.Fatalf("read tolerations: %v", err)
	}
	return len(tolerations) == 1
}

func replicas(t *testing.T, u *unstructured.Unstructured) int64 {
	t.Helper()
	n, _, err := unstructured.NestedInt64(u.Object, "spec", "replicas")
	if err != nil {
		t.Fatalf("read replicas: %v", err)
	}
	return n
}

func TestStrategicMergePatchSelectedByTarget(t *testing.T) {
	objs := render(t, spec("", armadav1.KustomizePatch{
		Patch:  tolerationPatch,
		Target: &armadav1.KustomizeSelector{Kind: "Deployment", Name: "worker"},
	}))
	if hasToleration(t, objs["api"]) {
		t.Error("api was patched, but the target selects worker only")
	}
	if !hasToleration(t, objs["worker"]) {
		t.Error("worker was not patched")
	}
}

func TestStrategicMergePatchSelectedByLabelSelector(t *testing.T) {
	objs := render(t, spec("", armadav1.KustomizePatch{
		Patch:  tolerationPatch,
		Target: &armadav1.KustomizeSelector{Kind: "Deployment", LabelSelector: "component=api"},
	}))
	if !hasToleration(t, objs["api"]) {
		t.Error("api was not patched")
	}
	if hasToleration(t, objs["worker"]) {
		t.Error("worker was patched, but the label selector selects api only")
	}
}

func TestStrategicMergePatchWithoutTarget(t *testing.T) {
	objs := render(t, spec("", armadav1.KustomizePatch{
		Patch: strings.Replace(tolerationPatch, "name: ignored", "name: api", 1),
	}))
	if !hasToleration(t, objs["api"]) {
		t.Error("api was not patched")
	}
	if hasToleration(t, objs["worker"]) {
		t.Error("worker was patched, but the patch names api")
	}
}

func TestJSON6902Patch(t *testing.T) {
	objs := render(t, spec("", armadav1.KustomizePatch{
		Patch:  replicasJSONPatch,
		Target: &armadav1.KustomizeSelector{Kind: "Deployment", Name: "api"},
	}))
	if got := replicas(t, objs["api"]); got != 3 {
		t.Errorf("api replicas = %d, want 3", got)
	}
	if got := replicas(t, objs["worker"]); got != 1 {
		t.Errorf("worker replicas = %d, want 1", got)
	}
}

func TestPostRenderersRunInOrder(t *testing.T) {
	s := &armadav1.ArmadaChartSpec{
		PostRenderers: []armadav1.PostRenderer{
			{Kustomize: &armadav1.KustomizePostRenderer{Patches: []armadav1.KustomizePatch{{
				Patch:  replicasJSONPatch,
				Target: &armadav1.KustomizeSelector{Name: "api"},
			}}}},
			{Kustomize: &armadav1.KustomizePostRenderer{Patches: []armadav1.KustomizePatch{{
				// Only matches once the first post-renderer has set 3 replicas.
				Patch:  "- op: test\n  path: /spec/replicas\n  value: 3\n- op: replace\n  path: /spec/replicas\n  value: 5\n",
				Target: &armadav1.KustomizeSelector{Name: "api"},
			}}}},
		},
	}
	objs := render(t, s)
	if got := replicas(t, objs["api"]); got != 5 {
		t.Errorf("api replicas = %d, want 5", got)
	}
}

// TestConcurrentRuns mirrors the controller, which reconciles several
// ArmadaCharts at once. Run it with -race.
func TestConcurrentRuns(t *testing.T) {
	s := spec("", armadav1.KustomizePatch{
		Patch:  tolerationPatch,
		Target: &armadav1.KustomizeSelector{Kind: "Deployment", LabelSelector: "component=api"},
	})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pr, err := New(s)
			if err == nil {
				_, err = pr.Run(bytes.NewBufferString(manifests))
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func TestRunErrorIsPostRenderError(t *testing.T) {
	pr, err := New(spec("", armadav1.KustomizePatch{
		Patch: strings.Replace(tolerationPatch, "name: ignored", "name: missing", 1),
	}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = pr.Run(bytes.NewBufferString(manifests))
	if err == nil {
		t.Fatal("expected an error for a patch whose resource is not rendered")
	}
	// Helm wraps post-render errors with %w.
	wrapped := fmt.Errorf("error while running post render on manifests: %w", err)
	if !IsError(wrapped) {
		t.Errorf("IsError(%v) = false, want true", wrapped)
	}
	if !strings.Contains(err.Error(), "missing") {
		t.Errorf("error %q does not name the missing resource", err)
	}
}

func TestNewWithoutPatchesReturnsNil(t *testing.T) {
	tests := []struct {
		name string
		spec *armadav1.ArmadaChartSpec
	}{
		{name: "nil spec", spec: nil},
		{name: "no post_renderers", spec: &armadav1.ArmadaChartSpec{}},
		{name: "no kustomize", spec: &armadav1.ArmadaChartSpec{PostRenderers: []armadav1.PostRenderer{{}}}},
		{name: "no patches", spec: spec(armadav1.PostRenderStrategySeparate)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pr, err := New(tt.spec)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if pr != nil {
				t.Errorf("New returned %T, want nil so Helm skips post-rendering", pr)
			}
			if d := Digest(tt.spec); d != "" {
				t.Errorf("Digest = %q, want empty", d)
			}
		})
	}
}

func TestNewValidatesPatches(t *testing.T) {
	deployment := &armadav1.KustomizeSelector{Kind: "Deployment"}
	tests := []struct {
		name     string
		strategy string
		patch    armadav1.KustomizePatch
		wantErr  string
	}{
		{
			name:    "not YAML",
			patch:   armadav1.KustomizePatch{Patch: "kind: [", Target: deployment},
			wantErr: "unable to parse patch",
		},
		{
			name:    "whitespace only",
			patch:   armadav1.KustomizePatch{Patch: " \n"},
			wantErr: "patch is empty",
		},
		{
			name:    "JSON6902 without target",
			patch:   armadav1.KustomizePatch{Patch: replicasJSONPatch},
			wantErr: "requires a target",
		},
		{
			name:     "untargeted strategic merge patch with separate",
			strategy: armadav1.PostRenderStrategySeparate,
			patch:    armadav1.KustomizePatch{Patch: tolerationPatch},
			wantErr:  "requires a target",
		},
		{
			name: "targeted strategic merge patch with several documents",
			patch: armadav1.KustomizePatch{
				Patch:  tolerationPatch + "---\n" + strings.Replace(tolerationPatch, "ignored", "other", 1),
				Target: deployment,
			},
			wantErr: "single document",
		},
		{
			name:     "targeted strategic merge patch with separate",
			strategy: armadav1.PostRenderStrategySeparate,
			patch:    armadav1.KustomizePatch{Patch: tolerationPatch, Target: deployment},
		},
		{
			name:  "untargeted strategic merge patch with nohooks",
			patch: armadav1.KustomizePatch{Patch: tolerationPatch},
		},
		{
			name:  "JSON6902 patch as JSON",
			patch: armadav1.KustomizePatch{Patch: `[{"op": "remove", "path": "/spec/replicas"}]`, Target: deployment},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(spec(tt.strategy, tt.patch))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("New: unexpected error %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("New: expected error containing %q", tt.wantErr)
			}
			if !IsError(err) {
				t.Errorf("New error %T is not a post-render *Error", err)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("New error %q does not contain %q", err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), "post_renderers[0].kustomize.patches[0]") {
				t.Errorf("New error %q does not locate the patch", err)
			}
		})
	}
}

func TestDigest(t *testing.T) {
	patch := armadav1.KustomizePatch{Patch: tolerationPatch, Target: &armadav1.KustomizeSelector{Kind: "Deployment"}}
	base := Digest(spec("", patch))

	if !strings.HasPrefix(base, "sha256:") {
		t.Fatalf("Digest = %q, want sha256: prefix", base)
	}
	if got := Digest(spec("", patch)); got != base {
		t.Errorf("Digest is not stable: %q != %q", got, base)
	}
	if got := Digest(spec(armadav1.PostRenderStrategyNoHooks, patch)); got != base {
		t.Errorf("explicit nohooks digest %q differs from the default %q", got, base)
	}
	if got := Digest(spec(armadav1.PostRenderStrategySeparate, patch)); got == base {
		t.Error("changing the strategy did not change the digest")
	}
	changed := patch
	changed.Target = &armadav1.KustomizeSelector{Kind: "StatefulSet"}
	if got := Digest(spec("", changed)); got == base {
		t.Error("changing the target did not change the digest")
	}
}
