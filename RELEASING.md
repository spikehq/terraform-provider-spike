# Releasing the Spike provider

A release is a signed GitHub release of `spikehq/terraform-provider-spike`, built by
[GoReleaser](https://goreleaser.com) from `.goreleaser.yml` on a maintainer's laptop. The
[Terraform Registry](https://registry.terraform.io/providers/spikehq/spike) and the
[OpenTofu Registry](https://search.opentofu.org) pick new versions up from GitHub by themselves.

Releases are made by hand on purpose: Spike's GitHub Actions are not available for this repository, so
there is no release workflow. Do not add files under `.github/workflows/`.

- [One-time setup](#one-time-setup)
  - [Tools](#tools)
  - [Create the signing key](#create-the-signing-key)
  - [Add the key to the Terraform Registry and claim the `spikehq` namespace](#add-the-key-to-the-terraform-registry-and-claim-the-spikehq-namespace)
  - [Submit the provider to the OpenTofu Registry](#submit-the-provider-to-the-opentofu-registry)
- [Choosing the version number](#choosing-the-version-number)
- [Making a release](#making-a-release)
- [Never re-release a version](#never-re-release-a-version)
- [Pre-publication checklist](#pre-publication-checklist)

## One-time setup

### Tools

On macOS with Homebrew:

```shell
brew install go goreleaser gnupg pinentry-mac gh
```

You need Go at the version in `go.mod`, GoReleaser v2 (the configuration is `version: 2`), GnuPG 2, and
the GitHub CLI for authentication. Check with `go version`, `goreleaser --version` and `gpg --version`.

So that GnuPG can ask for the key's passphrase in a dialog, add pinentry to its agent configuration
once:

```shell
echo "pinentry-program $(brew --prefix)/bin/pinentry-mac" >> ~/.gnupg/gpg-agent.conf
gpgconf --kill gpg-agent
```

### Create the signing key

Every release's checksum file is signed with one GPG key, and both registries check that signature
against the public key you upload. Both registries accept RSA keys but **not** GnuPG's default ECC keys,
so create an RSA 4096 key.

This is the **organisation's** signing key, not a personal one. What makes it the company's is its
identity, its custody, and where it is registered:

- **Identity:** a role name and a company address the org controls — `Spike Terraform Provider
  <security@spike.sh>` — never a maintainer's personal name or email.
- **Custody:** the private key and passphrase live in the company secrets store (team password manager /
  vault), so the key outlives any one maintainer. Whoever cuts a release imports it from there.
- **Registration:** the public key is uploaded under the `spikehq` registry namespace by a `spikehq`
  GitHub org owner, so the registries bind the trust to the organisation.

Generate it on a clean machine (a shared/ops box or a fresh container is ideal); the only copy that must
persist is the one in the company vault.

```shell
gpg --full-generate-key
```

Answer the prompts:

1. Kind of key: **(4) RSA (sign only)**.
2. Key size: **4096**.
3. Expiry: choose one, for example `3y`. The OpenTofu Registry refuses a key that has already expired
   when it is submitted; the Terraform Registry does not check. Put a reminder in the calendar to extend
   it (`gpg --edit-key <fingerprint>`, then `expire`, then `save`, then upload the public key again).
4. Real name: `Spike Terraform Provider`. Email: `security@spike.sh` (a company address the org
   controls — confirm the alias exists first).
5. A strong passphrase, stored in the company secrets store, not a personal one.

Find the key's fingerprint (the 40-character hexadecimal string):

```shell
gpg --list-secret-keys --keyid-format=long
export GPG_FINGERPRINT=<fingerprint>
```

Export the public key in ASCII armour; this is what the registries need:

```shell
gpg --armor --export "$GPG_FINGERPRINT" > spike-provider-signing-key.asc
```

Back the private key up to the team password manager, together with the revocation certificate GnuPG
wrote to `~/.gnupg/openpgp-revocs.d/<fingerprint>.rev`:

```shell
gpg --armor --export-secret-keys "$GPG_FINGERPRINT" > spike-provider-signing-key.private.asc
# store it, then delete the file
rm spike-provider-signing-key.private.asc
```

Any maintainer who releases imports the private key with `gpg --import`. If the key is ever lost or
exposed, revoke it, create a new one, and replace it in both registries before the next release.

### Add the key to the Terraform Registry and claim the `spikehq` namespace

The Terraform Registry's namespaces are GitHub organisations: the `spikehq` namespace belongs to whoever
administers the `spikehq` GitHub organisation, so claiming it means signing in with such an account.

1. Make sure the repository is **public** and named exactly `terraform-provider-spike` (the registry only
   detects public repositories named `terraform-provider-<name>`, in lowercase).
2. Sign in to [registry.terraform.io](https://registry.terraform.io) with a GitHub account that is an
   owner (admin) of the `spikehq` organisation.
3. Give the Terraform Registry OAuth application access to the organisation: in GitHub, Settings →
   Applications → Authorized OAuth Apps → Terraform Registry, grant `spikehq` (or, as an organisation
   owner, approve it under the organisation's third-party application access policy).
4. Open [User Settings → Signing Keys](https://registry.terraform.io/settings/gpg-keys), choose the
   `spikehq` namespace, and paste the contents of `spike-provider-signing-key.asc`.
5. Publish at least one release (see [Making a release](#making-a-release)); the registry needs one to
   exist before it accepts the provider.
6. Choose [Publish → Provider](https://registry.terraform.io/publish/provider), select the `spikehq`
   organisation and the `terraform-provider-spike` repository, and confirm. The registry adds a webhook
   to the repository for `release` events, so later releases are ingested automatically.

If a later release does not appear, open the provider's settings page on the registry, remove any stale
`registry.terraform.io` webhook from the GitHub repository, and press **Resync**.

### Submit the provider to the OpenTofu Registry

The OpenTofu Registry takes submissions only through its GitHub issue forms (not pull requests, the `gh`
CLI or the API). Once the repository is public and has a release:

1. Open [Submit new Provider](https://github.com/opentofu/registry/issues/new?template=provider.yml) and
   enter the repository as `spikehq/terraform-provider-spike`.
2. Open [Submit new Provider Signing Key](https://github.com/opentofu/registry/issues/new?template=provider_key.yml)
   for the `spikehq` namespace and paste the same `spike-provider-signing-key.asc`. The person submitting
   must be a **public** member of the `spikehq` GitHub organisation (GitHub → the organisation → People →
   your membership → Public), and the key must not be expired.

The OpenTofu maintainers review both issues. After that, new GitHub releases are indexed automatically,
usually within 30 minutes.

## Choosing the version number

Tags are [semantic versions](https://semver.org) with a `v` prefix: `v0.1.0`, `v0.2.0`, `v1.0.0`,
`v1.0.1-rc.1`. Pre-release versions (with a hyphen) are published but never chosen automatically by
version constraints.

From `v1.0.0` on:

- **Major** (`v2.0.0`): anything that can break an existing configuration or state. Removing or renaming
  a resource, data source or attribute; changing an attribute's type; making an optional attribute
  required; tightening a validator so values that were accepted are refused; making a change to an
  attribute replace the resource where it used to update in place.
- **Minor** (`v1.1.0`): new resources, data sources or optional attributes, and new accepted values.
- **Patch** (`v1.0.1`): bug fixes and documentation that change no schema.

Before `v1.0.0`, breaking changes bump the minor version (`v0.1.0` to `v0.2.0`) and must be listed under
a `BREAKING CHANGES` heading in `CHANGELOG.md`.

## Making a release

1. **Start from a clean, current `main`.**

   ```shell
   git switch main && git pull --ff-only
   git status --short        # must print nothing
   ```

2. **Run the checks.** The registries publish whatever the tag contains.

   ```shell
   go build ./... && go vet ./... && test -z "$(gofmt -l .)"
   make test
   make generate && git diff --exit-code docs examples   # docs/ must match the schemas
   ```

   Run the live acceptance tests against a staging Spike organisation too (see the README's Testing
   section). They create, change and archive real records.

3. **Update `CHANGELOG.md`.** Rename `## X.Y.Z (Unreleased)` to the version and today's date, for example
   `## 0.1.0 (October 1, 2026)`, commit it, and push:

   ```shell
   git commit -am "Release v0.1.0" && git push
   ```

4. **Tag the release and push the tag.** No branch may have the same name as the tag.

   ```shell
   git tag -a v0.1.0 -m "v0.1.0"
   git push origin v0.1.0
   ```

5. **Set up the environment GoReleaser needs.**

   ```shell
   export GITHUB_TOKEN="$(gh auth token)"   # or a token with write access to the repository's contents
   export GPG_FINGERPRINT=<fingerprint>
   export GPG_TTY=$(tty)
   ```

   `.goreleaser.yml` signs with `gpg --batch`, which cannot ask for the passphrase, so unlock the key in
   the agent first. This signs a throwaway message and caches the passphrase for a few minutes:

   ```shell
   echo "cache the passphrase" | gpg --armor --detach-sign --local-user "$GPG_FINGERPRINT" > /dev/null
   ```

6. **Do a dry run** that builds and signs everything without publishing:

   ```shell
   goreleaser release --clean --skip=publish
   ls dist/
   gpg --verify dist/terraform-provider-spike_0.1.0_SHA256SUMS.sig dist/terraform-provider-spike_0.1.0_SHA256SUMS
   ```

   `dist/` must hold a zip for every platform, `terraform-provider-spike_0.1.0_SHA256SUMS`, its `.sig`,
   and `terraform-provider-spike_0.1.0_manifest.json` (protocol version 6.0).

7. **Publish.** Pass the version's section of `CHANGELOG.md` as the release notes (the file must live
   outside `dist/`, which `--clean` empties):

   ```shell
   awk '/^## 0\.1\.0 /{found=1; next} found && /^## /{exit} found' CHANGELOG.md > ../release-notes.md
   goreleaser release --clean --release-notes=../release-notes.md
   ```

   GoReleaser creates the GitHub release for the tag and uploads the archives, checksums, signature and
   manifest. The release must be published, not a draft: the registries ignore drafts.

8. **Check that the registries have it.** Within a few minutes the version should appear on
   [registry.terraform.io/providers/spikehq/spike](https://registry.terraform.io/providers/spikehq/spike),
   and within about 30 minutes on the OpenTofu Registry. Then install it from each registry in an empty
   directory, bypassing any `dev_overrides` you use for development:

   ```shell
   mkdir /tmp/spike-release-check && cd /tmp/spike-release-check
   cat > main.tf <<'EOF'
   terraform {
     required_providers {
       spike = { source = "spikehq/spike", version = "0.1.0" }
     }
   }
   EOF
   TF_CLI_CONFIG_FILE=/dev/null terraform init
   TF_CLI_CONFIG_FILE=/dev/null tofu init
   ```

9. **Open the next version.** Add a `## X.Y.Z (Unreleased)` section at the top of `CHANGELOG.md`.

If GoReleaser fails **before** it has published the GitHub release, fix the cause and run step 7 again
for the same tag. If it fails **after** the release exists, do not delete or re-upload anything: follow
the next section.

## Never re-release a version

Once a version's GitHub release exists, treat it as permanent:

- never move or delete its tag, and never push a tag with the same name again;
- never replace, add or remove its release assets, and never run GoReleaser for it again.

Terraform and OpenTofu record each version's checksums in users' `.terraform.lock.hcl` files and in the
registries. Changed artifacts under an old version number make `terraform init` fail with checksum errors
for everyone who already uses it, and the OpenTofu Registry treats published versions as immutable.

If a release is broken, fix forward: release the next patch version (`v0.1.1`) with the fix and a
`CHANGELOG.md` entry that says what was wrong with the previous one. Asking the registries to remove a
version is only for emergencies such as a leaked secret or a compromised signing key. Turning on GitHub's
immutable releases for the repository enforces this on GitHub's side.

## Pre-publication checklist

Work through this before the repository is made public and the first version is published.

- [ ] Code comments and test fixtures were scrubbed of Spike API internals in the "prepare comments and
      fixtures for public release" commit. Re-check with a grep for source citations (`.js:`), internal
      identifiers and secret-shaped fixture fields before publishing.
- [ ] Exclude the private-only files from the public tree: the **whole `design/` directory** and `CLAUDE.md`.
- [ ] Publish from fresh history. This repository's history contains `design/` and the pre-scrub
      comments, and deleting files does not remove them from history, so never switch it to public as it
      is. Rename it (for example to `terraform-provider-spike-private`), create a new public
      `spikehq/terraform-provider-spike`, and push a single squashed commit of the reviewed tree
      (without `design/` or `CLAUDE.md`) to it.
- [ ] Scan the whole git history for secrets (API keys, tokens, `.env.acceptance`, Terraform state),
      for example with `gitleaks detect`, and confirm `.gitignore` covers local files.
- [ ] Choose a licence and add a `LICENSE` file.
- [ ] Decide where security reports go and add a `SECURITY.md`.
- [ ] Make sure the public repository is `spikehq/terraform-provider-spike` with no `.github/workflows/`.
      The Registry only accepts repositories named `terraform-provider-<name>`.
- [ ] Check the rendered documentation with the registry's
      [doc preview tool](https://registry.terraform.io/tools/doc-preview), and that `make generate` leaves
      `docs/` unchanged.
- [ ] Create the signing key, store the private key and revocation certificate in the team password
      manager, and add the public key to the Terraform Registry (`spikehq` namespace).
- [ ] Run `make test` and a full live acceptance run against staging on the commit to be tagged.
- [ ] Give `CHANGELOG.md` its `0.1.0` entry, then follow [Making a release](#making-a-release).
- [ ] Publish the provider on the Terraform Registry and submit it, with its signing key, to the
      OpenTofu Registry.
