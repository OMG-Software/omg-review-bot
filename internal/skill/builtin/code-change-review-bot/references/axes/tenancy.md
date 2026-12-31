# Axis: Multi-Tenancy

Load when the code serves more than one tenant (an organisation, workspace, account or boundary) from shared infrastructure. That includes code that reads or writes tenant-scoped data, adds tables, caches, search indexes, queues, jobs or exports, or builds admin and support tools. Use with `review-angles.md`. `axes/access.md` covers who may act, and this axis covers whose data they reach.

- **Every query is scoped.** Each read and write of tenant data filters by the tenant from the authenticated context, never from a request field. That includes joins (a join to another table without its tenant filter can pull another tenant's rows), subqueries, counts, aggregates, bulk updates and deletes.
- **Enforced below the application where possible.**
  - Use row-level security, or put the tenant in composite primary and foreign keys, so a row can't reference another tenant's row.
  - Separate schemas or databases also work.
  - With row-level security, the tenant setting is set for each transaction and can't survive into the next user of a pooled connection.
- **IDs.** A global or guessable ID never grants access: a lookup by ID still checks the tenant. Scope unique constraints per tenant where that is meant, and make them global only where they must be.
- **Background work.** Jobs, messages and scheduled tasks carry their tenant explicitly and set the scope again when they run. A "current tenant" in a global or thread-local must not leak from one job to the next on a shared worker. A job over all tenants isolates one tenant's failure from the others.
- **Shared stores.** Cache keys, search indexes, object-storage paths, queue names, rate-limit keys, metric labels and exported files all include the tenant (`axes/caching.md`).
- **Fairness.** One tenant's traffic or data size must not starve the others. Use per-tenant quotas and rate limits, pagination, and bounded batch sizes.
- **Tenant lifecycle.** Suspending, exporting and deleting a tenant must reach every store its data goes to: search, caches, object storage, analytics, backups by their retention. A new table or store joins those paths in the same change. Deleting one tenant must never touch another.
- **Admin and support tools.** Cross-tenant access is explicit, authorized for that purpose, as narrow as the task needs, and audited.
- **Per-tenant configuration.** A tenant's settings can't change another tenant's behaviour, and a missing setting falls back to a safe default.
- **Tests.** Each new read or write path gets a test with two tenants that asserts the other tenant's data is neither returned nor changed.
