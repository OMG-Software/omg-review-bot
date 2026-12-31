# Axis: Data Integrity and Migrations

Load when the change alters a database schema, writes a migration or backfill, changes ORM models or constraints, or rewrites stored data. Use with `review-angles.md`; `languages/sql.md` has the SQL- and framework-specific forms.

- Reversible? Is there a down migration, or a documented forward-only plan? Walk the down step or rollback note against everything the up step creates or changes: tables, columns (count them, and check their nullability and defaults as the note describes them), functions, triggers, policies, grants, audit or enum values and widened `CHECK` constraints. Then check the order: an object can't be dropped while a function, trigger, view or column still depends on it. A `CHECK` or enum widened to accept new values can't be narrowed again while rows hold them, so the note must say what happens to those rows.
- Locking: will `ALTER`/index creation lock a hot table? Is it batched?
- Mixed-version window: the old app running against the new schema, and the reverse.
- Backfills: idempotent, resumable, throttled?
- Constraints: is uniqueness or foreign-key integrity enforced in the DB, or only in app code (which races)?
