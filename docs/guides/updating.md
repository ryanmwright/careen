# Updating the flake

```console
$ careen update                        # every input
$ careen update nixpkgs home-manager   # only these
$ careen update --plan                 # show what would change and stop
```

updates `flake.lock`, commits it and pushes it, so the fleet's new versions are ready to deploy.
In the [TUI](tui.md#updating-the-flake) it's ++shift+u++. An input of an input is named by its
path, such as `home-manager/nixpkgs`.

careen:

1. checks that your checkout matches the flake it deploys (below);
2. updates the lock, without touching the checkout;
3. evaluates every host with the new lock, and stops if one fails (`--no-check` skips this);
4. shows each input's old and new revision and date, and asks;
5. commits `flake.lock` and pushes the commit.

The hosts don't change until you [deploy](deploy-and-rollback.md); `careen status` shows them as
behind.

A host that evaluates can still fail to build. A deploy builds before it switches, so such a host
keeps running what it has.

## The checkout

The commit is made in your checkout of the flake: `--repo`, else `$CAREEN_REPO`, else the nearest
`flake.nix` at or above the current directory. `flake.lock` is the only file careen ever commits.
The update starts from the last commit, so other uncommitted changes, staged or not, stay as they
are and aren't part of the check.

careen stops before changing anything when:

| Code | Reason |
| --- | --- |
| `dirty` | `flake.lock` has uncommitted changes. |
| `behind` | The branch lacks commits its upstream has. |
| `ahead` | The branch has unpushed commits, which the push would send too. |
| `mismatch` | `--flake` isn't at the branch's commit, so the update wouldn't reach the fleet. |
| `branch`, `upstream` | The checkout isn't on a branch, or the branch has no upstream to push to. |

If the commit fails (a hook refuses it, say), the old `flake.lock` is put back. If the push fails,
the commit stays in your checkout for you to push.

With `--no-push` careen only commits. It does the same when `--flake` is a local checkout whose
branch has no upstream.

## In scripts

```console
$ careen update --yes --json && careen deploy --all --yes --json
```

When there's nothing to update, `careen update` succeeds without a commit. See
[JSON output](../reference/json-output.md#update-results).
