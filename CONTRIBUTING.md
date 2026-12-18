# Contributing to Crossdesk

Use Go 1.27+ as specified in `go.mod`. On macOS, install Xcode Command Line
Tools for cgo and run `./build.sh` to create the release files in `dist/`.
On Windows, run `go build ./cmd/crossdesk`.

Before opening a pull request, format changed Go files with `gofmt`, then run

```sh
go vet ./...
go test ./...
```

Some desktop tests skip when no GUI session is available. To opt into the
Windows smoke test, set `$env:CROSSDESK_WIN_SMOKE = '1'` on an interactive
desktop before testing.

Keep changes focused and use the Go standard library. Include a regression
test for a bug fix. Explain the user-visible change, list the platforms and
architectures tested, and flag anything you could not verify. For input or
transfer changes, describe how you checked both directions on a Mac and a PC.
Remove keys, machine names, addresses and private file paths from logs.
