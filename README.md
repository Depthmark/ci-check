# ci-check

A GitHub App that runs each check on a pull request in its own sandbox and reports one check run per step. The first check scans GitHub Actions workflows with actionlint, zizmor and poutine.

Status: design. Nothing here is usable yet.

## Develop

`make ci` runs the lint, race tests, vulnerability scan, `go.mod` check and build that CI runs on a pull request.

## License

[MIT](LICENSE)
