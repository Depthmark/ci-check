# ci-check

A GitHub App that runs each check a pull request needs in its own sandbox, and reports each in a check run.

Status: preview. One replica, whose waiting checks end with it.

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

Install it with the [Helm chart](deploy/helm/ci-check/README.md), which has the same version as the service.

## Develop

| To | Run |
| --- | --- |
| Check the service | `make ci` |
| Check the chart without a cluster | `make -C deploy/helm ci` (needs `helm` and its `unittest` plugin) |
| Regenerate the chart's README | `make -C deploy/helm helm-docs` |
| Test the chart and the sandbox in `kind` | `make -C deploy/helm integration NETWORK=cilium`, then `kubernetes` |

Merging the release pull request tags `v<version>`, and the Release workflow publishes the two signed images, then the signed chart.

## Licences of the scanners

All five are open source, and may be offered as a service. `/licenses` in the `checks-scanners` image holds their licences, where their source is, and the licence of every library that the first four link. Its build fails when one of them, or a library, comes with no licence or with one that limits offering it as a service.

| Program | Licence | Note |
| --- | --- | --- |
| [actionlint](https://github.com/rhysd/actionlint) | MIT | |
| [zizmor](https://github.com/zizmorcore/zizmor) | MIT | |
| [poutine](https://github.com/boostsecurityio/poutine) | Apache-2.0 | |
| [plumber](https://github.com/getplumber/plumber) | MPL-2.0 | Before v0.1.20 it had the Elastic License, which forbids offering it as a service: never pin one of those |
| [ShellCheck](https://github.com/koalaman/shellcheck) | GPL-3.0 | actionlint starts it as a program of its own, so nothing else falls under the GPL |

## License

[MIT](LICENSE)
