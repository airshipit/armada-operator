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

package runner

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	armadav1 "opendev.org/airship/armada-operator/api/v1"
	"opendev.org/airship/armada-operator/pkg/postrender"
)

const testNamespace = "test"

const configMapTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: dup
data:
  a: "1"
`

const hookTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: dup
  annotations:
    helm.sh/hook: pre-install,pre-upgrade
data:
  a: "1"
`

const configMapPatch = `apiVersion: v1
kind: ConfigMap
metadata:
  name: dup
data:
  b: patched
`

// newTestRunner returns a Runner backed by a fake kube client and in-memory
// release storage.
func newTestRunner(t *testing.T) *Runner {
	t.Helper()
	mem := driver.NewMemory()
	mem.SetNamespace(testNamespace)
	cfg := action.NewConfiguration()
	cfg.Releases = storage.Init(mem)
	cfg.KubeClient = &kubefake.PrintingKubeClient{Out: io.Discard}
	cfg.Capabilities = common.DefaultCapabilities
	return &Runner{
		config:    cfg,
		logBuffer: NewLogBuffer(NewDebugLog(logr.Discard()), defaultBufferSize),
	}
}

func testChart(templates ...string) *chart.Chart {
	c := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "test", Version: "0.1.0"},
	}
	for i, tpl := range templates {
		c.Templates = append(c.Templates, &common.File{
			Name: "templates/t" + string(rune('a'+i)) + ".yaml",
			Data: []byte(tpl),
		})
	}
	return c
}

func testArmadaChart(spec armadav1.ArmadaChartSpec) armadav1.ArmadaChart {
	spec.Namespace = testNamespace
	return armadav1.ArmadaChart{
		ObjectMeta: metav1.ObjectMeta{Name: "release", Namespace: testNamespace},
		Spec:       spec,
	}
}

func withPatch(spec armadav1.ArmadaChartSpec, patch armadav1.KustomizePatch) armadav1.ArmadaChartSpec {
	spec.PostRenderers = []armadav1.PostRenderer{
		{Kustomize: &armadav1.KustomizePostRenderer{Patches: []armadav1.KustomizePatch{patch}}},
	}
	return spec
}

var dupTarget = &armadav1.KustomizeSelector{Kind: "ConfigMap", Name: "dup"}

func history(t *testing.T, r *Runner) []*release.Release {
	t.Helper()
	revs, err := r.config.Releases.History("release")
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	out := make([]*release.Release, 0, len(revs))
	for _, rev := range revs {
		out = append(out, rev.(*release.Release))
	}
	return out
}

func TestNoPostRenderersRendersAsBefore(t *testing.T) {
	ctx := context.Background()
	chrt := testChart(configMapTemplate)

	rel, err := newTestRunner(t).Install(ctx, testArmadaChart(armadav1.ArmadaChartSpec{}), chrt, nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	// The install action as configured before post-renderers were added.
	ref := newTestRunner(t)
	install := action.NewInstall(ref.config)
	install.ReleaseName = "release"
	install.Namespace = testNamespace
	install.DisableOpenAPIValidation = true
	install.CreateNamespace = true
	install.ForceConflicts = true
	refReli, err := install.RunWithContext(ctx, chrt, nil)
	if err != nil {
		t.Fatalf("reference install: %v", err)
	}

	if want := refReli.(*release.Release).Manifest; rel.Manifest != want {
		t.Errorf("manifest differs from an install without post-renderers:\ngot:\n%s\nwant:\n%s", rel.Manifest, want)
	}
}

func TestPostRendererPatchesManifest(t *testing.T) {
	r := newTestRunner(t)
	ac := testArmadaChart(withPatch(armadav1.ArmadaChartSpec{}, armadav1.KustomizePatch{Patch: configMapPatch}))

	rel, err := r.Install(context.Background(), ac, testChart(configMapTemplate), nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if !strings.Contains(rel.Manifest, "b: patched") {
		t.Errorf("manifest was not patched:\n%s", rel.Manifest)
	}
}

// TestPostRenderStrategies installs a chart that declares the same resource
// as a hook and as a regular template.
func TestPostRenderStrategies(t *testing.T) {
	tests := []struct {
		strategy        string
		wantErr         bool
		wantHookPatched bool
	}{
		{strategy: armadav1.PostRenderStrategyCombined, wantErr: true},
		{strategy: armadav1.PostRenderStrategyNoHooks, wantHookPatched: false},
		{strategy: armadav1.PostRenderStrategySeparate, wantHookPatched: true},
	}
	for _, tt := range tests {
		t.Run(tt.strategy, func(t *testing.T) {
			spec := withPatch(armadav1.ArmadaChartSpec{PostRenderStrategy: tt.strategy},
				armadav1.KustomizePatch{Patch: configMapPatch, Target: dupTarget})
			r := newTestRunner(t)

			rel, err := r.Install(context.Background(), testArmadaChart(spec), testChart(configMapTemplate, hookTemplate), nil)
			if tt.wantErr {
				if err == nil {
					t.Fatal("Install succeeded, but wanted a duplicate resource error from kustomize")
				}
				if !postrender.IsError(err) {
					t.Errorf("error %v is not a post-render error", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Install: %v", err)
			}
			if !strings.Contains(rel.Manifest, "b: patched") {
				t.Errorf("regular template was not patched:\n%s", rel.Manifest)
			}
			if len(rel.Hooks) != 1 {
				t.Fatalf("got %d hooks, want 1", len(rel.Hooks))
			}
			if got := strings.Contains(rel.Hooks[0].Manifest, "b: patched"); got != tt.wantHookPatched {
				t.Errorf("hook patched = %v, want %v:\n%s", got, tt.wantHookPatched, rel.Hooks[0].Manifest)
			}
		})
	}
}

func TestPostRenderDisabled(t *testing.T) {
	spec := withPatch(armadav1.ArmadaChartSpec{PostRenderStrategy: armadav1.PostRenderStrategyDisabled},
		armadav1.KustomizePatch{Patch: configMapPatch, Target: dupTarget})
	r := newTestRunner(t)

	rel, err := r.Install(context.Background(), testArmadaChart(spec), testChart(configMapTemplate), nil)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if strings.Contains(rel.Manifest, "b: patched") {
		t.Errorf("post-rendered not disabled, configmap patched:\n%s", rel.Manifest)
	}
}


func TestMaxHistory(t *testing.T) {
	tests := []struct {
		name       string
		maxHistory *int
		upgrades   int
		want       int
	}{
		{name: "explicit limit", maxHistory: ptr(2), upgrades: 4, want: 2},
		{name: "default", maxHistory: nil, upgrades: armadav1.DefaultMaxHistory + 2, want: armadav1.DefaultMaxHistory},
		{name: "unlimited", maxHistory: ptr(0), upgrades: armadav1.DefaultMaxHistory + 2, want: armadav1.DefaultMaxHistory + 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			r := newTestRunner(t)
			ac := testArmadaChart(armadav1.ArmadaChartSpec{
				Upgrade: armadav1.ArmadaChartUpgrade{MaxHistory: tt.maxHistory},
			})
			chrt := testChart(configMapTemplate)
			if _, err := r.Install(ctx, ac, chrt, nil); err != nil {
				t.Fatalf("Install: %v", err)
			}
			for i := 0; i < tt.upgrades; i++ {
				if _, err := r.Upgrade(ctx, ac, chrt, nil); err != nil {
					t.Fatalf("Upgrade %d: %v", i, err)
				}
			}
			if got := len(history(t, r)); got != tt.want {
				t.Errorf("stored revisions = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestServerSideApply(t *testing.T) {
	tests := []struct {
		name            string
		installSSA      *bool
		upgradeSSA      *bool
		wantApplyMethod string
	}{
		{name: "unset keeps client-side apply", installSSA: ptr(false), upgradeSSA: nil, wantApplyMethod: "csa"},
		{name: "unset keeps server-side apply", installSSA: nil, upgradeSSA: nil, wantApplyMethod: "ssa"},
		{name: "true switches to server-side apply", installSSA: ptr(false), upgradeSSA: ptr(true), wantApplyMethod: "ssa"},
		{name: "false switches to client-side apply", installSSA: nil, upgradeSSA: ptr(false), wantApplyMethod: "csa"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			r := newTestRunner(t)
			chrt := testChart(configMapTemplate)
			if _, err := r.Install(ctx, testArmadaChart(armadav1.ArmadaChartSpec{ServerSideApply: tt.installSSA}), chrt, nil); err != nil {
				t.Fatalf("Install: %v", err)
			}
			rel, err := r.Upgrade(ctx, testArmadaChart(armadav1.ArmadaChartSpec{ServerSideApply: tt.upgradeSSA}), chrt, nil)
			if err != nil {
				t.Fatalf("Upgrade: %v", err)
			}
			if rel.ApplyMethod != tt.wantApplyMethod {
				t.Errorf("apply method = %q, want %q", rel.ApplyMethod, tt.wantApplyMethod)
			}
		})
	}
}

// TestForceConflictsOnlyWithServerSideApply covers the Helm SDK rejecting
// ForceConflicts without server-side apply ("forceConflicts enabled when
// serverSideApply disabled"). The fake kube client does not enforce this,
// so the configured actions are checked instead.
func TestForceConflictsOnlyWithServerSideApply(t *testing.T) {
	ctx := context.Background()
	r := newTestRunner(t)
	chrt := testChart(configMapTemplate)
	if _, err := r.Install(ctx, testArmadaChart(armadav1.ArmadaChartSpec{ServerSideApply: ptr(false)}), chrt, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}

	tests := []struct {
		name string
		spec armadav1.ArmadaChartSpec
		want bool
	}{
		{name: "auto after client-side revision", spec: armadav1.ArmadaChartSpec{}, want: false},
		{name: "explicit server-side apply", spec: armadav1.ArmadaChartSpec{ServerSideApply: ptr(true)}, want: true},
		{name: "force_conflicts false", spec: armadav1.ArmadaChartSpec{ServerSideApply: ptr(true), ForceConflicts: ptr(false)}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			upgrade, err := r.prepareUpgrade(testArmadaChart(tt.spec))
			if err != nil {
				t.Fatalf("prepareUpgrade: %v", err)
			}
			if upgrade.ForceConflicts != tt.want {
				t.Errorf("upgrade ForceConflicts = %v, want %v", upgrade.ForceConflicts, tt.want)
			}
		})
	}

	install, err := r.prepareInstall(testArmadaChart(armadav1.ArmadaChartSpec{ServerSideApply: ptr(false)}))
	if err != nil {
		t.Fatalf("prepareInstall: %v", err)
	}
	if install.ForceConflicts {
		t.Error("install ForceConflicts = true with server_side_apply false")
	}
}

func TestReleaseLabels(t *testing.T) {
	ctx := context.Background()
	r := newTestRunner(t)
	chrt := testChart(configMapTemplate)

	if _, err := r.Install(ctx, testArmadaChart(armadav1.ArmadaChartSpec{
		ReleaseLabels: map[string]string{"keep": "1", "drop": "1"},
	}), chrt, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	rel, err := r.Upgrade(ctx, testArmadaChart(armadav1.ArmadaChartSpec{
		ReleaseLabels: map[string]string{"keep": "2"},
	}), chrt, nil)
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if rel.Labels["keep"] != "2" {
		t.Errorf("label keep = %q, want 2", rel.Labels["keep"])
	}
	if v, ok := rel.Labels["drop"]; ok {
		t.Errorf("label drop = %q, want it removed", v)
	}
}

func TestUpgradeLabelsSkipSystemLabels(t *testing.T) {
	last := &release.Release{Labels: map[string]string{"name": "release", "owner": "helm", "status": "deployed", "custom": "x"}}
	got := upgradeLabels(nil, last)
	if len(got) != 1 || got["custom"] != "null" {
		t.Errorf("upgradeLabels = %v, want only custom=null", got)
	}
}

// TestPostRenderErrorLeavesReleaseUnchanged covers the operator's rule that
// a post-render error happens before anything is sent to Kubernetes.
func TestPostRenderErrorLeavesReleaseUnchanged(t *testing.T) {
	ctx := context.Background()
	r := newTestRunner(t)
	chrt := testChart(configMapTemplate)
	if _, err := r.Install(ctx, testArmadaChart(armadav1.ArmadaChartSpec{}), chrt, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}

	// Valid syntax, but the patched resource is not rendered by the chart.
	bad := testArmadaChart(withPatch(armadav1.ArmadaChartSpec{}, armadav1.KustomizePatch{
		Patch: strings.Replace(configMapPatch, "name: dup", "name: missing", 1),
	}))

	if err := r.PreflightUpgrade(ctx, bad, chrt, nil); !postrender.IsError(err) {
		t.Errorf("PreflightUpgrade error = %v, want a post-render error", err)
	}
	_, err := r.Upgrade(ctx, bad, chrt, nil)
	if !postrender.IsError(err) {
		t.Errorf("Upgrade error = %v, want a post-render error", err)
	}
	var actionErr *ActionError
	if !errors.As(err, &actionErr) {
		t.Errorf("Upgrade error %T is not an *ActionError", err)
	}

	revs := history(t, r)
	if len(revs) != 1 || revs[0].Version != 1 || revs[0].Info.Status != "deployed" {
		t.Errorf("release changed: %d revisions, last %+v", len(revs), revs[len(revs)-1].Info)
	}
}

func TestPreflightUpgradeDoesNotCreateRevision(t *testing.T) {
	ctx := context.Background()
	r := newTestRunner(t)
	chrt := testChart(configMapTemplate)
	if _, err := r.Install(ctx, testArmadaChart(armadav1.ArmadaChartSpec{}), chrt, nil); err != nil {
		t.Fatalf("Install: %v", err)
	}
	good := testArmadaChart(withPatch(armadav1.ArmadaChartSpec{}, armadav1.KustomizePatch{Patch: configMapPatch}))
	if err := r.PreflightUpgrade(ctx, good, chrt, nil); err != nil {
		t.Fatalf("PreflightUpgrade: %v", err)
	}
	if got := len(history(t, r)); got != 1 {
		t.Errorf("stored revisions = %d after a dry run, want 1", got)
	}
}

func ptr[T any](v T) *T {
	return &v
}
