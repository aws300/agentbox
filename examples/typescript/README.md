# TypeScript example

`quickstart.ts` creates a named `code` box, runs Python, reads a file the code wrote and stops the
box. It imports the SDK from `../../sdk/typescript/src` so that it runs from this repository
without a build; in your own project install `@agentbox/sdk` and import from it.

```sh
export AGENTBOX_TOKEN=...       # a JWT access token issued for agentbox (see sdk/typescript/README.md)
node quickstart.ts              # Node >= 23.6; AGENTBOX_URL overrides https://agentbox.example.com
```

What was run (2026-12-16): against a local fake agentbox that speaks the Connect protocol, not a
real deployment.
