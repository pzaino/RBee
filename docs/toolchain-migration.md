# Downstream toolchain and build-copy migration

- **Status:** prepared by P01 for the later CROWler/VDI work (P11)
- **Applies to:** `pzaino/thecrowler`, its `scripts/build-vdi.sh`, `docker-build.sh` and Selenium image patches
- **Important:** CROWler has not been modified. This note is an input to the coordinated migration, not evidence that the migration has happened.

## 1. What changed in RBee

RBee now declares Go 1.26.11 as its minimum language/toolchain version in `go.mod`. Release and CI builds install exactly Go 1.26.11 and set `GOTOOLCHAIN=local`, so a newer compiler cannot silently replace the pinned one.

`./autobuild.sh` now accepts `all`, `rb` or no argument and writes the executable to `./bin/rbee` directly. It no longer deletes the output directory, no longer builds into the repository root, and rejects unknown selections with exit status 2.

The build is still CGO-based and still requires the X11/XTest development libraries. `-trimpath` is now used so paths from the build host do not leak into the binary.

## 2. Verified Go 1.26.11 archives

The following SHA-256 values were read from the official Go download metadata (`https://go.dev/dl/?mode=json&include=all`) and cross-checked against `https://dl.google.com/go/...sha256` on 8 December 2026.

```text
go1.26.11.linux-amd64.tar.gz
9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec

go1.26.11.linux-arm64.tar.gz
6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e
```

A manual installation in a container should download the archive for the actual `TARGETARCH`, compare it with `sha256sum -c`, and only then extract it. The current Selenium patch downloads the tarball and extracts it without comparing a checksum.

## 3. Changes required in the VDI build definitions

The following are P11 tasks and must be validated with the actual Selenium build variants before they are claimed to work.

1. Replace Go 1.24.11 with Go 1.26.11 in every supported Selenium patch that builds RBee.
2. Select the archive by `TARGETARCH` (`amd64` or `arm64`), reject anything else, and verify the SHA-256 value above before extraction.
3. Set `GOTOOLCHAIN=local` and assert `go env GOVERSION` equals `go1.26.11` in the build step.
4. Copy the full RBee source set needed by the current layout. The existing patch copies `cmd/`, `pkg/`, `go.mod`, `go.sum` and `autobuild.sh`; once P02 adds `internal/`, that directory must be copied too. Later phases add `pkg/api` and `pkg/client`, which are already covered by the `pkg/` copy.
5. Build with `./autobuild.sh rb` and install or invoke `bin/rbee`, not a binary in the source root. The current supervisor command is `/opt/bin/rbee`; the image must either copy `bin/rbee` there or change the command explicitly.
6. Pin the RBee clone in `scripts/build-vdi.sh` and `docker-build.sh` to an immutable commit or verified release tag. Neither script currently checks out a ref.
7. Keep the RBee management listener private. Do not publish the port, do not pass credentials on the command line, and mount certificates/credentials from restricted runtime paths.
8. Keep the browser and RBee under separate service identities where the deployment permits it. A browser and RBee running as the same OS user are not a strong credential boundary.
9. Run RBee as `seluser` with an explicit configuration file, `DISPLAY`, `XAUTHORITY` and graceful termination settings. Do not put secrets in the image layers or browser environment.

## 4. What must not be copied downstream

- No management token, private key or client certificate belongs in the VDI image or in Action Rules.
- No browser-originated XHR to RBee should remain after P11; the Engine must use the authenticated management transport.
- No unauthenticated compatibility listener should be exposed remotely. The legacy route is opt-in, authenticated and lease-bound.
- Do not add a central fleet manager, message broker or database as part of this migration.

## 5. Validation checklist for P11

- The VDI image builds for amd64 and arm64 with the pinned toolchain.
- `sha256sum -c` runs before extraction and fails the build on a mismatch.
- `ldd` on the final image shows the expected X11/XTest runtime libraries.
- RBee readiness, version and capabilities are checked before native work.
- The supervisor starts RBee as the intended user with the intended display and config.
- Browser network logs contain no privileged RBee request.
- The RBee management port is not published.
- A blocked or failed native call leaves the desktop fenced until supervised recovery.
- The CROWler integration tests pass with the pinned RBee client and no unsafe fallback.

Until those checks pass, CROWler compatibility with the new RBee must not be claimed.
