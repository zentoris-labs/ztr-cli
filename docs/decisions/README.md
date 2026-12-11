# Decision records

Short, dated notes on decisions that shaped `zentoris` and are not obvious from the code
alone - mostly about the public surface (flags, environment variables, endpoints) where the
"why" matters as much as the "what". Newest concerns first; keep each entry to a page.

This directory is public like the rest of the repository - describe the CLI's own behavior
and the reasoning, never Zentoris internals.

| # | Decision |
|---|----------|
| [0007](0007-declarative-reference-verification.md) | Declarative steps are verified against a reference built on the database's own server |
| [0006](0006-schema-command-surface.md) | `zentoris schema lint \| apply`: the database URL and the adoption flags |
| [0005](0005-exported-schema-package.md) | An exported `schema` package for applying SQL migrations to PostgreSQL |
| [0004](0004-trust-id-env-only.md) | `ZENTORIS_TRUST_ID`: environment only, no flag |
| [0003](0003-silent-token-refresh.md) | Silent token refresh with a per-profile lock |
| [0002](0002-managed-profiles.md) | Managed profiles: switch, list, and an active default |
| [0001](0001-configuration-surface.md) | Configuration surface: one `--domain` knob, fixed identity constants |
