# bloodup

Installs and switches versions of the [Blood](https://github.com/anomalyco/blood) compiler on Windows.

As of 0.0.23, `blood toolchain install` and `blood toolchain default` don't work on Windows. `blood` can already switch to the version a project pins, but only if something has put it in the right folder. `bloodup` does that.

Unofficial: not made or endorsed by the Blood project.

## Get it

Download `bloodup.exe` from the [latest release](https://github.com/gonzalogjuka/bloodup/releases/latest) and put it in a folder in your `PATH`. The file isn't signed, so Windows may warn you the first time. `SHA256SUMS.txt` has its checksum.

## Use it

```powershell
bloodup install          # latest version; the first one becomes the default
bloodup setup            # add Blood to your user PATH, once
bloodup doctor           # check what is missing to build programs
```

| Command | What it does |
|---|---|
| `install [X.Y.Z]` | Downloads, verifies and installs a version |
| `update` | Installs the latest version and makes it the default |
| `list [--remote]` | Shows installed versions, or the ones you can install |
| `default X.Y.Z` | Chooses the version that runs outside pinned projects |
| `use X.Y.Z` | Pins a version in the current project |
| `run X.Y.Z [ARGS...]` | Runs one version directly, whatever the project pins |
| `uninstall X.Y.Z` | Removes a version |
| `setup` | Puts the default version first in your user `PATH` |
| `doctor` | Checks the default version, `PATH`, Clang, Visual C++ and the Windows SDK |

Windows archives exist from 0.0.21 on, for x86-64 only.

## Good to know

- **Another folder:** set `BLOODUP_HOME` to a full path to keep versions there. `blood` itself only looks in `%LOCALAPPDATA%\Blood`, so it won't switch to a project's pinned version by itself; use `bloodup default` or `bloodup run`.
- **No administrator rights.** Versions go in `%LOCALAPPDATA%\Blood\toolchains\vX.Y.Z`. `%LOCALAPPDATA%\Blood\default` is a junction to the default one.
- **Downloads are checked** against the release's `SHA256SUMS.txt` before anything is unpacked. That catches a damaged download, not a compromised release: the checksums come from the same place.
- **`use` won't pin a version that your default `blood` refuses to open.** Each release sets a minimum: 0.0.23 rejects projects pinned to 0.0.22.
- **The official installer is separate.** If you also used `install.ps1`, two copies of `blood` may be in your `PATH`. `doctor` tells you which one runs.
- `BLOOD_TOOLCHAIN_REPO`, `BLOOD_RELEASE_REPO` and `BLOOD_OFFLINE` work as they do in `blood`.
- A download stops if no data arrives for a minute. Slow connections are fine.

## Build it

Needs Go 1.26 or newer.

```powershell
go build -o bloodup.exe .
go test .
```
