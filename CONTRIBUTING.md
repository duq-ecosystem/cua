# Contributing to CUA

Thank you for contributing to `github.com/duq-ecosystem/cua`!

## Requirements

- **Go 1.26+**
- **Pure Go (`CGO_ENABLED=0`)**: All packages must build cleanly with `CGO_ENABLED=0` across `linux/amd64`, `linux/arm64`, and `windows/amd64`.
- **Event-driven synchronization**: Never use `time.Sleep` in production code. Use context timers, channels, or platform/CDP lifecycle events instead (enforced by `golangci-lint`).
- **3-minute CI ceiling**: Every CI job has a hard `timeout-minutes: 3` limit. Keep tests fast, deterministic, and isolated.

## Local Verification

Run the full verification suite before opening a pull request:

```bash
go test -race -count=1 ./...
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build ./...
```

## Commit Convention

Use Conventional Commits in English following `<type>(<scope>): <sentence>`:

- `feat(browser): add event-driven DOM settle barrier`
- `fix(desktop): handle DPI scaling on multi-monitor capture`
- `docs(readme): document Chrome 144 DevToolsActivePort attach flow`
- `test(mcp): add stdio tool round-trip coverage`

## License Agreement

By submitting a pull request or patch, you agree that your contributions will be licensed under the Apache License, Version 2.0, in accordance with Section 5 of [`LICENSE`](LICENSE).
