# Upgrades

Two independent upgrade paths, by design (see [DESIGN.md](DESIGN.md) §2, §7).

## 1. Runtime module (imported) — trivial

```sh
go get -u github.com/appsome/ix/runtime@latest
go mod tidy
```

No merge. The API is stable and SemVer'd; breaking changes bump the major and
are called out in the [runtime changelog](../runtime/CHANGELOG.md). `ix add` and
`ix upgrade` do it for you when a block needs a newer runtime than `go.mod` has.
They take the version the block asks for, and never lower a newer one.

## 2. Vendored blocks — 3-way merge

For files a block marks `managed: true`:

```
BASE   = last pristine render (from .ix/baseline/, written on every add/upgrade)
THEIRS = your current file on disk
OURS   = new pristine render at the new block version

merged, conflicts = diff3(OURS, BASE, THEIRS)
```

- `ix diff [block]` previews the merge — writes nothing.
- `ix upgrade [block]` writes the merge, updates `.ix/baseline/` and `ix.lock`,
  and reports any conflicts (standard `<<<<<<<` markers — resolve like a git
  merge).
- `managed: false` files (e.g. `seed_policy.csv`) are rendered once on `add`
  and never touched again.
- `once: true` files (e.g. a migration) are skipped if they already exist.
- An upgrade does not write a `once: true` or `managed: false` file at all, also
  when the new version of the block is the first that has it. `ix add <block>`
  writes the files that are missing and leaves every other file as it is. A block
  that needs such a file says so after the upgrade.
- A file that is new in the block's version is added. When the project already
  has a file in that place which ix did not write (it has no copy in
  `.ix/baseline/`), the upgrade never writes over it: it reports the file as
  skipped, and you compare the two by hand.

### Changing how the admin signs in

`frontend.auth` in `ix.yaml` chooses between two sets of files of `admin-svelte`
(see [frontend.md](frontend.md#auth)). To change the mode, set it and run
`ix upgrade admin-svelte`. The files that differ between the modes are merged
like any upgrade: a file you never edited becomes that of the new mode, and one
you edited gets conflict markers where the modes differ. `ix doctor` warns while
the session mode still has files of the other one, or lacks the `oidc-bff` block.

### Why `.ix/baseline/`

It is the committed, never-hand-edited pristine copy of every managed file. It
makes the merge deterministic and offline: `ix` does not need to embed every
historical template version in the binary to reconstruct BASE. Cost is a little
repo weight; the directory is excluded from editor search.

### Patches (anchors)

Blocks that inject into another block's file (e.g. `authz` wiring into
`cmd/api/main.go`) do so at named anchor comments like `// ix:wire-services`,
not line numbers. Re-applying is idempotent: if the insert text is already
present, the patch is skipped. If the anchor is gone (you deleted it), `ix
upgrade` reports it rather than guessing.
