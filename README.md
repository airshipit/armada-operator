# armada-operator


## Description
// TODO(user): An in-depth paragraph about your project and overview of use

## Getting Started
You’ll need a Kubernetes cluster to run against. You can use [KIND](https://sigs.k8s.io/kind) to get a local cluster for testing, or run against a remote cluster.
**Note:** Your controller will automatically use the current context in your kubeconfig file (i.e. whatever cluster `kubectl cluster-info` shows).

### Running on the cluster
1. Install Instances of Custom Resources:

```sh
kubectl apply -k config/samples/
```

2. Build and push your image to the location specified by `IMG`:

```sh
make docker-build docker-push IMG=<some-registry>/armada-operator:tag
```

3. Deploy the controller to the cluster with the image specified by `IMG`:

```sh
make deploy IMG=<some-registry>/armada-operator:tag
```

### Uninstall CRDs
To delete the CRDs from the cluster:

```sh
make uninstall
```

### Undeploy controller
UnDeploy the controller from the cluster:

```sh
make undeploy
```

## Post-renderers and release options

The fields below go under `data` of an `ArmadaChart`, which is also the `data` of an `armada/Chart/v1`
document. Leaving all of them unset keeps the behavior of earlier releases, except for the
`upgrade.max_history` default (see [Upgrade notes](#upgrade-notes)).

### Post-renderers

`post_renderers` applies kustomize patches to the manifests rendered by Helm, before they are sent to
Kubernetes. kustomize runs inside the operator; no binary or Helm plugin is needed. Use it to adjust
rendered resources (tolerations, security contexts, probes, resources...) without a chart values key
for every field.

Each entry has a `kustomize.patches` list. Entries, and patches within an entry, apply in order. A patch
is either:

- a **strategic merge patch**. Without a `target`, it applies to the resource with the `kind` and
  `metadata.name` given in the patch. With a `target`, it applies to every selected resource and the
  name in the patch is ignored.
- a **JSON6902 patch** (a list of operations). It requires a `target`.

`target` takes the kustomize selector fields `group`, `version`, `kind`, `name`, `namespace`,
`labelSelector` and `annotationSelector`. The names are camelCase as in kustomize, so patches can be
copied from kustomize or Flux. A misspelled field is dropped by the API server, and the target then
matches more resources than intended.

```yaml
data:
  post_renderers:
    - kustomize:
        patches:
          # Strategic merge patch applied to every selected Deployment.
          - target:
              kind: Deployment
              labelSelector: application=keystone,component=api
            patch: |
              apiVersion: apps/v1
              kind: Deployment
              metadata:
                name: not-used
              spec:
                template:
                  spec:
                    tolerations:
                      - key: node-role.kubernetes.io/control-plane
                        operator: Exists
                        effect: NoSchedule
          # JSON6902 patch.
          - target:
              kind: Deployment
              name: keystone-api
            patch: |
              - op: add
                path: /spec/template/spec/containers/0/securityContext
                value:
                  readOnlyRootFilesystem: true
          # Strategic merge patch without a target: applies to keystone-api.
          - patch: |
              apiVersion: apps/v1
              kind: Deployment
              metadata:
                name: keystone-api
              spec:
                replicas: 3
```

`post_render_strategy` decides which rendered resources are patched:

| Value | Behavior |
|---|---|
| `nohooks` (default) | Only regular templates are patched; Helm hooks are left as rendered. Same as Helm 3. |
| `separate` | Hooks and regular templates are patched in two separate runs. Every strategic merge patch must have a `target`, because a patch without one fails on whichever group lacks its resource. |
| `combined` | Hooks and regular templates are patched together (the Helm 4 default). Fails when a chart declares the same resource as both a hook and a regular template. |

Notes:

- A change to `post_renderers` or `post_render_strategy` triggers an upgrade on its own. The status
  field `lastAppliedPostRenderersDigest` records the configuration of the last successful install or
  upgrade.
- kustomize re-serializes the resources it processes, so the first upgrade after adding post-renderers
  reformats the stored manifest of every resource. The objects themselves only change where patched.

#### Failures

A post-render failure (invalid patch, a patch whose resource is not rendered, a kustomize error)
happens before anything is sent to Kubernetes:

- Patches are validated before any Helm action runs.
- Before an upgrade, the chart is post-rendered as a server-side dry run, before the `upgrade.pre`
  actions (`delete`, `update_crd`, `cleanup`) run.
- On failure the release is **not** uninstalled. The `ArmadaChart` becomes `Ready=False` with reason
  `PostRenderFailed` and a message such as
  `post-render failed, release keystone left at revision 3: <kustomize error>`.
  `status.helmStatus` keeps the existing release's status.

### Release options

| Field | Default | Applies to | Notes |
|---|---|---|---|
| `server_side_apply` | unset | install, upgrade | Unset: install uses server-side apply; upgrade reuses the apply method of the previous revision. `true`/`false` select it explicitly. |
| `force_conflicts` | `true` | install, upgrade | Server-side apply takes ownership of fields owned by other managers. Ignored with client-side apply. |
| `take_ownership` | `false` | install, upgrade | Adopt existing resources not annotated as belonging to the release, e.g. objects created outside Helm. |
| `disable_hooks` | `false` | install, upgrade | Skip chart hooks. |
| `release_labels` | none | install, upgrade | Labels on the Helm release storage object. Labels removed from the spec are removed from the release. Helm's own label names (`name`, `owner`, `status`, ...) are rejected. |
| `upgrade.max_history` | `10` | upgrade | Release revisions kept in Helm storage. `0` means unlimited. |

A change to any of these fields does not trigger an upgrade by itself; it takes effect at the next
upgrade, like `upgrade.pre` and `wait.native.enabled`.

### Upgrade notes

- **Update the CRD first.** The CRD is at `config/crd/bases/armada.airshipit.org_armadacharts.yaml`.
  Copies in armada-go (`crd.yaml`) and in the armada chart (`charts/armada/crds/`) must stay
  identical to it. Neither Helm (`crds/`) nor armada-go (which only creates a missing CRD) updates an
  existing CRD, so update it on existing clusters by other means. With the old CRD the API server
  silently drops the new fields.
- **`upgrade.max_history` now defaults to 10.** Previously no limit was set, so every upgrade kept
  another release Secret. Older revisions are pruned at the next upgrade of each release. Set
  `max_history: 0` to keep the old behavior.
- **Upgrades of client-side-applied releases are fixed.** Earlier versions forced server-side apply
  conflicts on every upgrade. For a release whose last revision was applied client-side, which
  includes every release created by Helm 3, Helm rejected the upgrade
  (`forceConflicts enabled when serverSideApply disabled`) and the operator then uninstalled and
  reinstalled the release. Conflicts are now forced only when server-side apply is used.

## Contributing
// TODO(user): Add detailed information on how you would like others to contribute to this project

### How it works
This project aims to follow the Kubernetes [Operator pattern](https://kubernetes.io/docs/concepts/extend-kubernetes/operator/).

It uses [Controllers](https://kubernetes.io/docs/concepts/architecture/controller/),
which provide a reconcile function responsible for synchronizing resources until the desired state is reached on the cluster.

### Test It Out
1. Install the CRDs into the cluster:

```sh
make install
```

2. Run your controller (this will run in the foreground, so switch to a new terminal if you want to leave it running):

```sh
make run
```

**NOTE:** You can also run this in one step by running: `make install run`

### Modifying the API definitions
If you are editing the API definitions, generate the manifests such as CRs or CRDs using:

```sh
make manifests
```

**NOTE:** Run `make --help` for more information on all potential `make` targets

More information can be found via the [Kubebuilder Documentation](https://book.kubebuilder.io/introduction.html)

## License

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

