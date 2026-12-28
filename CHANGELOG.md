<!-- On release, rename [Unreleased] to the version and date, point [unreleased] at the new tag and add the link of the version below it. Do not leave an [Unreleased] section behind. -->

# Changelog

## [Unreleased]

* Adding a column whose name an index expression, the `WHERE` of a partial index or a generated column has in double quotes, as in `WHERE status = "active"`, no longer leaves the index or the stored values wrong. SQLite takes such a name for a string until the column is added, so the index is dropped and created again, and a table with such a generated column is rebuilt.

* Dropping a column with an unnamed `REFERENCES` or `CHECK` in its definition no longer rebuilds the table, unless the `CHECK` reads another column that is dropped too. `DROP COLUMN` drops the constraints written in the definition of the column.

* Dropping a generated column together with a column it reads no longer fails. The generated column is dropped first.

* Adding a column whose generated expression, `CHECK` or `-- hazel:backfill` reads another new column written after it no longer fails. The column it reads is added first.

## [1.4.0] - 2026-11-15

* **BREAKING**: `--allow-table-rebuild` is renamed to `--allow-rebuild`, `HAZEL_ALLOW_TABLE_REBUILD` to `HAZEL_ALLOW_REBUILD`, and `allow-table-rebuild` in the configuration file to `allow-rebuild`. The old names are no longer accepted.

## [1.3.0] - 2026-11-15

* `plan --no-create` and `apply --no-create` fail when the database file does not exist, instead of taking it as an empty database or creating it. `HAZEL_NO_CREATE` and `no-create` in the configuration file set it too.

## [1.2.0] - 2026-11-15

* `fmt` prints the name of each file it rewrites, as `--check` prints the files it would rewrite. It writes a file by renaming a new one over it, so a failure partway through leaves the file as it was; the directory of the file must be writable.

## [1.1.0] - 2026-11-15

* The `-- hazel:backfill EXPRESSION` directive on a column fills the rows already in the table with the value of the expression, when the plan adds the column or makes it `NOT NULL`. An added column is filled in every row and a column made `NOT NULL` in the rows where it is NULL, with an `UPDATE` before the `SET NOT NULL`, or by the copy when the table is rebuilt. So a `NOT NULL` column with no `DEFAULT` can be added to a table that has rows, and a column that holds NULLs can be made `NOT NULL`.

## [1.0.0] - 2026-11-14

* hazel is generally available.

## [0.1.0] - 2026-11-14

* A demo image, `ghcr.io/winebarrel/hazel-demo`, bundles hazel, sqlite3 and a sample database: `docker run --rm -it ghcr.io/winebarrel/hazel-demo`.

* A name written in single quotes where SQLite expects a name, such as `CREATE TABLE 'sq' ('b' TEXT)`, is read as that name. `dump` and the CREATE statements hazel runs keep such a name as it is written.

* The output goes through the command in `HAZEL_PAGER`, run with `sh -c` (`cmd /c` on Windows), when it goes to a terminal. `--pager` uses the pager for any output, and `--no-pager` never does; without `HAZEL_PAGER`, neither does anything. The pager starts on the first output, so a command that prints nothing, or fails before it prints, does not open it.

* `plan`, `apply` and `diff` write the CREATE statements they run in the layout of `dump`: a CREATE TABLE has one column or constraint per line, and names lose the quotes they do not need. The statements are kept that way in the database.

* A CREATE statement that ends with a `--` comment gets its `;` on the next line in the output of `plan`, `apply` and `diff`.

* `hazel fmt SCHEMA_FILE...` lays out the schema files in place, the way `dump` writes the statements. The statements are separated by one blank line, the comments before a statement stay before it, and a comment on the line of a `;` stays on that line. Statements that hazel does not manage and those marked with `-- hazel:execute` are left as they are. The files are loaded together before and after, and nothing is written unless both give the same schema. `--check` writes nothing, prints the files that are not formatted and exits with status 2 when there are any. `--strip-renamed-from` drops the `-- hazel:renamed-from` directives.

* `hazel dump --split=DIR` writes a file for each table, view and virtual table, named after it with `.sql`, holding its CREATE statement, then its indexes and triggers. The directory is created if it does not exist, a file of the same name is overwritten, and files of objects no longer in the database are left alone. A name that differs from an earlier one in case only gets `_2`, `_3` and so on, and a name with `/` or `\` is an error.

* `hazel dump DB` prints the schema of a database as the CREATE statements that make it: each table followed by its indexes and triggers, then the views, each followed by its triggers. Given back as the schema file, the dump plans clean. A CREATE TABLE is laid out with one column or constraint per line, indented by four spaces; nothing else in the statements changes but the whitespace and the quotes of names that do not need them. `--no-format` prints the statements as SQLite keeps them, and `-I` / `-E` select the tables, views and virtual tables.

* `hazel apply DB SCHEMA_FILE...` runs the plan in one transaction, started with `BEGIN IMMEDIATE`, which waits up to `--busy-timeout` (5s by default) for the write lock. It prints each statement with its time, runs the statements marked with `-- hazel:execute` whose condition holds after the DDL, checks the foreign keys before the commit, and rolls everything back when a statement fails. `--skip-foreign-key-check` turns the foreign key check off, and `-- hazel:skip-foreign-key-check` leaves one table out of it. The condition of `-- hazel:execute` must return 0 or 1; any other result, NULL and no rows included, is an error. `plan` shows those statements too, with a note when their condition cannot be evaluated before the DDL.

* The `hazel` command, with `plan` and `diff`. `plan DB SCHEMA_FILE...` prints the DDL that takes a database to the schema files, and `diff OLD_SCHEMA_FILE NEW_SCHEMA_FILE` the DDL that takes one schema file to another. A plan that rebuilds a table fails with exit status 3 unless `--allow-table-rebuild` is given, `--check` exits with status 2 when there are changes, and `-I` / `-E` select the tables, views and virtual tables by name. Options can also come from environment variables (`HAZEL_*`) and from a YAML file given with `-C`.

[unreleased]: https://github.com/winebarrel/hazel/compare/v1.4.0...HEAD
[1.4.0]: https://github.com/winebarrel/hazel/compare/v1.3.0...v1.4.0
[1.3.0]: https://github.com/winebarrel/hazel/compare/v1.2.0...v1.3.0
[1.2.0]: https://github.com/winebarrel/hazel/compare/v1.1.0...v1.2.0
[1.1.0]: https://github.com/winebarrel/hazel/compare/v1.0.0...v1.1.0
[1.0.0]: https://github.com/winebarrel/hazel/compare/v0.1.0...v1.0.0
[0.1.0]: https://github.com/winebarrel/hazel/commits/v0.1.0
