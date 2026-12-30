package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "github.com/tursodatabase/libsql-client-go/libsql"
	_ "modernc.org/sqlite"
)

type schemaEntry struct {
	kind string
	name string
	sql  string
}

func main() {
	outDir := flag.String("out", "local-backups", "directory for private database backups")
	retentionDays := flag.Int("retention-days", 35, "number of daily backups to retain")
	flag.Parse()

	if err := backup(*outDir, *retentionDays); err != nil {
		log.Fatal(err)
	}
}

func backup(outDir string, retentionDays int) error {
	if retentionDays < 1 {
		return errors.New("retention-days must be at least 1")
	}
	remoteURL := os.Getenv("TURSO_DATABASE_URL")
	token := os.Getenv("TURSO_AUTH_TOKEN")
	if remoteURL == "" || token == "" {
		return errors.New("TURSO_DATABASE_URL and TURSO_AUTH_TOKEN are required")
	}
	dsn, err := remoteDSN(remoteURL, token)
	if err != nil {
		return err
	}

	outDir, err = filepath.Abs(outDir)
	if err != nil {
		return fmt.Errorf("resolve backup directory: %w", err)
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return fmt.Errorf("create backup directory: %w", err)
	}
	if err := os.Chmod(outDir, 0o700); err != nil {
		return fmt.Errorf("protect backup directory: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Minute)
	defer cancel()

	remote, err := sql.Open("libsql", dsn)
	if err != nil {
		return fmt.Errorf("open Turso connection: %s", redactedError(err, token, dsn))
	}
	defer remote.Close()
	remote.SetMaxOpenConns(1)
	remote.SetMaxIdleConns(1)
	if err := remote.PingContext(ctx); err != nil {
		return fmt.Errorf("connect to Turso: %s", redactedError(err, token, dsn))
	}

	// The libSQL driver does not support the SQL read-only transaction option.
	// This transaction still performs only schema and row SELECTs.
	sourceTx, err := remote.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("start consistent Turso snapshot: %s", redactedError(err, token, dsn))
	}
	defer sourceTx.Rollback()

	schema, err := readSchema(ctx, sourceTx)
	if err != nil {
		return fmt.Errorf("read Turso schema: %s", redactedError(err, token, dsn))
	}
	tables := make([]schemaEntry, 0)
	for _, entry := range schema {
		if entry.kind == "table" {
			tables = append(tables, entry)
		}
	}
	if len(tables) == 0 {
		return errors.New("Turso returned no application tables; refusing to replace local backups")
	}

	stamp := time.Now().Local()
	tmpPath := filepath.Join(outDir, fmt.Sprintf(".litenotes-%d.partial.sqlite", stamp.UnixNano()))
	placeholder, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary backup: %w", err)
	}
	if err := placeholder.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temporary backup: %w", err)
	}
	published := false
	defer func() {
		if !published {
			_ = os.Remove(tmpPath)
		}
	}()

	local, err := sql.Open("sqlite", tmpPath)
	if err != nil {
		return fmt.Errorf("open local backup: %w", err)
	}
	local.SetMaxOpenConns(1)
	local.SetMaxIdleConns(1)
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		_ = local.Close()
		return fmt.Errorf("protect temporary backup: %w", err)
	}
	if _, err := local.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
		_ = local.Close()
		return fmt.Errorf("prepare local database: %w", err)
	}
	localTx, err := local.BeginTx(ctx, nil)
	if err != nil {
		_ = local.Close()
		return fmt.Errorf("begin local backup: %w", err)
	}

	for _, entry := range schema {
		if entry.kind == "table" {
			if _, err := localTx.ExecContext(ctx, entry.sql); err != nil {
				_ = localTx.Rollback()
				_ = local.Close()
				return fmt.Errorf("create local table %q: %w", entry.name, err)
			}
		}
	}

	var totalRows int64
	expectedRows := make(map[string]int64, len(tables)+1)
	for _, table := range tables {
		count, err := copyTable(ctx, sourceTx, localTx, table.name)
		if err != nil {
			_ = localTx.Rollback()
			_ = local.Close()
			return fmt.Errorf("copy table %q: %s", table.name, redactedError(err, token, dsn))
		}
		expectedRows[table.name] = count
		totalRows += count
	}
	if hasSequence, err := hasSQLiteSequence(ctx, sourceTx); err != nil {
		_ = localTx.Rollback()
		_ = local.Close()
		return fmt.Errorf("check SQLite sequence table: %s", redactedError(err, token, dsn))
	} else if hasSequence {
		// Inserts into AUTOINCREMENT tables have populated the local sequence
		// automatically. Replace those derived values with the source values so
		// deleted high row IDs are not accidentally reused after a restore.
		if _, err := localTx.ExecContext(ctx, "DELETE FROM sqlite_sequence"); err != nil {
			_ = localTx.Rollback()
			_ = local.Close()
			return fmt.Errorf("prepare SQLite sequence table: %w", err)
		}
		count, err := copyTable(ctx, sourceTx, localTx, "sqlite_sequence")
		if err != nil {
			_ = localTx.Rollback()
			_ = local.Close()
			return fmt.Errorf("copy SQLite sequence table: %s", redactedError(err, token, dsn))
		}
		expectedRows["sqlite_sequence"] = count
		totalRows += count
	}

	for _, entry := range schema {
		if entry.kind != "table" {
			if _, err := localTx.ExecContext(ctx, entry.sql); err != nil {
				_ = localTx.Rollback()
				_ = local.Close()
				return fmt.Errorf("create local %s %q: %w", entry.kind, entry.name, err)
			}
		}
	}
	if err := localTx.Commit(); err != nil {
		_ = local.Close()
		return fmt.Errorf("commit local backup: %w", err)
	}
	if err := sourceTx.Commit(); err != nil {
		_ = local.Close()
		return fmt.Errorf("finish Turso snapshot: %s", redactedError(err, token, dsn))
	}

	if _, err := local.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		_ = local.Close()
		return fmt.Errorf("enable local foreign keys: %w", err)
	}
	if err := verifyLocal(ctx, local, expectedRows); err != nil {
		_ = local.Close()
		return err
	}
	if err := local.Close(); err != nil {
		return fmt.Errorf("close local backup: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return fmt.Errorf("protect completed backup: %w", err)
	}

	latest := filepath.Join(outDir, "litenotes-latest.sqlite")
	if err := os.Rename(tmpPath, latest); err != nil {
		return fmt.Errorf("publish latest backup: %w", err)
	}
	published = true

	dayPath := filepath.Join(outDir, "litenotes-"+stamp.Format("20060102")+".sqlite")
	if err := refreshDailyLink(latest, dayPath); err != nil {
		return fmt.Errorf("publish daily backup: %w", err)
	}
	if err := pruneDaily(outDir, stamp.AddDate(0, 0, -retentionDays)); err != nil {
		return fmt.Errorf("prune old backups: %w", err)
	}
	info, err := os.Stat(latest)
	if err != nil {
		return fmt.Errorf("inspect completed backup: %w", err)
	}
	log.Printf("local backup updated: tables=%d rows=%d bytes=%d file=%s", len(tables), totalRows, info.Size(), latest)
	return nil
}

func remoteDSN(rawURL, token string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("parse TURSO_DATABASE_URL: %w", err)
	}
	if u.Scheme != "libsql" && u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("TURSO_DATABASE_URL must use libsql://, https://, or http://")
	}
	query := u.Query()
	query.Set("authToken", token)
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func readSchema(ctx context.Context, tx *sql.Tx) ([]schemaEntry, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT type, name, sql
		FROM sqlite_master
		WHERE type IN ('table','index','view','trigger')
		  AND name NOT LIKE 'sqlite_%'
		  AND sql IS NOT NULL
		ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'index' THEN 1 WHEN 'view' THEN 2 ELSE 3 END, name
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var schema []schemaEntry
	for rows.Next() {
		var entry schemaEntry
		if err := rows.Scan(&entry.kind, &entry.name, &entry.sql); err != nil {
			return nil, err
		}
		schema = append(schema, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return schema, nil
}

func hasSQLiteSequence(ctx context.Context, tx *sql.Tx) (bool, error) {
	var name string
	err := tx.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name='sqlite_sequence'").Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func copyTable(ctx context.Context, source, destination *sql.Tx, table string) (int64, error) {
	rows, err := source.QueryContext(ctx, "SELECT * FROM "+quoteIdentifier(table))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	if len(columns) == 0 {
		return 0, nil
	}

	quotedColumns := make([]string, len(columns))
	placeholders := make([]string, len(columns))
	for i, column := range columns {
		quotedColumns[i] = quoteIdentifier(column)
		placeholders[i] = "?"
	}
	insertSQL := "INSERT INTO " + quoteIdentifier(table) + " (" + strings.Join(quotedColumns, ",") + ") VALUES (" + strings.Join(placeholders, ",") + ")"
	stmt, err := destination.PrepareContext(ctx, insertSQL)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	values := make([]any, len(columns))
	scanTargets := make([]any, len(columns))
	for i := range values {
		scanTargets[i] = &values[i]
	}
	var count int64
	for rows.Next() {
		if err := rows.Scan(scanTargets...); err != nil {
			return count, err
		}
		if _, err := stmt.ExecContext(ctx, values...); err != nil {
			return count, err
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return count, err
	}
	return count, nil
}

func verifyLocal(ctx context.Context, db *sql.DB, expectedRows map[string]int64) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("verify backup integrity: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("backup integrity check failed: %s", result)
	}
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("verify backup foreign keys: %w", err)
	}
	if rows.Next() {
		_ = rows.Close()
		return errors.New("backup has foreign-key violations")
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("read foreign-key check: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close foreign-key check: %w", err)
	}
	for table, expected := range expectedRows {
		var count int64
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoteIdentifier(table)).Scan(&count); err != nil {
			return fmt.Errorf("verify table %q: %w", table, err)
		}
		if count != expected {
			return fmt.Errorf("backup row count mismatch for %q: copied %d, found %d", table, expected, count)
		}
	}
	return nil
}

func quoteIdentifier(value string) string {
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

func refreshDailyLink(latest, daily string) error {
	tmp := daily + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Link(latest, tmp); err != nil {
		if err := copyFile(latest, tmp); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, daily); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func copyFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(destination)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(destination)
		return closeErr
	}
	return os.Chmod(destination, 0o600)
}

func pruneDaily(dir string, cutoff time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	pattern := regexp.MustCompile(`^litenotes-(\d{8})\.sqlite$`)
	for _, entry := range entries {
		match := pattern.FindStringSubmatch(entry.Name())
		if match == nil || entry.IsDir() {
			continue
		}
		day, err := time.ParseInLocation("20060102", match[1], time.Local)
		if err != nil {
			continue
		}
		if day.Before(cutoff) {
			if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func redact(value string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[redacted]")
		}
	}
	return value
}

func redactedError(err error, token, dsn string) string {
	return redact(err.Error(), token, url.QueryEscape(token), dsn)
}
