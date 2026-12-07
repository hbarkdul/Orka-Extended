# orka-extended

**`orkaee` — Orka, extended edition.** A drop-in wrapper around the Orka CLI (`orka` 4.0+ or `orka3` 3.x)
that lets you override any command, and ships with two overrides that make day-to-day image work painless:

- **`image list` shows what's in Harbor**, not just the cluster's local images — with short, deployable names.
- **`vm deploy -i tahoe-golden-image`** just works. No more `harbor.orkv10000036.app/library/tahoe-golden-image:latest`.

Everything else passes straight through to the real CLI (same TTY, signals and exit code), so you can alias it
and forget it's there.

```console
$ orkx image list
IMAGE                      PROJECT   ARCH    SIZE     PUSHED
tahoe-golden-image:latest  library   arm64   31.0GiB  2h ago
tahoe-golden-image:v1      library   arm64   31.0GiB  9d ago
acme/xcode16:latest        custom    arm64   44.2GiB  3d ago

$ orkx vm deploy -i tahoe-golden-image --cpu 6
orkaee: tahoe-golden-image -> harbor.orkv10000036.app/library/tahoe-golden-image:latest
```

## Install (macOS)

```bash
curl -fsSL https://raw.githubusercontent.com/hbarkdul/orka-extended/main/install.sh | bash
```

That downloads the right binary for your Mac (Apple silicon or Intel), verifies its checksum, installs
`orkaee` and a short alias **`orkx`**, and then drops straight into first-run setup.

| Want…                         | Do this                                                                 |
|-------------------------------|-------------------------------------------------------------------------|
| a different alias             | `curl -fsSL …/install.sh \| ALIAS=oe bash` (`ALIAS=none` for no alias)   |
| a specific version            | `… \| VERSION=v0.3.0 bash`                                              |
| no sudo / a custom location   | `… \| INSTALL_DIR=$HOME/.local/bin bash` (chosen automatically if `/usr/local/bin` isn't writable) |
| skip the first-run wizard     | `… \| NO_SETUP=1 bash`                                                  |
| uninstall                     | `curl -fsSL …/install.sh \| bash -s -- --uninstall`                      |

Want `orka3`/`orka` itself to be the extended one? `alias orka3=orkaee` (or `orka=orkaee`) works — `orkaee`
never picks itself as the real CLI.

Prerequisite: an Orka CLI on your `PATH` — `orka` 4.0+ or `orka3` 3.x.

## First run: cache your Harbor login

The installer launches this for you; run it again any time with `orkx ee setup`. If you skipped it, the first
command that needs Harbor (`image list`, or `vm deploy -i <shortname>`) offers to start it.

```console
$ orkx ee setup

  orkaee setup — cache your Harbor login
  --------------------------------------
  Orka CLI: orka 4.0.1
  Found one registry already known to Orka: https://harbor.orkv10000036.app
  Harbor URL (e.g. https://harbor.example.app) [https://harbor.orkv10000036.app]:

  Tip: use a Harbor robot account (robot$name) with pull access.
  Username [you]: robot$orka-pull
  Password / robot secret:
  ✓ Logged in to harbor.orkv10000036.app as "robot$orka-pull"
  ✓ Saved to the macOS Keychain (service "orkaee-harbor", account "harbor.orkv10000036.app")

  Orka itself also needs this login to pull private images onto nodes
  (this is `orka regcred add`; it needs Orka admin rights).
  Add it to Orka now? [Y/n]:
  ✓ Registry credential added to Orka
  ✓ Found 12 tagged images

  Try:  orkaee image list
        orkaee vm deploy -i tahoe-golden-image
```

What it does, in order:

1. Detects your Orka CLI and, if Orka already knows exactly one registry, pre-fills the URL.
2. Asks for the Harbor URL and login (password is not echoed), and **validates it against Harbor** before saving anything.
3. Saves it in the **macOS Keychain** (the password is handed to `security` over stdin, never on a command line).
   Without a Keychain it falls back to `~/.config/orkaee/config.json` (mode 0600).
4. Optionally runs `regcred add` so the cluster can pull from the same registry (password via stdin; needs Orka admin).
5. Proves it works by listing your images.

Non-interactive (CI, provisioning scripts):

```bash
echo "$HARBOR_SECRET" | orkaee ee setup --url https://harbor.example.app --username 'robot$orka' \
  --password-stdin --yes            # or --no-orka to skip regcred, --store config to skip Keychain
```

`orkx ee logout` forgets the cached credentials. `orkx ee doctor` checks the CLI backend, URL, credentials and catalog.

## Everyday use

```bash
orkx image list                        # all Harbor images with shortnames
orkx image list tahoe -o wide          # filter; wide adds digest + full reference; -o json for scripts
orkx image list --project library      # one Harbor project
orkx image list --local                # the real CLI's list of cluster-local images
orkx image list --all                  # Harbor, then local

orkx vm deploy -i tahoe-golden-image               # → …/library/tahoe-golden-image:latest
orkx vm deploy -i tahoe-golden-image:v1 --cpu 4    # pick a tag
orkx vm deploy -i library/tahoe-golden-image       # project-qualified, if a name is ambiguous
orkx vm-config create cfg1 --image sequoia         # shortnames work here too
orkx vm list -n my-namespace                       # everything else: straight through
```

Shortname rules: a full reference (`host.tld/…`) is never touched; a name Harbor doesn't know passes through
unchanged (so cluster-local images keep working, and an unreachable Harbor never blocks a deploy); no tag means
`latest`, otherwise the only tag, otherwise you're asked to pick. Set `ORKAEE_NO_RESOLVE=1` to turn resolution off.
The catalog is cached for 60 seconds (`--refresh` to bypass).

## Overriding any command

```bash
orkx override image list ./my-script.sh                    # a script file…
orkx override vm delete 'echo "ask first"; exit 1'         # …or an inline snippet
orkx override vm list 'exec "$ORKA_BIN" vm list -o wide "$@"'
orkx override list                                         # built-in and script overrides
orkx override rm vm delete
orkx override disable "image list"                         # switch a built-in off
```

Scripts receive the original arguments as `$@`, plus `$ORKA_BIN` (the real CLI, to fall through to),
and `$ORKAEE_COMMAND`. Script overrides beat built-ins; built-ins beat passthrough. Aliases like `img ls`,
`vmc` and `regcred` are understood.

## Which Orka CLI does it use?

| Installed                             | `orkaee` uses                                          |
|---------------------------------------|--------------------------------------------------------|
| `orka` 4.0+ (with or without `orka3`) | `orka` — 4.0+ is backwards compatible with Orka 3      |
| `orka3` 3.x only                      | `orka3`                                                |
| `orka` 2.x + `orka3`                  | `orka3` (the 2.x CLI is ignored)                       |
| `orka` 2.x only / nothing usable      | refuses, and tells you why                             |

Each candidate is probed with `version`; results are cached. Force one with `ORKAEE_BACKEND=orka|orka3` or
`orkx ee config set backend orka3`. Explicit paths: `ORKAEE_ORKA`, `ORKAEE_ORKA3`.

## Where credentials come from

First match wins: `ORKAEE_HARBOR_USER`/`ORKAEE_HARBOR_PASSWORD` → macOS Keychain (`ee setup`) → config file →
the registry secret created by `regcred add`, read with `kubectl` → `~/.docker/config.json`.

## Reference

| Setting / env                                   | Purpose                                         |
|-------------------------------------------------|-------------------------------------------------|
| `orkx ee config [view]`, `ee config set K V`    | `backend`, `orka_path`, `orka3_path`, `harbor.url`, `harbor.projects`, `harbor.insecure`, `harbor.cache_ttl`, `harbor.secret_namespace` |
| `ORKAEE_HARBOR_URL`                             | Harbor URL                                      |
| `ORKAEE_KUBECONFIG`                             | kubeconfig for the `kubectl` credential lookup  |
| `ORKAEE_NO_PROMPT=1`                            | never offer first-run setup                     |
| `ORKAEE_KEYCHAIN=off`                           | don't use the Keychain                          |
| `ORKAEE_DEBUG=1`                                | explain what was chosen and why                 |

Files: `~/.config/orkaee/config.json` (0600), caches in `~/Library/Caches/orkaee`.

## Build from source

```bash
go test ./...                       # needs Go 1.24+
make dist                           # dist/orkaee-darwin-{arm64,amd64}
```

## CI and releases

`.github/workflows/ci.yml`:

- **every push and PR** — `go vet` + `go test` on GitHub-hosted Ubuntu.
- **pushes to `main` and tags** — native tests and the real darwin builds on the **self-hosted macOS runner**
  (`runs-on: [self-hosted, macOS]`).
- **tags `v*`** — publishes a GitHub Release with `orkaee-darwin-arm64`, `orkaee-darwin-amd64` and `SHA256SUMS`;
  that's what `install.sh` downloads.

To cut a release: `git tag v0.3.0 && git push origin v0.3.0`.

> **Public repo + self-hosted runner:** the macOS jobs deliberately never run for pull requests, so a fork can't
> execute code on your Mac. Also set *Settings → Actions → General → Fork pull request workflows* to
> "Require approval for all outside collaborators".
