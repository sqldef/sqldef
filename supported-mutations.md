# Supported Mutations

sqldef compares a desired schema to the current one and emits DDL to close the gap. Database engines differ in which `ALTER` forms they accept: some mutations happen in place, some replace an object, and some require dropping and recreating objects or rebuilding a table.

Each cell shows the **status** and the **strategy sqldef uses**:

## Key

### Status

| Icon | Meaning |
|---|---|
| ✅ | Converges using the engine's preferred strategy |
| ⚠️ | Converges with caveats, or via a fallback strategy instead of the engine's preferred one |
| ❌ | Not supported (see note for engine requirement) |
| `n/a` | Object or mutation does not exist on this engine |

### Strategy

| Strategy | Meaning |
|---|---|
| `alter` | In-place DDL (`ALTER TABLE`, `CHANGE COLUMN`, `sp_rename`, `CREATE INDEX`, `ALTER TYPE`, `COMMENT ON`, `GRANT`/`REVOKE`, `ENABLE ROW LEVEL SECURITY`) |
| `replace` | `CREATE OR REPLACE` / `CREATE OR ALTER` |
| `drop_create` | Drop and recreate the object |
| `dependents` | Drop and recreate dependent objects around the inner mutation |
| `column_copy` | Add new column, copy data with `UPDATE`, drop old column |

> **Note on `--enable-drop`:** Destructive operations (e.g., `DROP COLUMN`, `DROP VIEW`, `DROP INDEX`, `DROP TRIGGER`, `REVOKE`) require `--enable-drop` (default off) or an equivalent `manage:` rule. Dropping constraints (`DROP CONSTRAINT`, `DROP PRIMARY KEY`, `DROP FOREIGN KEY`) does not.

<!-- Notes use <sup>[N](#section-N)</sup> links and <a id="section-N"></a> anchors in
     per-section lists rather than GFM [^N] footnotes, which GitHub always hoists to the
     bottom of the page. Section prefixes: col-, idx-, view-, obj-. -->

## Tables and Columns

| Scenario | PostgreSQL | MySQL | SQL Server | SQLite |
|---|---|---|---|---|
| Rename table | ✅ `alter` | ✅ `alter` | ✅ `alter` | ✅ `alter` |
| Add column | ✅ `alter` | ✅ `alter` | ✅ `alter` | ✅ `alter` |
| Drop column | ✅ `alter` | ✅ `alter` | ✅ `alter` | ✅ `alter` |
| Drop column used by a view | ⚠️ `dependents`<sup>[1](#col-1)</sup> | ✅ `alter` | ✅ `alter`<sup>[2](#col-2)</sup> | ✅ `dependents` |
| Rename column | ✅ `alter` | ✅ `alter` | ✅ `alter` | ✅ `alter` |
| Rename column & change type | ✅ `alter` | ✅ `alter` | ✅ `alter` | ⚠️ `column_copy`<sup>[3](#col-3)</sup> |
| Change column type | ✅ `alter` | ✅ `alter` | ✅ `alter` | ❌<sup>[4](#col-4)</sup> |
| Change column type used by a view | ✅ `dependents`<sup>[5](#col-5)</sup> | ✅ `alter` | ✅ `alter`<sup>[2](#col-2)</sup> | ❌<sup>[4](#col-4)</sup> |
| Change nullability | ✅ `alter` | ✅ `alter` | ✅ `alter` | ❌<sup>[6](#col-6)</sup> |
| Change default | ✅ `alter` | ✅ `alter` | ✅ `drop_create` | ❌<sup>[4](#col-4)</sup> |
| Change column collation | ✅ `alter` | ✅ `alter` | ❌<sup>[7](#col-7)</sup> | ❌<sup>[4](#col-4)</sup> |
| Change table/column comment | ✅ `alter` | ✅ `alter` | ❌<sup>[8](#col-8)</sup> | `n/a` |
| Add `VIRTUAL` generated column | ✅ `alter`<sup>[9](#col-9)</sup> | ✅ `alter` | ❌<sup>[10](#col-10)</sup> | ✅ `alter` |
| Add `STORED` generated column | ✅ `alter`<sup>[9](#col-9)</sup> | ✅ `alter`<sup>[11](#col-11)</sup> | ❌<sup>[10](#col-10)</sup> | ❌<sup>[4](#col-4)</sup> |
| Change generated column expression | ❌<sup>[9](#col-9)</sup> | ✅ `alter`<sup>[12](#col-12)</sup> | ❌<sup>[10](#col-10)</sup> | ❌<sup>[4](#col-4)</sup> |
| Change generated column storage | ❌<sup>[9](#col-9)</sup> | ✅ `drop_create`<sup>[11](#col-11)</sup> | ❌<sup>[10](#col-10)</sup> | ❌<sup>[4](#col-4)</sup> |
| Add/change identity / `AUTO_INCREMENT` | ✅ `alter` | ✅ `alter`<sup>[13](#col-13)</sup> | ❌<sup>[14](#col-14)</sup> | ❌<sup>[4](#col-4)</sup> |

1. <a id="col-1"></a>PostgreSQL rejects [`DROP COLUMN`](https://www.postgresql.org/docs/current/sql-altertable.html) while a view depends on the column. `psqldef` updates or drops changed views before `DROP COLUMN`, so this works when the view is edited or removed in the desired schema, but fails for unmodified `SELECT *` views or materialized views.
2. <a id="col-2"></a>Ordinary views do not block `DROP COLUMN` or `ALTER COLUMN` in SQL Server. [Schema-bound views](https://learn.microsoft.com/en-us/sql/t-sql/statements/create-view-transact-sql) (`WITH SCHEMABINDING`) do, and `mssqldef` does not parse `WITH SCHEMABINDING`.
3. <a id="col-3"></a>SQLite's general strategy is a [12-step table rebuild](https://www.sqlite.org/lang_altertable.html#making_other_kinds_of_table_schema_changes). `sqlite3def` uses `ADD COLUMN` + `UPDATE` + `DROP COLUMN`, which fails on non-empty tables for `NOT NULL` columns without a default and on constrained, indexed, or view-referenced columns.
4. <a id="col-4"></a>SQLite requires a [12-step table rebuild](https://www.sqlite.org/lang_altertable.html#making_other_kinds_of_table_schema_changes) for column changes `ALTER TABLE` cannot express (column type, default, collation, `STORED` generated columns, generated expressions, `AUTOINCREMENT`). `sqlite3def` does not rebuild tables. When `sqlite3def` matches two generated columns (`VIRTUAL` or `STORED`) by name or a valid `@renamed` annotation, it reports a detected expression change before applying any DDL. A direct input rename is allowed. For new generated columns, `sqlite3def` orders additions and renames so the expression can bind its inputs. It rejects missing strict references and unsafe dependencies during planning. Changing only the storage mode does not trigger the expression error. ([#1461](https://github.com/sqldef/sqldef/discussions/1461))
5. <a id="col-5"></a>`psqldef` drops dependent views and materialized views around `ALTER COLUMN ... TYPE` and recreates them when `--enable-drop` is set (see [psqldef](./cmd-psqldef.md#create-or-replace-view)). Does not cover views reading the column through a function or partition/inheritance child.
6. <a id="col-6"></a>SQLite 3.53+ supports [`ALTER COLUMN ... SET/DROP NOT NULL`](https://www.sqlite.org/lang_altertable.html#alter_table_alter_column) (older versions require a table rebuild); `sqlite3def` does not support nullability changes. ([#1461](https://github.com/sqldef/sqldef/discussions/1461))
7. <a id="col-7"></a>SQL Server supports [`ALTER COLUMN ... COLLATE`](https://learn.microsoft.com/en-us/sql/t-sql/statements/alter-table-transact-sql), but `mssqldef` does not export column collations.
8. <a id="col-8"></a>SQL Server stores comments as [extended properties](https://learn.microsoft.com/en-us/sql/relational-databases/system-stored-procedures/sp-addextendedproperty-transact-sql) (`sp_addextendedproperty` / `sp_updateextendedproperty`); `mssqldef` does not manage them.
9. <a id="col-9"></a>PostgreSQL supports `STORED` (12+) and `VIRTUAL` (18+) [generated columns](https://www.postgresql.org/docs/current/ddl-generated-columns.html), `ALTER COLUMN ... SET EXPRESSION` (17+), and no in-place storage switch (requires drop and recreate). `psqldef` can add generated columns via `ADD COLUMN`, but does not export or diff existing generated columns. ([#1106](https://github.com/sqldef/sqldef/discussions/1106))
10. <a id="col-10"></a>SQL Server supports computed columns (`AS (...) [PERSISTED]`) and [`ALTER COLUMN ... ADD|DROP PERSISTED`](https://learn.microsoft.com/en-us/sql/t-sql/statements/alter-table-transact-sql); `mssqldef` does not parse, export, or manage them.
11. <a id="col-11"></a>TiDB cannot add a `STORED` [generated column](https://docs.pingcap.com/tidb/stable/generated-columns) or switch between `VIRTUAL` and `STORED` via `ALTER TABLE`.
12. <a id="col-12"></a>MariaDB and TiDB reject modifying `STORED` generated column expressions in place via `CHANGE COLUMN`.
13. <a id="col-13"></a>TiDB cannot add [`AUTO_INCREMENT`](https://docs.pingcap.com/tidb/stable/auto-increment) to an existing column.
14. <a id="col-14"></a>SQL Server cannot add or remove [`IDENTITY`](https://learn.microsoft.com/en-us/sql/t-sql/statements/alter-table-column-definition-transact-sql) in place (requires a table rebuild); `mssqldef` does not support changing `IDENTITY` on an existing column.

## Constraints and Indexes

| Scenario | PostgreSQL | MySQL | SQL Server | SQLite |
|---|---|---|---|---|
| Add unique constraint | ✅ `alter` | ✅ `alter` | ⚠️ `alter`<sup>[1](#idx-1)</sup> | ❌<sup>[2](#idx-2)</sup> |
| Change unique constraint | ✅ `drop_create` | ✅ `drop_create` | ⚠️ `drop_create`<sup>[1](#idx-1)</sup> | ❌<sup>[2](#idx-2)</sup> |
| Add foreign key | ✅ `alter` | ✅ `alter` | ✅ `alter` | ❌<sup>[2](#idx-2)</sup> |
| Change foreign key | ✅ `drop_create` | ✅ `drop_create` | ✅ `drop_create` | ❌<sup>[2](#idx-2)</sup> |
| Add primary key | ✅ `alter` | ✅ `alter` | ✅ `alter` | ❌<sup>[2](#idx-2)</sup> |
| Change primary key | ✅ `drop_create` | ✅ `drop_create`<sup>[3](#idx-3)</sup> | ✅ `drop_create` | ❌<sup>[2](#idx-2)</sup> |
| Change primary key (referenced by FK) | ✅ `dependents` | ✅ `dependents`<sup>[3](#idx-3)</sup> | ✅ `dependents` | ❌<sup>[2](#idx-2)</sup> |
| Add `CHECK` | ✅ `alter` | ✅ `alter` | ✅ `alter` | ⚠️ `alter`<sup>[4](#idx-4)</sup> |
| Change `CHECK` | ✅ `drop_create` | ✅ `drop_create` | ✅ `drop_create` | ❌<sup>[4](#idx-4)</sup> |
| Add index | ✅ `alter` | ✅ `alter` | ✅ `alter` | ✅ `alter` |
| Change index | ✅ `drop_create` | ✅ `drop_create` | ✅ `drop_create` | ✅ `drop_create` |
| Rename index | ✅ `alter` | ✅ `alter` | ✅ `alter` | ✅ `drop_create` |

1. <a id="idx-1"></a>Standalone `ALTER TABLE ... ADD CONSTRAINT ... UNIQUE` is supported; inline `UNIQUE` constraints in `CREATE TABLE` are emitted as unique indexes.
2. <a id="idx-2"></a>SQLite requires a [12-step table rebuild](https://www.sqlite.org/lang_altertable.html#making_other_kinds_of_table_schema_changes) to add or change `UNIQUE`, `FOREIGN KEY`, or `PRIMARY KEY` constraints; `sqlite3def` does not rebuild tables. ([#1460](https://github.com/sqldef/sqldef/discussions/1460), [#1461](https://github.com/sqldef/sqldef/discussions/1461))
3. <a id="idx-3"></a>TiDB cannot [`DROP PRIMARY KEY`](https://docs.pingcap.com/tidb/stable/clustered-indexes) on a clustered index.
4. <a id="idx-4"></a>SQLite 3.53+ supports [adding and dropping named `CHECK` constraints](https://sqlite.org/releaselog/3_53_0.html) (older versions require a table rebuild). `sqlite3def` adds named table-level `CHECK` constraints only; unnamed or column-level `CHECK`s and `CHECK` edits are not supported. ([#1461](https://github.com/sqldef/sqldef/discussions/1461))

## Views and Triggers

| Scenario | PostgreSQL | MySQL | SQL Server | SQLite |
|---|---|---|---|---|
| Change view | ✅ `replace` | ✅ `replace` | ⚠️ `drop_create`<sup>[1](#view-1)</sup> | ✅ `drop_create` |
| Change view used by another view | ✅ `dependents` | ✅ `replace` | ⚠️ `drop_create`<sup>[1](#view-1)</sup> | ✅ `drop_create` |
| Change trigger | ⚠️ `drop_create`<sup>[2](#view-2)</sup> | ✅ `drop_create`<sup>[3](#view-3)</sup> | ✅ `replace` | ✅ `drop_create` |

1. <a id="view-1"></a>SQL Server 2016 SP1+ supports [`CREATE OR ALTER VIEW`](https://learn.microsoft.com/en-us/sql/t-sql/statements/create-view-transact-sql) (preserving permissions); `mssqldef` always emits `DROP VIEW` + `CREATE VIEW`.
2. <a id="view-2"></a>PostgreSQL 14+ supports [`CREATE OR REPLACE TRIGGER`](https://www.postgresql.org/docs/current/sql-createtrigger.html); `psqldef` always emits `DROP TRIGGER` + `CREATE TRIGGER`.
3. <a id="view-3"></a>TiDB does not support [triggers](https://docs.pingcap.com/tidb/stable/mysql-compatibility).

## Functions, Enums, and Other Objects

| Scenario | PostgreSQL | MySQL | SQL Server | SQLite |
|---|---|---|---|---|
| Add enum value | ✅ `alter` | ✅ `alter` | `n/a` | `n/a` |
| Remove enum value | ❌<sup>[1](#obj-1)</sup> | ✅ `alter` | `n/a` | `n/a` |
| Change function body | ✅ `replace` | ❌<sup>[2](#obj-2)</sup> | ❌<sup>[3](#obj-3)</sup> | `n/a` |
| Change function signature | ✅ `drop_create` | ❌<sup>[2](#obj-2)</sup> | ❌<sup>[3](#obj-3)</sup> | `n/a` |
| Change stored procedure | ❌<sup>[4](#obj-4)</sup> | ❌<sup>[2](#obj-2)</sup> | ❌<sup>[3](#obj-3)</sup> | `n/a` |
| Create/change sequence | ✅ `alter`<sup>[5](#obj-5)</sup> | `n/a`<sup>[5](#obj-5)</sup> | ❌<sup>[5](#obj-5)</sup> | `n/a` |
| Create/drop schema | ⚠️ `alter`<sup>[6](#obj-6)</sup> | `n/a` | ❌<sup>[6](#obj-6)</sup> | `n/a` |
| Add/drop partition | ⚠️ `alter`<sup>[7](#obj-7)</sup> | ⚠️ `alter`<sup>[8](#obj-8)</sup> | ❌<sup>[9](#obj-9)</sup> | `n/a` |
| Change table options | ⚠️ `alter`<sup>[10](#obj-10)</sup> | ❌<sup>[11](#obj-11)</sup> | `n/a` | `n/a` |
| Change privileges | ✅ `alter`<sup>[12](#obj-12)</sup> | ❌<sup>[13](#obj-13)</sup> | ❌<sup>[13](#obj-13)</sup> | `n/a` |

1. <a id="obj-1"></a>PostgreSQL has no `ALTER TYPE ... DROP VALUE` (requires creating a new type, migrating columns, and dropping the old type); `psqldef` skips removed enum values. ([#1466](https://github.com/sqldef/sqldef/discussions/1466))
2. <a id="obj-2"></a>MySQL requires `DROP` + `CREATE` for stored function or procedure body/signature changes ([`ALTER FUNCTION`](https://dev.mysql.com/doc/refman/8.4/en/alter-function.html) / `ALTER PROCEDURE` only change characteristics); `mysqldef` does not export or manage functions or procedures.
3. <a id="obj-3"></a>SQL Server supports [`CREATE OR ALTER FUNCTION`](https://learn.microsoft.com/en-us/sql/t-sql/statements/create-function-transact-sql) / `PROCEDURE` (or `DROP` + `CREATE` when changing function kind); `mssqldef` does not export or manage functions or procedures.
4. <a id="obj-4"></a>PostgreSQL supports [`CREATE OR REPLACE PROCEDURE`](https://www.postgresql.org/docs/current/sql-createprocedure.html) (or `DROP` + `CREATE` for signature changes); `psqldef` does not manage stored procedures.
5. <a id="obj-5"></a>`psqldef` manages sequences declared with `CREATE SEQUENCE`, but never drops one (see [psqldef](./cmd-psqldef.md#managing-sequences)). MariaDB, TiDB and SQL Server also support sequences, which `mysqldef` and `mssqldef` do not manage.
6. <a id="obj-6"></a>`psqldef` emits `CREATE SCHEMA` but not `DROP SCHEMA`. `mssqldef` emits `CREATE SCHEMA` but does not export schemas, making applies non-idempotent.
7. <a id="obj-7"></a>`psqldef` creates and drops `PARTITION OF` child tables, but does not alter partition bounds and `--export` omits `PARTITION BY`. ([#1465](https://github.com/sqldef/sqldef/discussions/1465))
8. <a id="obj-8"></a>`mysqldef` supports `ADD PARTITION` and `DROP PARTITION` for `RANGE` / `LIST` on already-partitioned tables; adding/removing partitioning or `REORGANIZE PARTITION` is not supported.
9. <a id="obj-9"></a>SQL Server partition functions and partition schemes are not supported.
10. <a id="obj-10"></a>`psqldef` manages table storage parameters (`WITH (...)`) with `ALTER TABLE ... SET` / `RESET`; `UNLOGGED` ([#1464](https://github.com/sqldef/sqldef/discussions/1464)) is not managed.
11. <a id="obj-11"></a>`mysqldef` does not alter `ENGINE`, table `DEFAULT CHARSET`/`COLLATE`, or `ROW_FORMAT` ([#644](https://github.com/sqldef/sqldef/discussions/644)); TiDB table options (`SHARD_ROW_ID_BITS`, `PRE_SPLIT_REGIONS`, `AUTO_ID_CACHE`) are managed.
12. <a id="obj-12"></a>Manages [`GRANT`](https://www.postgresql.org/docs/current/sql-grant.html) / [`REVOKE`](https://www.postgresql.org/docs/current/sql-revoke.html) for roles configured via `manage.privilege` (or deprecated `managed_roles`; see [psqldef](./cmd-psqldef.md#managing-privileges)).
13. <a id="obj-13"></a>`mysqldef` and `mssqldef` do not export or manage privileges (`GRANT` / `REVOKE`).

## Engine-Specific Mutations

### PostgreSQL

| Scenario | Support | Notes |
|---|---|---|
| Change materialized view | ❌ | [`CREATE MATERIALIZED VIEW`](https://www.postgresql.org/docs/current/sql-creatematerializedview.html) has no `OR REPLACE` (requires drop and recreate). `psqldef` creates and drops materialized views, but does not diff existing definitions. |
| Rename enum value | ✅ `alter` | `ALTER TYPE ... RENAME VALUE` via `-- @renamed`. |
| Rename enum type | ✅ `alter` | `ALTER TYPE ... RENAME TO` via `-- @renamed`. |
| Change policy | ⚠️ `drop_create` | PostgreSQL supports in-place [`ALTER POLICY`](https://www.postgresql.org/docs/current/sql-alterpolicy.html) for roles, `USING`, and `WITH CHECK`; `psqldef` always emits `DROP POLICY` + `CREATE POLICY`. |
| Enable/force row-level security | ✅ `alter` | `ALTER TABLE ... ENABLE/FORCE ROW LEVEL SECURITY`; `DISABLE` / `NO FORCE` requires `--enable-drop`. |
| Change owner | ✅ `alter` | `ALTER ... OWNER TO` for roles configured via `manage.owner` (see [psqldef](./cmd-psqldef.md#managing-owners)). |
| Add exclusion constraint | ✅ `alter` | `ALTER TABLE ... ADD CONSTRAINT ... EXCLUDE`. |
| Change exclusion constraint | ✅ `drop_create` | `DROP CONSTRAINT` + `ADD CONSTRAINT ... EXCLUDE`. |
| Change domain | ⚠️ `alter` | Supports default, `NOT NULL`, and `CHECK` via [`ALTER DOMAIN`](https://www.postgresql.org/docs/current/sql-alterdomain.html); base type and collation changes require drop and recreate (not supported). |
| Create/drop extension | ✅ `alter` | `CREATE`/`DROP EXTENSION`; selective management via `manage.extension` (see [psqldef](./cmd-psqldef.md#managing-extensions)). |

### MySQL

| Scenario | Support | Notes |
|---|---|---|
| Reorder column (`FIRST` / `AFTER`) | ✅ `alter` | `CHANGE COLUMN ... FIRST` / `AFTER`. ([#1438](https://github.com/sqldef/sqldef/discussions/1438)) |
| Change scheduled event | ✅ `alter` | `ALTER EVENT`; TiDB does not support events. |

### SQL Server

| Scenario | Support | Notes |
|---|---|---|
| Change indexed view | ❌ | Requires `WITH SCHEMABINDING`, which `mssqldef` does not parse. |
| Change security policy (RLS) | ❌ | [`CREATE`/`ALTER SECURITY POLICY`](https://learn.microsoft.com/en-us/sql/t-sql/statements/create-security-policy-transact-sql) is not supported. |
| Create/drop synonym | ❌ | `CREATE`/`DROP SYNONYM` is not supported. |
| Create/change user-defined type | ❌ | Alias and table `CREATE TYPE` are not supported. |
