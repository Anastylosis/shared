# Changelog

Release notes, written by hand once per release; see
[README.md](README.md#cutting-a-release).

## v0.1.1 (2027-01-01) — sizes as GB

- `bytesize`: `Format` and `Decimals` take `bytesize.Short` to write KB, MB and GB instead of KiB, MiB
  and GiB. Without it nothing changes.

## v0.1.0 (2026-12-31) — the first version

Eight packages:

- `sshconn`: an SSH connection, with its login, the check of the host's key and SFTP
- `runlock`: a lock on a file for one process
- `jobs`: work that outlasts the call that asked for it
- `previews`: carries out what a person was shown, once
- `mcpserve`: runs an MCP server and ends it well
- `visible`: spells out hidden characters
- `semver`: compares release versions
- `bytesize`: numbers of bytes for people

For the Anastylosis apps only. The module stays at v0 and may break at any release.
