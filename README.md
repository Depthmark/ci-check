# ci-check

A GitHub App that runs each check on a pull request in its own sandbox and reports one check run per step. The first check scans GitHub Actions workflows with actionlint, zizmor and poutine.

Status: preview. The pool operator keeps check pods ready with their network closed. Nothing reads pull requests yet.

## Deploy

Install it with the [Helm chart](deploy/helm/ci-check/README.md), which has the same version as the service.

## Develop

| To | Run |
| --- | --- |
| Check the service | `make ci` |
| Check the chart without a cluster | `make -C deploy/helm ci` (needs `helm` and its `unittest` plugin) |
| Regenerate the chart's README | `make -C deploy/helm helm-docs` |
| Test the chart and the sandbox in `kind` | `make -C deploy/helm integration NETWORK=cilium`, then `kubernetes` |

Merging the release pull request tags `v<version>`, and the Release workflow publishes the signed image, then the signed chart.

## License

[MIT](LICENSE)
