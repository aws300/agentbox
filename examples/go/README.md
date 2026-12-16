# Go example

`quickstart/` creates a named `code` box, runs Python, reads a file the code wrote and stops the
box. `go.mod` points the SDK at `../../sdk/go` with a `replace` directive; in your own module,
`go get github.com/aws300/agentbox/sdk/go` instead.

```sh
export AGENTBOX_TOKEN=...       # a JWT access token issued for agentbox (see sdk/go/README.md)
go run ./quickstart             # AGENTBOX_URL overrides https://agentbox.example.com
```

What was run (2026-12-16): against a local fake agentbox that speaks the Connect protocol, not a
real deployment.
