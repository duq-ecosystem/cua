## Summary

<!-- Briefly describe what changed and why. -->

## Verification

- [ ] `go test -race -count=1 ./...`
- [ ] `CGO_ENABLED=0` cross-build passes for `linux/amd64`, `linux/arm64`, and `windows/amd64`
- [ ] No `time.Sleep` added in production code (use event-driven waits or context timers)
- [ ] `golangci-lint` passes on Linux and Windows targets
- [ ] Commit messages follow `<type>(<scope>): <sentence>`

## Notes

<!-- Any OS-specific caveats, Chrome version requirements, or test output. -->
