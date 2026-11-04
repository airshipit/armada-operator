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

// Package postrender builds the Helm post-renderers configured on an
// ArmadaChart.
package postrender

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	jsonpatch "gopkg.in/evanphx/json-patch.v4"
	helmpostrender "helm.sh/helm/v4/pkg/postrenderer"
	"sigs.k8s.io/kustomize/api/provider"
	"sigs.k8s.io/yaml"

	armadav1 "opendev.org/airship/armada-operator/api/v1"
)

// Error reports an invalid post-renderer configuration or a failed
// post-render run. Helm wraps post-render errors with %w, so callers can
// detect it with errors.As on the error returned by an install or upgrade.
type Error struct {
	Err error
}

func (e *Error) Error() string {
	return e.Err.Error()
}

func (e *Error) Unwrap() error {
	return e.Err
}

// IsError reports whether err is or wraps a post-render *Error.
func IsError(err error) bool {
	var prErr *Error
	return errors.As(err, &prErr)
}

// New builds the post-renderer for the given spec. It returns nil when the
// spec has no patches, so that Helm renders exactly as without post-renderers.
// Each patch is validated first; a validation failure is returned as *Error.
func New(spec *armadav1.ArmadaChartSpec) (helmpostrender.PostRenderer, error) {
	if !HasPatches(spec) {
		return nil, nil
	}

	strategy := spec.GetPostRenderStrategy()
	renderers := make([]helmpostrender.PostRenderer, 0, len(spec.PostRenderers))
	for i, r := range spec.PostRenderers {
		if r.Kustomize == nil || len(r.Kustomize.Patches) == 0 {
			continue
		}
		for j, p := range r.Kustomize.Patches {
			if err := validatePatch(p, strategy); err != nil {
				return nil, &Error{Err: fmt.Errorf("post_renderers[%d].kustomize.patches[%d]: %w", i, j, err)}
			}
		}
		renderers = append(renderers, &Kustomize{Patches: r.Kustomize.Patches})
	}
	return NewCombined(renderers...), nil
}

// Digest returns a digest of the post-renderers and the post-render strategy
// of the given spec, or "" when the spec has no patches. A change of digest
// means the rendered manifests may change, so the release must be upgraded.
func Digest(spec *armadav1.ArmadaChartSpec) string {
	if !HasPatches(spec) {
		return ""
	}
	data, err := json.Marshal(struct {
		PostRenderers []armadav1.PostRenderer `json:"post_renderers"`
		Strategy      string                  `json:"post_render_strategy"`
	}{
		PostRenderers: spec.PostRenderers,
		Strategy:      spec.GetPostRenderStrategy(),
	})
	if err != nil {
		// The types are plain structs of strings, so this cannot happen.
		return ""
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

// HasPatches reports whether the spec configures at least one patch, that is
// whether Helm will run a post-renderer for it.
func HasPatches(spec *armadav1.ArmadaChartSpec) bool {
	if spec == nil {
		return false
	}
	for _, r := range spec.PostRenderers {
		if r.Kustomize != nil && len(r.Kustomize.Patches) > 0 {
			return true
		}
	}
	return false
}

// validatePatch checks a patch the same way kustomize's PatchTransformer
// classifies it, so that errors are reported before Helm renders the chart.
func validatePatch(p armadav1.KustomizePatch, strategy string) error {
	text := strings.TrimSpace(p.Patch)
	if text == "" {
		return errors.New("patch is empty")
	}

	smPatches, errSM := parseStrategicMergePatch(text)
	jsonPatch, errJSON := jsonPatchFromBytes([]byte(text))
	switch {
	case errSM == nil && errJSON == nil && smPatches > 0 && len(jsonPatch) > 0:
		return errors.New("patch qualifies as both a strategic merge patch and a JSON6902 patch")
	case errSM != nil && errJSON != nil:
		return fmt.Errorf("unable to parse patch as a strategic merge patch (%v) or a JSON6902 patch (%v)", errSM, errJSON)
	case errSM == nil:
		if p.Target != nil && smPatches > 1 {
			return errors.New("a strategic merge patch with a target must contain a single document")
		}
		if p.Target == nil && strategy == armadav1.PostRenderStrategySeparate {
			return errors.New("post_render_strategy 'separate' requires a target on every strategic merge patch, " +
				"because the patch is also applied to the hooks, which may not contain the patched resource")
		}
	default:
		if p.Target == nil {
			return errors.New("a JSON6902 patch requires a target")
		}
	}
	return nil
}

// parseStrategicMergePatch returns the number of resources in a strategic
// merge patch.
func parseStrategicMergePatch(text string) (int, error) {
	kustomizeRenderMutex.Lock()
	defer kustomizeRenderMutex.Unlock()

	resources, err := provider.NewDefaultDepProvider().GetResourceFactory().SliceFromBytes([]byte(text))
	if err != nil {
		return 0, err
	}
	return len(resources), nil
}

// jsonPatchFromBytes is copied from kustomize api/internal/builtins
// PatchTransformer.go (v0.21.1).
func jsonPatchFromBytes(in []byte) (jsonpatch.Patch, error) {
	ops := string(in)
	if ops == "" {
		return nil, fmt.Errorf("empty json patch operations")
	}

	if ops[0] != '[' {
		jsonOps, err := yaml.YAMLToJSON(in)
		if err != nil {
			return nil, err
		}
		ops = string(jsonOps)
	}
	return jsonpatch.DecodePatch([]byte(ops))
}
