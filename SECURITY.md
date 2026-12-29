# Reporting a security issue

Use [GitHub private vulnerability reporting](https://github.com/happytoolin/agentlog/security/advisories/new) when available. If it is unavailable, open an issue requesting a private contact channel. Leave sensitive details out of public issues.

Include the agentlog version, OS, affected feature, expected behavior and a minimal synthetic example. Never attach a real transcript, archive, index, key file or unedited configuration.

## Protecting an archive

Treat the archive, search index, backups and bucket trash as sensitive. Use a private account, encrypted storage and a dedicated bucket with scoped credentials. Local redaction cannot identify every secret. IDs, source references, timestamps and machine names remain available. If a credential was recorded, rotate it before cleaning up copies.

The UI listens on loopback. Other programs on the same host may be able to reach it. Avoid exposing it through a tunnel or shared host. Only connect agents you trust. Use the restricted MCP profile described in the reference for project-specific reads. Local programs running as your user can still read your files directly.

Use a trusted configuration. Filter and credential commands execute with your account permissions. A remote bucket should only have trusted writers. Review backup retention and versioning before relying on a deletion.

agentlog connects to your bucket if you configure one, and once a day to GitHub and models.dev for public model prices. The price requests contain no data of yours; `[prices] update = false` turns them off.
