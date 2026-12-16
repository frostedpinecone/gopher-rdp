# Contributing to gopher-rdp

Start with the [architecture overview](docs/architecture.md) to locate
the code for a feature. Follow the [development guide](docs/development.md)
for build variants, tests and diagnostics.

## Report a problem

Include the revision, operating system and architecture, viewer, relevant
browser version, server edition, and the shortest steps that reproduce
the behavior. Describe the expected and observed results separately.
For hardware issues, explain whether the problem occurs with a physical
device or a simulated one.

Replace identifying details with examples. Remove credentials, tokens,
private hostnames and remote screen contents. Use the
[private reporting instructions](SECURITY.md) for sensitive issues.

## Prepare a change

1. Keep the change focused. Explain the affected user workflow or protocol
   behavior and link the relevant specification if applicable.
2. For a bug fix, include a regression test that fails for the original
   behavior and passes with the fix. Prefer deterministic, local fixtures.
3. Check the affected packages and the relevant build variants. State
   which targets were compiled and which you exercised on real systems.
4. Update examples and documentation alongside behavior changes. Keep
   flag defaults in the [CLI reference](docs/cli.md) and library contracts
   in Go documentation next to the exported declarations.
5. Summarize the change, how you verified it and any remaining limitations.

## Resources

- [Go documentation comments](https://go.dev/doc/comment)
- [Go testing examples](https://go.dev/blog/examples)
- [Protocol map](docs/protocols.md)
