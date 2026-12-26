# fpcloud

The command-line interface for [Fogpipe Cloud](https://cloud.fogpipe.com) — deploy
apps, manage Postgres instances, attach domains, and serve object storage.

## Install

### Shell (macOS / Linux)

```sh
curl -fsSL https://raw.githubusercontent.com/fogpipe/cloud-cli/main/install.sh | sh
```

Pin a version or install location with `FPCLOUD_VERSION` / `FPCLOUD_INSTALL_DIR`.

### PowerShell (Windows)

```powershell
irm https://raw.githubusercontent.com/fogpipe/cloud-cli/main/install.ps1 | iex
```

It installs to `%LOCALAPPDATA%\Programs\fpcloud` and adds that to your PATH. The
same `FPCLOUD_VERSION` / `FPCLOUD_INSTALL_DIR` overrides apply.

### Homebrew

```sh
brew tap fogpipe/cloud-cli https://github.com/fogpipe/cloud-cli
brew install fogpipe/cloud-cli/fpcloud
```

### Nix

Run it directly:

```sh
nix run github:fogpipe/cloud-cli/release
```

Or add it to your flake:

```nix
{
  inputs.fpcloud.url = "github:fogpipe/cloud-cli/release";
  # then, in your outputs, for a given system:
  #   fpcloud.packages.${system}.default
}
```

## Update

Update through the channel you installed from:

| Installed with | Update with |
| --- | --- |
| the shell or PowerShell script | `fpcloud upgrade` |
| Homebrew | `brew upgrade fpcloud` |
| a Nix flake input | `nix flake update fpcloud`, then re-enter the dev shell |
| `nix profile install` | `nix profile upgrade fpcloud` |

`fpcloud upgrade` replaces the binary in place with the version your control
plane advertises, so the CLI tracks the API you talk to. It only works for the
shell install: a Nix-installed fpcloud lives in the read-only store and can't
replace itself, so `fpcloud upgrade` prints the commands above instead. It also
shows no upgrade notice: the Nix channel moves on its own schedule, and
`nix flake update` is the only way to follow it.

When a release renamed something your OpenTofu configuration uses, run
`fpcloud migrate` in that directory after upgrading. It rewrites the
configuration for the new provider, adds `moved` blocks so no resource is
replaced, raises the provider's version constraint, and lists the scripts that
still call a removed command. Then `tofu init -upgrade` and `tofu plan`.

## Quickstart

```sh
fpcloud login                                # browser sign-in
fpcloud switch <org> <project>               # select your org and project
                                             # (no arguments: pick from a list)
fpcloud app deploy <app> --image <image>     # deploy or update an app
```

`fpcloud --help` lists everything; `fpcloud <command> --help-llm` prints dense,
machine-readable help for a command and its subtree.

## Source

This repository is the CLI. `cmd/fpcloud` is a thin main over `pkg/cli`, which
holds the command tree, and `pkg/client` is the Go SDK for the Fogpipe REST API
— usable on its own:

```go
import "github.com/fogpipe/cloud-cli/pkg/client"
```

```sh
go build ./...
go test ./...
```

A binary you build yourself is the same one we release — nothing is injected at
release time. The CLI carries no identity provider and no client: it asks the
control plane where humans sign in (`GET /api/v1/auth/config`) and runs a
public PKCE login against that, so `fpcloud login` works from a plain
`go build`. `FPCLOUD_OIDC_ISSUER` and `FPCLOUD_OIDC_CLIENT_ID` point it at
another issuer while developing against one.

The API this speaks to is published: `openapi.yaml`, `/docs` and `/llms.txt` on
your platform host.

Read rather than contributed to: the source is here so you can audit what holds
your identity, mints your tokens and tunnels to your instance. There is no
contribution process, and issues here are not a support channel.

## Licensing

[Apache-2.0](LICENSE), the licence every public Fogpipe repository carries.

Releases up to and including v0.117.0 were published under MIT, and that grant
stands for those versions.
