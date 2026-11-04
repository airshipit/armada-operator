/*
Copyright 2023.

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
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chart "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/kube"
	release "helm.sh/helm/v4/pkg/release/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/cli-runtime/pkg/genericclioptions"

	armadav1 "opendev.org/airship/armada-operator/api/v1"
	"opendev.org/airship/armada-operator/pkg/postrender"
)

// Runner represents a Helm action runner capable of performing Helm
// operations for a ArmadaChart.
type Runner struct {
	mu        sync.Mutex
	config    *action.Configuration
	logBuffer *LogBuffer
}

type ActionError struct {
	Err          error
	CapturedLogs string
}

func (e ActionError) Error() string {
	return e.Err.Error()
}

func (e ActionError) Unwrap() error {
	return e.Err
}

// NewRunner constructs a new Runner configured to run Helm actions with the
// given genericclioptions.RESTClientGetter, and the release and storage
// namespace configured to the provided values.
func NewRunner(getter genericclioptions.RESTClientGetter, storageNamespace string, logger logr.Logger) (*Runner, error) {
	runner := &Runner{
		logBuffer: NewLogBuffer(NewDebugLog(logger.V(2)), defaultBufferSize),
	}

	handler := runner.logBuffer.SlogHandler()
	cfg := action.NewConfiguration(action.ConfigurationSetLogger(handler))
	if err := cfg.Init(getter, storageNamespace, "secret"); err != nil {
		return nil, err
	}

	// Override the kube client logger with our log buffer so captured logs
	// appear in error messages.
	if kc, ok := cfg.KubeClient.(*kube.Client); ok {
		kc.SetLogger(handler)
	}
	runner.config = cfg

	return runner, nil
}

// Install runs a Helm install action for the given ArmadaChart.
func (r *Runner) Install(ctx context.Context, ac armadav1.ArmadaChart, chrt *chart.Chart, values common.Values) (*release.Release, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.logBuffer.Reset()

	install, err := r.prepareInstall(ac)
	if err != nil {
		return nil, err
	}

	reli, err := install.RunWithContext(ctx, chrt, values.AsMap())
	if err != nil {
		return nil, wrapActionErr(r.logBuffer, err)
	}
	rel, ok := reli.(*release.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type: %T", reli)
	}
	return rel, nil
}

// Upgrade runs a Helm upgrade action for the given ArmadaChart.
func (r *Runner) Upgrade(ctx context.Context, ac armadav1.ArmadaChart, chrt *chart.Chart, values common.Values) (*release.Release, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.logBuffer.Reset()

	upgrade, err := r.prepareUpgrade(ac)
	if err != nil {
		return nil, err
	}

	reli, err := upgrade.RunWithContext(ctx, ac.Name, chrt, values.AsMap())
	if err != nil {
		return nil, wrapActionErr(r.logBuffer, err)
	}
	rel, ok := reli.(*release.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type: %T", reli)
	}
	return rel, nil
}

// PreflightUpgrade renders the upgrade for the given ArmadaChart, including
// post-rendering, as a server-side dry run. It changes neither the release
// nor any cluster object, so a post-render error can be reported before any
// pre-upgrade action runs.
func (r *Runner) PreflightUpgrade(ctx context.Context, ac armadav1.ArmadaChart, chrt *chart.Chart, values common.Values) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.logBuffer.Reset()

	upgrade, err := r.prepareUpgrade(ac)
	if err != nil {
		return err
	}
	upgrade.DryRunStrategy = action.DryRunServer

	_, err = upgrade.RunWithContext(ctx, ac.Name, chrt, values.AsMap())
	return wrapActionErr(r.logBuffer, err)
}

// prepareInstall configures a Helm install action for the given ArmadaChart.
func (r *Runner) prepareInstall(ac armadav1.ArmadaChart) (*action.Install, error) {
	pr, err := postrender.New(&ac.Spec)
	if err != nil {
		return nil, err
	}

	install := action.NewInstall(r.config)
	install.ReleaseName = ac.Name
	install.Namespace = ac.Namespace
	install.Timeout = time.Duration(int64(time.Second) * int64(ac.Spec.Wait.Timeout))

	// HookOnly: wait for hooks only; Legacy: wait for all resources and hooks.
	install.WaitStrategy = kube.HookOnlyStrategy
	if ac.Spec.Wait.Native != nil && ac.Spec.Wait.Native.Enabled {
		install.WaitStrategy = kube.LegacyStrategy
	}
	install.DisableOpenAPIValidation = true
	install.CreateNamespace = true
	install.ServerSideApply = ac.Spec.GetInstallServerSideApply()
	// Force SSA to take ownership of CRD fields from any conflicting field
	// manager. Helm rejects ForceConflicts without server-side apply.
	install.ForceConflicts = ac.Spec.GetForceConflicts() && install.ServerSideApply
	install.TakeOwnership = ac.Spec.TakeOwnership
	install.DisableHooks = ac.Spec.DisableHooks
	install.Labels = ac.Spec.ReleaseLabels
	if ac.Spec.GetPostRenderStrategy() != armadav1.PostRenderStrategyDisabled {
		install.PostRenderer = pr
		install.PostRenderStrategy = action.PostRenderStrategy(ac.Spec.GetPostRenderStrategy())
	}
	return install, nil
}

// prepareUpgrade configures a Helm upgrade action for the given ArmadaChart.
func (r *Runner) prepareUpgrade(ac armadav1.ArmadaChart) (*action.Upgrade, error) {
	pr, err := postrender.New(&ac.Spec)
	if err != nil {
		return nil, err
	}
	last, err := r.ObserveLastRelease(ac)
	if err != nil {
		return nil, err
	}

	upgrade := action.NewUpgrade(r.config)
	upgrade.Namespace = ac.Spec.Namespace
	upgrade.Timeout = time.Duration(int64(time.Second) * int64(ac.Spec.Wait.Timeout))

	// HookOnly: wait for hooks only; Legacy: wait for all resources and hooks.
	upgrade.WaitStrategy = kube.HookOnlyStrategy
	if ac.Spec.Wait.Native != nil && ac.Spec.Wait.Native.Enabled {
		upgrade.WaitStrategy = kube.LegacyStrategy
	}
	upgrade.DisableOpenAPIValidation = true
	upgrade.ServerSideApply = ac.Spec.GetUpgradeServerSideApply()
	// To align with install behavior. Helm rejects ForceConflicts without
	// server-side apply, which "auto" selects when the previous revision was
	// applied client-side.
	upgrade.ForceConflicts = ac.Spec.GetForceConflicts() && upgradeUsesServerSideApply(upgrade.ServerSideApply, last)
	upgrade.TakeOwnership = ac.Spec.TakeOwnership
	upgrade.DisableHooks = ac.Spec.DisableHooks
	upgrade.MaxHistory = ac.Spec.Upgrade.GetMaxHistory()
	upgrade.Labels = upgradeLabels(ac.Spec.ReleaseLabels, last)
	if ac.Spec.GetPostRenderStrategy() != armadav1.PostRenderStrategyDisabled {
		upgrade.PostRenderer = pr
		upgrade.PostRenderStrategy = action.PostRenderStrategy(ac.Spec.GetPostRenderStrategy())
	}
	return upgrade, nil
}

// upgradeUsesServerSideApply resolves the upgrade server-side apply setting
// the same way the Helm SDK does: "auto" follows the previous revision.
func upgradeUsesServerSideApply(setting string, last *release.Release) bool {
	if setting == "auto" {
		return last != nil && last.ApplyMethod == string(release.ApplyMethodServerSideApply)
	}
	return setting == "true"
}

// upgradeLabels returns the release labels to pass to a Helm upgrade. Helm
// merges them into the labels of the previous revision, so a label that is
// no longer in the spec is passed as "null", which makes Helm remove it.
func upgradeLabels(desired map[string]string, last *release.Release) map[string]string {
	labels := maps.Clone(desired)
	if last == nil {
		return labels
	}
	for k := range last.Labels {
		if _, ok := desired[k]; ok || slices.Contains(driver.GetSystemLabels(), k) {
			continue
		}
		if labels == nil {
			labels = map[string]string{}
		}
		labels[k] = "null"
	}
	return labels
}

// Test runs a Helm test action for the given ArmadaChart.
func (r *Runner) Test(ac armadav1.ArmadaChart) (*release.Release, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.logBuffer.Reset()

	r.logBuffer.Log("performing test")
	test := action.NewReleaseTesting(r.config)
	test.Namespace = ac.Spec.Namespace
	test.Timeout = time.Duration(int64(time.Second) * int64(ac.Spec.Wait.Timeout))

	reli, _, err := test.Run(ac.Name)
	if err != nil {
		return nil, wrapActionErr(r.logBuffer, err)
	}
	rel, ok := reli.(*release.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type: %T", reli)
	}
	return rel, nil
}

// Uninstall runs a Helm uninstall action
func (r *Runner) Uninstall(ac armadav1.ArmadaChart) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	defer r.logBuffer.Reset()

	uninstall := action.NewUninstall(r.config)
	uninstall.WaitStrategy = kube.LegacyStrategy
	uninstall.Timeout = time.Duration(int64(time.Second) * 300)

	_, err := uninstall.Run(ac.Name)
	return wrapActionErr(r.logBuffer, err)
}

// ObserveLastRelease observes the last revision, if there is one,
// for the actual Helm release associated with the given ArmadaChart.
func (r *Runner) ObserveLastRelease(ac armadav1.ArmadaChart) (*release.Release, error) {
	reli, err := r.config.Releases.Last(ac.Name)
	if err != nil && errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rel, ok := reli.(*release.Release)
	if !ok {
		return nil, fmt.Errorf("unexpected release type: %T", reli)
	}
	return rel, nil
}

// UpdateReleaseStatus sets the new status for release
func (r *Runner) UpdateReleaseStatus(rel *release.Release) error {
	return r.config.Releases.Update(rel)
}

func wrapActionErr(log *LogBuffer, err error) error {
	if err == nil {
		return err
	}
	err = &ActionError{
		Err:          err,
		CapturedLogs: log.String(),
	}
	return err
}
