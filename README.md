# shared

[![CI](https://github.com/Anastylosis/shared/actions/workflows/ci.yml/badge.svg)](https://github.com/Anastylosis/shared/actions/workflows/ci.yml)

Go packages that the Anastylosis apps have in common. **They are for those apps and
nobody else: this module stays at v0, promises nothing and may break at any release.**
The licence lets you use it all the same; copying the few files you need is the better way.

## What it covers

| Package | What it is |
|---|---|
| `sshconn` | an SSH connection: logging in with keys, ssh-agent or a password, checking the host's key, noticing that the connection is gone |
| `runlock` | a lock on a file that one process holds at a time, and that ends with it |
| `jobs` | work that outlasts the call that asked for it: a line or a limit, waiting, stopping, progress, closing |
| `previews` | what a person was shown, kept so that exactly that can be carried out: once, within an hour, never more than was shown |
| `mcpserve` | running an MCP server for as long as its app wants it, and ending it without cutting work off |
| `visible` | spelling out characters that change a text without being seen |
| `semver` | comparing release versions, and builds from git after one |
| `bytesize` | 1.2 GiB, or 1.2 GB if asked |

An app compiles only what it imports: `runlock` and `bytesize` do not pull in SSH or MCP.

## What goes in

Something at least two of the apps use, that knows nothing about videos, media servers or
any one app. It has no settings that apps share, logs nothing and has no text for people
beyond plain Go errors: the app words its own answers. When in doubt, it stays in the app.

No option may weaken what a package promises. A preview cannot be made to work twice or
for longer than an hour, and a host whose key has changed is not accepted by any setting.

## Working on it

```sh
go test -race ./...
golangci-lint run
GOOS=windows go vet ./...
```

`jobs`, `previews` and `sshconn` hold the cases that the apps' own tests had. A bug found in
one app gets its test here.

To try a change in an app, use a `go.work` outside the repositories. A `replace` in an app's
`go.mod` is never committed.

### Cutting a release

1. Add `## vX.Y.Z (YYYY-MM-DD) — a few words` at the top of [CHANGELOG.md](CHANGELOG.md)
   and say what changed for the apps, what breaks first. Commit it: `changelog for vX.Y.Z`.
2. When CI is green, tag that commit, signed, with the section as the message, and push
   the tag. The [release workflow](.github/workflows/release.yml) refuses a tag without a
   section, tests once more and publishes the notes. Nobody has to approve it.

## License

MIT, see [LICENSE](LICENSE).
