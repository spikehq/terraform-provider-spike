# Security policy

## Reporting a vulnerability

Please report security issues in this provider privately, not in a public issue
or pull request.

- Email **security@spike.sh** with a description, the steps to reproduce, and
  the versions of the provider and Terraform (or OpenTofu) you used.
- We aim to acknowledge a report within three working days and to keep you
  updated while we work on a fix.
- Please give us a reasonable time to release a fix before any public
  disclosure.

This policy covers the Terraform provider in this repository. To report a
vulnerability in the Spike product or API, use the same address.

## Supported versions

Until the provider reaches `v1.0.0`, only the latest released version receives
security fixes.

## Handling of secrets

The provider reads a Spike API key and never writes it to Terraform state.
Values that Spike generates and the provider must expose — an integration's
token and webhook URL, an outbound webhook's headers — are marked sensitive so
Terraform keeps them out of console output, but Terraform still stores them in
plaintext in state. Protect your state as you would any file of secrets: use a
remote backend with encryption and access control, and avoid committing state
or `.tfvars` files that contain credentials.
