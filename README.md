# ci-check

A GitHub App that runs each check a pull request needs in its own sandbox, and reports each in a check run.

Status: preview. One replica, whose waiting checks end with it. Webhooks that it missed while it was down [come back](deploy/helm/ci-check/README.md#missed-webhooks).

## Checks

| Check run | What it runs | Where | Fails on |
| --- | --- | --- | --- |
| `depthmark/hello-world` | One program that prints `Hello World`: the smallest check, to copy | Repositories that ask for it | Nothing |
| `depthmark/review-baseline` | actionlint, plumber, poutine and zizmor, on the GitHub Actions workflows and with no network | Every repository | Any finding of actionlint, plumber or poutine, one of zizmor from medium up, a scanner that cannot finish |
| `depthmark/required-checks` | Nothing: it sums up the others | Every repository | Any of them that failed |

[Define another](deploy/helm/ci-check/README.md#define-a-check) in the chart's values.

## Choose the checks of a repository

In its ruleset, require `depthmark/required-checks` alone, with the App as its source. That never changes; what it asks for comes from two places:

- **The platform** makes a check mandatory, by custom property or by name of the repository. That is [`mandatory`](deploy/helm/ci-check/README.md#choose-who-needs-it) in the check type.
- **The repository** asks for more in `.github/checks.yml`:
  ```yaml
  _version: 1
  opt_in: [hello-world]
  ```

A pull request can add a check for itself and not leave one out, because what the default branch asks for counts too. A mistake in the file, or a check that does not exist, fails `depthmark/required-checks`. Its summary says who requires each check, and which others the repository can ask for.

## Deploy

Install it with the [Helm chart](deploy/helm/ci-check/README.md#install), which has the same version as the service, then [roll out workflow-security](deploy/helm/ci-check/README.md#roll-out-workflow-security) one repository at a time.

## Develop

| To | Run |
| --- | --- |
| Check the service | `make ci` |
| Check the chart without a cluster | `make -C deploy/helm ci` (needs `helm` and its `unittest` plugin) |
| Regenerate the chart's README | `make -C deploy/helm helm-docs` |
| Test the chart and the sandbox in `kind` | `make -C deploy/helm integration NETWORK=cilium`, then `kubernetes` |

Merging the release pull request tags `v<version>`, and the Release workflow publishes the signed image, then the signed chart.

## The scanners

ci-check ships none of them. A check pod gets each from the image that its authors publish, and the cluster pulls it from them.

- **Versions** are in the [chart's values](deploy/helm/ci-check/values.yaml), by tag and digest, beside the command that was tested with them. Each check run shows them too.
- **Updates:** Dependabot opens one `deps` pull request a week for the scanners, apart from the base images. The chart's test in `kind` runs the new version on a good and a bad workflow. A merge makes release-please propose a release.
- **ShellCheck**, which actionlint starts, stays at the version of the `ubuntu-24.04` runner.
- **Another scanner** is a tool and a step in the chart's values, and a name in the `scanners` group of [`dependabot.yml`](.github/dependabot.yml). Read its licence first: plumber before v0.1.20 had one that forbids offering it as a service.

| Program | Licence |
| --- | --- |
| [actionlint](https://github.com/rhysd/actionlint), [zizmor](https://github.com/zizmorcore/zizmor) | MIT |
| [poutine](https://github.com/boostsecurityio/poutine) | Apache-2.0 |
| [plumber](https://github.com/getplumber/plumber) | MPL-2.0 |
| [ShellCheck](https://github.com/koalaman/shellcheck) | GPL-3.0 |

## License

[MIT](LICENSE)
