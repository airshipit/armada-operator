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

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	release "helm.sh/helm/v4/pkg/release/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	armadav1 "opendev.org/airship/armada-operator/api/v1"
	"opendev.org/airship/armada-operator/pkg/postrender"
	"opendev.org/airship/armada-operator/pkg/runner"
)

// helmPostRenderError builds a post-render error as returned by the runner:
// a post-render *Error wrapped by Helm and then by runner.ActionError.
func helmPostRenderError(msg string) error {
	return &runner.ActionError{
		Err: fmt.Errorf("error while running post render on manifests: %w", &postrender.Error{Err: errors.New(msg)}),
	}
}

func TestUpgradeFailureActionFor(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want upgradeFailureAction
	}{
		{
			name: "post-render error",
			err:  helmPostRenderError("no resource matches strategic merge patch"),
			want: keepReleasePostRenderFailed,
		},
		{
			name: "post-render error with a retryable-looking message",
			err:  helmPostRenderError("i/o timeout"),
			want: keepReleasePostRenderFailed,
		},
		{
			name: "retryable error",
			err:  &runner.ActionError{Err: context.DeadlineExceeded},
			want: keepReleaseRetry,
		},
		{
			name: "other error still uninstalls and reinstalls",
			err:  &runner.ActionError{Err: errors.New("cannot patch Deployment: field is immutable")},
			want: uninstallAndReinstall,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := upgradeFailureActionFor(tt.err); got != tt.want {
				t.Errorf("upgradeFailureActionFor() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPostRenderNotReady(t *testing.T) {
	err := helmPostRenderError("no resource matches strategic merge patch")
	base := armadav1.ArmadaChart{
		Status: armadav1.ArmadaChartStatus{
			HelmStatus:                     "deployed",
			LastAppliedPostRenderersDigest: "sha256:old",
		},
	}

	tests := []struct {
		name        string
		rel         *release.Release
		wantMessage string
	}{
		{
			name:        "existing release",
			rel:         &release.Release{Name: "keystone", Version: 3},
			wantMessage: "post-render failed, release keystone left at revision 3: ",
		},
		{
			name:        "no release",
			rel:         nil,
			wantMessage: "post-render failed, no release installed: ",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac := postRenderNotReady(*base.DeepCopy(), tt.rel, err)

			cond := apimeta.FindStatusCondition(ac.Status.Conditions, armadav1.ReadyCondition)
			if cond == nil {
				t.Fatal("no Ready condition")
			}
			if cond.Status != metav1.ConditionFalse || cond.Reason != armadav1.PostRenderFailedReason {
				t.Errorf("Ready = %s/%s, want False/%s", cond.Status, cond.Reason, armadav1.PostRenderFailedReason)
			}
			if !strings.HasPrefix(cond.Message, tt.wantMessage) || !strings.Contains(cond.Message, "no resource matches") {
				t.Errorf("message %q, want prefix %q and the kustomize error", cond.Message, tt.wantMessage)
			}
			if ac.Status.HelmStatus != "deployed" {
				t.Errorf("HelmStatus = %q, want it unchanged", ac.Status.HelmStatus)
			}
			if ac.Status.LastAppliedPostRenderersDigest != "sha256:old" {
				t.Errorf("digest = %q, want it unchanged", ac.Status.LastAppliedPostRenderersDigest)
			}
			if ac.Status.Failures != 1 {
				t.Errorf("Failures = %d, want 1", ac.Status.Failures)
			}
		})
	}
}

func TestIsUpdateRequiredPostRenderers(t *testing.T) {
	chrt := &chart.Chart{
		Metadata:  &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "test", Version: "0.1.0"},
		Templates: []*common.File{{Name: "templates/cm.yaml", Data: []byte("kind: ConfigMap")}},
	}
	vals := common.Values{"key": "value"}
	rel := &release.Release{Chart: chrt, Config: vals.AsMap()}

	withPatches := armadav1.ArmadaChartSpec{
		PostRenderers: []armadav1.PostRenderer{{Kustomize: &armadav1.KustomizePostRenderer{
			Patches: []armadav1.KustomizePatch{{
				Patch:  "kind: ConfigMap\nmetadata:\n  name: x\n",
				Target: &armadav1.KustomizeSelector{Kind: "ConfigMap"},
			}},
		}}},
	}
	applied := postrender.Digest(&withPatches)

	tests := []struct {
		name         string
		spec         armadav1.ArmadaChartSpec
		storedDigest string
		want         bool
	}{
		{name: "no post-renderers, as before", spec: armadav1.ArmadaChartSpec{}, storedDigest: "", want: false},
		{name: "post-renderers added", spec: withPatches, storedDigest: "", want: true},
		{name: "post-renderers unchanged", spec: withPatches, storedDigest: applied, want: false},
		{name: "post-renderers removed", spec: armadav1.ArmadaChartSpec{}, storedDigest: applied, want: true},
		{
			name:         "strategy changed",
			spec:         func() armadav1.ArmadaChartSpec { s := withPatches; s.PostRenderStrategy = "separate"; return s }(),
			storedDigest: applied,
			want:         true,
		},
		{
			name:         "strategy changed without post-renderers",
			spec:         armadav1.ArmadaChartSpec{PostRenderStrategy: "separate"},
			storedDigest: "",
			want:         false,
		},
		{
			name:         "release option changed",
			spec:         func() armadav1.ArmadaChartSpec { s := withPatches; s.TakeOwnership = true; return s }(),
			storedDigest: applied,
			want:         false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ac := armadav1.ArmadaChart{
				Spec:   tt.spec,
				Status: armadav1.ArmadaChartStatus{LastAppliedPostRenderersDigest: tt.storedDigest},
			}
			if got := isUpdateRequired(context.Background(), ac, rel, chrt, vals); got != tt.want {
				t.Errorf("isUpdateRequired() = %v, want %v", got, tt.want)
			}
		})
	}
}
