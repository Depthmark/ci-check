# Ultrareview: feature/first-checks → main

Cloud ultrareview of 67 changed files (+5795 / −175). Findings are reported as the reviewer wrote them. None has been checked against the code locally yet.

## Normal

### 1. Fork workflow files can bypass the security scanners

- **File:** `internal/ghclient/ghclient.go:163-167`
- **Problem:** For a fork PR, any head file matching an `IgnoreFiles` pattern is dropped, even when it also matches `Include`. The chart's workflow-security ignore patterns (`actionlint.yml`, `actionlint.yaml`, `.plumber.yaml`, `.poutine.yml`, `zizmor.yml`, `zizmor.yaml`) have no slash, so `check.Matcher` (`internal/check/check.go:84-85`) turns them into `**/<name>`, which also matches `.github/workflows/<name>`.
- **Scenario:** A fork PR adds `.github/workflows/zizmor.yml` containing a script-injection or pwn-request workflow. The file is never written into the check pod, so actionlint, zizmor, poutine and plumber never scan it. `depthmark/review-baseline` and `depthmark/required-checks` both pass.
- **Fix:** Keep every included head file, even in a fork. Let the default branch override only real tool-config paths, or anchor the ignore patterns to config locations.

### 2. Private registry breaks every check pod

- **File:** `internal/operator/manifest.go:53-54`
- **Problem:** Every pool now mounts `tool-ci-check` from `cfg.AgentImage` as an image volume, and it is the root image when a CheckType sets no `image`. The pod template sets no `imagePullSecrets`, and `Config` has no way to pass them. The service account carries none either.
- **Scenario:** An install uses the chart's private-registry setup (`ci/broker-values.yaml`: `registry.example.com`, `imagePullSecrets: [{name: registry}]`) and has no node-level registry credentials. Checks-service and pool-operator start; check pods stay in `ErrImagePull`. `tryClaim` never finds a Ready pod, so every mandatory check waits 10 minutes and fails as `sandbox`, and `depthmark/required-checks` fails on every PR.
- **Fix:** Pass the pull secrets through `Config` and set them in the pod spec and on the check service accounts.

### 3. Large repositories can never pass the required check

- **File:** `internal/ghclient/ghclient.go:184-189`
- **Problem:** `files[e.GetPath()] = nil` runs for every regular path in the tree, not only included ones, so `len(files)` counts the whole repository. Over 20,000 paths, or a truncated tree, `Files` returns an error. `pipeline.check` classes it as fetch and fails the check.
- **Scenario:** The default workflow-security check is mandatory for `*` (`values.yaml:71`). Any repo over the limit is blocked on every PR, and the summary says the check "can be run again", which it cannot.
- **Fix:** Send only the paths the inputs match, or report a distinct, non-retryable reason the platform can act on.

### 4. Retargeted PRs never get the summary check

- **File:** `internal/webhook/webhook.go:91-98`
- **Problem:** Only `opened`, `synchronize` and `reopened` are handled. `edited` hits `default: return j, errIgnored`.
- **Scenario:** A PR is opened against `feature-x` (ignored), then retargeted to `main`, which GitHub sends as `pull_request` `edited` with `changes.base`. No job runs, `depthmark/required-checks` is never written on the head SHA, and the ruleset waits forever. The `rerequested` path needs an existing check run of this App, and none exists, so the only way out is a new commit. GitHub also does this on its own when a stacked PR's base branch is merged and deleted.
- **Fix:** Also queue `edited` deliveries whose `changes.base` is set and whose new base is the default branch.

### 5. One busy pool starves every other pool

- **File:** `internal/pool/pool.go:226-241`
- **Problem:** `Do` takes the global `maxActive` (50) semaphore (`case p.active <- struct{}{}`) before waiting for a pod of its own pool, and keeps it through claim and send.
- **Scenario:** Fifty workflow-security jobs (max 4 pods, `ci/workflow-security-values.yaml`) hold the slots and wait up to 10 minutes for a warm pod. Hello-world or critical checks with idle warm pods cannot get a turn. Their `waiting` context expires and they report "No sandbox could run it", failing `depthmark/required-checks` on PRs whose own pools were healthy.
- **Fix:** Take the slot only around fetching files and sending, or limit it per pool.

### 6. The replacement claim reuses an expired deadline

- **File:** `internal/pool/pool.go:233-259`
- **Problem:** The "replaced once" retry claims its second pod with the same `waiting` context as the first. That context's `waitAtMost` (10 min) starts before the queue turn, the file fetch and the first send.
- **Scenario:** A pool with `taskTimeoutSeconds` near 570 or more (the 600 s pool in `ci/broker-values.yaml:34` and `tests/sandbox_test.yaml:35`) loses its pod after about 10 minutes. The retry fails at once with "nothing for 10m0s", and the check is reported as `sandbox`. The same happens to a job that queued for several minutes before its pod was lost.
- **Fix:** Give each claim its own bounded wait deadline.

### 7. Memory can exceed checks-service's 512Mi limit

- **File:** `internal/pool/pool.go:36-49`
- **Problem:** Nothing bounds the total bytes held in memory. Up to 50 jobs can hold fetched files (up to 5 MiB each, plus up to 20,000 paths). Each answer may be up to `maxAnswerBytes` (128 MiB). Checkd allows 8 MiB of stdout per step, and workflow-security has 4 SARIF steps (about 43 MiB of JSON). Results and the sent task are also kept after `Do` releases the slot.
- **Scenario:** Several fork PRs on a public repo, each with several MiB of workflow files full of findings, push memory past `limits.memory: 512Mi` (`values.yaml:148-149`). The kernel OOM-kills checks-service. In-flight jobs live only in memory and are never reported, so those PRs have no `depthmark/required-checks` run and stay blocked until a new push. An attacker can repeat this.
- **Fix:** Bound total in-memory bytes (a byte-weighted semaphore over files and answers, with `maxAnswerBytes` sized to limit ÷ concurrency), or raise the chart limit to match.

### 8. Rollouts run new steps on old pods

- **File:** `internal/pool/pool.go:331-351`
- **Problem:** `refresh()` (`pool.go:158-201`) reads CheckType steps every 10 s and sends them to whatever pod `claim` returns. `tryClaim` selects only on `pool=<name>,state=warm`, so pods built from an older pod template can be handed steps they cannot run.
- **Scenario:** A scanner is added: a new `tools.foo` and a step `/tools/foo/bin/foo` in workflow-security. The new steps are live within 10 s, but `maxUnavailable: 0` keeps old warm pods until new ones (which first pull the new image) are Ready. That can take minutes, or never happen if the pull fails. The exec fails with "no such file or directory", the mandatory check fails, and `depthmark/required-checks` fails on every PR in that window.
- **Fix:** Stamp a hash of the CheckType spec on pods (label or annotation) and only send a task to a pod built from the same spec.

## Nit

### 9. Tool names are not validated

- **File:** `internal/operator/manifest.go:50-57`; also `deploy/helm/ci-check/crds/crds.yaml:57`
- **Problem:** Tool names become volume names (`tool-<name>`) and mount paths (`/tools/<name>`) unchecked. `additionalProperties` has no key pattern and no rule against reserved names.
- **Scenario:** A CheckType with `tools: {ci-check: ...}` duplicates the agent's `tool-ci-check` volume and `/tools/ci-check` mount. A key that is not a DNS-1123 label (uppercase, `_`, `.`, or over 58 characters once prefixed) is an invalid volume name. Either way the pool's Deployment is rejected, and its PRs fail with "No sandbox could run it".
- **Fix:** Validate tool keys as DNS labels other than `ci-check`, in the CRD (`x-kubernetes-validations` on `self.tools` keys) or in the operator before it builds the Deployment.

### 10. "Re-run all checks" does nothing

- **File:** `internal/webhook/webhook.go:80-110`
- **Problem:** `job()` accepts only `pull_request` and `check_run` `rerequested`. `check_suite` `rerequested` hits `if d.Event != "pull_request" && d.Event != "check_run" { return pipeline.Job{}, errIgnored }` and returns 202.
- **Scenario:** A required check failed on a transient fetch, sandbox or timeout error, and the summary says it "can be run again". Clicking "Re-run all checks" on the suite delivers `check_suite` `rerequested`, which is ignored. The PR stays blocked until someone finds the per-check Re-run button or pushes a commit. The chart README asks for Checks (write), which GitHub uses to subscribe the App to check_suite events.
- **Fix:** Handle `check_suite` `rerequested`, taking the PR from the event's `pull_requests`, or from the check runs' `external_id` for forks.
