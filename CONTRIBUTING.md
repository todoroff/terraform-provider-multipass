# Contributing to the Terraform Provider for Multipass

For a first VM with the published provider, follow the [quick start](README.md#quick-start). To work on the provider itself, use the Go version in [go.mod](go.mod) or newer. Run the commands below from the repository root.

## Build and test

Leave `TF_ACC` and `PULUMI_TEST` unset for ordinary development. These commands build the provider in `bin/`, run unit tests and check the code without creating VMs.

```sh
go build -o ./bin/ ./cmd/terraform-provider-multipass
go test ./...
go vet ./...
```

[CI](.github/workflows/ci.yml) runs the Go tests on Linux, macOS and Windows. The separate [Pulumi workflow](.github/workflows/pulumi.yml) checks the schema, generates TypeScript and Python SDKs, type-checks TypeScript and previews both examples with a simulated Multipass CLI. See [running Pulumi checks locally](docs/guides/pulumi.md#compatibility-checks).

## Documentation

Edit the Markdown files in [docs/](docs/) directly. Registry pages use YAML front matter. Give each guide a `page_title` and omit the `multipass_` prefix from resource and data source filenames. For example, the instance [resource](docs/resources/instance.md) and [data source](docs/data-sources/instance.md) have separate pages.

The documentation check verifies that the [README quick start](README.md#quick-start) matches [examples/basic/main.tf](examples/basic/main.tf) and that the example is formatted. Update links in the READMEs, [AGENTS.md](AGENTS.md) and [llms.txt](llms.txt) when moving pages.

Run the [documentation check](.github/workflows/docs.yml) with PowerShell, Go and either Terraform or OpenTofu on `PATH`. Choose the command for your CLI.

```powershell
# Terraform
./scripts/validate-docs.ps1

# OpenTofu
./scripts/validate-docs.ps1 -TerraformPath tofu
```

From another shell, use `pwsh -File scripts/validate-docs.ps1` with the same optional argument. The [script](scripts/validate-docs.ps1) checks local Markdown links, builds the provider, exports its schema and validates the registry docs with `tfplugindocs` 0.25.0. That tool requires Go 1.25.8 or newer. The script isolates temporary CLI settings and files under `build/` and needs no running Multipass daemon.

Check external links and headings separately. Use the [Registry preview](https://registry.terraform.io/tools/doc-preview) to review page rendering.

## Live acceptance tests

**These tests create and delete real VMs.** Use a dedicated shell and a test daemon. Check `MULTIPASS_SERVER_ADDRESS` and run `multipass list` before enabling the tests. Allow space for VM images. Upgrade tests also download provider versions 2.1.0 and 2.2.0 from the Terraform Registry.

Set the provider namespace to `todoroff` and select the CLI executable. For OpenTofu, replace `terraform` with `tofu` in the path lookup.

**PowerShell**

```powershell
$env:TF_ACC = "1"
$env:TF_ACC_PROVIDER_NAMESPACE = "todoroff"
$env:TF_ACC_TERRAFORM_PATH = (Get-Command terraform).Source
```

**Bash or Zsh**

```sh
export TF_ACC=1
export TF_ACC_PROVIDER_NAMESPACE=todoroff
export TF_ACC_TERRAFORM_PATH="$(command -v terraform)"
```

Run the main suite in that shell. It covers instance lifecycle, resizing, cloud-init, file transfers, aliases, data sources and snapshots. The longer Multipass 1.17 tests run separately.

```sh
go test -p 1 ./internal/multipasscli ./internal/provider -run '^TestAcc' -skip '^TestAcc117' -count=1 -v -timeout 30m
```

For just the resize tests, run `go test ./internal/provider -run '^TestAccInstanceResource_resize' -count=1 -v -timeout 30m`. For zone placement, Debian and Fedora launches, and cloud-init reboot checks, follow the [1.17 verification guide](docs/guides/multipass-1.17.md#readiness-and-verification).

Close the test shell when finished. To return to unit tests in the same shell, remove `TF_ACC` entirely. Even `TF_ACC=0` enables the [CLI lifecycle test](internal/multipasscli/lifecycle_acc_test.go).

## Releases

A version tag such as `2.4.0` triggers the [release workflow](.github/workflows/release.yml). [GoReleaser](.goreleaser.yml) builds the platform archives and signs the checksum file. Verify installation from the Terraform and OpenTofu registries separately after publication.
