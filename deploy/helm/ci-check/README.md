# ci-check

Deploys [ci-check](https://github.com/Depthmark/ci-check): the checks service, which answers the pull requests of a GitHub App, and the pool operator, which keeps warm, single-use check pods ready and closes the network around them.

## Install

It needs:

- **Kubernetes 1.35 or later**, with containerd 2.1 or CRI-O 1.33 or later, because check pods mount the images of their scanners. Helm refuses an older Kubernetes.
- **Nodes that allow user namespaces.** Talos does not until `user.max_user_namespaces` is set.
- **A way to `ghcr.io` and Docker Hub** from the nodes, or [a mirror](#update-the-scanners).

1. Create a GitHub App with Checks (write), Contents (read) and Pull requests (read), and the events `Pull request` and `Check run`.
2. Create both namespaces, that of the check pods for them alone, and the App's Secret:
   ```bash
   kubectl create namespace checks-sandbox
   kubectl label namespace checks-sandbox pod-security.kubernetes.io/enforce=restricted
   kubectl create namespace ci-check
   kubectl -n ci-check create secret generic ci-check-app --from-file=private-key.pem --from-file=webhook-secret
   ```
3. Choose how check pods are isolated. `kubectl get runtimeclass` lists what the cluster has, and there is no default. `runc` shares the node's kernel: keep it for a lab, and use a VM runtime such as Kata where outsiders can open a pull request. For `runc`:
   ```bash
   kubectl create -f - <<< '{"apiVersion": "node.k8s.io/v1", "kind": "RuntimeClass", "metadata": {"name": "runc"}, "handler": "runc"}'
   ```
4. Write `values.yaml` from [this example](https://github.com/Depthmark/ci-check/blob/main/deploy/helm/ci-check/ci/workflow-security-values.yaml), with your App and your runtime class. It runs `workflow-security` alone. Each check type needs a pool: remove one you do not want with `null`.
5. Run `helm install ci-check oci://ghcr.io/depthmark/charts/ci-check --version <version> -n ci-check -f values.yaml`.
6. Publish `/webhook` of the Service `ci-check-checks-service`, and nothing else of it, as the App's webhook URL.

## Roll out workflow-security

It runs on every repository that the App is installed on, and blocks nothing until a ruleset requires it.

1. Install the App on one repository, and open a pull request that changes a workflow. `depthmark/review-baseline` shows what each scanner found.
2. Fix the findings, or hide one in the scanner's own file, such as `zizmor.yml` or `.poutine.yml`.
3. In the repository's ruleset, require `depthmark/required-checks` alone, with your App as its source. It passes when every check that the pull request needs does, and its summary says who requires each.
4. Install the App on the next repositories, and do the same.

To go back, remove the rule: pull requests merge again at once, whatever the App says.

## Missed webhooks

GitHub sends each webhook once. The service reads GitHub's log of them when it starts and every 5 minutes, and asks for those that failed to be sent again. The App needs no more permissions for it.

- **How far back:** 3 days, which is as long as GitHub keeps them.
- **How fast:** 50 every 5 minutes, so that a long outage does not fill the pools.
- **How often:** 3 times for each. After that the service logs `missed delivery given up` with its `delivery_id`. Restart the service, or redeliver it from the App's Advanced page.

A webhook that the service accepted is not sent again. If the service crashes while it checks that pull request, push to it again, or close and reopen it.

## Update the scanners

The chart pins each scanner by digest, so an upgrade of the chart can bring new versions. They can find more, and so block pull requests that passed.

1. Read the release notes, and upgrade a test installation before the one that blocks merges.
2. To keep or take back one version, or to pull from a registry that asks the nodes for no password, name the image in your values:
   ```yaml
   checkTypes:
     workflow-security:
       image: registry.example.com/zizmor:1.33.1@sha256:...   # zizmor
       tools:
         poutine: {image: 'registry.example.com/poutine:1.1.7@sha256:...'}
   ```
3. Remove it once the chart has the version you want: until then it hides every update.

## Define a check

Add a check type, with the images of its programs by digest, and a pool:

```yaml
checkTypes:
  yaml-style:
    grants: []                      # its network: none, DNS included
    reportsIn: example/yaml-style   # its check run
    mandatory:                      # who cannot do without it: one rule that fits is enough
      - repos: [infra-*]
      - customProperties: {repo-type: [application, library]}
    image: example/yamllint:1.0@sha256:...   # the root of its pods, without it that of ci-check
    tools: {}                       # more images, each in a folder: /tools/<name>
    inputs: {include: ['*.yml']}    # what it is about: a commit without any of these has nothing to check
    steps:
      - {name: yamllint, cmd: [yamllint, .]}
```

- **An image** is the one its authors publish: ci-check adds what it needs. It runs as user 65532, on a read-only root.
- **A step passes** when it exits with 0, and the check run shows its output. With `format: sarif`, each finding goes on its line, `blocking` is the lowest level that fails the check, and `docs` is where links to the rules may go.
- **To try a scanner** before it can stop anybody, give its step `blocking: never`: its findings are shown, and fail nothing. It needs `format: sarif`.
- **A step that breaks**, runs out of time or writes no report fails the check: nothing passes because a program could not run.
- **`inputs.ignoreFiles`** are the files that hide findings. A fork gets those of the default branch.

## Choose who needs it

A pull request gets the checks that are `mandatory` for its repository, and those that [the repository asks for](https://github.com/Depthmark/ci-check#choose-the-checks-of-a-repository).

- **A custom property** is one of the organization's. Let only the organization set its values, or a repository can excuse itself. One without a value fits every rule on that property, until it gets one.
- **A change** of a rule or of a property counts from the next push, or once somebody runs a check of the pull request again.

## Operate it

- **Look:** `kubectl -n checks-sandbox get checktypes,sandboxpools` shows each check, who needs it, the size of its pool, and why a pod cannot start.
- **Egress:** a job reaches the broker or nothing at all, and its grants, those of its type and of its pool, say what the broker lets through. A pool with grants does not run without `operator.broker`. With `kubernetes` policies, one elsewhere that allows DNS to every pod opens it here too, and a network may close a new pod late: kind's takes 0.3 s. `cilium` has neither limit.
- **Size:** a pool holds one pod for each waiting job, plus those it expects to lose while a new one boots, between `min` and `max`. It grows at once, and shrinks five minutes after a peak. A pod still claimed two minutes after its task's timeout is deleted.
- **Upgrade:** Helm installs the resource types once, then never changes them. Set `crds: CreateReplace` in Flux, or first run `helm show crds oci://ghcr.io/depthmark/charts/ci-check --version <version> | kubectl apply --server-side --force-conflicts -f -`.
- **Remove:** after `helm uninstall`, delete the `checks-sandbox` namespace. A pod that a job still held stays there, with its network closed.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| checkTypes | object | `hello-world` and `workflow-security`, in [values.yaml](values.yaml) | Check types, by name. Each value is the `spec` of a `CheckType`. Two come with the chart: give each a pool, or remove it with `null` |
| fullnameOverride | string | `""` | Replaces the full resource name |
| github.apiUrl | string | `""` | REST API of a GitHub Enterprise Server (`https://<host>/api/v3/`), `https` only |
| github.appId | int | `0` | ID of the GitHub App that receives the pull requests and writes the checks. 0 installs the pool operator alone |
| github.existingSecret | string | `""` | Existing Secret with the App's `private-key.pem` and its `webhook-secret`. Required with `appId`. During a rotation, `next-webhook-secret` is accepted too |
| github.requiredCheck | string | `"depthmark/required-checks"` | Check run that passes when all the checks a pull request needs do: the only one to require in a ruleset. Never change it afterwards |
| image.digest | string | `""` | Image digest (`sha256:...`). When set, it replaces the tag |
| image.pullPolicy | string | `"IfNotPresent"` | Image pull policy |
| image.registry | string | `"ghcr.io"` | Image registry |
| image.repository | string | `"depthmark/ci-check"` | Image repository |
| image.tag | string | `""` | Image tag (defaults to the chart's appVersion) |
| imagePullSecrets | list | `[]` | Image pull secrets for a private registry |
| nameOverride | string | `""` | Replaces the chart name in resource names |
| operator.affinity | object | `{}` | Affinity rules |
| operator.broker | string | `""` | The broker, the only thing a check pod with grants reaches, as `<namespace>/<app.kubernetes.io/name>`. Without it, a pool with grants does not run |
| operator.metricsUrl | string | `""` | Where the checks service exports its demand (defaults to the chart's own). Without either, each pool stays at its `min` |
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
| service.affinity | object | `{}` | Affinity rules |
| service.nodeSelector | object | `{}` | Node selector |
| service.podAnnotations | object | `{}` | Pod annotations |
| service.podLabels | object | `{}` | Pod labels |
| service.resources.limits.memory | string | `"1536Mi"` |  |
| service.resources.requests.cpu | string | `"50m"` |  |
| service.resources.requests.memory | string | `"64Mi"` |  |
| service.tolerations | list | `[]` | Tolerations |
| tracing.endpoint | string | `""` | OTLP over HTTP address of a trace collector, as `http://tempo.monitoring:4318`. Empty traces nothing. A network policy must let the checks service reach it |
