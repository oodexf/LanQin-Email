package app

import "strings"

func insertIgnoreSQL(driver, insert, conflictTarget string) string {
	switch sqlDialect(driver) {
	case databaseDriverMySQL:
		return strings.Replace(insert, "INSERT INTO", "INSERT IGNORE INTO", 1)
	case databaseDriverPostgres:
		return insert + " ON CONFLICT " + conflictTarget + " DO NOTHING"
	default:
		return strings.Replace(insert, "INSERT INTO", "INSERT OR IGNORE INTO", 1)
	}
}

func upsertSQL(driver, insert, conflictTarget, update, mysqlUpdate string) string {
	if sqlDialect(driver) == databaseDriverMySQL {
		return insert + " ON DUPLICATE KEY UPDATE " + mysqlUpdate
	}
	return insert + " ON CONFLICT " + conflictTarget + " DO UPDATE SET " + update
}

func scalarMaxSQL(driver, left, right string) string {
	if sqlDialect(driver) == databaseDriverSQLite {
		return "MAX(" + left + "," + right + ")"
	}
	return "GREATEST(" + left + "," + right + ")"
}

// groupConcatSQL aggregates expr into a comma-separated string. SQLite and MySQL
// provide GROUP_CONCAT; PostgreSQL only has string_agg.
func groupConcatSQL(driver, expr string) string {
	if sqlDialect(driver) == databaseDriverPostgres {
		return "string_agg(" + expr + ", ',')"
	}
	return "GROUP_CONCAT(" + expr + ")"
}

// concatSQL joins string expressions. MySQL treats || as logical OR unless
// PIPES_AS_CONCAT is enabled, so it needs CONCAT().
func concatSQL(driver string, parts ...string) string {
	if sqlDialect(driver) == databaseDriverMySQL {
		return "CONCAT(" + strings.Join(parts, ",") + ")"
	}
	return strings.Join(parts, " || ")
}

// mailboxAddressesSQL aggregates a user's mailbox addresses (upstream helper).
func mailboxAddressesSQL(driver string) string {
	return groupConcatSQL(driver, "mb.address")
}

func permissionGroupRenameSQL(driver string) string {
	if sqlDialect(driver) == databaseDriverMySQL {
		return `UPDATE permission_groups SET name=CONCAT(name,' (',id,')') WHERE name=? AND id<>?`
	}
	return `UPDATE permission_groups SET name=name || ' (' || id || ')' WHERE name=? AND id<>?`
}

func permissionGroupSystemColumnSQL(driver string) string {
	if sqlDialect(driver) == databaseDriverMySQL {
		return "`system`"
	}
	return "system"
}

func keyColumnSQL(driver string) string {
	if sqlDialect(driver) == databaseDriverMySQL {
		return "`key`"
	}
	return "key"
}

func apiTokenLastUsedUpdateSQL(driver string) string {
	if sqlDialect(driver) == databaseDriverSQLite {
		return `UPDATE api_tokens SET last_used_at=?
			WHERE id=? AND (last_used_at IS NULL OR julianday(last_used_at) < julianday(?))`
	}
	return `UPDATE api_tokens SET last_used_at=?
		WHERE id=? AND (last_used_at IS NULL OR last_used_at < ?)`
}

func sqlDialect(driver string) string {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "mysql":
		return databaseDriverMySQL
	case "pg", "pgsql", "postgres", "postgresql":
		return databaseDriverPostgres
	default:
		return databaseDriverSQLite
	}
}

// lockUserQuotaRowSQL returns a statement that takes an exclusive lock on a user's
// row, used to serialize rate-limit checks that must count rows before inserting.
//
// Counting and then inserting is not safe on its own: PostgreSQL's READ COMMITTED
// and MySQL's REPEATABLE READ both let two concurrent transactions observe the same
// count, and SQLite's busy-timeout retries only the blocked statement, leaving the
// earlier count stale. Serializing on the user row makes the second transaction wait
// until the first commits, so its subsequent count sees the new row.
//
// SQLite has no row-level locking and no FOR UPDATE, so a no-op write is used there
// to promote the transaction to a writer. Elsewhere FOR UPDATE locks without
// producing a dead tuple.
func lockUserQuotaRowSQL(driver string) string {
	if sqlDialect(driver) == databaseDriverSQLite {
		return `UPDATE users SET updated_at=updated_at WHERE id=?`
	}
	return `SELECT id FROM users WHERE id=? FOR UPDATE`
}
