<p align="center"><img src="docs/images/banner.png" alt="luns"></p>

luns is a desktop Kubernetes client for a small team, built as a stable replacement for Lens. It has two frontends over one Go library: an Electron GUI and a terminal UI. Both read the real kubeconfig, connect to every open cluster concurrently, and show an explicit state for every cluster.

![The luns GUI with Pods, a Pod overview, and the merged log of a Deployment](docs/images/screenshot.png)

How luns works is described in [docs/architecture.md](docs/architecture.md).

## Requirements

- macOS (arm64 or x64) or Linux (x64 or arm64).
- Go 1.26 or later.
- Node 24 or later, for the GUI only.
- A kubeconfig with at least one context. Exec plugins referenced by the kubeconfig, such as `gke-gcloud-auth-plugin` or `kubelogin`, must be installed and logged in, as for `kubectl`.

## Build

```sh
git clone git@github.com:NovelAI/luns.git luns
cd luns

# for GUI (installs electron dependencies, etc, works on Windows and Linux):
make run-gui

# for just CLI:
make build
bin/luns # terminal UI
bin/luns-sidecar # core backend (no need to run this)
bin/luns-debug # CLI interface for debugging
```

## Electron GUI

### Run from source

```sh
make run-gui
```

`make run-gui` builds the binaries, installs the GUI dependencies when `gui/package.json` or `gui/package-lock.json` changed, and starts the GUI in development mode with the sidecar from `bin/`.


## Terminal UI

```sh
bin/luns
```

Copy `bin/luns` to a directory on `PATH` to run it as `luns`. The first start shows the context list; Enter on a context opens a tab on its Pods. Open tabs are saved and restored at the next start.

Flags:

| Flag | Effect |
|---|---|
| `--context <name>` | Open or focus a tab on that context. |
| `--kubeconfig <path>` | Add a kubeconfig file to the ones luns already reads. Repeatable. |
| `--config <path>` | Use a different luns config file. |

Keys follow k9s where an equivalent exists. `?` shows the keys for the current kind. The most used ones:

| Key | Action |
|---|---|
| `:` | Command line: `:pods`, `:deploy`, `:pods kube-system`, `:ctx`, `:ns all`, `:pf`, `:create`, `:config`, `:q`. Completes over every kind the cluster serves, CRDs included. |
| `/` | Filter rows. `esc` clears the filter. |
| `Enter` | Drill down (Deployment to its Pods, Node to its Pods), or show YAML. |
| `esc` | Back one level. |
| `y`, `e` | YAML, edit in `$EDITOR`. |
| `l`, `s` | Logs, shell. |
| `ctrl-d` | Delete, with confirmation. |
| `ctrl-t`, `ctrl-w`, `[`, `]`, `1` to `9` | Open, close, cycle, and jump to tabs. |

Edit uses `$VISUAL`, then `$EDITOR`, then `vi`. The TUI writes its tab state and log to `$XDG_STATE_HOME/luns`, or `~/.local/state/luns` when `XDG_STATE_HOME` is unset.

### Packages

Released versions are on the [Releases page](https://github.com/NovelAI/luns/releases): unsigned `.dmg` and `.zip` files for macOS arm64 and x64, and AppImages for Linux x64 and arm64. [Releases](#releases) describes how a release is made.

CI also builds the packages on every push to `main` and attaches them to the workflow run as artifacts: `luns-macos`, `luns-linux-x64`, and `luns-linux-arm64`. They are kept for 14 days. Download them from the run page under Actions, or with `gh run download <run-id> -n luns-macos`. Each package passes the safe-mode GUI test before upload.

To build the packages for the local platform into `gui/release/`:

```sh
make dist
```

On macOS this writes `.dmg` and `.zip` files for arm64 and x64; on Linux, AppImages for x64 and arm64. `npm run dist:linux` in `gui/` also builds the AppImages on macOS. Each package contains its own sidecar, so the installed app needs no Go toolchain. `sh gui/scripts/test-package.sh <package>` runs the safe-mode test against a built package.

The macOS builds are unsigned. Gatekeeper blocks an unsigned app on first launch. Either open it once through right-click and Open, or remove the quarantine attribute after copying it to `/Applications`:

```sh
xattr -d com.apple.quarantine /Applications/luns.app
```

On Linux, make the AppImage executable and run it:

```sh
chmod +x luns-*-linux-x86_64.AppImage
./luns-*-linux-x86_64.AppImage
```

The AppImage mounts itself through FUSE. On a system without FUSE, run it with `--appimage-extract-and-run`.

### Exec plugins when started from Finder

An app started from Finder or the Dock does not inherit the login shell `PATH`, so an exec plugin referenced by bare name would not be found. At startup the sidecar runs the login shell once, with a 10 second timeout, and uses its environment for exec plugins. If that fails or is slow, set `env.path` in the luns config, or set `env.loadLoginShell: false` and rely on `env.path` alone.

The GUI writes its log to `~/Library/Application Support/luns/logs/main.log` on macOS and `~/.config/luns/logs/main.log` on Linux. Help > Copy Diagnostics copies versions, cluster states, and recent errors to the clipboard.

## Configuration

luns reads the kubeconfig files in `$KUBECONFIG`, or `~/.kube/config` when it is unset, and never copies or modifies them. Changes to those files are picked up while luns runs.

The luns config file is `~/.config/luns/config.yaml` on macOS and Linux. It is optional. Both frontends read it, edit it (the TUI through `:config`, the GUI through Settings), and apply external edits live. An invalid file is reported, and the last valid config stays in effect.

```yaml
# Extra kubeconfig files, read in addition to $KUBECONFIG or ~/.kube/config.
kubeconfigs: []

env:
  # false skips running the login shell at GUI startup.
  loadLoginShell: true
  # Prepended to PATH for exec plugins.
  path: ""

# Highlight rules. "context" is a glob over context names; "*" matches all.
# "namespaces" omitted means the whole cluster.
highlight:
  - context: "*"
    namespaces: ["prod", "payments"]
    color: "#ff3b30"
    protected: true

# Namespaces to list per context when the user cannot list cluster-wide.
accessibleNamespaces:
  some-context: ["team-a", "team-b"]
```

A highlight rule colours matching rows and tabs. With `protected: true`, delete, evict, drain, scale to 0, and applying an edit require typing the namespace name, or the context name for a whole-cluster rule, before the action proceeds.

## Diagnosing connections

`luns-debug` connects to every context and prints its state and error, without a frontend:

```sh
bin/luns-debug connect
bin/luns-debug -shell-env connect      # use the login shell environment, as the GUI does
bin/luns-debug list <context> pods -watch
```

A context that fails here with an exec plugin error usually needs the plugin's own login, for example `gcloud auth login` for GKE contexts. `kubectl` fails the same way in that case.

## Development

```sh
make test       # core, sidecar, and TUI tests against a local kube-apiserver (envtest)
make ci-local   # CI's envtest job in a Linux container with 2 CPUs and the race detector
make test-e2e   # logs, exec, and port-forward tests against a real cluster
make gen        # regenerate the GUI's TypeScript types from the Go API
cd gui && npm test          # GUI tests on the built renderer
cd gui && npm run test:dev  # GUI tests on the Vite dev server
```

`make test` downloads the envtest binaries (`kube-apiserver` and `etcd`) on first run through `setup-envtest`.

The end-to-end and GUI cluster tests create and delete namespaces, pods, and services. Point them only at a disposable local cluster, such as Rancher Desktop or kind, through a kubeconfig that contains only that cluster:

```sh
kubectl config view --minify --flatten --context rancher-desktop > /tmp/rd-kubeconfig
LUNS_E2E_KUBECONFIG=/tmp/rd-kubeconfig LUNS_E2E_CONTEXT=rancher-desktop make test-e2e
cd gui && LUNS_E2E_KUBECONFIG=/tmp/rd-kubeconfig npm test
```

## Releases

A release is a GitHub Release with the macOS and Linux packages attached. CI creates it when a tag of the form `vX.Y.Z` is pushed. The version in `gui/package.json` is the release version, and the tag must match it: CI refuses `v0.2.0` when `gui/package.json` says `0.1.0`. Versions follow semantic versioning.

To release version `X.Y.Z`:

1. Check that CI is green on the tip of `main`:

   ```sh
   gh run list --branch main --limit 1
   ```

2. Set the version in `gui/package.json` and `gui/package-lock.json`, commit, and push:

   ```sh
   cd gui && npm version X.Y.Z --no-git-tag-version && cd ..
   git commit -am "Release vX.Y.Z"
   git push origin main
   ```

3. Wait until CI is green on that commit, then tag it and push the tag:

   ```sh
   gh run watch "$(gh run list --commit "$(git rev-parse HEAD)" --limit 1 --json databaseId --jq '.[0].databaseId')" --exit-status
   git tag -a vX.Y.Z -m "luns vX.Y.Z"
   git push origin vX.Y.Z
   ```

4. The tag starts a full CI run. The `release` job runs after the test and package jobs pass, checks the tag against `gui/package.json`, and creates the release with notes generated from the commits since the previous tag. The v0.1.0 run took 16 minutes. Check the result:

   ```sh
   gh release view vX.Y.Z
   ```

   The release has six files: `luns-X.Y.Z-mac-arm64.dmg`, `luns-X.Y.Z-mac-arm64.zip`, `luns-X.Y.Z-mac-x64.dmg`, `luns-X.Y.Z-mac-x64.zip`, `luns-X.Y.Z-linux-x86_64.AppImage`, and `luns-X.Y.Z-linux-arm64.AppImage`.

If the tag run fails, no release is created. Delete the tag, fix the cause on `main`, and repeat from step 3:

```sh
git push --delete origin vX.Y.Z
git tag -d vX.Y.Z
```

If a release was created with a fault, delete it with `gh release delete vX.Y.Z --cleanup-tag` and release the fix as the next patch version. Reusing a version number that teammates may already have downloaded makes it unclear which build they run.

## License

luns is licensed under the Apache License, Version 2.0. The full text is in [LICENSE](LICENSE).

## Why?

<rant>

Lens has caused me ([luna](https://l4.pm)) a lot of headaches:
1. Sometimes the UI is just gone, complete gray screen, and a restart of Lens does not work to bring it back.
2. Sometimes the connection fails but the UI doesn't properly tell me what is going on and leaves me in async design hell (and then I'm forced to restart it).
3. The UI loads for the cluster but it starts at 0 pods and depending on network conditions it can take from 0 to 100 seconds for it to load and it's infuriating. Please, give me a loading bar.
4. The tab design does not really work (this could be PEBKAC), but you can't open two clusters at once (????), clicking on one just makes your tab be replaced by the other cluster, this doesn't make any sense to me (and the tab replacements imply a reconnection, so depending on network conditions I wait 0 to 100 seconds _again_).

These and other things have left me with too many headaches. Lens is a great product, but given it's not open source there is no way I could make those patches or redesigns into things that I would personally expect, hence creating Luns.

</rant>
