# Security

## Report privately

Do not post credentials, private data or a security reproduction in an issue or pull request. If GitHub offers **Report a vulnerability** under the repository’s **Security** tab, use it. Otherwise, contact the maintainer who granted you access through your existing private channel. Confirm a private channel before sending details.

Include the affected command or endpoint, commit ID, operating system, impact and the smallest reproduction using synthetic files and a disposable local account. Omit bearer tokens, private keys, database copies, backup images and real dataset paths.

## Operating boundaries

- Keep the administrative Unix socket local. Restrict its group and do not forward it over HTTP.
- Verify the HTTPS hostname and certificate. Keep each device token in a private regular file outside the workspace, with permissions `0600` and no other links. If exposed, revoke it with `ragctl token revoke` and issue a replacement.
- Review the data directory before pushing. Dotfiles are included and `.gitignore` is not a snapshot filter.
- Protect metadata and data blocks separately. TLS protects transfers; access controls and encryption at rest are host responsibilities.

See the [server guide](nas_server/README.md) for configuration and the [client guide](nas_client/README.md) for credential locations.
