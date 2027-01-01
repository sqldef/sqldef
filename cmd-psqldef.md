# psqldef

`psqldef` works the same way as `psql` for setting connection information.

```
Usage:
  psqldef [OPTION]... DBNAME --export
  psqldef [OPTION]... DBNAME --apply < desired.sql
  psqldef [OPTION]... DBNAME --dry-run < desired.sql
  psqldef [OPTION]... current.sql < desired.sql

Application Options:
  -U, --user=USERNAME         PostgreSQL user name (default: postgres)
  -W, --password=PASSWORD     PostgreSQL user password, overridden by $PGPASSWORD
  -h, --host=HOSTNAME         Host or socket directory to connect to the PostgreSQL server (default: 127.0.0.1)
  -p, --port=PORT             Port used for the connection (default: 5432)
      --password-prompt       Force PostgreSQL user password prompt
  -f, --file=FILENAME         Read desired SQL from the file, rather than stdin (default: -)
      --dry-run               Don't run DDLs but just show them
      --check                 Like --dry-run, but exit with code 2 when DDL would be applied (useful as a CI gate to detect schema drift)
      --apply                 Apply DDLs to the database (default, but will require this flag in future versions)
      --export                Just dump the current schema to stdout
      --enable-drop           Enable destructive changes such as DROP for TABLE, SCHEMA, ROLE, USER, FUNCTION, PROCEDURE, TRIGGER, VIEW, INDEX, SEQUENCE, TYPE
      --skip-view             Skip managing views/materialized views
      --skip-extension        Skip managing extensions
      --skip-partition        Skip managing partitioned tables
      --disable-ddl-transaction
                              Execute DDL statements outside a transaction block
      --before-apply=SQL      Execute the given string before applying the regular DDLs
      --config=PATH           YAML configuration file (can be specified multiple times)
      --config-inline=YAML    YAML configuration as inline string (can be specified multiple times)
      --help                  Show this help
      --version               Show version information
```

Use `PGSSLMODE` environment variable to specify sslmode.

## Synopsis

```shell
# Verify PostgreSQL server connectivity
$ psql -U postgres test -c "select 1;"
 ?column?
----------
        1
(1 row)

# Export current schema
$ psqldef -U postgres test --export
CREATE TABLE public.users (
    id bigint NOT NULL,
    name text,
    age integer
);

CREATE TABLE public.bigdata (
    data bigint
);

# Save it to edit
$ psqldef -U postgres test --export > schema.sql
```

Update schema.sql as follows:

```diff
 CREATE TABLE users (
     id bigint NOT NULL PRIMARY KEY,
-    name text,
     age int
 );

-CREATE TABLE bigdata (
-    data bigint
-);
```

And then run:

```shell
# Preview migration plan (dry run)
$ psqldef -U postgres test --dry-run < schema.sql
-- dry run --
BEGIN;
DROP TABLE bigdata;
ALTER TABLE users DROP COLUMN name;
COMMIT;

# Apply DDLs
$ psqldef -U postgres test --apply < schema.sql
-- Apply --
BEGIN;
DROP TABLE bigdata;
ALTER TABLE users DROP COLUMN name;
COMMIT;

# Operations are idempotent - safe to run multiple times
$ psqldef -U postgres test --apply < schema.sql
-- Nothing is modified --

# By default, DROP operations are skipped (safe mode)
# To enable DROP TABLE, DROP COLUMN, etc., use --enable-drop
$ psqldef -U postgres test --apply --enable-drop < schema.sql
-- Apply --
BEGIN;
DROP TABLE users;
COMMIT;

# Managing table privileges for specific roles via config
$ cat schema.sql
CREATE TABLE users (
    id bigint NOT NULL PRIMARY KEY,
    name text
);
GRANT SELECT ON TABLE users TO readonly_user;
GRANT SELECT, INSERT, UPDATE ON TABLE users TO app_user;

# Use config file to filter tables and manage privileges
$ cat > config.yml <<EOF
target_tables: |
  public\.users
  public\.posts_\d+
skip_tables: |
  migrations
  temp_.*
skip_views: |
  materialized_view_.*
target_schema: |
  public
  app
managed_roles:
  - readonly_user
  - app_user
enable_drop: true
dump_concurrency: 4
create_index_concurrently: true
EOF
$ psqldef -U postgres test --apply --config=config.yml < schema.sql

# Use inline YAML configuration with managed roles
$ psqldef -U postgres test --apply --config-inline="managed_roles: [readonly_user, app_user]" < schema.sql

# Multiple configs (later values override earlier ones)
$ psqldef -U postgres test --apply --config=base.yml --config-inline="skip_tables: archived_.*" < schema.sql

# Execute DDLs outside a transaction block
$ psqldef -U postgres test --apply --disable-ddl-transaction < schema.sql
```

Use `--disable-ddl-transaction` for PostgreSQL-compatible databases that reject multiple DDL statements in one transaction block, such as Aurora DSQL. This flag is equivalent to `--config-inline "disable_ddl_transaction: true"`.

psqldef sends the statements of a transaction to the server in one round trip, so `--apply` prints them once they have run. When one of them fails, it prints the statements up to that one, `ROLLBACK;` and the error, as when they ran one at a time.

## Offline Mode (File-to-File Comparison)

psqldef can compare two schema files **without connecting to a database**. This is useful for CI/CD pipelines, schema validation, and generating migration scripts.

### How It Works

When the database argument ends with `.sql`, psqldef operates in offline mode:

```shell
# Normal mode: connects to database
$ psqldef -U postgres mydb --apply < schema.sql

# Offline mode: compares two files (no database connection)
$ psqldef current.sql < desired.sql
```

In offline mode:
- No database connection is established
- The tool compares two SQL files (current vs desired)
- DDL statements are generated to show what would change
- Changes are **always** shown in dry-run mode (not applied to any database)
- The version of the server is unknown. PostgreSQL 13 and earlier store `EXTRACT(year FROM t)` in a view as `date_part('year', t)`, and `--export` writes that, so comparing such an export with a schema file that says `EXTRACT` shows a difference that a live comparison does not

### Basic Usage

```shell
# Compare two schema files
$ psqldef current_schema.sql < desired_schema.sql
-- dry run --
BEGIN;
ALTER TABLE ""."users" ADD COLUMN "email" text NOT NULL;
CREATE INDEX idx_users_email ON users(email);
COMMIT;

# Using --file flag instead of stdin
$ psqldef --file desired_schema.sql current_schema.sql

# Verify idempotency (compare identical schemas)
$ psqldef desired_schema.sql < desired_schema.sql
-- Nothing is modified --
```

## Supported features

The following DDLs are generated by updating `CREATE TABLE`.
Some can also be used in the input schema.sql file.

- Tables: CREATE TABLE, DROP TABLE, ALTER TABLE RENAME TO, COMMENT ON TABLE, storage parameters (WITH, ALTER TABLE SET/RESET)
- Columns: ADD COLUMN, ALTER COLUMN, DROP COLUMN, ALTER COLUMN RENAME TO, GENERATED AS IDENTITY, COMMENT ON COLUMN, ALTER COLUMN SET STATISTICS
  - COLLATE on a column is changed with ALTER COLUMN TYPE. A column whose COLLATE is omitted keeps its current collation; write `COLLATE "default"` to change it back to the default. With `legacy_ignore_quotes: true`, only a quoted collation name such as `COLLATE "C"` is changed
- Constraints: PRIMARY KEY, FOREIGN KEY, CHECK, UNIQUE, EXCLUDE, ADD CONSTRAINT, DROP CONSTRAINT, INCLUDE, NULLS NOT DISTINCT
- Indexes: CREATE INDEX, CREATE UNIQUE INDEX, DROP INDEX, ALTER INDEX RENAME TO, CREATE INDEX CONCURRENTLY, INCLUDE, WHERE, COLLATE, operator classes, ASC/DESC, NULLS FIRST/LAST, NULLS NOT DISTINCT
- Views: CREATE VIEW, CREATE OR REPLACE VIEW, DROP VIEW, CREATE MATERIALIZED VIEW, DROP MATERIALIZED VIEW
- Schemas: CREATE SCHEMA, COMMENT ON SCHEMA. A comment that the schema file does not mention is left alone; write `COMMENT ON SCHEMA name IS NULL` to remove it. `--export` leaves out the comment `standard public schema`, which every new database has
- Extensions: CREATE EXTENSION, CREATE EXTENSION IF NOT EXISTS, DROP EXTENSION
- Types: CREATE TYPE, ENUM, ALTER TYPE ADD VALUE, removing and reordering enum values
- Privileges: GRANT, REVOKE (with managed_roles configuration)

## Example
### CREATE TABLE

```diff
+CREATE TABLE users (
+  id BIGINT PRIMARY KEY
+);
```

Remove the statement to DROP TABLE.

### ADD COLUMN

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY,
+  name VARCHAR(40)
 );
```

Remove the line to DROP COLUMN.

### CREATE INDEX

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY,
   name VARCHAR(40)
 );
+CREATE INDEX index_name on users (name);
```

Remove the line to DROP INDEX.

#### Unnamed indexes and constraints

An index, UNIQUE constraint, PRIMARY KEY, or foreign key declared without a name is matched to
an existing one by its definition, whatever that one is named. psqldef adds a missing one
without a name (`CREATE INDEX ON users (name)`, `ALTER TABLE users ADD UNIQUE (name)`), so
PostgreSQL chooses the name. Declared twice with the same definition, it stands for two indexes,
except for two constraints in one `CREATE TABLE`, which PostgreSQL creates as one.

Give an index a name if you refer to it by name, as `COMMENT ON INDEX` and
`-- @renamed from=old_name` do.

#### CREATE INDEX CONCURRENTLY

To create indexes without blocking writes, use the `create_index_concurrently` configuration:

```shell
# Using configuration file
$ cat > config.yml <<EOF
create_index_concurrently: true
EOF
$ psqldef -U postgres test --apply --config=config.yml < schema.sql

# Using inline configuration
$ psqldef -U postgres test --apply --config-inline="create_index_concurrently: true" < schema.sql

# Example output with create_index_concurrently enabled
-- Apply --
BEGIN;
ALTER TABLE users ADD COLUMN email VARCHAR(255);
COMMIT;
CREATE INDEX CONCURRENTLY idx_users_email ON users (email);  # Runs outside transaction
BEGIN;
COMMENT ON INDEX idx_users_email IS 'lookup by email';
COMMIT;
```

Note: CREATE INDEX CONCURRENTLY operations must run outside of transactions. psqldef runs every
statement in the order it generated them, so such a statement commits the transaction that
precedes it and the statements after it run in a new one. A run that creates an index
concurrently is therefore not atomic: if a later statement fails, what was committed before it
stays applied.

### ADD FOREIGN KEY

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY,
   name VARCHAR(40)
 );
 CREATE INDEX index_name on users (name);

 CREATE TABLE posts (
   user_id BIGINT,
+  CONSTRAINT fk_posts_user_id FOREIGN KEY (user_id) REFERENCES users (id)
 )
```

Remove the line to DROP CONSTRAINT.

### ADD POLICY

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY,
   name VARCHAR(40)
 );

+CREATE POLICY p_users ON users AS PERMISSIVE FOR ALL TO PUBLIC USING (id = (current_user)::integer) WITH CHECK ((name)::text = current_user)
```

Remove the line to DROP POLICY.

The `AS`, `FOR`, and `TO` clauses are optional; omitted clauses are treated as the PostgreSQL defaults (`AS PERMISSIVE FOR ALL TO PUBLIC`).

### ENABLE/FORCE ROW LEVEL SECURITY

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY,
   name VARCHAR(40)
 );

+ALTER TABLE users ENABLE ROW LEVEL SECURITY;
+ALTER TABLE users FORCE ROW LEVEL SECURITY;
```

Remove the `ENABLE ROW LEVEL SECURITY` line to DISABLE ROW LEVEL SECURITY, and the `FORCE ROW LEVEL SECURITY` line to NO FORCE ROW LEVEL SECURITY.

### Table storage parameters

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY
-);
+) WITH (parallel_workers = 0, fillfactor = 70);
```

Changed parameters are applied with `ALTER TABLE ... SET (...)`, and removed ones with `ALTER TABLE ... RESET (...)`, which, like DROP, only runs with `--enable-drop`.
`toast.*` parameters are supported; PostgreSQL discards them on tables without a TOAST table (e.g. only fixed-width columns), so declare them only where one exists.

### ALTER COLUMN SET STATISTICS

```diff
 CREATE TABLE users (
   id BIGINT PRIMARY KEY,
   name VARCHAR(40)
 );

+ALTER TABLE users ALTER COLUMN name SET STATISTICS 1000;
```

The target is set with `ALTER TABLE ONLY`, so the partitions and the inheritance children of the table keep their own. A target cannot be declared for a partition.

Remove the line to set the column back to the system default with `SET STATISTICS -1`, which requires `--enable-drop`. A target above 10000 is treated as 10000, as PostgreSQL stores it.

### CREATE (OR REPLACE) VIEW

```diff
 CREATE VIEW foo AS
   select u.id as id, p.id as post_id
   from  (
     mysqldef_test.users as u
     join mysqldef_test.posts as p on ((u.id = p.user_id))
   )
 ;
+ CREATE OR REPLACE VIEW foo AS select u.id as id, p.id as post_id from (users as u join posts as p on (((u.id = p.user_id) and (p.is_deleted = 0))));
```

Remove the line to DROP VIEW.

psqldef writes a view it replaces or creates again as the desired schema writes it. With the default `legacy_ignore_quotes: true`, only the name of the view is quoted. When `CREATE OR REPLACE VIEW` cannot make a change, such as removing a column, the view and the views that depend on it are dropped and created again.

PostgreSQL does not change the type of a column that a view or materialized view reads. With `--enable-drop`, psqldef drops the views that select from the table and read the column, in their FROM, joins or subqueries, and the views that depend on them, before `ALTER TABLE ... ALTER COLUMN ... TYPE`, and creates them again after it. A materialized view is filled again when it is created, unless the desired schema creates it `WITH NO DATA`, which leaves it empty until `REFRESH MATERIALIZED VIEW`. Privileges on those views of roles that psqldef does not manage are not restored. Without `--enable-drop`, or when a view reads the column through a function or from a partition or inheritance child of the table, the change fails as PostgreSQL reports it.

#### Functions in FROM

A view can use functions in FROM, such as `unnest(...)`, with `LATERAL` and `WITH ORDINALITY`. psqldef assumes such a function returns one column named after its alias. For a function that returns a composite type, several columns, or a column with its own name, write the column alias list in full, as PostgreSQL stores it. Otherwise the view is replaced on every run:

```sql
CREATE VIEW user_attrs AS
  SELECT u.id, j.key, e.value
  FROM users u
  CROSS JOIN LATERAL jsonb_each(u.attrs) AS j(key, value)
  CROSS JOIN LATERAL jsonb_array_elements(u.items) AS e(value);
```

## Column, Table, and Index Renaming

### Column Renaming

psqldef supports renaming columns using the `-- @renamed from=old_name` annotation:

```sql
CREATE TABLE users (
  id bigint NOT NULL,
  user_name text, -- @renamed from=username
  age integer
);
```

This generates:
```sql
ALTER TABLE users RENAME COLUMN username TO user_name;
```

For columns with special characters or spaces, use double quotes:

```sql
CREATE TABLE users (
  id bigint NOT NULL,
  column_with_underscore varchar(50), -- @renamed from="column-with-dash"
  normal_column text, -- @renamed from="special column"
);
```

### Table Renaming

psqldef supports renaming tables using the `-- @renamed from=old_name` annotation on the CREATE TABLE line:

```sql
CREATE TABLE users ( -- @renamed from=user_accounts
  id bigint NOT NULL,
  username text,
  age integer
);
```

You can also use the block comment style:

```sql
CREATE TABLE users /* @renamed from=user_accounts */ (
  id bigint NOT NULL,
  username text,
  age integer
);
```

This generates:
```sql
ALTER TABLE user_accounts RENAME TO users;
```

For tables with special characters or spaces, use double quotes:

```sql
CREATE TABLE user_profiles ( -- @renamed from="user accounts"
  id bigint NOT NULL,
  name text
);
```

You can combine table renaming with column renaming and other schema changes:

```sql
CREATE TABLE accounts ( -- @renamed from=old_accounts
  id bigint NOT NULL PRIMARY KEY,
  username varchar(100) NOT NULL, -- @renamed from=user_name
  is_active boolean DEFAULT true
);
```

### Index Renaming

psqldef supports renaming indexes using the `-- @renamed from=old_name` or `/* @renamed from=old_name */` annotation:

```sql
CREATE INDEX new_email_idx /* @renamed from=old_email_idx */ ON users (email);
```

This generates:
```sql
ALTER INDEX old_email_idx RENAME TO new_email_idx;
```

You can rename multiple indexes:

```sql
CREATE INDEX email_idx ON users (email); -- @renamed from=idx_email
CREATE INDEX username_idx ON users (username); -- @renamed from=idx_username
```

The rename annotation also works for unique indexes:

```sql
CREATE UNIQUE INDEX unique_email /* @renamed from=old_unique_email */ ON users (email);
```

### Enum Value Renaming

psqldef supports renaming enum values using the `-- @renamed from=old_value` or `/* @renamed from=old_value */` annotation (PostgreSQL 10+):

```sql
CREATE TYPE status AS ENUM (
  'active',
  'waiting' /* @renamed from=pending */,
  'inactive'
);
```

This generates:
```sql
ALTER TYPE status RENAME VALUE 'pending' TO 'waiting';
```

You can also use line comments:

```sql
CREATE TYPE priority AS ENUM (
  'minor', -- @renamed from=low
  'high'
);
```

Multiple values can be renamed at once:

```sql
CREATE TYPE level AS ENUM (
  'minor' /* @renamed from=low */,
  'normal' /* @renamed from=medium */,
  'critical' /* @renamed from=high */
);
```

### Removing and Reordering Enum Values

PostgreSQL can add an enum value at any position, but it can neither remove nor move one. With `--enable-drop`, psqldef creates the type again and moves the columns to it:

```sql
ALTER TYPE public.status RENAME TO status_sqldef_old;
CREATE TYPE public.status AS ENUM ('active', 'inactive');
ALTER TABLE public.users ALTER COLUMN status TYPE public.status USING status::text::public.status;
DROP TYPE public.status_sqldef_old;
ANALYZE public.users;
```

- Every table with a column of the type is rewritten under an `ACCESS EXCLUSIVE` lock, also when only the order changes. PostgreSQL has no way around it.
- Connections with prepared statements on such a column get errors like `cached plan must not change result type` until they are opened again, as after every change of a column type. Many drivers prepare statements on their own.
- The type keeps its owner, privileges and comment. `ANALYZE` runs for each rewritten table, because PostgreSQL drops the statistics of the columns.
- Defaults, CHECK constraints, and partial or expression indexes that depend on the type are dropped and created again from the schema file. The indexes of partitions get the names that PostgreSQL generates. `CONCURRENTLY` does not apply to these indexes, as their table is rewritten under a lock anyway.
- psqldef used to add every new value at the end of the type. If the database has values in another order than the schema file for that reason, upgrading psqldef creates the type again. Without `--enable-drop`, or if the type cannot be created again, `--check` reports the order as a difference (exit code 2). Look for it with `--dry-run` first.

psqldef asks the database beforehand, with `--dry-run` too, whether the type can be created again. If not, it applies the other changes and only shows these statements as `-- Skipped:`, with the reason in a warning. Values that the schema file adds are still added. The database cannot tell everything beforehand. If PostgreSQL rejects the migration, for example because the schema file still uses a removed value in a default, psqldef rolls it back, and applies the other changes without creating the type again, with the error in a warning. If these use a value that they add to an enum type, which PostgreSQL allows only after a commit, psqldef commits the new values first. If the type is not the only one that can be to blame, psqldef then goes on with each of the types alone, as if you ran it for each one. If `--before-apply` has statements other than `SET` and `RESET`, psqldef commits only one migration, so that they take effect once. It does not commit new values first then, and you have to run it again for the types that are left. `--dry-run` does not show that. The same goes for a `statement_timeout`, which a large table can exceed, if the server's messages are in English. A lock timeout or a deadlock ends psqldef with the error instead, so that you can run it again. If `--before-apply` has statements other than `SET` and `RESET`, psqldef does not look for rows with a removed value beforehand. If they drop a dependent object, run psqldef again. Without a database to ask, as when it compares two files, psqldef always shows the statements. They are skipped in these cases:

- `--enable-drop` is not given, `disable_ddl_transaction` is set, or `--before-apply` begins or ends a transaction itself.
- A row has a removed value. Update such rows first, or in `--before-apply`. To find them, psqldef reads the tables with a column of the type, which fails if row-level security applies to the role.
- An object that psqldef does not create again depends on the type or on a column of the type, such as a view, a function, a trigger, a policy, a composite type, a generated column, a partition key, a foreign key, or a table that the configuration excludes. psqldef cannot restore everything about such an object. Drop it first, or change the type by hand.
- Creating a constraint or an index again, or changing the type of a column, would lose something: a CHECK constraint is `NOT VALID`, an index has its own tablespace or operator class parameters, or a name, options or an access method that the schema file does not state, a partition has a default, a comment on a constraint, or a name, option, comment, `CLUSTER` or `REPLICA IDENTITY` of an index that its parent does not give it, or a column has a storage mode of its own.
- The connecting role, or the one that a `SET ROLE` in `--before-apply` gives, does not own the type or a table that depends on it.
- The type has the name of a built-in type such as `time`, or with `legacy_ignore_quotes: true` differs from another type only in the case of its name. With that setting, also if a table with a dependent default or CHECK constraint is not written in the case that the database has.
- The same run drops a column of the type or gives it another type. Run psqldef again after that.
- The same run creates an index concurrently, which would commit while the indexes and constraints that depend on the type are dropped. Run psqldef again after that.
- The expression of a dependent CHECK constraint, default or index is one that psqldef may not write back unchanged. It can only compare columns and literals with `=`, `<>`, `<`, `>`, `<=`, `>=` or `IN`, cast literals to the type and anything to `text`, and combine them with `AND`, `OR`, `NOT` and `IS`. `IN` does not count if psqldef warns that it uses the pgquery fallback for the schema file. For example, write `status IN ('active')` instead of `status = ANY (ARRAY['active'::status])`, and in a default `('active'::status)::text` instead of `'active'::status::text`.
- The values change their order, and a dependent CHECK constraint, default or index compares values of the type with `<`, `>`, `<=` or `>=`. The rows may not satisfy it in the new order.

### Enum Type Renaming

psqldef supports renaming an enum type itself using the `-- @renamed from=old_name` or `/* @renamed from=old_name */` annotation:

```sql
CREATE TYPE order_status /* @renamed from=order_state */ AS ENUM ('pending', 'shipped');
```

This generates:
```sql
ALTER TYPE order_state RENAME TO order_status;
```

The annotation can also be placed right after the parenthesis that opens the enum body:

```sql
CREATE TYPE order_status AS ENUM ( -- @renamed from=order_state
  'pending',
  'shipped'
);
```

Without the annotation, psqldef cannot tell a rename from a new type, so it creates the new type, rewrites every referencing column with `ALTER COLUMN ... TYPE ... USING`, and drops the old one. Each of those rewrites takes an `ACCESS EXCLUSIVE` lock and rewrites the whole table, while `ALTER TYPE ... RENAME TO` is a single catalog update.

Renaming the type can be combined with renaming and adding values in the same migration:

```sql
CREATE TYPE order_status /* @renamed from=order_state */ AS ENUM (
  'pending',
  'shipped' /* @renamed from=shipping */,
  'delivered'
);
```

Note: After the migration is complete, you can remove the `@renamed` annotation from your schema file. The annotation is only needed during the migration process.

## Configuration

Configuration can be provided through YAML files (`--config`) or inline YAML strings (`--config-inline`). Multiple configurations can be specified and will be merged in order.

### Using Configuration Files

```shell
$ psqldef -U postgres dbname --apply --config config.yml < schema.sql
```

### Using Inline Configuration

```shell
$ psqldef -U postgres dbname --apply --config-inline 'enable_drop: true' < schema.sql
```

### Combining Multiple Configurations

```shell
$ psqldef -U postgres dbname --apply \
  --config base.yml \
  --config-inline 'managed_roles: [app_user, readonly]' \
  --config-inline 'enable_drop: true' \
  < schema.sql
```

### Available Configuration Options

| Field | Type | Description |
|-------|------|-------------|
| `enable_drop` | boolean | Enable destructive changes (DROP statements). Equivalent to `--enable-drop` flag. Default is false. |
| `target_tables` | string | Regular expression patterns (one per line) to specify which tables to manage. Only tables matching these patterns will be processed. |
| `skip_tables` | string | Regular expression patterns (one per line) to specify which tables to skip. Tables matching these patterns will be ignored. |
| `skip_views` | string | Regular expression patterns (one per line) to specify which views/materialized views to skip. |
| `target_schema` | string | Schema names (one per line) to specify which schemas to manage. Only objects in these schemas will be processed, and `CREATE SCHEMA` is exported only for these names. |
| `managed_roles` | array | List of role names whose privileges (GRANT/REVOKE) should be managed. Only privileges for these roles will be applied. If not specified or empty, no privileges are managed. |
| `dump_concurrency` | integer | Number of parallel connections to use when exporting the schema. Improves performance for large schemas. Default is 1. |
| `create_index_concurrently` | boolean | When true, adds CONCURRENTLY to all CREATE INDEX statements. Default is false. |
| `disable_ddl_transaction` | boolean | When true, all DDL statements are executed outside of transactions. Required for Aurora DSQL which does not support transactional DDL. Default is false. |
| `clustered_primary_key` | boolean | When true, primary keys are treated as clustered: the INCLUDE columns of an existing primary key are ignored unless the desired primary key declares INCLUDE columns. Aurora DSQL forces every primary key to be clustered, implicitly including all other columns, so set this for Aurora DSQL. Default is false. |
| `legacy_ignore_quotes` | boolean | Controls identifier quoting behavior. When `true` (default), all identifiers are quoted in output. When `false`, identifiers preserve their original quoting from the source SQL. Default is `true` but will change to `false` in the next major version. See [Identifier Quoting](#identifier-quoting) for details. |
| `manage.extension` | array | List of `{target, drop}` rules for which extensions to manage; see [Managing Extensions](#managing-extensions). |
| `manage.function` | array | List of `{target, drop}` rules for which functions to manage; see [Managing Functions](#managing-functions). |
| `manage.privilege` | array | List of `{target, drop}` rules for which grantees' privileges to manage; see [Managing Privileges](#managing-privileges). |
| `manage.sequence` | array | List of `{target, drop}` rules for which sequences to manage; see [Managing Sequences](#managing-sequences). |
| `manage.owner` | bool or array | `true`, `false`, or a list of role names whose ownership to manage; see [Managing Owners](#managing-owners). |

### Managing Extensions

By default, psqldef manages every extension in the database (equivalent to `--skip-extension` being off). Some managed PostgreSQL services (e.g. AlloyDB) auto-install extensions such as `google_columnar_engine` that should never be diffed or dropped, while `--skip-extension` would also stop managing extensions you do want tracked, like `vector` or `pg_trgm`.

`--skip-extension` excludes all extensions from both the current and desired schemas. It applies consistently to live database comparisons, offline comparisons using a current SQL file, and `--export`. The flag takes precedence over `manage.extension`, so no extension is created, dropped, or exported when both are specified. To manage only selected extensions, omit `--skip-extension` and use `manage.extension`.

`manage.extension` restricts management to extensions matching a rule, leaving everything else untouched:

```yaml
manage:
  extension:
    - target: vector
    - target: pg_trgm
```

Rules are evaluated in order; the first match wins. `target` is a regular expression anchored with `^...$` (empty matches all). `drop` (default `false`) controls whether `DROP EXTENSION` is emitted for that extension when it's missing from the desired schema; otherwise the drop is commented out as `-- Skipped: ...`, regardless of `enable_drop`. Extensions matching no rule are excluded from both the diff and `--export` output.

If `manage.extension` is omitted, all extensions are managed as before. An empty `manage.extension:` section manages all extensions but disables drop for all of them by default.

`manage.extension` is part of a broader `manage:` configuration block for controlling which objects psqldef manages across all object types (tables, views, indexes, ...); see [object-management.md](object-management.md) for the full design. Besides `manage.extension`, `manage.function`, `manage.owner`, `manage.privilege` and `manage.sequence`, other `manage:` keys are not implemented yet and are ignored with a warning.

### Managing Sequences

psqldef manages the sequences a schema file declares with `CREATE SEQUENCE`. The sequence a `serial` column creates is not one of them, as long as it still carries the name `serial` asks for — `<table>_<column>_seq`, with the table and the column shortened to fit when it would be too long. Such a sequence belongs to that column's definition, so declaring it separately would define the same object twice.

A sequence under any other name *is* managed, because the name is then part of the schema: a `GRANT USAGE ON SEQUENCE` or a `DEFAULT nextval()` elsewhere spells it out. This happens when a column is renamed after it was created, since the sequence keeps the old column's name. Such a column is exported as its underlying type with a `DEFAULT nextval()`, rather than as `serial`, and the sequence is exported beside it:

```sql
-- f_app_group_no was created as bigserial under its old name, f_group_no
CREATE SEQUENCE "public"."app_group_f_group_no_seq" AS bigint START WITH 1 INCREMENT BY 1 MINVALUE 1 MAXVALUE 9223372036854775807 CACHE 1 NO CYCLE;

CREATE TABLE "public"."app_group" (
    "f_app_group_no" bigint NOT NULL DEFAULT nextval('app_group_f_group_no_seq'::regclass)
);

ALTER SEQUENCE "public"."app_group_f_group_no_seq" OWNED BY "public"."app_group"."f_app_group_no";
```

Exporting it as `bigserial` instead would drop the name, and a database rebuilt from that export would get a sequence called `app_group_f_app_group_no_seq`, breaking anything that names the original.

PostgreSQL drops an owned sequence when its column is dropped. A default that calls `nextval()` does not establish that dependency. A column can own a sequence even without a default. `--export` reads the dependency from `pg_depend` and writes `ALTER SEQUENCE ... OWNED BY` after the table, so the default can refer to the sequence and the sequence can then refer to the column.

For a declared sequence, use `ALTER SEQUENCE s OWNED BY [schema.]table.column` to set or move the dependency, or `ALTER SEQUENCE s OWNED BY NONE` to remove it. Declare the target table and column in the desired schema. The table and sequence must be in the same schema and have the same role owner. The role is managed separately with `manage.owner` and `OWNER TO`. Changing just the dependency preserves the sequence value.

Omitting `OWNED BY` keeps the existing dependency, so older schema files still work. When the plan drops an owning column and the file still declares the sequence without a binding, psqldef detaches it first. This includes dropping a parent column inherited by a partition. psqldef never emits `DROP SEQUENCE`. An undeclared sequence may still disappear when PostgreSQL drops its owning column.

Table filters also exclude bindings to those tables. When reading a live database, psqldef uses the catalog to check whether a planned drop would remove an excluded sequence. For example, dropping a parent column can remove a sequence owned by a partition in another schema. In that case psqldef rejects the plan before executing any DDL. A partition-local default such as `nextval('c_id_seq')` can hide the dependency from the schema export. The live check still considers it.

For ordinary `INHERITS`, the live check covers a column inherited directly from a single parent with no local definition. Check deeper inheritance chains and multiple parents manually before dropping a column. An offline diff can only check dependencies recorded in its input.

Sequence filters and `OWNED BY` resolve unquoted PostgreSQL names in lowercase. Quoted names keep their case. For example, `T.id` refers to `t.id`, while `t."ID"` names a different column. An unqualified sequence uses the exact schema name returned by `current_schema()`.

These are not covered:

- Inline `CREATE SEQUENCE ... OWNED BY table.column`. Use a separate `ALTER SEQUENCE` after declaring the table.
- Setting a new binding to a view or to a child declared with `CREATE TABLE ... PARTITION OF`. An existing binding can be exported, but applying that export to a fresh database with psqldef reports an error.
- Sequence management with `PSQLDEF_PARSER=pgquery`. This mode ignores sequence declarations and rejects explicit `ALTER SEQUENCE ... OWNED BY`. Use the generic parser to export and manage sequence bindings.
- The sequences of `IDENTITY` columns, because `GENERATED AS IDENTITY` names no sequence. A renamed `IDENTITY` column's sequence name is not preserved.
- `COMMENT ON SEQUENCE` for the sequence of a `serial` or `IDENTITY` column, which is an error.
- Carrying values over. A `serial` column whose schema names a sequence that does not exist yet, as in an export from a database where the column was renamed, moves to a new sequence that starts from its `START` value. psqldef logs a warning; set the value with `setval()`.
- Options that exclude the current value of a sequence, such as raising `MINVALUE` above it. PostgreSQL refuses them, and psqldef does not restart a sequence.
- A `search_path` of several schemas. PostgreSQL writes a sequence in any of them without its schema, so such an export needs the same `search_path` where it is applied.

`manage.sequence` restricts sequence management to those matching a rule, leaving everything else untouched. Rules match the sequence name as PostgreSQL resolves it. For example, a rule for `s` matches `public.S` and `public."s"`. It excludes `public."S"`, even in legacy quoting mode.

```yaml
manage:
  sequence:
    - target: 'app_.*'
```

A rule's `target` is a regexp anchored with `^...$` and matched against the sequence name; the first matching rule wins. `manage.sequence` is scoped by schema the same way `manage.function` is: without `target_schema` the rules reach the default schema only, and with `target_schema` set they reach exactly the schemas it names. A sequence no rule matches is excluded from the diff entirely, on both the desired and the current side, so it is neither created nor altered. The comment of an unmanaged sequence is excluded with it: a comment belongs to the object it describes.

Unlike other `manage` rules, one for a sequence cannot set `drop: true`.

Declaring the sequence that a `serial` column creates is an error. When the column is written as an integer type with `DEFAULT nextval()` instead, the sequence can be declared, but while the column owns it the options are not compared: they log a warning and change nothing.

A column declared as `serial` accepts whichever sequence it already draws from, so a schema that says `bigserial` for a column with a renamed or shared sequence has nothing to change. When such a column gets a wider type, its sequence is widened too, unless `manage.sequence` excludes it or `CREATE SEQUENCE` declares its type; a narrower type leaves the sequence as it is, because another column may use it.

The options of a sequence that already exists are brought in line with the declaration through a single `ALTER SEQUENCE`, since PostgreSQL takes them all in one statement. Only the options a declaration states are compared: `CREATE SEQUENCE s;` against a sequence someone gave a `MAXVALUE` to says nothing about that `MAXVALUE`, so it is left as it is. A schema file produced by `--export` states them all.

`NO MINVALUE` and `NO MAXVALUE` are compared against the bounds PostgreSQL gives a sequence declared without them, which depend on the type and on the sign of the increment: counting up, 1 and the type's maximum; counting down, the type's minimum and -1.

### Managing Functions

`manage.function` restricts function management to those matching a rule, leaving everything else untouched. This is useful when some functions are maintained outside of psqldef (for example an `awsdms_intercept_ddl` event-trigger function installed by AWS DMS, or functions applied by a separate tool):

```yaml
manage:
  function:
    - target: 'app_.*'
    - target: 'tmp_.*'
      drop: true  # allows DROP FUNCTION for these functions
```

Rules are evaluated in order; the first match wins. `target` is a regular expression matched against the function name, anchored with `^...$` (empty matches all). `manage.function` is scoped by schema before a rule is matched. Without `target_schema` the rules reach the default schema only — `current_schema()`, taken from the connection's `search_path`. With `target_schema` set they reach exactly the schemas it names, and the default schema is out of scope unless `target_schema` names it as well. A function written with no schema qualifier belongs to the default schema either way. Functions in a schema the rules do not reach match no rule and are left untouched (schema-qualified rules are not implemented yet). Functions matching no rule are left completely untouched: their definitions in the desired schema are ignored, and their existing definitions are excluded from the diff and `--export`.

`drop` (default `false`) controls whether `DROP FUNCTION` is emitted for a managed function that is missing from the desired schema. As with `manage.privilege`, the rule's `drop` decides alone, independent of the global `enable_drop`: a function matched by a `drop: true` rule can be dropped even when `enable_drop` is `false`, while otherwise the drop is commented out as `-- Skipped: ...`.

If `manage.function` is omitted, all functions are managed as before. An empty `manage.function:` section manages all functions but disables drop for all of them by default.

### Managing Privileges

`manage.privilege` declares which grantees' (roles') privileges psqldef manages, replacing the deprecated `managed_roles` list, and controls REVOKE per rule:

```yaml
manage:
  privilege:
    - target: 'readonly_.*'
    - target: 'app_.*'
      drop: true  # allows REVOKE for these roles
```

Rules are evaluated in order; the first match wins. `target` is a regular expression matched against the grantee name, anchored with `^...$` (empty matches all). Grantees matching no rule are left completely untouched: their GRANTs in the desired schema are ignored, and their existing privileges are excluded from the diff and `--export`.

`drop` (default `false`) controls whether REVOKE statements are emitted for that grantee — for privileges that drifted or were removed from the desired schema, and for `REVOKE GRANT OPTION FOR` downgrades. Unlike the legacy behavior where REVOKE was tied to the global `enable_drop`, the rule's `drop` decides alone: a role with `drop: true` converges even when `enable_drop` is `false` (destructive object drops stay blocked), and a role with `drop: false` only ever gains privileges, with skipped revokes shown as `-- Skipped: ...`.

When `manage.privilege` is set, the deprecated `managed_roles` option is ignored (a warning is logged if both are present). An empty `manage.privilege:` section manages all grantees with REVOKE disabled by default.

Ownership is configured separately with `manage.owner`; see [Managing Owners](#managing-owners). Until psqldef v4, `manage.privilege` or `managed_roles` without `manage.owner` also manages the owners of all roles, and a deprecation warning is logged.

### Managing Owners

`manage.owner` declares which roles' ownership psqldef manages, for tables, partition parents and children, views, and materialized views:

```yaml
manage:
  owner: [app_owner, app_migrator]
```

`manage.owner` takes one of:

- a list of role names: manage the ownership of objects owned by these roles
- `true`: manage the ownership of objects owned by any role
- `false`: do not manage ownership

Role names match exactly as written, like `managed_roles`; they are neither regular expressions nor case-folded. An empty value (`owner:` or `owner: []`) is an error, because an empty section means "everything" for the other `manage:` keys.

An `ALTER TABLE`, `ALTER VIEW`, or `ALTER MATERIALIZED VIEW ... OWNER TO` declaration in the desired schema changes the owner only when both the current owner and the declared owner are managed roles. psqldef never takes an object away from an unmanaged role, and never gives one to an unmanaged role; a declaration outside the list is ignored with a warning. For a new object, the declared owner is applied when it is a managed role. Omitting the declaration preserves the current owner, including when a view must be recreated.

`--export` emits `OWNER TO` only for objects owned by a managed role. With `owner: false`, the export has no `OWNER TO` statements, and the desired schema's `OWNER TO` statements are ignored.

`manage.owner` is independent of `manage.privilege`: you can manage GRANTs without managing owners, and the other way round.

If `manage.owner` is omitted, ownership follows privilege management until psqldef v4: with `manage.privilege` or `managed_roles` set, the owners of all roles are managed (as with `owner: true`), and psqldef logs a warning asking you to set `manage.owner` explicitly. From v4, an omitted `manage.owner` means `false`.

## Identifier Quoting

PostgreSQL distinguishes between quoted and unquoted identifiers:
- **Unquoted identifiers** are normalized to lowercase (e.g., `Users` becomes `users`)
- **Quoted identifiers** preserve their exact case (e.g., `"Users"` remains `Users`)

The `legacy_ignore_quotes` configuration option controls how psqldef handles this distinction.

### Quote-Aware Mode (`legacy_ignore_quotes: false`)

When set to `false`, psqldef preserves the quoting from your source SQL:

```sql
-- Source schema (desired.sql)
CREATE TABLE users (
    id bigint NOT NULL PRIMARY KEY,
    name text
);
```

```shell
$ psqldef -U postgres mydb --apply --config-inline="legacy_ignore_quotes: false" < desired.sql
-- Apply --
ALTER TABLE public.users ADD COLUMN name text;
```

In this mode:
- Unquoted identifiers remain unquoted in generated DDL
- Quoted identifiers remain quoted in generated DDL
- This matches PostgreSQL's actual case-sensitivity semantics

### Legacy Mode (`legacy_ignore_quotes: true`)

When set to `true` (current default), all identifiers are quoted in output:

```shell
$ psqldef -U postgres mydb --apply --config-inline="legacy_ignore_quotes: true" < desired.sql
-- Apply --
ALTER TABLE "public"."users" ADD COLUMN "name" text;
```

**Problem with legacy mode:** It loses the semantic distinction between quoted and unquoted identifiers. Consider this schema with mixed quoting:

```sql
-- desired.sql: intentionally mixed quoting
CREATE TABLE users (           -- unquoted: normalizes to lowercase
    id bigint PRIMARY KEY
);
CREATE TABLE "AuditLog" (      -- quoted: preserves exact case
    id bigint PRIMARY KEY
);
```

In legacy mode, the output quotes everything uniformly:

```shell
$ psqldef -U postgres mydb --export
CREATE TABLE "public"."users" (
    "id" bigint NOT NULL
);
CREATE TABLE "public"."AuditLog" (
    "id" bigint NOT NULL
);
```

This makes it impossible to tell which identifiers were originally quoted (case-sensitive) vs unquoted (case-insensitive). If you use this exported schema as input, you lose the original intent—`users` is now explicitly quoted when it didn't need to be.

### Migration Guide

The default will change from `true` to `false` in the next major version. To prepare:

1. **Test with `legacy_ignore_quotes: false`** to see if your workflow is affected
2. **Explicitly set the option** in your configuration to avoid surprises during upgrade:

```yaml
# config.yml - explicitly set to maintain current behavior
legacy_ignore_quotes: true
```

Or to adopt the new behavior early:

```yaml
# config.yml - opt-in to quote-aware mode
legacy_ignore_quotes: false
```
