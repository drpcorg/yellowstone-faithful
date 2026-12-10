# Cutting a release of this fork (dRPC)

Read this before you tag. This fork has two lines of history, and tagging the
wrong one silently ships a different binary to production.

## Which branch is production

**`agave-4.4-rewards-v0.7.34`** is the branch our images are built from. It
carries the patches the fork exists for — the Agave 4.4 reward fields
(`commissionBps`, `DeactivatedStake`, still open upstream as
[rpcpool/yellowstone-faithful#393](https://github.com/rpcpool/yellowstone-faithful/pull/393))
and the jsonParsed fixes.

**`main` is not production.** It tracks upstream and does not contain those
patches. The two lines differ by thousands of lines, so a tag cut from `main`
would quietly revert everything the fork is for.

A change meant for production goes into `agave-4.4-rewards-v0.7.34`. If it is
also useful upstream, send it there separately — do not route it through `main`
and expect it to reach our servers.

## Tag naming

`v<upstream version>-agave-4.4-rewards-<n>`, where `<n>` increments per fork
release: `v0.7.34-agave-4.4-rewards`, `-1`, `-2`, `-3`.

## Before you push a tag

Check that the previous production tag is an ancestor of what you are about to
tag. If it is not, you are on the wrong branch:

```bash
git fetch origin
git merge-base --is-ancestor v0.7.34-agave-4.4-rewards-2 HEAD \
  && echo "ok: builds on the current production tag" \
  || echo "STOP: this is a different line of history"
```

A second sanity check, since the fork's whole reason to exist is a patch that
is easy to lose:

```bash
git grep -c commissionBps -- third_party/ | head -3   # must not be empty
```

## After the tag

The image is **not** built in this repository. It is built in
[`drpcorg/infra-bcn`](https://github.com/drpcorg/infra-bcn) from
`builds/nodes/faithful/`, which clones this repo at the tag and runs
`make jsonParsed-linux`. To ship a new tag:

1. bump `version:` in `builds/nodes/faithful/build.yaml` — merging that to
   `main` triggers the "Build and Push Node Images" workflow;
2. bump `releases.solana.mainnet.faithful.version` in `releases/solana.yaml`
   so the ansible role deploys it;
3. apply the `faithful` role on the RPC hosts.

## If you tagged the wrong commit

Delete the tag before anything consumes it, then re-tag from the right branch:

```bash
git push origin :refs/tags/<tag>
git tag -d <tag>
```

A tag that was already built into an image is not safe to move — cut the next
number instead.
