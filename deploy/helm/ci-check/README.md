# ci-check

Deploys [ci-check](https://github.com/Depthmark/ci-check), which runs each check of a pull request in a pod of its own.

**Preview:** it installs the pool operator, which keeps warm, single-use check pods ready and closes the network around them. Nothing reads pull requests yet.

## Install

Needs Kubernetes 1.33 or later, and nodes that allow user namespaces: Talos does not until `user.max_user_namespaces` is set.

1. Create the namespace of the check pods, for them alone:
   ```bash
   kubectl create namespace checks-sandbox
   kubectl label namespace checks-sandbox pod-security.kubernetes.io/enforce=restricted
   ```
2. Write `values.yaml`:
   ```yaml
   sandbox:
     networkPolicy: cilium # or kubernetes, when the cluster runs another network
   checkTypes:
     workflow-security: {grants: []} # the egress of all its jobs: none, DNS included
   pools:
     workflow-security-general:
       checkType: workflow-security
       image: ghcr.io/example/workflow-scan@sha256:<digest> # has checkd on its PATH, and runs as non-root
       runtimeClassName: runc # a RuntimeClass of the cluster. No default: this is the isolation you choose
       min: 2
       max: 10
       taskTimeoutSeconds: 120
       resources: {requests: {cpu: 500m, memory: 512Mi}, limits: {memory: 1Gi}}
   ```
3. Install the chart:
   ```bash
   helm install ci-check oci://ghcr.io/depthmark/charts/ci-check -n ci-check --create-namespace -f values.yaml
   ```

`kubectl -n checks-sandbox get sandboxpools` shows each pool's check, size and grants, and why a pod cannot start.

## Open the egress of a check

A job reaches the broker or nothing at all, and its grants say what the broker lets through. Without `operator.broker`, a pool with grants does not run.

- **For all jobs of a type:** the `grants` of its check type, such as `[github-git, advisories]`.
- **For one pool:** the `grants` of the pool are added to those. A pool cannot remove a default.
- **A change** replaces the warm pods, and a running job keeps what it had. To cut a grant at once, remove it from the broker's configuration and restart the broker.
- **With `kubernetes` policies,** one elsewhere that allows DNS to every pod opens it here too, and a network may close a new pod late: kind's takes 0.3 s. `cilium` has neither limit.

## Size

A pool holds one pod for each waiting job, plus the pods it expects to lose while a new one boots, between `min` and `max`. It grows at once, and shrinks five minutes after a peak. The operator reads `depthmark_checks_pool_waiting{pool}` and `depthmark_checks_pool_claims_total{pool}` from each replica behind `operator.metricsUrl`. When one does not answer, the pools keep their size. A pod still claimed two minutes after its task's timeout is deleted.

## Upgrade and remove

Helm installs the resource types once, then never changes or deletes them. Before an upgrade, apply those of the new version, or set `crds: CreateReplace` in Flux:
```bash
helm show crds oci://ghcr.io/depthmark/charts/ci-check --version <version> | kubectl apply --server-side --force-conflicts -f -
```
After `helm uninstall`, delete the `checks-sandbox` namespace: a pod that a job still held stays there, with its network closed.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| checkTypes | object | `{}` | Check types, by name. Each value is the `spec` of a `CheckType` |
| fullnameOverride | string | `""` | Replaces the full resource name |
| image.digest | string | `""` | Image digest (`sha256:...`). When set, it replaces the tag |
| image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| image.registry | string | `"ghcr.io"` | Image registry |
| image.repository | string | `"depthmark/ci-check"` | Image repository |
| image.tag | string | `""` | Image tag (defaults to the chart's appVersion) |
| imagePullSecrets | list | `[]` | Image pull secrets for a private registry |
| nameOverride | string | `""` | Replaces the chart name in resource names |
| operator.affinity | object | `{}` | Affinity rules |
| operator.broker | string | `""` | The broker, the only thing a check pod with grants reaches, as `<namespace>/<app.kubernetes.io/name>`. Without it, a pool with grants does not run |
| operator.metricsUrl | string | `""` | Where the checks service exports its demand. Without it, each pool stays at its `min` |
| operator.nodeSelector | object | `{}` | Node selector |
| operator.podAnnotations | object | `{}` | Pod annotations |
| operator.podLabels | object | `{}` | Pod labels |
| operator.resources.limits.memory | string | `"128Mi"` |  |
| operator.resources.requests.cpu | string | `"10m"` |  |
| operator.resources.requests.memory | string | `"32Mi"` |  |
| operator.tolerations | list | `[]` | Tolerations |
| podSecurityContext.runAsGroup | int | `65532` |  |
| podSecurityContext.runAsNonRoot | bool | `true` |  |
| podSecurityContext.runAsUser | int | `65532` |  |
| podSecurityContext.seccompProfile.type | string | `"RuntimeDefault"` |  |
| pools | object | `{}` | Pools of warm check pods, by name. Each value is the `spec` of a `SandboxPool` |
| sandbox.namespace | string | `"checks-sandbox"` | Namespace of the check pods, created before the install and for them alone: the operator closes the network of every pod in it |
| sandbox.networkPolicy | string | `""` | Kind of policy that closes it: `cilium` or `kubernetes`. Required |
| securityContext.allowPrivilegeEscalation | bool | `false` |  |
| securityContext.capabilities.drop[0] | string | `"ALL"` |  |
| securityContext.readOnlyRootFilesystem | bool | `true` |  |
